#!/usr/bin/env python3
"""Build a DSH npm tarball and a local preview, or verify a publication for indexing."""
import argparse
import base64
import datetime
import hashlib
import json
from pathlib import Path
import shutil
import tarfile
import tempfile
import time
import urllib.request

if __package__:
    from . import build
else:
    import build

SOURCE = Path("packaging/dsh")
REPO = "https://github.com/GilbertXD/CSM"
REGISTRY = "https://registry.npmjs.org/"


def listing(manifest, locales, icon, timestamp):
    def localized(key):
        return {lang: data["meta"][key] for lang, data in locales.items()}

    return {
        "format": 1,
        "title": {"en": "CSM for DeepSeek Harness", "zh": "CSM · DeepSeek Harness 插件"},
        "metadata": {"categories": {"development": {"title": {"en": "Development", "zh": "开发"}}}},
        "plugins": [{
            "name": manifest["name"], "title": localized("title"),
            "description": localized("description"), "author": manifest["author"],
            "homepage": manifest["homepage"],
            "repository": {"url": REPO, "directory": manifest["repository"]["directory"]},
            "metadata": {"category": "development", "keywords": manifest["keywords"]},
            "icon": "data:image/svg+xml;base64," + base64.b64encode(icon).decode("ascii"),
            "versions": [{
                "version": manifest["version"], "engines": {"dsh": manifest["engines"]["dsh"]},
                "publishTimestamp": timestamp, "source": {"type": "npm", "registry": REGISTRY},
            }],
        }],
    }


def index_from_tarball(package, published=None):
    with tarfile.open(package, "r:gz") as tar:
        def read(name):
            return tar.extractfile("package/" + name).read()

        manifest = json.loads(read("package.json"))
        locales = {key: json.loads(read("locale/" + key + ".json")) for key in ("en", "zh")}
        icon = read("icon.svg")
    timestamp = int(time.time())
    if published is not None:
        if manifest["name"] != build.load_json(SOURCE / "manifest.json")["name"]:
            raise ValueError("unexpected npm package")
        version = manifest["version"]
        sha = base64.b64encode(hashlib.sha512(package.read_bytes()).digest()).decode("ascii")
        if published["versions"][version]["dist"]["integrity"] != "sha512-" + sha:
            raise ValueError("published tarball differs from the local candidate")
        date = published["time"][version].replace("Z", "+00:00")
        timestamp = int(datetime.datetime.fromisoformat(date).timestamp())
    return listing(manifest, locales, icon, timestamp)


def bundle(work, output):
    version = build.package_version()
    manifest = build.load_json(SOURCE / "manifest.json")
    manifest["version"] = version
    manifest["description"] = build.load_json(SOURCE / "locale/en.json")["meta"]["description"]
    shared, root = work / "shared", work / "package"
    build.prepare(shared, version, False)
    root.mkdir()
    build.write_json(root / "package.json", manifest)
    for file in ("index.js", "cordis.patch.yml", "skills.json"):
        shutil.copyfile(shared / "hosts/dsh" / file, root / file)
    for file in ("README.md", "icon.svg", "locale/zh.json", "locale/en.json", "locale/zh.md", "locale/en.md"):
        build.copy_release_file(SOURCE / file, root / file)
    build.copy_release_file("LICENSE", root / "LICENSE")
    executables = []
    for target in build.TARGETS:
        print("Building", target, flush=True)
        name = target.replace("/", "-")
        stage = work / name
        shutil.copytree(shared / "payload", stage / "payload")
        build.stage(stage, target, version, False)
        dest = root / "native" / name
        dest.parent.mkdir(exist_ok=True)
        (stage / "payload").rename(dest)
        if not target.startswith("windows/"):
            executables.append(f"native/{name}/bin/csm")
    package = work / f"{manifest['name']}-{version}.tgz"
    checksum = build.archive(root, package, "package", executables)
    index = index_from_tarball(package)
    (output / "preview").mkdir(parents=True, exist_ok=True)
    shutil.copyfile(package, output / package.name)
    (output / "SHA256SUMS").write_text(f"{checksum}  {package.name}\n", encoding="ascii")
    build.write_json(output / "preview/index.json", index)
    print("Local candidate:", output / package.name)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, default=build.ROOT / "dist/dsh")
    parser.add_argument("--published", type=Path, metavar="FILE.tgz",
                        help="create the release index only after matching public npm integrity")
    args = parser.parse_args()
    if args.published:
        name = build.load_json(SOURCE / "manifest.json")["name"]
        with urllib.request.urlopen(REGISTRY + name, timeout=30) as response:
            data = json.load(response)
        index = index_from_tarball(args.published, data)
        args.output.mkdir(parents=True, exist_ok=True)
        build.write_json(args.output / "index.json", index)
        print("Verified index:", args.output / "index.json")
    else:
        with tempfile.TemporaryDirectory() as temp:
            bundle(Path(temp), args.output)


if __name__ == "__main__":
    main()
