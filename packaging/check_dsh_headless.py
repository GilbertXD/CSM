#!/usr/bin/env python3
"""Run a trusted local CSM tarball in a fresh DSH profile using a loopback Messages fixture.

Requires DSH, Node and locally installed pnpm. Pass --slash to test all three
user commands in addition to the model-facing skill and native shell tools.
"""
import argparse
import html
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import tempfile
from http.server import BaseHTTPRequestHandler, HTTPServer
from threading import Thread

WINDOWS = os.name == "nt"
SHELL = "pwsh" if WINDOWS else "bash"
SKILLS = ("csm", "csm-expand", "csm-maintain")
SUCCESS = "CSM_DSH_OFFLINE_OK"

# Reject a mistaken provider URL or registry fallback in Node. The only
# credential supplied is a dummy value for the fixture's own route.
GUARD = """
const net = require("node:net");
const connect = net.Socket.prototype.connect;
net.Socket.prototype.connect = function (...args) {
  const opt = Array.isArray(args[0]) ? args[0][0] : args[0];
  if (typeof opt !== "object" || (!opt.path &&
      !(opt.host === "127.0.0.1" && Number(opt.port) === PORT))) {
    throw new Error("Non-fixture connection blocked in DSH test");
  }
  return connect.apply(this, args);
};
"""


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def executable(name):
    path = shutil.which(name)
    check(path, f"required executable missing: {name}")
    return Path(path).absolute()


def environment(root, cli, pnpm, port):
    home, tools = root / "home", root / "tools"
    # Keep scratch data under the one isolated writable home granted to the shell.
    temp = home / "tmp"
    for directory in [home, temp, tools, root / "cwd", root / "dsh"]:
        directory.mkdir()
    if pnpm.suffix in (".js", ".cjs", ".mjs"):
        # Support a local pnpm entry without sharing Corepack's per-user cache.
        if WINDOWS:
            (tools / "pnpm.cmd").write_text(f'@node "{pnpm}" %*\n', encoding="utf-8")
        else:
            shim = tools / "pnpm"
            shim.write_text(f'#!/bin/sh\nexec node {shlex.quote(str(pnpm))} "$@"\n', encoding="utf-8")
            shim.chmod(0o700)
    paths = [tools, pnpm.parent, executable("node").parent, cli.parent, executable(SHELL).parent]
    guard = root / "guard.cjs"
    guard.write_text(GUARD.replace("PORT", str(port)), encoding="utf-8")
    env = dict(HOME=str(home), DSH_HOME=str(root / "dsh"), TMPDIR=str(temp), TMP=str(temp),
               TEMP=str(temp), CI="true", COREPACK_ENABLE_NETWORK="0", COREPACK_HOME=str(root / "corepack"),
               NODE_OPTIONS=f'--require="{guard.as_posix()}"', NO_COLOR="1",
               npm_config_offline="true", npm_config_update_notifier="false",
               npm_config_userconfig=str(root / "empty-npmrc"),
               DEEPSEEK_BASE_URL=f"http://127.0.0.1:{port}/anthropic")
    if WINDOWS:
        system = Path(os.environ["SystemRoot"])
        paths.extend([system / "System32", system])
        env.update(SystemRoot=str(system), WINDIR=str(system), COMSPEC=str(system / "System32/cmd.exe"),
                   USERPROFILE=str(home), HOMEDRIVE=home.drive, HOMEPATH=str(home)[len(home.drive):],
                   APPDATA=str(home / "AppData/Roaming"), LOCALAPPDATA=str(home / "AppData/Local"),
                   PATHEXT=".COM;.EXE;.BAT;.CMD")
    else:
        paths.extend(["/usr/bin", "/bin", "/usr/sbin", "/sbin"])
        env.update(SHELL="/bin/bash", LANG="en_US.UTF-8")
    env["PATH"] = os.pathsep.join(map(str, paths))
    return env


def model_step(s, payload):
    """Advance only after the previous tool result reaches the model."""
    if s.turn == 0:
        messages = json.dumps(payload["messages"], ensure_ascii=False)
        if s.slash:
            source = (s.native / "skills" / s.slash / "SKILL.md").read_text("utf-8")
            heading = next(line for line in source.splitlines() if line.startswith("# "))
            check(heading in messages and "Base directory for this skill:" in messages,
                  f"/{s.slash} did not load its instructions")
            return None
        check({"skill", SHELL} <= {t.get("name") for t in payload["tools"]}, "missing DSH tools")
        check(all(f"`{name}`" in messages for name in SKILLS), "incomplete model-facing skill catalog")
        check("<skill_instructions>" not in messages, "skill loaded before invocation")
        return "skill", {"name": "csm"}

    block = next(x for x in payload["messages"][-1]["content"] if x["type"] == "tool_result")
    text = "".join(x["text"] for x in block["content"] if x["type"] == "text")
    check(block["tool_use_id"] == f"toolu_{s.turn}" and not block.get("is_error"),
          f"failed tool result at step {s.turn}: {text[:500]}")
    if s.turn == 1:
        base = re.search(r"Base directory for this skill: (.+)", text)
        check(base and Path(html.unescape(base[1].strip())).samefile(s.native / "skills/csm"),
              "incorrect CSM skill resource base")
        check("csm run" in text and json.dumps(str(s.core), ensure_ascii=False) in text,
              "skill did not advertise the correct native Core")
        args = "version"
    elif s.turn == 3 and s.expect_denial:
        # Low-integrity pwsh cannot create CSM's protected private directories.
        # This negative test is separate from the mandatory successful task run.
        body, marker, suffix = text.strip().partition("[exit code: 1]")
        check(marker and not suffix.strip(), "expected a nonzero exit for a restricted private write")
        failure = json.loads(body)
        detail = failure["error"]
        message = detail["message"]
        check(failure["status"] == "failed" and failure["ok"] is False and
              detail["code"] == "invalid_request" and "mkdir " in message and
              "csm-preview-" in message and "Access is denied" in message,
              f"expected a Windows private-directory access denial, got {message!r}")
        check(not (s.home / ".csm/runs/dsh-smoke").exists(), "a denied task created a run")
        return None
    else:
        try:
            result = json.loads(text)
        except json.JSONDecodeError as error:
            raise RuntimeError(f"{SHELL} step {s.turn} returned non-JSON output: {text[:1000]}") from error
        if s.turn == 2:
            check(result["name"] == "CSM" and result["version"] == s.version, "wrong CSM version")
            check(Path(result["default_state_dir"]) == s.home / ".csm/runs", "unexpected CSM home")
            args = "run --run-id dsh-smoke --executor fake --task 'Offline CSM smoke test' --brief"
        elif s.turn == 3:
            check(result["status"] == "completed" and result["run_id"] == "dsh-smoke" and
                  result["simulated_executors"] == ["fake"], "fake task did not complete")
            args = "status --run-id dsh-smoke --result task"
        else:
            check(s.turn == 4 and result["node_id"] == "task" and "Fake" in result["text"], "unexpected result")
            check((s.home / ".csm/runs/dsh-smoke/run.json").is_file(), "run record missing")
            return None
    core = "& '" + str(s.core).replace("'", "''") + "'" if WINDOWS else shlex.quote(str(s.core))
    return SHELL, {"command": f"{core} {args}", "description": "Check the offline CSM package"}


def events(model, turn, call):
    message = dict(id=f"msg_{turn}", type="message", role="assistant", model=model, content=[],
                   stop_reason=None, stop_sequence=None, usage=dict(input_tokens=10, output_tokens=1))
    if call:
        block = dict(type="tool_use", id=f"toolu_{turn+1}", name=call[0], input={})
        delta = dict(type="input_json_delta", partial_json=json.dumps(call[1]))
    else:
        block = dict(type="text", text="")
        delta = dict(type="text_delta", text=SUCCESS)
    yield dict(type="message_start", message=message)
    yield dict(type="content_block_start", index=0, content_block=block)
    yield dict(type="content_block_delta", index=0, delta=delta)
    yield dict(type="content_block_stop", index=0)
    yield dict(type="message_delta", delta=dict(stop_reason="tool_use" if call else "end_turn",
                                                stop_sequence=None), usage=dict(output_tokens=5))
    yield dict(type="message_stop")


class Fixture(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        s = self.server
        try:
            check(self.path.split("?")[0] == "/anthropic/v1/messages", "unexpected request path")
            payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            check(payload["stream"] is True and s.turn < 5, "unexpected model request")
            call = model_step(s, payload)
            output = "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n"
                             for e in events(payload["model"], s.turn, call)).encode()
            s.turn += 1
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(output)))
            self.end_headers()
            self.wfile.write(output)
        except Exception as error:
            s.error = error
            self.send_error(400)


def verify(root, cli, pnpm, tarball, slash, server, mode):
    env = environment(root, cli, pnpm, server.server_port)
    server.error, server.home = None, root / "home"

    def run(*args):
        proc = subprocess.run([str(cli), *map(str, args)], cwd=root / "cwd", env=env,
                              stdin=subprocess.DEVNULL, capture_output=True, encoding="utf-8", timeout=90)
        if server.error:
            raise server.error
        check(proc.returncode == 0, f"DSH failed ({proc.returncode}): {proc.stderr[-1500:]} {proc.stdout[-800:]}")
        return proc.stdout

    version = run("--version").strip()
    check("csm-skills" not in run("headless", "--dump-default-config"), "profile already contains CSM")
    run("plugin", "--profile", "headless", "add", tarball, "--offline", "--ignore-scripts")
    check("csm-skills" in run("headless", "--dump-default-config"), "CSM patch not mounted")
    package = (root / "dsh/profiles/headless/node_modules/dsh-plugin-csm").resolve(strict=True)
    check(package.is_relative_to(root), "plugin resolved outside disposable profile")
    server.version = json.loads((package / "package.json").read_text("utf-8"))["version"]
    target = subprocess.check_output([executable("node"), "-p", "process.platform+'-'+process.arch"],
                                     cwd=root / "cwd", env=env, text=True).strip()
    server.native = package / "native" / target.replace("win32", "windows").replace("x64", "amd64")
    server.core = server.native / "bin" / ("csm.exe" if WINDOWS else "csm")
    patch = root / "fixture.yml"
    patch.write_text(json.dumps([
        {"id": "session-title-llm", "disabled": True},
        {"id": "llm-deepseek", "config": {"baseURL": env["DEEPSEEK_BASE_URL"], "apiKeyEnv": "CSM_OFFLINE_TEST_TOKEN"}},
    ]), encoding="utf-8")
    env["CSM_OFFLINE_TEST_TOKEN"] = "dummy-local-only"
    # The private home is the only extra writable location requested in the default mode.
    permissions = ["--permission-mode", mode]
    if mode == "workspace-write":
        permissions.extend(["--add-dir", server.home])
    for name in [*SKILLS, None] if slash else [None]:
        server.slash, server.turn = name, 0
        prompt = f"/{name} Explain this skill." if name else "Use CSM to run an offline fake executor test."
        lines = run("headless", "--patch", patch, "--json", "--approval-policy", "never",
                    *permissions, prompt)
        trace = [json.loads(line) for line in lines.splitlines() if line.strip()]
        expected = [] if name else ["skill"] + [SHELL] * (2 if server.expect_denial else 3)
        check([e["tool"] for e in trace if e["type"] == "tool_call"] == expected, "unexpected tool sequence")
        final = trace[-1]
        check(server.turn == len(expected) + 1 and final["type"] == "final" and final["reason"]["kind"] == "completed"
              and final["text"] == SUCCESS, "headless run did not complete")
        result = "version and private-write rejection" if server.expect_denial else "version/run/status"
        print(f"DSH {version} ({mode}) passed", f"/{name}" if name else f"skill(csm), {SHELL} {result}")
    run("plugin", "--profile", "headless", "remove", "dsh-plugin-csm", "--offline", "--ignore-scripts")
    check("csm-skills" not in run("headless", "--dump-default-config"), "CSM still mounted")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tarball", type=Path)
    parser.add_argument("--dsh", default="dsh")
    parser.add_argument("--pnpm", default="pnpm", help="standalone pnpm executable or local pnpm JS entry")
    parser.add_argument("--slash", action="store_true", help="also invoke all three / commands")
    parser.add_argument("--permission-mode", choices=("workspace-write", "danger-full-access"),
                        default="workspace-write", help="DSH preset for a trusted disposable test host")
    parser.add_argument("--expect-private-write-denial", action="store_true",
                        help="negative test for Windows workspace-write only")
    args = parser.parse_args()
    if args.expect_private_write_denial and (not WINDOWS or args.permission_mode != "workspace-write"):
        parser.error("the denial test requires Windows workspace-write")
    cli = executable(args.dsh)
    pnpm = (Path(args.pnpm).resolve(strict=True) if args.pnpm.endswith((".js", ".mjs", ".cjs"))
            else executable(args.pnpm))
    # Linux bubblewrap mounts a fresh /tmp. Use the runner's dedicated scratch space
    # so that the installed bundle remains readable from a sandboxed tool call.
    with (tempfile.TemporaryDirectory(prefix="csm-dsh-", dir=os.getenv("RUNNER_TEMP")) as tmp,
          HTTPServer(("127.0.0.1", 0), Fixture) as server):
        server.expect_denial = args.expect_private_write_denial
        worker = Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            verify(Path(tmp).resolve(), cli, pnpm, args.tarball.resolve(strict=True), args.slash, server,
                   args.permission_mode)
        finally:
            server.shutdown()
            worker.join()


if __name__ == "__main__":
    main()
