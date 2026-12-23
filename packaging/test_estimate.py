import unittest
from pathlib import Path
from runpy import run_path

estimate = run_path(str(Path(__file__).resolve().parents[1] / "skills/csm/scripts/estimate.py"))["estimate"]


class TestEstimate(unittest.TestCase):
    def test_partial_messages_are_a_subtotal(self):
        rates = {"currency": "TEST", "per_million": {
            "demo": {"uncached_input": "2", "cached_input": "1", "output": "4"}}}
        attempt = dict(known=True, partial=True, executor="demo", input_tokens=30,
                       cached_input_tokens=20, uncached_input_tokens=10, output_tokens=5,
                       input_includes_cached=True, output_includes_reasoning=True)
        status = {"usage_summary": {"attempts": [attempt]}}
        result = estimate(status, rates)
        self.assertEqual(result["estimated_subtotal"], "0.00006")
        self.assertIsNone(result["estimated_total"])

    def test_partial_and_repair(self):
        rates = {"currency": "TEST", "per_million": {
            "demo": {"uncached_input": 2, "cached_input": "0.5", "output": 4}}}
        usage = dict(known=True, input_tokens=100, cached_input_tokens=20,
                     output_tokens=5, reasoning_output_tokens=3, total_tokens=105)
        attempt = dict(attempt_id=1, task_id="api", executor="demo", usage=usage, mode="build")
        status = dict(graph_version="csm-task-plan-v1", run_id="demo",
                      attempts=[attempt, dict(attempt, attempt_id=2, mode="review_repair")])
        self.assertEqual(estimate(status, rates)["estimated_total"], "0.00038")
        status.update(graph_version="csm-static-v1")
        status["attempts"].append(dict(attempt, attempt_id=3, not_dispatched=True))
        self.assertEqual(estimate(status, rates)["estimated_total"], "0.00038")
        for change, reason in [({"usage": None}, "unknown_usage"),
                               ({"executor": "other"}, "missing_rate"),
                               ({"usage": dict(usage, cached_input_tokens=200)}, "inconsistent_usage")]:
            status["attempts"][1] = dict(attempt, **change)
            result = estimate(status, rates)
            self.assertIsNone(result["estimated_total"])
            self.assertEqual(result["estimated_subtotal"], "0.00019")
            self.assertEqual(result["attempts"][1]["reason"], reason)
        rates["per_million"]["demo"]["output"] = -1
        with self.assertRaises(ValueError):
            estimate(status, rates)

    def test_section5_reconciliation_sample(self):
        # Input 1,000 (cached 400 + cache_write 100 -> uncached 500),
        # Output 200 (includes reasoning 80), Total 1,200.
        # Synthetic per-1k rates: uncached=2, cached=0.5, cache_write=3, output=5 -> 2.5.
        card = {
            "version": "test-v1",
            "rules": [{
                "id": "synth", "provider": "synthetic", "model": "m1",
                "rate_version": "2026-12", "currency": "TEST", "unit_tokens": 1000,
                "uncached_input": "2", "cached_input": "0.5", "cache_write": "3", "output": "5",
            }],
        }
        attempt = {
            "dispatch_id": "run-1:step-001", "task_id": "api", "executor": "synth",
            "known": True, "provider": "synthetic", "model": "m1", "billing_mode": "api_metered",
            "input_tokens": 1000, "uncached_input_tokens": 500, "cached_input_tokens": 400,
            "cache_write_tokens": 100, "output_tokens": 200, "reasoning_tokens": 80, "total_tokens": 1200,
            "output_includes_reasoning": True,
        }
        status = {"run_id": "r1", "usage_summary": {"attempts": [attempt, attempt]}}
        res = estimate(status, card)
        self.assertEqual(res["by_currency"]["TEST"]["known_subtotal"], "2.5")
        self.assertEqual(res["by_currency"]["TEST"]["estimated_total"], "2.5")
        # Adding one unknown dispatch keeps known_subtotal=2.5 and sets estimated_total=None.
        status["usage_summary"]["attempts"].append({"dispatch_id": "run-1:step-002", "known": False})
        res2 = estimate(status, card)
        self.assertEqual(res2["by_currency"]["TEST"]["known_subtotal"], "2.5")
        self.assertIsNone(res2["by_currency"]["TEST"]["estimated_total"])

    def test_normalized_counters_take_priority_over_legacy_receipts(self):
        card = {"currency": "TEST", "per_million": {
            "demo": {"uncached_input": 2, "cached_input": 1, "output": 4}}}
        attempt = dict(known=True, executor="demo", input_tokens=100, uncached_input_tokens=80,
                       cached_input_tokens=20, output_tokens=5, dispatch_id="d1")
        status = dict(graph_version="csm-static-v1", run_id="demo",
                      attempts=[dict(task_id="api", attempt_id=2, mode="build",
                                     usage=dict(known=True, input_tokens=250, output_tokens=15))],
                      usage_summary={"attempts": [attempt]})
        self.assertEqual(estimate(status, card)["estimated_total"], "0.0002")
        for billing in ("subscription", "local", "included", "free", "unknown", "flat_rate"):
            status["usage_summary"]["attempts"] = [dict(attempt, billing_mode=billing)]
            self.assertIsNone(estimate(status, card)["estimated_total"])

    def test_no_silent_guess_about_prices_or_usage(self):
        rule = dict(executor="demo", currency="TEST", unit_tokens=1000,
                    uncached_input="2", cached_input="0.5", output="4", reasoning_output="10")
        att = dict(known=True, executor="demo", input_tokens=100, uncached_input_tokens=80,
                   cached_input_tokens=20, output_tokens=5, reasoning_tokens=2, dispatch_id="d1")

        def price(*rows, **fields):
            return estimate({"usage_summary": {"attempts": [dict(att, **fields)]}},
                            {"rules": rows or [rule]})["attempts"][0]

        self.assertEqual(price()["reason"], "ambiguous_reasoning_accounting")
        self.assertEqual(price(output_includes_reasoning=True)["estimate"], "0.202")
        self.assertEqual(price(output_includes_reasoning=False)["estimate"], "0.21")
        self.assertEqual(price(rule, rule)["reason"], "ambiguous_rate_rule")
        self.assertEqual(price(cached_input_tokens=None)["reason"], "unknown_cached_input_usage")
        self.assertEqual(price(dict(rule, cache_write="2"))["reason"], "cache_write_unknown")
        self.assertEqual(price(output_tokens=-1)["reason"], "inconsistent_usage")
        for bad in ("1/2", "0x11", "1_000", "1e999999", "NaN", "-1"):
            with self.assertRaises((ValueError, ArithmeticError)):
                price(dict(rule, output=bad))
        with self.assertRaisesRegex(ValueError, "csm status --rates"):
            price(dict(rule, effective_from="2099-01-01"))
        with self.assertRaisesRegex(ValueError, "conflicting"):
            estimate({"usage_summary": {"attempts": [att, dict(att, output_tokens=42)]}}, {"rules": [rule]})
        report = {"completeness": "partial", "attempts": []}
        self.assertEqual(estimate({"cost_report": report}, {}), report)
