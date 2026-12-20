"""Run the repeatable part of CSM onboarding with full capability auditing. Never invoke a guessed target command."""
import argparse
from contextlib import contextmanager
from datetime import datetime, timezone
from functools import lru_cache
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import uuid

PLUGIN_ROOT = Path(__file__).resolve().parents[3]  # skills/csm-expand/scripts/onboard.py
PACKAGE = PLUGIN_ROOT / "csm-package.json"
GO_MODULE = "github.com/GilbertXD/CSM/sdk/go"
WINDOWS = os.name == "nt"
CORE_NAME = "csm.exe" if WINDOWS else "csm"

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
    remedies = {
        "csm_not_found": "Use a CSM package or put the matching developer CLI on PATH.",
        "bundled_csm_unavailable": "Restore this host's CSM package for the current platform.",
        "bundled_csm_mismatch": "Restore the matching CSM package. The installed binary failed its checksum.",
        "incompatible_csm": "Use Core and skills from the same CSM release.",
        "nested_execution": "Return to the host. Only the host may connect CSM executors.",
        "use_private_work_directory": "Create a private work directory. On Windows use Python 3.13+ tempfile.mkdtemp().",
        "cli_not_found": "Provide the target CLI path or ask before installing it.",
        "sdk_unavailable": "Use the matching CSM package with sdk/go, or select another CEPP implementation.",
        "go_not_found": "Provide a compatible Go toolchain or ask before installing one.",
        "go_probe_failed": "Check the selected Go executable with automatic toolchain downloads disabled.",
        "go_too_old": "Use a Go toolchain that satisfies the SDK's go.mod, or select another CEPP implementation.",
        "prerequisites_missing": "Check the selected CLI's login, endpoint and configuration locally. Keep secrets out of chat.",
        "target_mismatch": "Check the target CLI path and version. Use csm-maintain for an installed adapter.",
        "policy_unavailable": "Check the target CLI and its login prerequisites before refreshing the policy.",
        "plugin_install": "Check candidate integrity, private file permissions and the destination store.",
        "stage_required_or_selection_changed": "Resume with the original CSM build and settings, or stage again in a fresh private directory.",
        "existing_binding_needs_maintenance": "Use csm-maintain to diagnose the existing adapter before replacing it.",
    }
    if reason in remedies:
        detail["next"] = remedies[reason]
    print(json.dumps(dict(state="blocked", reason=reason, **detail)))
    raise SystemExit(1)


@lru_cache(maxsize=1)
def resolve_core():
    # Source checkouts and legacy skill-only installs rely on PATH. An incomplete
    # release must never fall back to an unrelated global CSM installation.
    if PACKAGE.exists() or PACKAGE.is_symlink():
        binary = PLUGIN_ROOT / "bin" / CORE_NAME
        if is_redirect(binary) or not binary.is_file() or not os.access(binary, os.X_OK):
            stop("bundled_csm_unavailable")
        try:
            package = json.loads(PACKAGE.read_bytes())
            digest = hashlib.sha256(binary.read_bytes()).hexdigest()
        except (OSError, ValueError):
            stop("bundled_csm_unavailable")
        if not isinstance(package, dict) or digest != package.get("core_sha256"):
            stop("bundled_csm_mismatch")
        return str(binary), digest
    binary = shutil.which(CORE_NAME)
    if not binary:
        stop("csm_not_found")
    return binary, None


def go_toolchain(work):
    """Inspect the selected compiler and the SDK shipped with this skill, offline."""
    sdk = PLUGIN_ROOT / "sdk" / "go"
    mod = sdk / "go.mod"
    if not mod.is_file() or not (sdk / "cepp").is_dir() or not (sdk / "plugin").is_dir():
        stop("sdk_unavailable")
    text = mod.read_text(encoding="utf-8")
    required = re.search(r"^go (\d+\.\d+\.\d+)$", text, re.MULTILINE)
    if not required or "module " + GO_MODULE not in text.splitlines():
        stop("sdk_unavailable")
    minimum = required[1]
    compiler = shutil.which("go.exe" if WINDOWS else "go")
    if not compiler:
        stop("go_not_found", minimum=minimum)
    compiler = os.path.abspath(compiler)
    env = dict(PATH=os.environ.get("PATH", ""), HOME=str(work), GOENV="off",
               GOTOOLCHAIN="local", GOPROXY="off", GOWORK="off")
    if WINDOWS:
        env.update(SystemRoot=os.environ["SystemRoot"], USERPROFILE=str(work), TEMP=str(work), TMP=str(work),
                   LOCALAPPDATA=str(work), APPDATA=str(work))
    try:
        result = subprocess.run([compiler, "env", "GOVERSION"], cwd=work, env=env, timeout=10,
                                stdin=subprocess.DEVNULL, capture_output=True, check=True)
        version = result.stdout.decode("ascii").strip()
    except (OSError, UnicodeError, subprocess.SubprocessError):
        stop("go_probe_failed", minimum=minimum)
    if not re.fullmatch(r"go\d+\.\d+(?:\.\d+)?", version):
        stop("go_probe_failed", minimum=minimum)
    if tuple(map(int, version[2:].split("."))) < tuple(map(int, minimum.split("."))):
        stop("go_too_old", found=version, minimum=minimum)
    return dict(name="go", executable=compiler, version=version, minimum=minimum, sdk=str(sdk))


def csm(*args, report=None, offline=False, allow_error=False):
    # CSM owns credential handling and produces redacted JSON. Do not echo
    # raw stdout, stderr, auth sources or executor settings in the transcript.
    command, _ = resolve_core()
    try:
        proc = subprocess.run([command, *args], stdin=subprocess.DEVNULL, capture_output=True)
    except OSError:
        stop("bundled_csm_unavailable" if PACKAGE.exists() else "csm_not_found")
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
        failures = [c["name"] for c in data.get("checks") or [] if not c["ok"] and not c["skipped"]]
        reason = (data.get("error") or {}).get("code", "csm_failed")
        if args[:2] == ("executors", "check") and reason == "csm_failed":
            if "auth_prerequisites" in failures:
                reason = "prerequisites_missing"
            elif "cli_version" in failures or "binary" in failures:
                reason = "target_mismatch"
        stop(reason, command=args[:2],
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


@contextmanager
def _budget_lock(ledger_path):
    lock_path = ledger_path.with_name(ledger_path.name + ".lock")
    # Closing this handle releases the lock, including on error. Windows byte
    # range locks can extend beyond EOF. Give every writer the same byte.
    with lock_path.open("a+b") as lock_file:
        if WINDOWS:
            import msvcrt
            lock_file.seek(0)
            msvcrt.locking(lock_file.fileno(), msvcrt.LK_LOCK, 1)
        else:
            import fcntl
            fcntl.flock(lock_file.fileno(), fcntl.LOCK_EX)
        yield


def reserve_live_budget(ledger_path, executor_name, max_turns, required_turns, work_dir):
    ledger_path = Path(ledger_path)
    ledger_path.parent.mkdir(parents=True, exist_ok=True)
    with _budget_lock(ledger_path):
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


def finalize_live_budget(ledger_path, attempt_id, actual_turns, status):
    ledger_path = Path(ledger_path)
    with _budget_lock(ledger_path):
        data = _load_ledger_unlocked(ledger_path)
        for entry in data.get("attempts", []):
            if entry.get("attempt_id") == attempt_id:
                entry["actual_turns"] = int(actual_turns) if actual_turns is not None else None
                entry["status"] = status
                entry["finished_at"] = _utc_now()
                break
        _save_ledger_unlocked(ledger_path, data)
        return data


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


def is_redirect(path):
    if not WINDOWS:
        return path.is_symlink()
    try:
        return bool(path.lstat().st_file_attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT)
    except FileNotFoundError:
        return False


def private_work_directory(path):
    if not path.is_dir() or is_redirect(path):
        return False
    if not WINDOWS:
        info = path.stat()
        return info.st_uid == os.getuid() and not info.st_mode & 0o077
    # Windows reports synthetic POSIX mode bits. Inspect the DACL through
    # Windows PowerShell's built-in .NET APIs, matching the SDK's allowlist.
    # Never interpolate a caller-supplied path into a command string.
    root = os.environ["SystemRoot"]
    shell = Path(root) / "System32/WindowsPowerShell/v1.0/powershell.exe"
    check = """
$ErrorActionPreference = 'Stop'
$user = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
$trust = @($user, 'S-1-5-18', 'S-1-5-32-544')
$acl = [IO.Directory]::GetAccessControl($env:CSM_CHECK_DIRECTORY)
$raw = [Security.AccessControl.RawSecurityDescriptor]::new($acl.GetSecurityDescriptorBinaryForm(), 0)
if ($raw.Owner.Value -notin $trust -or $null -eq $raw.DiscretionaryAcl) { exit 1 }
# Python 3.13+ mkdir(0700) grants access to OWNER RIGHTS. This SID can
# only grant rights to the owner already checked above.
$trust += 'S-1-3-4'
foreach ($ace in $raw.DiscretionaryAcl) {
    if ($ace.AceType -eq 'AccessDenied') { continue }
    if ($ace.AceType -ne 'AccessAllowed' -or $ace.SecurityIdentifier.Value -notin $trust) { exit 1 }
}
exit 0
"""
    env = dict(SystemRoot=root, CSM_CHECK_DIRECTORY=str(path), USERPROFILE=str(path),
               LOCALAPPDATA=str(path), TEMP=str(path), TMP=str(path))
    try:
        result = subprocess.run([shell, "-NoProfile", "-NonInteractive", "-Command", check],
                                stdin=subprocess.DEVNULL, capture_output=True, env=env, timeout=15)
    except (OSError, subprocess.SubprocessError):
        return False
    return result.returncode == 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("phase", choices=["discover", "stage", "accept", "publish"])
    parser.add_argument("name", help="CEPP plugin name")
    parser.add_argument("cli", help="installed executable name or absolute path")
    parser.add_argument("--work", type=Path, required=True, help="private directory for this attempt")
    parser.add_argument("--toolchain", choices=["go"],
                        help="discover only: check Go and the local SDK if a new Go adapter is planned")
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
    if os.environ.get("CSM_EXEC_LOCK_FD"):
        stop("nested_execution")
    if args.toolchain and args.phase != "discover":
        parser.error("supply --toolchain only with discover")
    if args.max_live_turns < 0:
        parser.error("--max-live-turns must be non-negative")
    if (args.phase == "stage") != bool(args.package):
        parser.error("supply --package only with stage")
    name = args.name
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,127}", name):
        stop("invalid_name")
    work = args.work.resolve(strict=True)
    if not private_work_directory(work):
        stop("use_private_work_directory")
    repo = work / "repo"
    repo.mkdir(exist_ok=True)
    if is_redirect(repo) or not repo.is_dir():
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
    expected = dict(plugin_protocol_version="cepp/v2", skill_protocol_version="m01.6",
                    storage_schema_version=18, graph_version="csm-static-v1")
    if not isinstance(version, dict) or any(version.get(k) != v for k, v in expected.items()):
        stop("incompatible_csm")
    config_path = Path(os.getenv("CSM_CONFIG") or version["default_config_path"])
    target = shutil.which(args.cli)
    if not target:
        stop("cli_not_found")
    binary = Path(target).resolve(strict=True)
    core, core_sha = resolve_core()
    if binary.samefile(core):
        stop("nested_execution")
    destination = csm("plugins", "list")
    store = work / "plugins"
    if store.resolve() == Path(destination["plugins_dir"]).resolve() or is_redirect(store):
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
                     "--workspace-mode","direct","--state-dir", str(work / "runs"), *flags, *opts,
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
        if args.toolchain == "go":
            info["toolchain"] = go_toolchain(work)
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
    if core_sha:
        # Two hosts can have different CSM releases and share a plugin store.
        # A different build must re-stage even if both use the same protocol.
        selection.append(core_sha)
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
