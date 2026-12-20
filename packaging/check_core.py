"""Exercise a native CSM binary on an isolated, local Git repository."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile


def check(binary, root):
    env = {k: v for k, v in os.environ.items() if not k.upper().startswith(("CSM_", "GIT_"))}
    home = root / "home"
    home.mkdir(mode=0o700)
    env.update(HOME=str(home), USERPROFILE=str(home), GIT_CONFIG_NOSYSTEM="1",
               GIT_CONFIG_GLOBAL=os.devnull, GIT_TERMINAL_PROMPT="0")
    repo = root / "工程 project"
    repo.mkdir()

    def invoke(*args, code=0):
        p = subprocess.run([binary, *args], env=env, cwd=repo, capture_output=True, timeout=100)
        if p.returncode != code:
            raise AssertionError((args, p.returncode, p.stderr[:1024], p.stdout[:2048]))
        return json.loads(p.stdout)

    def git(*args):
        return subprocess.check_output(["git", *args], cwd=repo, env=env, timeout=30).strip()

    git("init", "-q", "-b", "main")
    (repo / "tracked.txt").write_bytes(b"initial\n")
    git("add", "tracked.txt")
    git("-c", "user.name=Smoke", "-c", "user.email=smoke@local", "commit", "-qm", "start")
    base = git("rev-parse", "HEAD")
    info = invoke("version")
    assert Path(info["default_state_dir"]) == home / ".csm/runs"
    invoke("config", "init")
    invoke("instances", "create", "--name", "dev", "--executor", "fake")
    invoke("instances", "inspect", "dev")
    print("Version, configuration and instance OK", flush=True)
    plan = root / "graph.json"
    plan.write_text(json.dumps({"version": 3, "max_parallel": 2, "tasks": [
        {"id": "a", "executor": "fake", "task": "left"},
        {"id": "b", "executor": "fake", "task": "right"},
        {"id": "join", "executor": "fake", "task": "combine", "depends_on": ["a", "b"]},
    ]}), encoding="utf-8")
    result = invoke("run", "--plan", str(plan), "--run-id", "parallel", "--brief")
    assert result["node_states"]["completed"] == 3, result
    assert invoke("status", "--run-id", "parallel", "--result", "join")["text"]
    print("Concurrent builders and persisted output OK", flush=True)
    paused = invoke("run", "--run-id", "files", "--task", "offline", "--executor", "fake",
                    "--start-paused", "--brief", code=10)
    resume = ["resume", "--run-id", "files", "--resume-build", "--interrupt-id",
              paused["interrupt"]["interrupt_id"], "--brief"]
    assert invoke(*resume)["status"] == "completed"
    invoke(*resume, code=1)
    scratch = home / ".csm/runs/files/scratch/task"
    (scratch / "sub").mkdir()
    report = scratch / "sub/result.txt"
    report.write_bytes(b"test")
    dest = root / "export 交付"
    export = ["runs", "export", "--run-id", "files", "--task-id", "task", "--to", str(dest)]
    os.link(report, scratch / "linked")
    invoke(*export, "--file", "linked", code=1)
    (scratch / "linked").unlink()
    files = [*export, "--file", "sub/result.txt"]
    digest = invoke(*files)["preview_digest"]
    report.write_bytes(b"changed")
    apply = [*files, "--apply", "--preview-digest", digest]
    invoke(*apply, code=1)
    assert not dest.exists()
    report.write_bytes(b"test")
    invoke(*apply)
    invoke(*apply, code=1)
    assert (dest / "sub/result.txt").read_bytes() == b"test"
    print("Pause, resume, hard-link rejection and no-overwrite export OK", flush=True)
    review = invoke("run", "--run-id", "delivery", "--executor", "fake", "--workspace", str(repo),
                    "--task", "verify existing file", "--verify-cmd", "git ls-files --error-unmatch tracked.txt",
                    "--max-verify-reworks", "0", "--brief", code=10)
    assert review["interrupt"]["kind"] == "review_required", review
    final = invoke("resume", "--run-id", "delivery", "--interrupt-id", review["interrupt"]["interrupt_id"],
                   "--decision", "approve", "--summary", "verified")
    assert final["status"] == "completed", final.get("error")
    assert final["delivery"]["verified_commit"] == final["delivery"]["final_commit"]
    assert final["delivery"]["verified_commit"]
    invoke("runs", "verification", "--run-id", "delivery")
    invoke("runs", "cleanup", "--run-id", "delivery")
    assert git("rev-parse", "HEAD") == base and not git("status", "--porcelain")
    assert git("worktree", "list", "--porcelain").count(b"worktree ") == 1
    print("Git worktree, command verification, external review and cleanup OK", flush=True)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="csm-check-") as tmp:
        check(Path(sys.argv[1]).resolve(strict=True), Path(tmp).resolve())
