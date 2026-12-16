"""Run the repeatable part of CSM onboarding with full capability auditing. Never invoke a guessed target command."""
import argparse
from datetime import datetime, timezone
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import uuid

DEFAULT_CAPABILITY_CATALOG = (
    "core_execution",
    "isolation_and_permissions",
    "model_discovery",
    "model_selection",
    "reasoning_effort",
    "system_instruction",
    "managed_rules",
    "managed_skills",
    "managed_mcp",
    "session_resume",
    "interrupted_turn_recovery",
    "usage_accounting",
    "cost_estimation",
    "output_schema",
    "streaming_events",
    "paused_limit",
    "provider_request_limit",
)


def stop(reason, **detail):
    print(json.dumps(dict(state="blocked", reason=reason, **detail)))
    raise SystemExit(1)


def csm(*args, report=None, offline=False, allow_error=False):
    # CSM owns credential handling and produces redacted JSON. Do not echo
    # raw stdout, stderr, auth sources or executor settings in the transcript.
    proc = subprocess.run(["csm", *args], stdin=subprocess.DEVNULL, capture_output=True)
    try:
        data = json.loads(proc.stdout)
    except ValueError:
        if allow_error:
            return {"_returncode": proc.returncode, "_parse_error": True}
        stop("missing_csm_json", command=args[:2], exit_code=proc.returncode)
    if report is not None:
        report.write_bytes(proc.stdout)
    if proc.returncode != 0 and not (offline and proc.returncode == 1):
        if allow_error:
            data["_returncode"] = proc.returncode
            return data
        failures = [c["name"] for c in data.get("checks", []) if not c["ok"] and not c["skipped"]]
        stop(data.get("error", {}).get("code", "csm_failed"), command=args[:2],
             checks=failures,
             failed=data.get("summary", {}).get("failed_gates", []))
    return data


def _utc_now():
    return datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")


def _load_ledger_unlocked(ledger_path):
    if not ledger_path.exists():
        return {"schema_version": 1, "attempts": []}
    data = json.loads(ledger_path.read_bytes(), object_pairs_hook=unique_object)
    if not isinstance(data, dict) or data.get("schema_version") != 1 or not isinstance(data.get("attempts"), list):
        raise ValueError("invalid budget ledger format")
    seen = set()
    for entry in data["attempts"]:
        if not isinstance(entry, dict):
            raise ValueError("invalid budget entry")
        key = entry.get("attempt_id")
        reserved, actual = entry.get("reserved_turns"), entry.get("actual_turns")
        if (not isinstance(key, str) or not key or key in seen
                or not isinstance(entry.get("executor"), str) or not entry["executor"]
                or type(reserved) is not int or reserved <= 0
                or (actual is not None and (type(actual) is not int or actual < 0))
                or entry.get("status") not in ("dispatched", "uncertain", "passed", "failed")
                or (entry["status"] in ("dispatched", "uncertain") and actual is not None)):
            raise ValueError("invalid budget entry")
        seen.add(key)
    return data


def _save_ledger_unlocked(ledger_path, data):
    ledger_path.parent.mkdir(parents=True, exist_ok=True)
    tmp = ledger_path.with_name(f".{ledger_path.name}.{os.getpid()}.tmp")
    tmp.write_text(json.dumps(data, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    os.chmod(tmp, 0o600)
    os.replace(tmp, ledger_path)


def ledger_used_turns(data, executor_name):
    used = 0
    for entry in data.get("attempts", []):
        if entry.get("executor") != executor_name:
            continue
        actual = entry.get("actual_turns")
        reserved = int(entry.get("reserved_turns") or 0)
        if actual is None:
            # Uncertain or in-flight dispatch counts conservatively at reserved turns.
            used += reserved
        else:
            used += max(0, int(actual))
    return used


def reserve_live_budget(ledger_path, executor_name, max_turns, required_turns, work_dir):
    ledger_path = Path(ledger_path)
    ledger_path.parent.mkdir(parents=True, exist_ok=True)
    lock_path = ledger_path.with_name(ledger_path.name + ".lock")
    with lock_path.open("a+") as lock_file:
        fcntl.flock(lock_file.fileno(), fcntl.LOCK_EX)
        try:
            data = _load_ledger_unlocked(ledger_path)
            used = ledger_used_turns(data, executor_name)
            if max_turns > 0 and used + required_turns > max_turns:
                return None, used
            attempt_id = uuid.uuid4().hex[:12]
            data["attempts"].append({
                "attempt_id": attempt_id,
                "executor": executor_name,
                "work": str(work_dir),
                "reserved_turns": int(required_turns),
                "actual_turns": None,
                "status": "dispatched",
                "started_at": _utc_now(),
            })
            _save_ledger_unlocked(ledger_path, data)
            return attempt_id, used
        finally:
            fcntl.flock(lock_file.fileno(), fcntl.LOCK_UN)


def finalize_live_budget(ledger_path, attempt_id, actual_turns, status):
    ledger_path = Path(ledger_path)
    lock_path = ledger_path.with_name(ledger_path.name + ".lock")
    with lock_path.open("a+") as lock_file:
        fcntl.flock(lock_file.fileno(), fcntl.LOCK_EX)
        try:
            data = _load_ledger_unlocked(ledger_path)
            for entry in data.get("attempts", []):
                if entry.get("attempt_id") == attempt_id:
                    entry["actual_turns"] = int(actual_turns) if actual_turns is not None else None
                    entry["status"] = status
                    entry["finished_at"] = _utc_now()
                    break
            _save_ledger_unlocked(ledger_path, data)
            return data
        finally:
            fcntl.flock(lock_file.fileno(), fcntl.LOCK_UN)


def dispatch_budget_args(work, max_turns, used):
    # The driver reserves attempts per executor. A separate shared CSM ledger
    # counts actual dispatches across executors and must keep its own ceiling.
    shared = os.getenv("CSM_BUDGET_LEDGER", "").strip()
    if shared:
        return []  # inherit all CSM_* caps and the ledger without overriding them
    args = ["--budget-ledger", str(work / "csm-dispatch-budget.json")]
    ceiling = int(os.getenv("CSM_MAX_LIVE_TURNS", "").strip() or "0")
    if ceiling < 0:
        raise ValueError("CSM_MAX_LIVE_TURNS must be non-negative")
    if max_turns > 0:
        remaining = max_turns - used
        if remaining <= 0:
            raise ValueError("no remaining turns")
        args += ["--max-live-turns", str(min(remaining, ceiling) if ceiling else remaining)]
    return args


def approved(check):
    status = check["verification_status"]
    return (status.get("status") == "valid" and status.get("mode") == "live"
            and status.get("ok") and (check["auth_mode"] == "none" or status.get("live_auth_verified")))


def unique_object(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        stop("duplicate_config_key")
    return obj


def blank_capability_matrix():
    return [
        {"capability": cap, "status": "UNKNOWN", "native_support": "unknown", "adapter_declared": False}
        for cap in DEFAULT_CAPABILITY_CATALOG
    ]


def summarize_audit(audit_doc):
    comp = audit_doc.get("completeness_audit", {})
    entries = audit_doc.get("capability_acceptance", {}).get("entries", [])
    matrix = [
        {
            "capability": e.get("capability"),
            "status": e.get("status"),
            "native_support": e.get("native_support"),
            "adapter_declared": e.get("adapter_declared", False),
        }
        for e in entries
    ]
    return {
        "audit_status": comp.get("audit_status", "pending_audit"),
        "basic_usable": bool(comp.get("basic_usable")),
        "completeness_ok": bool(comp.get("ok")),
        "completeness_status": comp.get("status", "not_usable"),
        "unimplemented": comp.get("unimplemented", []),
        "unknown": comp.get("unknown", []),
        "failed": comp.get("failed", []),
        "pending_live": comp.get("pending_live", []),
        "blockers": comp.get("blockers", []),
        "capability_matrix": matrix or blank_capability_matrix(),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("phase", choices=["discover", "stage", "accept", "publish"])
    parser.add_argument("name", help="CEPP plugin name")
    parser.add_argument("cli", help="installed executable name or absolute path")
    parser.add_argument("--work", type=Path, required=True, help="private directory for this attempt")
    parser.add_argument("--package", type=Path, help="new package for stage only")
    parser.add_argument("--audit-evidence", type=Path, help="optional capability audit evidence JSON to bind during verify")
    parser.add_argument("--max-live-turns", type=int, default=int(os.getenv("CSM_ONBOARD_MAX_LIVE_TURNS", "0") or "0"),
                        help="hard cap on cumulative live turns for this executor (0 disables cap)")
    parser.add_argument("--budget-ledger", type=Path,
                        help="persistent JSON dispatch ledger shared across live attempts (defaults to <work>/budget-ledger.json)")
    parser.add_argument("--require", action="append", default=[],
                        help="hard task capability constraint (adds requirement, never narrows full catalog audit)")
    parser.add_argument("--isolation", choices=("native", "host", "configuration"),
                        help="pin the selected sandbox owner across staging and publication")
    selectors = ("executor-config", "auth-mode", "auth-source", "auth-env-var", "auth-home")
    for option in selectors:
        parser.add_argument("--" + option)
    args = parser.parse_args()
    if args.max_live_turns < 0:
        parser.error("--max-live-turns must be non-negative")
    if (args.phase == "stage") != bool(args.package):
        parser.error("supply --package only with stage")
    name = args.name
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,127}", name):
        stop("invalid_name")
    work = args.work.resolve(strict=True)
    if not work.is_dir() or work.stat().st_uid != os.getuid() or work.stat().st_mode & 0o077:
        stop("use_private_work_directory")
    repo = work / "repo"
    repo.mkdir(exist_ok=True)
    if repo.is_symlink() or not repo.is_dir():
        stop("invalid_workspace")
    selection_flags = []
    for key in selectors:
        value = getattr(args, key.replace("-", "_"))
        if value is not None:
            selection_flags.append("--" + key + "=" + value)
    opts = ["--workspace", str(repo), *selection_flags]

    evidence_path = None
    evidence_sha = None
    if args.audit_evidence is not None:
        evidence_path = args.audit_evidence.resolve(strict=True)
        if not evidence_path.is_file():
            stop("invalid_audit_evidence")
        evidence_sha = hashlib.sha256(evidence_path.read_bytes()).hexdigest()

    version = csm("version")
    if (version["plugin_protocol_version"], version["skill_protocol_version"],
        version["storage_schema_version"], version["graph_version"]) != (
            "cepp/v2", "m01.5", 13, "csm-m01.4-v1"):
        stop("incompatible_csm")
    config_path = Path(os.getenv("CSM_CONFIG") or version["default_config_path"])
    target = shutil.which(args.cli)
    if not target:
        stop("cli_not_found")
    binary = Path(target).resolve(strict=True)
    destination = csm("plugins", "list")
    store = work / "plugins"
    if store.resolve() == Path(destination["plugins_dir"]).resolve() or store.is_symlink():
        stop("scratch_store_conflict")
    info = dict(
        cli=str(binary),
        plugin=name,
        work=str(work),
        config_found=config_path.is_file(),
        catalog_capabilities=list(DEFAULT_CAPABILITY_CATALOG),
        required_constraints=sorted(args.require),
    )

    def check_capabilities(manifest):
        info["capabilities"] = manifest["capabilities"]
        owner = manifest["environment_contract"].get("sandbox_owner")
        if not owner:
            owner = "native" if manifest["security_defaults"]["native_sandbox_enforced"] else "configuration"
        info["sandbox_owner"] = owner
        if args.isolation and args.isolation != owner:
            stop("isolation_mismatch", required=args.isolation, actual=owner)
        if owner == "configuration":
            info["isolation_limit"] = "No workspace write confinement guaranteed."
        if owner == "host":
            info["isolation_limit"] = "Host write restrictions are independent of network access."
            if sys.platform != "darwin":
                stop("host_sandbox_unavailable")
        missing = [key for key in args.require if info["capabilities"].get(key) is not True]
        if missing:
            stop("required_capability_missing", missing=missing)

    def readiness(flags):
        ready = csm("executors", "check", name, *flags, *opts)
        if not ready["ok"] or not ready["auth_prerequisites"]["local_prerequisites_met"]:
            stop("prerequisites_missing")
        cli = ready["cli_version"]
        if cli["status"] != "verified" or Path(cli["binary_path"]).resolve() != binary:
            stop("target_mismatch")
        info.update(version=cli["normalized"], sha256=cli["binary_sha256"])
        return ready

    def run_audit(flags, report=None):
        extra = ["--evidence", str(evidence_path)] if (evidence_path and report is None) else []
        doc = csm("executors", "audit", name, *flags, *selection_flags, *extra, report=report)
        return summarize_audit(doc)

    def describe(flags, refresh):
        inspect = csm("executors", "inspect", name, *flags, *selection_flags,
                      *(["--refresh-policy"] if refresh else []))
        description, digest = inspect.get("policy_description"), inspect.get("policy_digest")
        if (description is not None) != bool(digest):
            stop("invalid_policy_evidence")
        return dict(description=description, digest=digest)

    def preview(flags, filename, pending=False):
        result = csm("run", "--dry-run", "--builder-executor", name, "--task", "Check default policy",
                     "--workspace-mode", "direct", "--state-dir", str(work / "runs"), *flags, *opts,
                     report=work / filename, offline=True)
        if result.get("mode") != "dry_run":
            stop("invalid_preview")
        if result.get("ok"):
            info["preview"] = "passed"
            return
        reason = result.get("error", {}).get("code")
        if reason == "write_isolation_required":
            info["preview"] = "user_authorization_required"
            return
        if not pending or reason != "executor_unverified_environment":
            stop(reason or "preview_failed")
        info["preview"] = "live_verification_required"

    installed = {p["name"] for p in destination["plugins"]}
    if args.phase == "discover":
        info["instances"] = [i["name"] for i in csm("instances", "list")["instances"]
                             if i.get("executor") == name and i["valid"]]
        info["installed_plugins"] = sorted(installed)
    if name in installed:
        # Even for an installed plugin, always audit the full capability catalog
        # so plugins with missing capabilities or pending audits do NOT silently
        # finish as complete reuse.
        check_capabilities(csm("plugins", "verify", name)["manifest"])
        if not approved(readiness([])):
            stop("existing_binding_needs_maintenance")
        audit_summary = run_audit([])
        info.update(audit_summary)
        if not audit_summary["completeness_ok"]:
            return dict(info, state="needs_audit")
        return dict(info, state="reuse")
    if args.phase == "discover":
        info["capability_matrix"] = blank_capability_matrix()
        return dict(info, state="research")

    if not any(f["name"] == "verified" for f in csm("help", "--json", "plugins", "install")["flags"]):
        stop("csm_missing_verified_install")
    flags = ["--plugins-dir", str(store)]
    if args.phase == "stage":
        if store.exists():
            stop("use_fresh_work_directory")
        manifest = json.loads((args.package / "plugin.json").read_bytes())
        if manifest["name"] != name or manifest.get("simulated", False):
            stop("wrong_candidate")
        check_capabilities(manifest)
        csm("plugins", "install", "--from", str(args.package), *flags)
    package = csm("plugins", "verify", name, *flags)
    check_capabilities(package["manifest"])
    global_config = {}
    if info["config_found"] or os.getenv("CSM_CONFIG"):
        current = json.loads(config_path.read_bytes(), object_pairs_hook=unique_object)
        if not isinstance(current, dict):
            stop("invalid_config")
        selected = ("default_model", "default_effort", "proxy", name)
        if current.keys() - set(selected) - installed - set(version["executors"]):
            stop("unknown_config_key")
        global_config = {k: current[k] for k in selected if k in current}
    scratch_config = work / "config.json"
    if args.phase == "stage":
        with scratch_config.open("x") as file:
            json.dump(global_config, file)
    elif json.loads(scratch_config.read_bytes()) != global_config:
        stop("stage_required_or_selection_changed")
    flags += ["--config", str(scratch_config)]
    policy = describe(flags, refresh=args.phase in ("stage", "publish"))
    ready = readiness(flags)
    policy.update(effective=ready["effective"], sandbox_owner=info["sandbox_owner"],
                  auth_mode=ready["auth_mode"], warnings=ready.get("warnings", []),
                  summary=package["manifest"]["summary"], capabilities=info["capabilities"])
    policy_file = work / "policy.json"
    if args.phase == "stage":
        with policy_file.open("x") as file:
            json.dump(policy, file, sort_keys=True)
    elif json.loads(policy_file.read_bytes()) != policy:
        stop("stage_required_or_selection_changed")
    info["policy_digest"] = policy["digest"]
    selection = [str(binary), info["sha256"], info["version"], package["manifest_sha256"],
                 destination["plugins_dir"], opts, global_config, policy, args.isolation,
                 sorted(args.require), evidence_sha, version.get("commit")]
    if args.executor_config and not args.executor_config.lstrip().startswith("{"):
        selection.append(hashlib.sha256(Path(args.executor_config.strip()).read_bytes()).hexdigest())
    key = hashlib.sha256(json.dumps(selection, sort_keys=True).encode()).hexdigest()
    ticket = work / "offline.sha256"
    verify_extra = ["--audit-evidence", str(evidence_path)] if evidence_path else []
    if args.phase == "stage":
        preview(flags, "preview.json", pending=True)
        result = csm("executors", "verify", name, "--mode", "offline", *flags, *opts, *verify_extra,
                     report=work / "offline.json", offline=True)
        summary = result["summary"]
        if result["mode"] != "offline" or summary["failed_gates"] != [] or "G1" not in summary["passed_gates"]:
            stop("offline_failed", failed=summary["failed_gates"])
        audit_summary = run_audit(flags, report=work / "audit.json")
        info.update(audit_summary)
        ticket.write_text(key)
        return dict(info, state="offline_ready", unverified=summary["unverified_gates"])
    if not ticket.is_file() or ticket.read_text() != key:
        stop("stage_required_or_selection_changed")
    if args.phase == "accept" and not approved(ready):
        live = work / "live.json"
        try:
            live.touch(exist_ok=False)
        except FileExistsError:
            stop("live_attempt_already_started")
        ledger_path = args.budget_ledger or (work / "budget-ledger.json")
        # Native ambient auth can require a separate challenge even without resume.
        extra = info["capabilities"].get("session_resume") or ready["auth_mode"] == "native_ambient"
        required_turns = 2 if extra else 1
        attempt_id, used_before = reserve_live_budget(
            ledger_path, name, args.max_live_turns, required_turns, work
        )
        if attempt_id is None:
            live.unlink(missing_ok=True)
            stop("live_turn_budget_exceeded", executor=name, used_turns=used_before,
                 required_turns=required_turns, max_live_turns=args.max_live_turns,
                 ledger=str(ledger_path))
        budget_args = dispatch_budget_args(work, args.max_live_turns, used_before)
        result = csm("executors", "verify", name, "--mode", "live", *flags, *opts, *verify_extra,
                     *budget_args,
                     "--timeout", "5m", "--step-timeout", "90s", report=live, allow_error=True)
        if result.get("_parse_error"):
            finalize_live_budget(ledger_path, attempt_id, None, "uncertain")
            stop("missing_csm_json", command=["executors", "verify"], exit_code=result.get("_returncode"))
        actual_turns = result.get("execution_turns")
        passed = result.get("_returncode", 0) == 0 and bool(result.get("summary", {}).get("ok"))
        ledger_after = finalize_live_budget(
            ledger_path, attempt_id, actual_turns if actual_turns is not None else required_turns,
            "passed" if passed else "failed"
        )
        info["budget"] = {
            "ledger": str(ledger_path),
            "used_turns": ledger_used_turns(ledger_after, name),
            "max_live_turns": args.max_live_turns,
            "attempt_turns": actual_turns,
        }
        if not passed:
            failures = [c["name"] for c in result.get("checks", []) if not c["ok"] and not c["skipped"]]
            stop(result.get("error", {}).get("code", "acceptance_failed"), command=["executors", "verify"],
                 checks=failures, failed=result.get("summary", {}).get("failed_gates", []),
                 budget=info["budget"])
        ready = readiness(flags)
    if not approved(ready):
        stop("live_acceptance_required")
    if args.phase == "accept":
        info.update(run_audit(flags, report=work / "audit-live.json"))
        return dict(info, state="accepted")
    csm("plugins", "install", "--verified", "--from", str(store / name))
    published = describe([], refresh=True)
    if published["digest"] != policy["digest"] or published["description"] != policy["description"]:
        stop("published_policy_needs_maintenance")
    if not approved(readiness([])):
        stop("published_binding_needs_maintenance")
    preview([], "published-preview.json")
    info.update(run_audit([], report=work / "published-audit.json"))
    return dict(info, state="published")


if __name__ == "__main__":
    os.umask(0o077)
    try:
        print(json.dumps(main()))
    except (OSError, ValueError, KeyError, TypeError) as exc:
        stop("invalid_input_or_csm_response", kind=type(exc).__name__)
