"""Read an existing CSM cost report or estimate simple offline price tables.

The host owns dated pricing and overlapping rule selection. Offline estimates
use the normalized per-dispatch counters when available, even for per_million.
"""

import json
import re
import sys
from decimal import Decimal

RATE = re.compile(r"[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]{1,3})?")
COUNTS = ("input_tokens", "uncached_input_tokens", "output_tokens",
          "cached_input_tokens", "cache_write_tokens", "reasoning_tokens")
SELECTORS = ("provider", "model", "executor", "billing_mode")


def _dec(value):
    text = str(value).strip()
    if not RATE.fullmatch(text) or Decimal(text) < 0:
        raise ValueError("rates must be finite nonnegative decimals")
    return Decimal(text)


def _fmt(value):
    return format(value.normalize(), "f") if value else "0"


def _unique(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise ValueError("duplicate JSON member")
    return obj


def _rules(prices, legacy):
    if legacy:
        rows = [dict(row, executor=name, currency=prices["currency"], unit_tokens=1_000_000)
                for name, row in prices["per_million"].items()]
    else:
        rows = prices["rules"]
    if not rows:
        raise ValueError("missing rates")
    for row in rows:
        if not any(row.get(key) for key in ("model", "provider", "executor")):
            raise ValueError("missing rate selector")
        if not row["currency"].strip() or type(row["unit_tokens"]) is not int or row["unit_tokens"] <= 0:
            raise ValueError("missing currency or invalid unit_tokens")
        if row.get("effective_from"):
            raise ValueError("use csm status --rates for effective dates")
        for field in ("uncached_input", "output", "cached_input", "cache_write", "reasoning_output"):
            if field in ("uncached_input", "output") or field in row:
                _dec(row[field])
    return rows


def _legacy_attempt(raw):
    u = raw.get("usage") or {}
    a = dict(u, executor=raw.get("executor"), task_id=raw["task_id"])
    if u.get("known") is True:
        if u.get("detail"):
            raise ValueError("use csm status --rates for extended usage without usage_summary")
        inp, cached, out, total = (u.get(k) for k in ("input_tokens", "cached_input_tokens", "output_tokens", "total_tokens"))
        if (any(type(n) is not int or n < 0 for n in (inp, cached, out, total))
                or cached > inp or inp + out != total):
            a["inconsistent"] = True
        else:
            a.update(uncached_input_tokens=inp - cached, output_includes_reasoning=True)
    return a


def _price(a, rules):
    if a.get("inconsistent") or any(a.get(k) is not None and (type(a[k]) is not int or a[k] < 0) for k in COUNTS):
        return None, None, "inconsistent_usage"
    if a.get("known") is not True:
        return None, None, "unknown_usage"
    mode = (a.get("billing_mode") or "").strip().lower()
    if mode not in ("", "api_metered", "metered"):
        reason = {"subscription": "subscription_plan", "local": "local_model"}.get(mode, "non_metered_or_unknown")
        return None, None, reason
    if any(a.get(k) is None for k in COUNTS[:3]):
        return None, None, "missing_token_fields"
    matches = [r for r in rules if all(not r.get(k) or r[k] == a.get(k) for k in SELECTORS)]
    if len(matches) != 1:
        return None, None, "ambiguous_rate_rule" if matches else "missing_rate"
    rule = matches[0]
    cached, written, reasoning = (a.get(k) for k in COUNTS[3:])
    uncached_rate, out_rate = _dec(rule["uncached_input"]), _dec(rule["output"])
    if (cached is None and a["input_tokens"] and a.get("input_includes_cached") is not False
            and _dec(rule.get("cached_input", uncached_rate)) != uncached_rate):
        return None, None, "unknown_cached_input_usage"
    if written is None and _dec(rule.get("cache_write", 0)):
        return None, None, "cache_write_unknown"
    amount = a["uncached_input_tokens"] * uncached_rate
    for count, key in ((cached, "cached_input"), (written, "cache_write")):
        if count:
            if key not in rule:
                return None, None, "missing_" + key + "_rate"
            amount += count * _dec(rule[key])
    output = a["output_tokens"]
    reasoning_rate = _dec(rule.get("reasoning_output", out_rate))
    if reasoning is None and output and reasoning_rate != out_rate:
        return None, None, "reasoning_tokens_unknown"
    if reasoning:
        if type(a.get("output_includes_reasoning")) is not bool:
            return None, None, "ambiguous_reasoning_accounting"
        if a["output_includes_reasoning"]:
            if reasoning > output:
                return None, None, "inconsistent_usage"
            output -= reasoning
        amount += reasoning * reasoning_rate
    return (amount + output * out_rate) / rule["unit_tokens"], rule["currency"], None


def estimate(status, prices):
    if status.get("cost_report") is not None:
        return status["cost_report"]
    legacy = "per_million" in prices
    if legacy and "rules" in prices:
        raise ValueError("choose one price table format")
    rules = _rules(prices, legacy)
    raw = [a for a in status.get("attempts") or [] if not a.get("not_dispatched")]
    attempts = (status.get("usage_summary") or {}).get("attempts")
    if attempts is None:
        if not legacy or status.get("graph_version") not in ("csm-task-plan-v1", "csm-static-v1") or "attempts" not in status:
            raise ValueError("expected full status with usage_summary or legacy attempts")
        attempts = [_legacy_attempt(a) for a in raw]
    seen, totals, details = {}, {}, []
    for index, a in enumerate(attempts):
        did = a.get("dispatch_id")
        if did and did in seen:
            if seen[did] != a:
                raise ValueError("conflicting observations of one dispatch")
            continue
        if did:
            seen[did] = a
        item = {k: a.get(k) for k in ("dispatch_id", "task_id", "executor", "model")}
        if legacy and len(raw) == len(attempts):
            item.update(attempt_id=raw[index].get("attempt_id"), mode=raw[index].get("mode"))
        amount, cur, reason = _price(a, rules)
        if a.get("partial"):
            item["partial"] = True
        item["estimate"] = None if reason else _fmt(amount)
        if reason:
            item["reason"] = reason
        else:
            item["currency"] = cur
            totals.setdefault(cur, []).append(amount)
        details.append(item)
    priced = sum(map(len, totals.values()))
    result = dict(run_id=status.get("run_id"), scope="executor_only", priced_steps=priced,
                  total_steps=len(details), attempts=details)
    complete = (bool(priced) and priced == len(details) and len(totals) == 1
                and not any(item.get("partial") for item in details))
    if legacy:
        cur = prices["currency"]
        subtotal = _fmt(sum(totals[cur])) if priced else None
        return dict(result, currency=cur, estimated_subtotal=subtotal, estimated_total=subtotal if complete else None)
    by_currency = {}
    for cur, amounts in totals.items():
        subtotal = _fmt(sum(amounts))
        by_currency[cur] = dict(currency=cur, priced_attempts=len(amounts), known_subtotal=subtotal,
                                estimated_total=subtotal if complete else None)
    return dict(result, by_currency=by_currency, rate_card_version=prices.get("version", ""))


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("usage: estimate.py PRICES.json < status.json")
    try:
        with open(sys.argv[1], encoding="utf-8") as source:
            prices = json.load(source, parse_float=Decimal, object_pairs_hook=_unique)
        print(json.dumps(estimate(json.load(sys.stdin, object_pairs_hook=_unique), prices), indent=2))
    except (OSError, KeyError, ValueError, ArithmeticError, TypeError, AttributeError) as error:
        sys.exit(f"Cannot estimate charges: {error}")
