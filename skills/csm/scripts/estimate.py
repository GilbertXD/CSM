"""Estimate token charges from CSM status JSON using supplied rate cards.

Supports both CSM's unified `usage_summary` / `cost_report` output and legacy
task-plan `attempts` + `per_million` price tables. When CSM already produced
`cost_report`, prefer its exact result directly; otherwise apply the same
fixed-point Decimal rules without double-counting or fabricating totals.
"""

import json
import sys
from decimal import Decimal

FIELDS = ("uncached_input", "cached_input", "output")


def _dec(value):
    d = Decimal(str(value))
    if not d.is_finite() or d < 0:
        raise ValueError("rates must be finite and nonnegative")
    return d


def _fmt(value):
    s = format(value.normalize(), "f")
    if "." in s:
        s = s.rstrip("0").rstrip(".")
    return s or "0"


def _estimate_rate_card(status, prices):
    summary = status.get("usage_summary")
    attempts = (summary or {}).get("attempts") or []
    rules = prices.get("rules") or []
    seen = set()
    by_currency = {}
    details = []
    unpriced = 0
    for att in attempts:
        did = att.get("dispatch_id")
        if did and did in seen:
            continue
        if did:
            seen.add(did)
        item = dict(
            dispatch_id=did,
            task_id=att.get("task_id"),
            executor=att.get("executor"),
            model=att.get("model"),
            estimate=None,
        )
        if att.get("inconsistent"):
            item["reason"] = "inconsistent_usage"
            unpriced += 1
        elif not att.get("known"):
            item["reason"] = "unknown_usage"
            unpriced += 1
        elif att.get("billing_mode") in ("subscription", "local"):
            item["reason"] = "subscription_plan" if att["billing_mode"] == "subscription" else "local_model"
            unpriced += 1
        elif att.get("uncached_input_tokens") is None or att.get("output_tokens") is None:
            item["reason"] = "ambiguous_cache_accounting"
            unpriced += 1
        else:
            rule = None
            for r in rules:
                if r.get("model") and r["model"] == att.get("model") and (not r.get("provider") or r["provider"] == att.get("provider")):
                    rule = r
                    break
            if rule is None:
                for r in rules:
                    if not r.get("model") and r.get("executor") and r["executor"] == att.get("executor"):
                        rule = r
                        break
            if rule is None:
                item["reason"] = "missing_rate"
                unpriced += 1
            else:
                unit = _dec(rule["unit_tokens"])
                if unit <= 0:
                    raise ValueError("unit_tokens must be positive")
                amount = Decimal(att["uncached_input_tokens"]) * _dec(rule["uncached_input"])
                cached = att.get("cached_input_tokens") or 0
                if cached:
                    amount += Decimal(cached) * _dec(rule["cached_input"])
                cw = att.get("cache_write_tokens") or 0
                if cw:
                    amount += Decimal(cw) * _dec(rule["cache_write"])
                amount += Decimal(att["output_tokens"]) * _dec(rule["output"])
                amount /= unit
                cur = rule["currency"]
                item["currency"] = cur
                item["estimate"] = _fmt(amount)
                bucket = by_currency.setdefault(cur, {"subtotal": Decimal(0), "priced": 0})
                bucket["subtotal"] += amount
                bucket["priced"] += 1
        details.append(item)
    out_cur = {}
    for cur, bucket in by_currency.items():
        sub = _fmt(bucket["subtotal"])
        total = sub if unpriced == 0 and len(by_currency) == 1 and bucket["priced"] == len(details) and details else None
        out_cur[cur] = dict(currency=cur, priced_attempts=bucket["priced"], known_subtotal=sub, estimated_total=total)
    return dict(
        run_id=status.get("run_id"),
        rate_card_version=prices.get("version", ""),
        scope="executor_only",
        priced_steps=len(details) - unpriced,
        total_steps=len(details),
        by_currency=out_cur,
        attempts=details,
    )


def estimate(status, prices):
    if "cost_report" in status and status["cost_report"] is not None:
        return status["cost_report"]
    if "rules" in prices and "usage_summary" in status:
        return _estimate_rate_card(status, prices)
    if status.get("graph_version") not in ("csm-task-plan-v1", "csm-static-v1"):
        raise ValueError("expected task plan status or unified usage_summary")
    currency = prices["currency"]
    if not isinstance(currency, str) or not currency.strip():
        raise ValueError("missing currency")
    rates = {}
    for name, row in prices["per_million"].items():
        rates[name] = tuple(_dec(row[key]) for key in FIELDS)

    subtotal = Decimal(0)
    details = []
    for attempt in status["attempts"] or []:
        if attempt.get("not_dispatched"):
            continue
        aid = attempt.get("attempt_id")
        task = attempt["task_id"]
        executor = attempt.get("executor")
        usage = attempt.get("usage")
        item = dict(attempt_id=aid, task_id=task, executor=executor,
                    mode=attempt["mode"], estimate=None)
        if not usage or usage.get("known") is not True:
            item["reason"] = "unknown_usage"
        elif executor not in rates:
            item["reason"] = "missing_rate"
        else:
            counts = [usage[k] for k in ("input_tokens", "cached_input_tokens", "output_tokens", "total_tokens")]
            inp, cached, out, total = counts
            if (any(type(n) is not int or n < 0 for n in counts)
                    or cached > inp or inp + out != total):
                item["reason"] = "inconsistent_usage"
            else:
                amount = sum(n * price for n, price in zip((inp - cached, cached, out), rates[executor])) / 1_000_000
                item["estimate"] = format(amount, "f")
                subtotal += amount
        details.append(item)
    priced = sum(item["estimate"] is not None for item in details)
    return dict(run_id=status["run_id"], scope="executor_only", currency=currency,
                priced_steps=priced, total_steps=len(details),
                estimated_subtotal=format(subtotal, "f") if priced else None,
                estimated_total=format(subtotal, "f") if priced and priced == len(details) else None,
                attempts=details)


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("usage: estimate.py PRICES.json < status.json")
    try:
        with open(sys.argv[1], encoding="utf-8") as source:
            prices = json.load(source, parse_float=Decimal)
        print(json.dumps(estimate(json.load(sys.stdin), prices), indent=2))
    except (OSError, KeyError, ValueError, ArithmeticError, TypeError, AttributeError) as error:
        sys.exit(f"Cannot estimate charges: {error}")
