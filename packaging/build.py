#!/usr/bin/env python3
"""Build local release candidates from a CSM checkout. Never publish or install."""
import argparse
import gzip
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile
import zipfile

ROOT = Path(__file__).resolve().parents[1]
TARGETS = tuple(f"{system}/{arch}" for system in ("darwin", "linux", "windows")
                for arch in ("arm64", "amd64"))
SKILLS = ("csm", "csm-expand", "csm-maintain")
SKILL_FILES = (
    "skills/csm/references/engineering.md",
    "skills/csm/scripts/estimate.py",
    "skills/csm-expand/scripts/onboard.py",
    "skills/csm-expand/references/sdk-and-research-guide.md",
    "skills/csm-maintain/references/diagnosis-playbook.md",
)
MONITOR_FILES = ("monitor/dist/monitor.html", "monitor/dist/server.mjs")
GUIDES = ("docs/distribution.md", "docs/cepp-v2.md", "docs/onboarding.md",
          "docs/landing.md", "docs/storage.md")


def load_json(name):
    return json.loads((ROOT / name).read_bytes())


def write_json(file, data):
    file.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def package_version():
    version = load_json("plugin.json")["version"]
    if not re.fullmatch(r"\d+\.\d+\.\d+(?:-[A-Za-z0-9.-]+)?", version):
        raise ValueError("invalid plugin version")
    for name in ("monitor/package.json", "packaging/codex/plugin.json"):
        if load_json(name)["version"] != version:
            raise ValueError(f"{name} does not match plugin.json")
    return version


def copy_release_file(name, destination):
    src = ROOT / name
    if src.resolve() != src or not src.is_file():
        raise ValueError(f"expected a regular file: {name}")
    destination.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(src, destination)


def license_text(component, directory, extra=()):
    """Keep upstream license, patent and attribution files together."""
    files = [*directory.iterdir(), *extra]
    if (directory / "licenses").is_dir():
        files.extend((directory / "licenses").iterdir())
    sections = []
    has_license = False
    for path in sorted(files, key=lambda p: (p.parent.name == "licenses", p.name)):
        match = re.match(r"^(licen[cs]e|copying|notice|patents|copyright)(?:$|[._-])", path.name, re.I)
        if not match or not path.is_file():
            continue
        content = path.read_text(encoding="utf-8")
        if not content.strip():
            raise ValueError(f"empty {path.name} for {component}")
        has_license |= match[1].lower() in ("license", "licence", "copying")
        label = "licenses/" + path.name if path.parent.name == "licenses" else path.name
        sections.append(f"--- {label} ---\n{content}")
    if not has_license:
        raise ValueError(f"missing license text for {component}")
    return f"=== {component} ===\n" + "\n".join(sections)


def third_party_notices(env, monitor):
    """Use the same target and build constraints as Core, excluding test dependencies."""
    def go(*args):
        return subprocess.check_output(["go", *args], cwd=ROOT, env=env, encoding="utf-8")

    goroot, version = go("env", "GOROOT", "GOVERSION").splitlines()
    goroot = Path(goroot)
    # Homebrew places Go's LICENSE one level above libexec.
    extra = [goroot.parent / "LICENSE"] if goroot.name == "libexec" and not (goroot / "LICENSE").exists() else []
    sections = [license_text(f"Go runtime and standard library {version}", goroot, extra)]
    template = ('{{if .Module}}{{.Module.Path}}\t{{.Module.Version}}\t{{.Module.Dir}}'
                '{{else if .Standard}}{{.ImportPath}}{{end}}')
    packages = go("list", "-mod=readonly", "-deps", "-f", template, "./cmd/csm")
    dependencies = {}
    for entry in sorted(set(packages.splitlines())):
        if "\t" in entry:
            name, release, directory = entry.split("\t", 2)
            if Path(directory) not in (ROOT, ROOT / "sdk/go"):
                dependencies[f"Go module {name} {release}"] = Path(directory)
        elif entry.startswith("vendor/"):
            # Vendored standard-library dependencies have their own upstream notices.
            directory = goroot / "src" / entry
            while directory != goroot / "src/vendor" and not (directory / "LICENSE").is_file():
                directory = directory.parent
            dependencies[f"Go {version} {directory.relative_to(goroot / 'src')}"] = directory
    if monitor:
        packages = load_json("monitor/dist/packages.json")
        if not packages:
            raise ValueError("missing Monitor bundle dependencies")
        for name in packages:
            if not name.startswith("node_modules/") or ".." in Path(name).parts:
                raise ValueError(f"invalid Monitor package path: {name}")
            directory = ROOT / "monitor" / name
            info = load_json(directory / "package.json")
            dependencies[f"Monitor npm {info['name']} {info['version']}"] = directory
    sections.extend(license_text(key, path) for key, path in sorted(dependencies.items()))
    return "CSM third-party notices\n\n" + "\n\n".join(sections) + "\n"


def prepare(directory, version, monitor):
    """Host manifests stay separate so hosts never select another host's entry."""
    payload = directory / "payload"
    sdk = subprocess.check_output(
        ["git", "ls-files", "-z", "--", "sdk/go"], cwd=ROOT
    ).decode().rstrip("\0").split("\0")
    if not {"sdk/go/go.mod", "sdk/go/examples/refplugin/main.go"} <= set(sdk):
        raise ValueError("build from a Git checkout with the standalone SDK")
    for name in [*SKILL_FILES, *sdk, *GUIDES]:
        copy_release_file(name, payload / name)
    # The full architecture and runtime manuals reference source-only internals.
    for name, link in (("docs/cepp-v2.md", "architecture.md"),
                       ("sdk/go/README.md", "../../docs/runtime.md")):
        guide = payload / name
        url = "https://github.com/GilbertXD/CSM/blob/main/docs/" + Path(link).name
        content = guide.read_text(encoding="utf-8").replace("](" + link, "](" + url)
        guide.write_text(content, encoding="utf-8")
    descriptions = {}
    for skill in SKILLS:
        name = f"skills/{skill}/SKILL.md"
        copy_release_file(name, payload / name)
        _, front, body = (payload / name).read_text(encoding="utf-8").split("---", 2)
        if len(body.encode("utf-8")) > 24_000:
            raise ValueError(f"{name} exceeds the Antigravity 24,000-byte body limit")
        description = re.search(r"^description: (.+)$", front, re.M)
        if not description or f"name: {skill}\n" not in front:
            raise ValueError(f"expected a name and a single-line description in {name}")
        descriptions[skill] = description[1]
    if monitor:
        for name in MONITOR_FILES:
            copy_release_file(name, payload / name)
        copy_release_file("packaging/monitor.mjs", payload / "monitor/start.mjs")

    hosts = directory / "hosts"
    for name in ("dsh/index.js", "dsh/cordis.patch.yml", "codex/plugin.json", "codex/marketplace.json"):
        copy_release_file("packaging/" + name, hosts / name)
    copy_release_file("plugin.json", hosts / "antigravity/plugin.json")
    write_json(hosts / "dsh/skills.json", descriptions)
    write_json(hosts / "dsh/package.json", {
        "name": "dsh-plugin-csm", "version": version, "private": True,
        "type": "module", "main": "index.js",
        "engines": {"dsh": ">=0.2.2-rc.5 <0.3.0"},
        "dsh": {"bundle": {"patch": "./cordis.patch.yml"}},
    })
    copy_release_file("docs/distribution.md", directory / "README.md")
    copy_release_file("LICENSE", payload / "LICENSE")


def stage(directory, target, version, monitor):
    system, cpu = target.split("/")
    env = dict(os.environ, GOOS=system, GOARCH=cpu, CGO_ENABLED="0", GOWORK="off")
    binary = directory / "payload/bin" / ("csm.exe" if system == "windows" else "csm")
    binary.parent.mkdir(exist_ok=True)
    subprocess.run(
        ["go", "build", "-mod=readonly", "-trimpath", "-buildvcs=true",
         f"-ldflags=-s -w -X github.com/GilbertXD/CSM/internal/cli.packageVersion={version}",
         "-o", str(binary), "./cmd/csm"],
        check=True, cwd=ROOT, env=env,
    )
    notices = third_party_notices(env, monitor)
    (directory / "payload/THIRD_PARTY_NOTICES.txt").write_text(notices, encoding="utf-8")
    write_json(directory / "payload/csm-package.json", {
        "version": version, "target": target, "monitor": monitor,
        "skill_protocol_version": "m01.6", "graph_version": "csm-static-v1",
        "storage_schema_version": 18, "plugin_protocol_version": "cepp/v2",
        "core_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(),
    })
    installer = "install.ps1" if system == "windows" else "install.sh"
    script = (ROOT / "packaging" / installer).read_text(encoding="utf-8")
    install = directory / installer
    # Windows builders must preserve the LF shebang in Unix archives.
    install.write_bytes(script.replace("@TARGET@", target).replace("@VERSION@", version).encode("utf-8"))
    install.chmod(0o755)


def archive(directory, output, prefix, executables=("install.sh", "payload/bin/csm")):
    """Sorted regular files only. Normalize ownership, modes and timestamps."""
    with output.open("xb") as file, gzip.GzipFile(filename="", fileobj=file, mode="wb", mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w") as tar:
            for src in sorted(directory.rglob("*")):
                if src.is_symlink():
                    raise ValueError(f"symlink in package: {src}")
                if src.is_dir():
                    continue
                relative = src.relative_to(directory).as_posix()
                info = tarfile.TarInfo(prefix + "/" + relative)
                info.size = src.stat().st_size
                info.mode = 0o755 if relative in executables else 0o644
                with src.open("rb") as content:
                    tar.addfile(info, content)
    return hashlib.sha256(output.read_bytes()).hexdigest()


def windows_archive(directory, output, prefix):
    """Create an Explorer-compatible ZIP with reproducible metadata."""
    with zipfile.ZipFile(output, "x") as archive:
        for src in sorted(directory.rglob("*")):
            if src.is_symlink():
                raise ValueError(f"symlink in package: {src}")
            if src.is_dir():
                continue
            info = zipfile.ZipInfo(prefix + "/" + src.relative_to(directory).as_posix())
            info.create_system = 0
            info.external_attr = 0x20  # FILE_ATTRIBUTE_ARCHIVE
            archive.writestr(info, src.read_bytes(), compress_type=zipfile.ZIP_DEFLATED)
    return hashlib.sha256(output.read_bytes()).hexdigest()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", type=Path, required=True, help="new or empty output directory")
    parser.add_argument("--no-monitor", action="store_true", help="omit optional Node panel")
    targets = parser.add_mutually_exclusive_group()
    targets.add_argument("--target", choices=TARGETS, action="append", help="repeat for more platforms")
    targets.add_argument("--all", action="store_true", help="build all six platforms")
    args = parser.parse_args()
    outputs = TARGETS if args.all else args.target
    if not outputs:
        outputs = ["/".join(subprocess.check_output(["go", "env", "GOHOSTOS", "GOHOSTARCH"], text=True).split())]
        if outputs[0] not in TARGETS:
            parser.error("unsupported host, specify a --target")
    out = args.out.resolve()
    out.mkdir(exist_ok=True, parents=True)
    if any(out.iterdir()):
        parser.error("output directory must be empty")
    version = package_version()
    if not args.no_monitor:
        subprocess.run(["npm.cmd" if os.name == "nt" else "npm", "run", "build"],
                       cwd=ROOT / "monitor", check=True)
    checksums = []
    with tempfile.TemporaryDirectory(prefix="csm-payload-") as tmp:
        shared = Path(tmp) / "shared"
        prepare(shared, version, not args.no_monitor)
        for target in dict.fromkeys(outputs):
            prefix = f"csm-{version}-{target.replace('/', '-')}"
            directory = shutil.copytree(shared, Path(tmp) / prefix)
            stage(directory, target, version, not args.no_monitor)
            if target.startswith("windows/"):
                output = out / (prefix + ".zip")
                digest = windows_archive(directory, output, prefix)
            else:
                output = out / (prefix + ".tar.gz")
                digest = archive(directory, output, prefix)
            checksums.append(f"{digest}  {output.name}\n")
            print(checksums[-1], end="", flush=True)
    (out / "SHA256SUMS").write_bytes("".join(checksums).encode("ascii"))


if __name__ == "__main__":
    main()
