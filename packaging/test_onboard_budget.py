import importlib.util
import os
import subprocess
import sys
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

    def test_exclusive_budget_across_processes(self):
        script = """
from runpy import run_path
import sys
driver = run_path(sys.argv[1])
attempt, used = driver['reserve_live_budget'](sys.argv[2], 'ex', 1, 1, 'work')
print('reserved' if attempt else 'blocked')
"""
        with tempfile.TemporaryDirectory() as tmp:
            ledger = Path(tmp) / "budget.json"
            procs = [subprocess.Popen([sys.executable, "-B", "-c", script, SCRIPT_PATH, ledger],
                                      stdout=subprocess.PIPE, text=True) for _ in range(5)]
            results = [p.communicate(timeout=20)[0].strip() for p in procs]
            self.assertEqual([p.returncode for p in procs], [0] * len(procs))
            self.assertCountEqual(results, ["reserved", "blocked", "blocked", "blocked", "blocked"])

    @unittest.skipUnless(os.name == "nt", "requires a Windows ACL")
    def test_private_directory_rejects_world_readable_acl(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            self.assertTrue(onboard.private_work_directory(path))
            subprocess.run(["icacls.exe", tmp, "/grant", "*S-1-1-0:(R)"], stdout=subprocess.PIPE, check=True)
            self.assertFalse(onboard.private_work_directory(path))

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
