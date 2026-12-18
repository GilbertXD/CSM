"""A31 offline comparison. Pass the P8 binary and the P9 binary, in that order."""

import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

PLAN = Path(__file__).resolve().with_name("ordinary.json")
BODY = "Fake Executor simulated agent work."


def snapshot(root):
    files = {
        str(path.relative_to(root)): (
            hashlib.sha256(path.read_bytes()).hexdigest() if path.is_file() else "dir"
        )
        for path in sorted(root.rglob("*"))
    }
    return len(files), hashlib.sha256(json.dumps(files, sort_keys=True).encode()).hexdigest()


def compare(root, old, new):
    repo = root / "repo"
    repo.mkdir()
    config = root / "config.json"
    config.write_text("{}")
    env = {
        "PATH": os.environ["PATH"],
        "HOME": str(root),
        "CSM_CONFIG": str(config),
        "CSM_RESOURCES_DIR": str(root / "resources"),
        "CSM_PLUGINS_DIR": str(root / "plugins"),
        "GIT_CONFIG_GLOBAL": os.devnull,
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_AUTHOR_NAME": "Offline",
        "GIT_AUTHOR_EMAIL": "test@local",
        "GIT_AUTHOR_DATE": "2026-12-18T10:00:00Z",
        "GIT_COMMITTER_NAME": "Offline",
        "GIT_COMMITTER_EMAIL": "test@local",
        "GIT_COMMITTER_DATE": "2026-12-18T10:00:00Z",
    }

    def git(*args):
        return subprocess.check_output(["git", *args], env=env, cwd=repo, text=True).strip()

    def run(binary, state, code, *args):
        result = subprocess.run(
            [binary, *args], cwd=root, env=dict(env, CSM_STATE_DIR=str(state)),
            capture_output=True, text=True, timeout=60,
        )
        assert result.returncode == code, (args, result.returncode, result.stdout, result.stderr)
        return json.loads(result.stdout)

    git("init", "-q", "-b", "main")
    for name in ("expected.txt", "value.txt"):
        (repo / name).write_text("ok\n")
    git("add", ".")
    git("commit", "-qm", "sample")
    head = git("rev-parse", "HEAD")
    print("base", head)
    for schema, owner, other in ((17, old, new), (18, new, old)):
        state = root / str(schema)
        assert run(owner, state, 0, "version")["storage_schema_version"] == schema
        for engineering in (False, True):
            rid = ("eng" if engineering else "plain") + str(schema)
            ledger = root / (rid + ".json")
            args = [
                "run", "--run-id", rid, "--executor", "fake", "--task", "Check contract",
                "--budget-ledger", ledger, "--max-live-turns", "2",
            ]
            if engineering:
                args += ["--workspace", repo, "--workspace-mode", "worktree",
                         "--verify-cmd", "cmp expected.txt value.txt"]
            run(owner, state, 0, *args, "--dry-run")
            assert not (state / rid).exists() and not ledger.exists()
            view = run(owner, state, 10 if engineering else 0, *args)
            charged = ledger.read_bytes()
            if engineering:
                assert view["interrupt"]["kind"] == "review_required"
                view = run(owner, state, 0, "resume", "--run-id", rid, "--interrupt-id",
                           view["interrupt"]["interrupt_id"], "--decision", "approve",
                           "--summary", "Offline verification complete")
                assert view["delivery"]["final_commit"] == view["delivery"]["verified_commit"] == head
            else:
                assert "delivery" not in view
                body = run(owner, state, 0, "status", "--run-id", rid, "--result", "task")
                assert body["text"] == BODY
            assert ledger.read_bytes() == charged and view["status"] == "completed"
            entries = json.loads(charged)["entries"]
            intents = list((state / rid).rglob("intent.json"))
            assert len(intents) == len(view["attempts"]) == len(entries) == 1
            attempt = view["attempts"][0]
            assert entries[0]["consumed"] and attempt["reservation_id"] == entries[0]["id"]
            assert attempt["step_id"] == json.loads(intents[0].read_text())["step_id"]
            assert len(view["checks"] or []) == int(engineering)
            print(rid, "calls", len(intents), "tokens", attempt["usage"]["total_tokens"],
                  "checks", len(view["checks"] or []), "bytes", (state / rid / "run.json").stat().st_size)

        rid = "history" + str(schema)
        view = run(owner, state, 10, "run", "--run-id", rid, "--plan", PLAN, "--hold")
        view = run(owner, state, 10, "resume", "--run-id", rid, "--interrupt-id",
                   view["interrupt"]["interrupt_id"], "--graph", "1", "--decision", "next",
                   "--plan-file", PLAN)
        pause = view["interrupt"]["interrupt_id"]
        if schema == 17:
            audit = run(old, state, 10, "run", "--task", "audit", "--run-id", "audit",
                        "--workspace", repo, "--workspace-mode", "worktree", "--executor", "fake",
                        "--executor-config", '{"scenario":"dirty_fail_then_pass"}')
            e = audit["recovery"]
            run(old, state, 2, "resume", "--run-id", "audit", "--interrupt-id", e["interrupt_id"],
                "--graph", "1", "--target", e["task_id"], "--attempt", str(e["attempt_id"]),
                "--scene", e["scene_sha256"], "--decision", "abort", "--summary", "closed")

        before = snapshot(state)
        for args in (
            ("resume", "--interrupt-id", pause, "--abort"),
            ("runs", "recover", "--to-pause"),
            ("runs", "recover", "--abort"),
            ("runs", "cleanup"),
            ("cancel", "--graph", "2", "--target", "task", "--attempt", "2"),
        ):
            failure = run(other, state, 1, *args, "--run-id", rid)
            assert failure["error"]["code"] and snapshot(state) == before

        if schema == 17:
            for graph in ("1", "2"):
                select = ("--run-id", rid, "--graph", graph)
                for command in (("status",), ("runs", "inspect")):
                    original = run(old, state, 0, *command, *select)
                    read = run(new, state, 0, *command, *select)
                    for key in ("attempts", "versions", "results", "graphs",
                                "executor_usage", "usage_summary"):
                        assert read[key] == original[key], key
                body = run(new, state, 0, "status", *select, "--result", "task", "--result-version", "1")
                assert body["graph_id"] == int(graph) and body["text"] == BODY
            audit = run(new, state, 0, "status", "--run-id", "audit")["recoveries"][0]
            assert audit["decision"] == "abort" and audit["applied"]
            assert len(run(new, state, 0, "runs", "list")["runs"]) == 4

            # Exercise fallback on a copy of the ordinary paused graph only.
            copy = root / "fallback"
            copy.mkdir()
            shutil.copytree(state / rid, copy / rid)
            resumed = run(old, copy, 0, "resume", "--run-id", rid, "--interrupt-id", pause,
                          "--graph", "2", "--decision", "finish", "--summary", "complete")
            assert resumed["status"] == "completed" and len(resumed["attempts"]) == 2
        assert snapshot(state) == before
        print(schema, "unchanged", *before)
    assert git("rev-parse", "HEAD") == head and not git("status", "--porcelain")


if __name__ == "__main__":
    if not __debug__ or len(sys.argv) != 3:
        sys.exit("usage: python3 -B verify_p9_compat.py P8_BINARY P9_BINARY (assertions required)")
    os.umask(0o077)
    with tempfile.TemporaryDirectory() as tmp:
        compare(Path(tmp).resolve(), Path(sys.argv[1]).resolve(), Path(sys.argv[2]).resolve())
