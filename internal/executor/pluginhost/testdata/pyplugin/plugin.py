#!/usr/bin/env python3
"""Small CEPP peer implemented without a Go or CSM dependency."""
import datetime
import hashlib
import json
import os
import pathlib
import sys

NAME = "python-cepp"


def security(workspace=None):
    result = dict(native_sandbox_enforced=False, sandbox_mode="none",
                  network_isolated=False, approval_mode="")
    if workspace:
        result["workspace_path"] = workspace
    return result


def metadata():
    capabilities = dict.fromkeys(
        ("native_sandbox", "network_isolation", "output_schema", "session_resume",
         "interrupted_turn_recovery", "streaming_events", "paused_limit",
         "managed_skills", "managed_mcp"), False)
    capabilities["streaming_events"] = True
    return dict(
        protocol_version="cepp/v1", name=NAME, plugin_version="1.0.0",
        simulated=True, summary="Python CEPP test executor", capabilities=capabilities,
        security_defaults=security(), version_support={"verified_versions": ["1.0.0"]},
        config_schema={"wait_for_cancel": "bool"}, default_config={"wait_for_cancel": False},
        unsupported_policies=[])


def write(message):
    print(json.dumps(message, ensure_ascii=False, allow_nan=False, separators=(",", ":")), flush=True)


def read():
    line = sys.stdin.buffer.readline((8 << 20) + 2)
    if not line.endswith(b"\n") or len(line) > (8 << 20) + 1:
        raise ValueError("incomplete or oversized CEPP frame")

    def unique(pairs):
        obj = {}
        for key, value in pairs:
            if key in obj:
                raise ValueError("duplicate member")
            obj[key] = value
        return obj

    message = json.loads(line.decode("utf-8"), object_pairs_hook=unique)
    if not isinstance(message, dict) or message.get("jsonrpc") != "2.0":
        raise ValueError("invalid CEPP envelope")
    return message


def run(params):
    os.fstat(int(os.environ["CSM_EXEC_LOCK_FD"]))
    write(dict(jsonrpc="2.0", method="execute/event", params=dict(
        timestamp=datetime.datetime.now(datetime.timezone.utc).isoformat().replace("+00:00", "Z"),
        kind="progress", effective_progress=True, message="python fixture progress")))
    if params["config"]["wait_for_cancel"]:
        cancel = read()
        if cancel.get("method") != "execute/cancel" or "id" in cancel:
            raise ValueError("expected a cancellation notification")
        if cancel["params"]["step_id"] != params["step_id"]:
            raise ValueError("unexpected cancellation step")
        marker = pathlib.Path(params["dirs"]["step_artifact_dir"], "python.cancel")
        with os.fdopen(os.open(marker, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "w") as out:
            out.write(cancel["params"]["reason"])
    return dict(ok=True, outcome="completed", failure_kind="none", message="", retryable=False,
                output={"text": "completed in Python"},
                reported=dict(target_exit_code=0, stdout_bytes=0, stderr_bytes=0,
                              stderr_truncated=False, artifacts={},
                              security_boundary=security(params["workspace"]),
                              usage=dict(known=False, input_tokens=0, cached_input_tokens=0,
                                         output_tokens=0, total_tokens=0, reasoning_output_tokens=0)))


def main():
    if sys.argv[1:] == ["--metadata"]:
        write(metadata())
        return
    request = read()
    method, params = request["method"], request["params"]
    if method == "plugin/handshake" and params["protocol_version"] == "cepp/v1":
        result = metadata()
    elif method == "config/validate":
        config = params["config"]
        if (not isinstance(config, dict) or config.keys() - {"wait_for_cancel"}
                or not isinstance(config.get("wait_for_cancel", False), bool)):
            result = dict(config=None, error=dict(outcome="failed", failure_kind="env_error",
                                                  message="invalid Python fixture config", retryable=False))
        else:
            result = dict(config={"wait_for_cancel": config.get("wait_for_cancel", False)}, error=None)
    elif method == "version/probe":
        target = pathlib.Path("/bin/sh").resolve()
        result = dict(probe_ok=True, normalized="1.0.0", raw="python fixture 1.0.0",
                      binary_path=str(target), binary_sha256=hashlib.sha256(target.read_bytes()).hexdigest())
    elif method == "execute/run":
        result = run(params)
    else:
        write(dict(jsonrpc="2.0", id=request["id"], error={"code": -32601, "message": "unknown method"}))
        return
    write(dict(jsonrpc="2.0", id=request["id"], result=result))


if __name__ == "__main__":
    main()
