"""Exercise the DSH npm bundle and index without compiling Go or querying npm."""
import base64
import hashlib
import io
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

if __package__:
    from . import build_dsh as dsh
else:
    import build_dsh as dsh


class DshDistributionTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(tmp.cleanup)
        root = Path(tmp.name)
        cls.out = root / "dist"
        cls.version = dsh.build.package_version()
        cls.package = cls.out / f"dsh-plugin-csm-{cls.version}.tgz"

        def compile_core(argv, *, env, **kwargs):
            if argv[:2] != ["go", "build"]:
                raise AssertionError(argv)
            Path(argv[argv.index("-o") + 1]).write_bytes(f"{env['GOOS']}/{env['GOARCH']}".encode())

        commands = SimpleNamespace(run=compile_core, check_output=subprocess.check_output)
        with patch.object(dsh.build, "subprocess", commands), patch.object(
                dsh.build, "third_party_notices", return_value="notices"), patch(
                "time.time", return_value=1700000000), patch("builtins.print"):
            dsh.bundle(root, cls.out)

    def test_npm_layout_and_platforms(self):
        digest = hashlib.sha256(self.package.read_bytes()).hexdigest()
        self.assertEqual((self.out / "SHA256SUMS").read_text(), f"{digest}  {self.package.name}\n")
        with tarfile.open(self.package) as tar:
            files = {}
            for member in tar:
                self.assertTrue(member.isfile() and member.name.startswith("package/"))
                self.assertEqual(member.mode, 0o755 if member.name.endswith("/bin/csm") else 0o644)
                files[member.name.removeprefix("package/")] = tar.extractfile(member).read()

        manifest = json.loads(files["package.json"])
        self.assertEqual(manifest["name"], "dsh-plugin-csm")
        self.assertEqual(manifest["version"], self.version)
        self.assertEqual(manifest["publishConfig"]["access"], "public")
        self.assertFalse(any(manifest.get(k) for k in ("private", "scripts", "dependencies", "optionalDependencies")))
        self.assertEqual(manifest["csm"]["layout"], "native-v1")
        self.assertEqual(manifest["dsh"]["bundle"]["patch"], "./cordis.patch.yml")
        self.assertEqual(manifest["main"], "index.js")
        self.assertEqual(set(manifest["files"]), {"index.js", "cordis.patch.yml", "skills.json", "locale", "icon.svg", "native"})
        self.assertEqual({name.split("/")[0] for name in files},
                         set(manifest["files"]) | {"package.json", "README.md", "LICENSE"})
        skills = {"csm", "csm-expand", "csm-maintain"}
        self.assertEqual(set(json.loads(files["skills.json"])), skills)
        targets = {f"{os}/{arch}" for os in ("linux", "darwin", "windows") for arch in ("arm64", "amd64")}
        self.assertEqual({p.split("/")[1] for p in files if p.startswith("native/")},
                         {target.replace("/", "-") for target in targets})
        for target in targets:
            prefix = "native/" + target.replace("/", "-") + "/"
            binary = "bin/csm.exe" if target.startswith("windows/") else "bin/csm"
            self.assertEqual([p for p in files if p.startswith(prefix + "bin/")], [prefix + binary])
            self.assertEqual(files[prefix + binary], target.encode())
            meta = json.loads(files[prefix + "csm-package.json"])
            self.assertEqual((meta["target"], meta["version"], meta["monitor"]), (target, self.version, False))
            self.assertEqual(meta["core_sha256"], hashlib.sha256(target.encode()).hexdigest())
            for path in ["sdk/go/go.mod", "sdk/go/go.sum", "LICENSE", "THIRD_PARTY_NOTICES.txt",
                         *dsh.build.SKILL_FILES, *(f"skills/{name}/SKILL.md" for name in skills)]:
                self.assertTrue(files[prefix + path])

    @unittest.skipUnless(shutil.which("node"), "Node not available")
    def test_provider_rejects_corrupt_or_missing_core(self):
        with tempfile.TemporaryDirectory(prefix="CSM 测试 ") as tmp:
            root = Path(tmp).resolve()
            with tarfile.open(self.package) as tar:
                for member in tar:
                    path = root / member.name
                    path.parent.mkdir(parents=True, exist_ok=True)
                    path.write_bytes(tar.extractfile(member).read())
                    path.chmod(member.mode)
            subprocess.run(["node", dsh.build.ROOT / "packaging/dsh/tests/provider.mjs"],
                           cwd=root / "package", check=True)

    def test_preview_uses_packed_metadata(self):
        self.assertFalse((self.out / "index.json").exists())
        preview = json.loads((self.out / "preview/index.json").read_bytes())
        with patch("time.time", return_value=1700000000):
            self.assertEqual(preview, dsh.index_from_tarball(self.package))
        self.assertEqual(preview["format"], 1)
        plugin, = preview["plugins"]
        release, = plugin["versions"]
        self.assertEqual(release["publishTimestamp"], 1700000000)
        self.assertEqual(release["source"], {"type": "npm", "registry": "https://registry.npmjs.org/"})
        with tarfile.open(self.package) as tar:
            manifest = json.load(tar.extractfile("package/package.json"))
            self.assertEqual((plugin["name"], release["version"]), (manifest["name"], self.version))
            self.assertEqual(release["engines"]["dsh"], manifest["engines"]["dsh"])
            self.assertEqual(plugin["metadata"]["keywords"], manifest["keywords"])
            self.assertEqual(base64.b64decode(plugin["icon"].split(",")[1]), tar.extractfile("package/icon.svg").read())
            for lang in ("en", "zh"):
                meta = json.load(tar.extractfile(f"package/locale/{lang}.json"))["meta"]
                detail = tar.extractfile("package/" + meta["detail"]).read()
                self.assertIn(b"/csm-expand", detail)
                for field in ("title", "description"):
                    self.assertEqual(plugin[field][lang], meta[field])

    def test_published_requires_matching_integrity_and_uses_registry_time(self):
        def publish(output, payload):
            integrity = "sha512-" + base64.b64encode(hashlib.sha512(payload).digest()).decode()
            data = {"versions": {self.version: {"dist": {"integrity": integrity}}},
                    "time": {self.version: "2025-01-01T00:00:00.123Z"}}
            args = ["build_dsh.py", "--published", str(self.package), "--output", str(output)]
            with patch.object(sys, "argv", args), patch("builtins.print"), patch(
                    "urllib.request.urlopen", return_value=io.BytesIO(json.dumps(data).encode())) as fetch:
                dsh.main()
                fetch.assert_called_once_with("https://registry.npmjs.org/dsh-plugin-csm", timeout=30)

        verified = self.out / "verified"
        with self.assertRaisesRegex(ValueError, "differs"):
            publish(verified, b"different tarball")
        self.assertFalse((verified / "index.json").exists())
        publish(verified, self.package.read_bytes())
        expected = json.loads((self.out / "preview/index.json").read_bytes())
        expected["plugins"][0]["versions"][0]["publishTimestamp"] = 1735689600
        self.assertEqual(json.loads((verified / "index.json").read_bytes()), expected)
