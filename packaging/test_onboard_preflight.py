"""Offline driver checks in an unpacked host plugin with an isolated PATH."""
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


DRIVER = Path("skills/csm-expand/scripts/onboard.py")
SOURCE = Path(__file__).resolve().parents[1]
CORE = r"""
case "$1 $2" in
  'version ') echo '{"plugin_protocol_version":"cepp/v2","skill_protocol_version":"m01.6","storage_schema_version":18,"graph_version":"csm-static-v1","default_config_path":"unused"}' ;;
  'plugins list') echo "{\"plugins_dir\":\"store\",\"plugins\":$PLUGINS}" ;;
  'instances list') echo '{"instances":[]}' ;;
  'plugins verify') echo '{"manifest":{"capabilities":{},"environment_contract":{"sandbox_owner":"native"}}}' ;;
  'executors check')
    echo "{\"checks\":[{\"name\":\"$FAILURE\",\"ok\":false,\"skipped\":false}],\"details\":\"private failure details\"}"
    exit 1 ;;
  *) exit 99 ;;
esac
"""
UNEXPECTED = 'echo "$0" > "$PATH/unexpected"\nexit 99'


def executable(path, script):
    path.write_text("#!/bin/sh\n" + script + "\n", encoding="utf-8")
    path.chmod(0o700)


@unittest.skipIf(sys.platform == "win32", "POSIX shell fixtures. Windows exercises packaged Core in smoke-windows.ps1")
class TestOnboardPreflight(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name).resolve()
        self.release = self.root / "CSM plugin"
        self.work = self.root / "work"
        self.path = self.root / "commands"
        self.core = self.release / "bin/csm"
        self.package = self.release / "csm-package.json"
        self.driver = self.release / DRIVER
        self.sdk = self.release / "sdk/go"
        for d in (self.work, self.path, self.core.parent, self.driver.parent):
            d.mkdir(mode=0o700, parents=True)
        shutil.copyfile(SOURCE / DRIVER, self.driver)
        executable(self.core, CORE)
        self.package.write_text(json.dumps({"core_sha256": hashlib.sha256(self.core.read_bytes()).hexdigest()}))
        for name in ("agent", "other-agent", "go", "csm"):
            executable(self.path / name, UNEXPECTED)
        self.env = dict(HOME=str(self.root), PATH=str(self.path), PLUGINS="[]", PRIVATE_TEST="private")

    def discover(self, *args, blocked=None):
        result = subprocess.run(
            [sys.executable, "-B", self.driver, "discover", "example", "agent", "--work", self.work, *args],
            cwd=self.root, env=self.env, capture_output=True, text=True, timeout=20,
        )
        self.assertFalse((self.path / "unexpected").exists(), "Unexpected command invocation")
        self.assertEqual(result.stderr, "")
        self.assertNotIn("private failure details", result.stdout)
        self.assertEqual(result.returncode, 1 if blocked else 0, result.stdout)
        doc = json.loads(result.stdout)
        self.assertEqual(doc["state"], "blocked" if blocked else "research", doc)
        if blocked:
            self.assertEqual(doc["reason"], blocked)
            self.assertTrue(doc["next"])
        return doc

    def test_release_does_not_launch_target_other_agents_global_core_or_compiler(self):
        doc = self.discover()
        self.assertEqual(doc["cli"], str(self.path / "agent"))
        self.assertNotIn("toolchain", doc)

    def test_incomplete_release_never_uses_path(self):
        executable(self.core, UNEXPECTED)
        self.discover(blocked="bundled_csm_mismatch")
        self.core.unlink()
        self.discover(blocked="bundled_csm_unavailable")

    def test_parallel_releases_use_the_invoked_skill_location(self):
        other = self.root / "second host"
        shutil.copytree(self.release, other)
        self.core.unlink()
        self.discover(blocked="bundled_csm_unavailable")
        self.driver = self.path / "driver"
        self.driver.symlink_to(other / DRIVER)
        self.discover()

    def test_developer_checkout_supports_path(self):
        self.package.unlink()
        self.core.replace(self.path / "csm")
        self.discover()
        (self.path / "csm").unlink()
        self.discover(blocked="csm_not_found")

    def test_executor_cannot_reenter_onboarding(self):
        self.env["CSM_EXEC_LOCK_FD"] = "3"
        self.core.unlink()
        self.discover(blocked="nested_execution")
        self.assertFalse((self.work / "repo").exists())

    def test_core_cannot_be_its_own_executor(self):
        agent = self.path / "agent"
        agent.unlink()
        agent.symlink_to(self.core)
        self.discover(blocked="nested_execution")

    def test_missing_executable_precedes_optional_go(self):
        (self.path / "agent").unlink()
        self.discover("--toolchain", "go", blocked="cli_not_found")

    def test_existing_adapter_diagnosis_precedes_go_and_redacts_details(self):
        self.env["PLUGINS"] = '[{"name":"example"}]'
        for check, expected in (("auth_prerequisites", "prerequisites_missing"), ("cli_version", "target_mismatch")):
            with self.subTest(check=check):
                self.env["FAILURE"] = check
                result = self.discover("--toolchain", "go", blocked=expected)
                self.assertEqual(result["checks"], [check])

    def test_selected_go_requires_sdk_and_an_offline_compatible_toolchain(self):
        flags = ("--toolchain", "go")
        self.discover(*flags, blocked="sdk_unavailable")
        for package in ("cepp", "plugin"):
            (self.sdk / package).mkdir(parents=True)
        (self.sdk / "go.mod").write_text("module github.com/GilbertXD/CSM/sdk/go\n\ngo 1.27.2\n")
        go = self.path / "go"
        go.unlink()
        self.assertEqual(self.discover(*flags, blocked="go_not_found")["minimum"], "1.27.2")
        executable(go, "echo 'private failure details'")
        self.discover(*flags, blocked="go_probe_failed")
        executable(go, "echo go1.27.1")
        self.assertEqual(self.discover(*flags, blocked="go_too_old")["found"], "go1.27.1")
        executable(go, """
set -e
test "$*" = 'env GOVERSION'
test "$PWD" = "$HOME"
test "$GOWORK/$GOENV/$GOPROXY/$GOTOOLCHAIN" = off/off/off/local
test -z "$PRIVATE_TEST"
echo go1.27.2
""")
        result = self.discover(*flags)["toolchain"]
        self.assertEqual(result["sdk"], str(self.sdk))
        self.assertEqual(result["executable"], str(go))
        self.assertEqual(result["version"], "go1.27.2")


if __name__ == "__main__":
    unittest.main()
