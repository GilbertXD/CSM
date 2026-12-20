#!/usr/bin/env python3
"""Exercise a packed CSM plugin in DSH Discover using an isolated profile and loopback npm."""
import argparse
import base64
from datetime import datetime, timezone
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
from tempfile import TemporaryDirectory
from threading import Thread
from urllib.parse import unquote, urlsplit

PROBE = Path(__file__).resolve().parent / "dsh/tests/market-probe.mjs"
PUBLIC_NPM = "https://registry.npmjs.org"


class Registry(BaseHTTPRequestHandler):
    """Only serve in-memory fixture files. No upstream, filesystem access or writes."""

    def do_GET(self):
        path = unquote(urlsplit(self.path).path)
        if path not in self.server.files:
            self.send_error(404)
            return
        body = self.server.files[path]
        self.server.reads.add(path)
        self.send_response(200)
        self.send_header("Content-Type", "application/octet-stream" if path.endswith(".tgz") else "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


def serve_candidate(server, registry, index, tarball):
    with tarfile.open(tarball, "r:gz") as tar:
        manifest = json.load(tar.extractfile("package/package.json"))
    name, version = manifest["name"], manifest["version"]
    if name != "dsh-plugin-csm" or any(manifest.get(field) for field in (
        "dependencies", "optionalDependencies", "peerDependencies", "scripts",
    )):
        raise ValueError("Expected the self-contained CSM plugin without install scripts")
    if manifest.get("private") or not manifest.get("dsh", {}).get("bundle", {}).get("patch"):
        raise ValueError("Expected a publishable DSH bundle")
    plugin = next((p for p in index["plugins"] if p["name"] == name), None)
    if plugin is None:
        raise ValueError(f"Index does not list {name}")
    release = next((v for v in plugin["versions"] if v["version"] == version), None)
    if release is None:
        raise ValueError(f"Index does not list {name}@{version}")
    if (release["source"]["type"] != "npm" or
            release["source"].get("registry", PUBLIC_NPM).rstrip("/") != PUBLIC_NPM or
            release["engines"]["dsh"] != manifest["engines"]["dsh"]):
        raise ValueError("Index source or engine range differs from the npm candidate")
    # Redirect only this in-memory index copy to the throwaway registry.
    release["source"]["registry"] = registry
    stamp = datetime.fromtimestamp(release["publishTimestamp"], timezone.utc).isoformat()
    payload = tarball.read_bytes()
    route = name + "/-/" + tarball.name
    manifest["dist"] = {
        "tarball": registry + route,
        "integrity": "sha512-" + base64.b64encode(hashlib.sha512(payload).digest()).decode("ascii"),
    }
    metadata = {
        "name": name, "dist-tags": {"latest": version}, "versions": {version: manifest},
        "time": {"created": stamp, "modified": stamp, version: stamp},
    }
    server.files = {
        "/index.json": json.dumps(index).encode(),
        "/" + name: json.dumps(metadata).encode(),
        "/" + route: payload,
    }
    server.reads = set()
    return name, version


def verify(dsh, root, registry, name, version):
    # Allowlist environment variables. No real profile, credentials, repository
    # configuration, npm user settings or model provider settings are used.
    env = {key: os.environ[key] for key in ("PATH", "SystemRoot", "ComSpec", "PATHEXT") if key in os.environ}
    env.update(HOME=str(root), USERPROFILE=str(root), DSH_HOME=str(root / "dsh"),
               APPDATA=str(root), LOCALAPPDATA=str(root), TMPDIR=str(root), TEMP=str(root), TMP=str(root),
               DSH_TELEMETRY_DISABLED="1", CI="true", NO_COLOR="1", COREPACK_ENABLE_NETWORK="0",
               NO_PROXY="localhost,127.0.0.1", npm_config_registry=registry, npm_config_ignore_scripts="true",
               npm_config_fetch_retries="0", npm_config_update_notifier="false",
               CSM_REGISTRY=registry, CSM_PACKAGE=name, CSM_VERSION=version)
    patch = root / "probe.yml"
    patch.write_text(json.dumps([
        {"id": "headless-runner", "disabled": True},
        {"id": "plugin-manager", "config": {"registry": registry, "fallbackRegistries": []}},
        {"insert": [
            {"id": "plugin-market", "name": "@deepseek-ai/dsh-plugin-market",
             "config": {"indexes": [registry + "index.json"]}},
            {"id": "csm-market-probe", "name": PROBE.as_uri()},
        ]},
    ]), encoding="utf-8")

    def run(*args):
        result = subprocess.run([dsh, *args], cwd=root, env=env, stdin=subprocess.DEVNULL,
                                stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=120)
        # DSH emits UTF-8 even when Windows redirects the log to a cp1252 pipe.
        sys.stdout.buffer.write(result.stdout)
        sys.stdout.buffer.flush()
        result.check_returncode()
        return result.stdout

    for phase in ("install", "installed", "removed"):
        if phase == "removed":
            # DSH requires a stopped profile to remove an active bundle without HMR.
            run("plugin", "--profile", "headless", "remove", name)
        env["CSM_PHASE"] = phase
        output = run("--profile", "headless", "--patch", str(patch))
        if ("CSM market probe passed: " + phase).encode() not in output:
            raise RuntimeError(f"DSH did not run the {phase} probe")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dsh", default="dsh", help="path to the DSH CLI")
    parser.add_argument("--serve", action="store_true",
                        help="serve only the preview index and package on loopback until Ctrl+C")
    parser.add_argument("index", type=Path)
    parser.add_argument("tarball", type=Path)
    args = parser.parse_args()
    dsh = shutil.which(args.dsh)
    if not args.serve and (not dsh or not shutil.which("pnpm")):
        parser.error("DSH and a locally available pnpm are required")
    with TemporaryDirectory(prefix="csm-market-") as home, ThreadingHTTPServer(("127.0.0.1", 0), Registry) as server:
        registry = f"http://127.0.0.1:{server.server_port}/"
        name, version = serve_candidate(server, registry, json.loads(args.index.read_bytes()), args.tarball)
        if args.serve:
            print(f"DSH Discover preview for {name}@{version} (Ctrl+C to stop)", flush=True)
            print(registry + "index.json", flush=True)
            try:
                server.serve_forever()
            except KeyboardInterrupt:
                pass
            return
        worker = Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            verify(os.path.abspath(dsh), Path(home).resolve(), registry, name, version)
        finally:
            server.shutdown()
            worker.join()
        if server.reads != set(server.files):
            raise RuntimeError(f"DSH did not request {server.files.keys() - server.reads}")


if __name__ == "__main__":
    main()
