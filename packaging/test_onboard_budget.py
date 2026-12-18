import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

SCRIPT_PATH = Path(__file__).resolve().parent.parent / "skills" / "csm-expand" / "scripts" / "onboard.py"
SPEC = importlib.util.spec_from_file_location("onboard", SCRIPT_PATH)
onboard = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(onboard)


class TestOnboardBudgetGuard(unittest.TestCase):
    def test_static_run_writer_version_before_discovery(self):
        version = dict(plugin_protocol_version="cepp/v2", skill_protocol_version="m01.6",
                       graph_version="csm-static-v1", default_config_path="unused")
        for schema, reason in ((17, "incompatible_csm"), (18, "cli_not_found")):
            with self.subTest(schema=schema), tempfile.TemporaryDirectory() as work:
                argv = ["onboard.py", "discover", "example", "example-cli", "--work", work]
                with (patch("sys.argv", argv),
                      patch.object(onboard, "csm", return_value=dict(version, storage_schema_version=schema)) as cli,
                      patch.object(onboard.shutil, "which", return_value=None),
                      patch.object(onboard, "stop", side_effect=SystemExit(1)) as stop,
                      self.assertRaises(SystemExit)):
                    onboard.main()
                cli.assert_called_once_with("version")
                stop.assert_called_once_with(reason)

    def test_shared_dispatch_ledger_and_tighter_env_limit_are_preserved(self):
        with patch.dict("os.environ", {"CSM_BUDGET_LEDGER": "/private/shared.json"}, clear=True):
            self.assertEqual(onboard.dispatch_budget_args(Path("work"), 5, 1), [])
        with patch.dict("os.environ", {"CSM_MAX_LIVE_TURNS": "2"}, clear=True):
            self.assertEqual(onboard.dispatch_budget_args(Path("work"), 5, 1)[-1], "2")

    def test_corrupt_driver_ledger_cannot_reset_usage(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "budget.json"
            for raw in ('null', '{}', '{"schema_version":1,"attempts":[{}]}',
                        '{"schema_version":1,"entries":[]}'):
                path.write_text(raw)
                with self.assertRaises(ValueError):
                    onboard.reserve_live_budget(path, "pi", 2, 2, tmp)
                self.assertEqual(path.read_text(), raw)

    def test_hard_cap_blocks_over_budget_and_counts_uncertain_attempts(self):
        with tempfile.TemporaryDirectory() as tmp:
            ledger = Path(tmp) / "budget-ledger.json"

            # First 2-turn reservation succeeds under cap=4
            a1, used1 = onboard.reserve_live_budget(ledger, "codex", 4, 2, tmp)
            self.assertIsNotNone(a1)
            self.assertEqual(used1, 0)

            # Finalize with 2 actual turns
            data = onboard.finalize_live_budget(ledger, a1, 2, "passed")
            self.assertEqual(onboard.ledger_used_turns(data, "codex"), 2)

            # Second 2-turn reservation succeeds (2 + 2 <= 4), left uncertain (not finalized!)
            a2, used2 = onboard.reserve_live_budget(ledger, "codex", 4, 2, tmp)
            self.assertIsNotNone(a2)
            self.assertEqual(used2, 2)

            # Third reservation MUST fail closed (uncertain attempt counts as 2 -> used=4, 4+1 > 4)
            a3, used3 = onboard.reserve_live_budget(ledger, "codex", 4, 1, tmp)
            self.assertIsNone(a3)
            self.assertEqual(used3, 4)

            # Different executor has independent budget
            p1, pused = onboard.reserve_live_budget(ledger, "pi", 4, 2, tmp)
            self.assertIsNotNone(p1)
            self.assertEqual(pused, 0)


if __name__ == "__main__":
    unittest.main()
