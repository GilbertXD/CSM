"""Offline distribution contracts. Only synthetic hosts run here."""
import hashlib
import json
import os
from pathlib import Path
import platform
from runpy import run_path
import shutil
import subprocess
import tarfile
import tempfile
import unittest
import zipfile
from unittest.mock import patch

build = run_path(str(Path(__file__).with_name("build.py")))
ROOT = build["ROOT"]
TARGET = platform.system().lower() + "/" + {"x86_64": "amd64", "aarch64": "arm64"}.get(
    platform.machine(), platform.machine()
)


class WindowsDistributionTests(unittest.TestCase):
    def test_cross_build_preserves_unix_installer_line_endings(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            binary = directory / "payload/bin/csm"
            binary.parent.mkdir(parents=True)
            binary.write_bytes(b"core")
            with patch("subprocess.run"), patch.dict(
                    build["stage"].__globals__, third_party_notices=lambda *_: "notices"):
                build["stage"](directory, "linux/amd64", build["package_version"](), False)
            installer = (directory / "install.sh").read_bytes()
            self.assertTrue(installer.startswith(b"#!/bin/sh\n"))
            self.assertNotIn(b"\r", installer)

    def test_windows_zip_is_reproducible_and_self_contained(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp)
            release = directory / "release"
            version = build["package_version"]()
            build["prepare"](release, version, False)

            def build_exe(argv, *, env, **kwargs):
                self.assertEqual(env["GOOS"], "windows")
                self.assertEqual(env["GOARCH"], arch)
                self.assertEqual(env["CGO_ENABLED"], "0")
                path = Path(argv[argv.index("-o") + 1])
                self.assertEqual(path.name, "csm.exe")
                path.write_bytes(arch.encode())

            for arch in ("amd64", "arm64"):
                with self.subTest(arch=arch), patch("subprocess.run", side_effect=build_exe), patch.dict(
                        build["stage"].__globals__, third_party_notices=lambda *_: "notices"):
                    build["stage"](release, "windows/" + arch, version, False)
                    first = directory / (arch + ".zip")
                    digest = build["windows_archive"](release, first, "csm")
                    self.assertEqual(digest, build["windows_archive"](release, first.with_suffix(".copy"), "csm"))
                    with zipfile.ZipFile(first) as package:
                        self.assertIsNone(package.testzip())
                        self.assertNotIn("csm/install.sh", package.namelist())
                        self.assertNotIn("csm/payload/bin/csm", package.namelist())
                        self.assertIn("csm/payload/sdk/go/go.sum", package.namelist())
                        self.assertIn("csm/payload/sdk/go/hostfs/acl_windows.go", package.namelist())
                        metadata = json.loads(package.read("csm/payload/csm-package.json"))
                        self.assertEqual(metadata["target"], "windows/" + arch)
                        self.assertEqual(metadata["core_sha256"], hashlib.sha256(arch.encode()).hexdigest())
                        installer = package.read("csm/install.ps1").decode()
                        self.assertIn("windows/" + arch, installer)
                        self.assertNotIn("@VERSION@", installer)
                        self.assertNotIn("@TARGET@", installer)


@unittest.skipUnless(os.name == "posix" and TARGET in build["TARGETS"], "requires a POSIX CSM platform")
class DistributionTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name).resolve() / "test user's home"
        self.package = self.home / "release"
        self.package.mkdir(parents=True)
        self.stage = self.home / "host install"
        self.plugin = self.stage / "plugins/csm"
        self.log = self.home / "invocations"
        self.env = {"HOME": str(self.home), "PATH": str(self.home) + os.pathsep + os.defpath,
                    "CSM_INSTALL_DIR": str(self.stage)}
        for host in ("codex", "agy", "dsh", "pi", "csm"):
            script = self.home / host
            script.write_text('#!/bin/sh\necho "${0##*/} $*" >> "$HOME/invocations"\n')
            script.chmod(0o755)
        self.version = build["package_version"]()
        build["prepare"](self.package, self.version, False)
        core = self.package / "payload/bin/csm"
        core.parent.mkdir()
        core.write_text('#!/bin/sh\necho core >> "$HOME/invocations"\n')
        core.chmod(0o755)
        runtime = self.home / "go"
        runtime.mkdir()
        (runtime / "LICENSE").write_text("Go license text")
        with patch("subprocess.run"), patch("subprocess.check_output", side_effect=[
                f"{runtime}\ngo1.27.2\n", f"runtime\nexample/csm\t\t{ROOT}\n"]):
            build["stage"](self.package, TARGET, self.version, False)

    def install(self, *args, success=True):
        result = subprocess.run([self.package / "install.sh", *args], env=self.env,
                                cwd=self.home, capture_output=True, text=True)
        self.assertEqual(result.returncode == 0, success, result.stderr)

    def test_reproducible_archive_with_private_core_and_no_adapters(self):
        first = self.home / "first.tgz"
        digest = build["archive"](self.package, first, "csm")
        self.assertEqual(digest, build["archive"](self.package, self.home / "second.tgz", "csm"))
        with tarfile.open(first) as tar:
            self.assertTrue(all(item.isfile() and item.mtime == 0 for item in tar))
            self.assertEqual([item.name for item in tar if item.mode & 0o111],
                             ["csm/install.sh", "csm/payload/bin/csm"])
            self.assertNotIn("csm/payload/plugin.json", tar.getnames())
            self.assertFalse(any("/payload/plugins/" in name for name in tar.getnames()))
        (self.package / "link").symlink_to(self.home)
        with self.assertRaisesRegex(ValueError, "symlink"):
            build["archive"](self.package, self.home / "linked.tgz", "csm")

    def test_notices_preserve_upstream_terms_and_reject_missing_license(self):
        dependency = self.home / "module"
        (dependency / "licenses").mkdir(parents=True)
        (dependency / "NOTICE").write_text("Required attribution")
        with self.assertRaisesRegex(ValueError, "missing license"):
            build["license_text"]("example", dependency)
        (dependency / "COPYING").write_text("Main terms")
        (dependency / "licenses/LICENSE-extra").write_text("Other terms")
        args = [f"{self.home / 'go'}\ngo1.27.2\n", f"example/lib\tv1.2.3\t{dependency}\n" * 2]
        with patch("subprocess.check_output", side_effect=args):
            text = build["third_party_notices"]({}, False)
        for phrase in ("example/lib v1.2.3", "Main terms", "Other terms", "Required attribution"):
            self.assertEqual(text.count(phrase), 1)
        self.assertNotIn(str(self.home), text)

    def test_codex_installs_one_local_marketplace(self):
        self.install("codex")
        self.assertEqual(self.log.read_text().splitlines(), [
            f"codex plugin marketplace add {self.stage}", "codex plugin add csm@csm-local"])
        self.assertTrue((self.stage / ".agents/plugins/marketplace.json").is_file())
        metadata = json.loads((self.plugin / "csm-package.json").read_bytes())
        core = (self.plugin / "bin/csm").read_bytes()
        self.assertEqual(metadata["core_sha256"], hashlib.sha256(core).hexdigest())
        self.assertEqual((self.plugin / "LICENSE").read_bytes(), (ROOT / "LICENSE").read_bytes())
        notices = (self.plugin / "THIRD_PARTY_NOTICES.txt").read_text()
        self.assertIn("Go license text", notices)
        self.assertNotIn("Monitor npm", notices)
        self.assertFalse(metadata["monitor"])
        self.assertFalse((self.plugin / ".mcp.json").exists())
        self.assertFalse((self.plugin / "plugin.json").exists())
        self.assertTrue((self.plugin / "docs/cepp-v2.md").is_file())
        for name in (*build["SKILL_FILES"], "sdk/go/go.mod", "docs/onboarding.md",
                     "sdk/go/examples/refplugin/main.go"):
            self.assertEqual((ROOT / name).read_bytes(), (self.plugin / name).read_bytes())
        self.install("codex", success=False)
        self.assertEqual(len(self.log.read_text().splitlines()), 2)

    def test_antigravity_validation_precedes_install(self):
        self.install("antigravity")
        self.assertEqual(self.log.read_text().splitlines(), [
            f"agy plugin validate {self.plugin} --strict", f"agy plugin install {self.plugin}"])
        self.assertTrue((self.plugin / "plugin.json").is_file())
        self.assertFalse((self.plugin / "mcp_config.json").exists())
        self.assertFalse((self.plugin / ".codex-plugin").exists())

    def test_dsh_uses_one_profile_and_embeds_three_skills(self):
        self.install("dsh", "web")
        self.assertEqual(self.log.read_text().splitlines(), [f"dsh plugin --profile web add {self.plugin}"])
        manifest = json.loads((self.plugin / "package.json").read_bytes())
        self.assertTrue((self.plugin / manifest["dsh"]["bundle"]["patch"]).is_file())
        descriptions = json.loads((self.plugin / "skills.json").read_bytes())
        self.assertEqual(set(descriptions), {"csm", "csm-expand", "csm-maintain"})
        for skill, description in descriptions.items():
            self.assertIn(description, (self.plugin / "skills" / skill / "SKILL.md").read_text())

    def test_invalid_flags_or_missing_panel_do_not_register(self):
        for args in ((), ("all",), ("dsh",), ("dsh", "--monitor"), ("dsh", "../web"),
                     ("codex", "--monitor"), ("antigravity", "--install-cli")):
            self.install(*args, success=False)
        self.assertFalse(self.stage.exists())
        self.assertFalse(self.log.exists())

    @unittest.skipUnless(shutil.which("node"), "optional Node runtime unavailable")
    def test_opt_in_monitor_pins_same_installation(self):
        (self.home / "node").symlink_to(shutil.which("node"))
        (self.package / "payload/monitor").mkdir()
        shutil.copyfile(ROOT / "packaging/monitor.mjs", self.package / "payload/monitor/start.mjs")
        self.install("codex", "--monitor")
        config = json.loads((self.plugin / ".mcp.json").read_bytes())
        server = config["mcpServers"]["csm-monitor"]
        self.assertEqual(server["args"], [str(self.plugin / "monitor/start.mjs")])
        self.assertTrue(Path(server["command"]).is_absolute())
