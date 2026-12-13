"""Run the repeatable part of CSM onboarding. Never invoke a guessed target command."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys


def stop(reason, **detail):
    print(json.dumps(dict(state="blocked", reason=reason, **detail)))
    raise SystemExit(1)


def csm(*args, report=None, offline=False):
    # CSM owns credential handling and produces redacted JSON. Do not echo
    # raw stdout, stderr, auth sources or executor settings in the transcript.
    proc = subprocess.run(["csm", *args], stdin=subprocess.DEVNULL, capture_output=True)
    try:
        data = json.loads(proc.stdout)
    except ValueError:
        stop("missing_csm_json", command=args[:2], exit_code=proc.returncode)
    if report is not None:
        report.write_bytes(proc.stdout)
    if proc.returncode != 0 and not (offline and proc.returncode == 1):
        failures = [c["name"] for c in data.get("checks", []) if not c["ok"] and not c["skipped"]]
        stop(data.get("error", {}).get("code", "csm_failed"), command=args[:2],
             checks=failures,
             failed=data.get("summary", {}).get("failed_gates", []))
    return data


def approved(check):
    status = check["verification_status"]
    return (status.get("status") == "valid" and status.get("mode") == "live"
            and status.get("ok") and (check["auth_mode"] == "none" or status.get("live_auth_verified")))


def unique_object(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        stop("duplicate_config_key")
    return obj


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("phase", choices=["discover", "stage", "accept", "publish"])
    parser.add_argument("name", help="CEPP plugin name")
    parser.add_argument("cli", help="installed executable name or absolute path")
    parser.add_argument("--work", type=Path, required=True, help="private directory for this attempt")
    parser.add_argument("--package", type=Path, help="new package for stage only")
    parser.add_argument("--require", action="append", default=[], help="required manifest capability, repeatable")
    parser.add_argument("--isolation", choices=("native", "host", "configuration"),
                        help="pin the selected sandbox owner across staging and publication")
    selectors = ("executor-config", "auth-mode", "auth-source", "auth-env-var", "auth-home")
    for option in selectors:
        parser.add_argument("--" + option)
    args = parser.parse_args()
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

    version = csm("version")
    if (version["plugin_protocol_version"], version["skill_protocol_version"],
        version["storage_schema_version"], version["graph_version"]) != (
            "cepp/v2", "m01.5", 13, "csm-m01.4-v1"):
        stop("incompatible_csm")
    # Global validation would execute unrelated plugins and reject settings
    # for a new candidate. Validate the selected configuration in its store.
    config_path = Path(os.getenv("CSM_CONFIG") or version["default_config_path"])
    target = shutil.which(args.cli)
    if not target:
        stop("cli_not_found")
    binary = Path(target).resolve(strict=True)
    destination = csm("plugins", "list")
    store = work / "plugins"
    if store.resolve() == Path(destination["plugins_dir"]).resolve() or store.is_symlink():
        stop("scratch_store_conflict")
    info = dict(cli=str(binary), plugin=name, work=str(work), config_found=config_path.is_file())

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
            info["isolation_limit"] = "Tools share access to configured loopback proxy ports."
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
                     report=work / filename, offline=pending)
        if result.get("mode") != "dry_run":
            stop("invalid_preview")
        if result.get("ok"):
            info["preview"] = "passed"
            return
        reason = result.get("error", {}).get("code")
        if not pending or reason != "executor_unverified_environment":
            stop(reason or "preview_failed")
        info["preview"] = "live_verification_required"

    installed = {p["name"] for p in destination["plugins"]}
    if args.phase == "discover":
        info["instances"] = [i["name"] for i in csm("instances", "list")["instances"]
                             if i.get("executor") == name and i["valid"]]
        info["installed_plugins"] = sorted(installed)
    if name in installed:
        # There is no upgrade or removal path in this skill.
        check_capabilities(csm("plugins", "verify", name)["manifest"])
        if not approved(readiness([])):
            stop("existing_binding_needs_maintenance")
        return dict(info, state="reuse")
    if args.phase == "discover":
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
    # The scratch store does not know the other installed plugins. Their
    # top-level settings would make an otherwise valid CSM config fail.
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
    # Bind the offline decision to this binary, destination and selection.
    # Keep secret values out of state. CSM checks the effective live binding.
    selection = [str(binary), info["sha256"], info["version"], package["manifest_sha256"],
                 destination["plugins_dir"], opts, global_config, policy, args.isolation,
                 sorted(args.require), version.get("commit")]
    if args.executor_config and not args.executor_config.lstrip().startswith("{"):
        selection.append(hashlib.sha256(Path(args.executor_config.strip()).read_bytes()).hexdigest())
    key = hashlib.sha256(json.dumps(selection, sort_keys=True).encode()).hexdigest()
    ticket = work / "offline.sha256"
    if args.phase == "stage":
        preview(flags, "preview.json", pending=True)
        result = csm("executors", "verify", name, "--mode", "offline", *flags, *opts,
                     report=work / "offline.json", offline=True)
        summary = result["summary"]
        if result["mode"] != "offline" or summary["failed_gates"] != [] or "G1" not in summary["passed_gates"]:
            stop("offline_failed", failed=summary["failed_gates"])
        ticket.write_text(key)
        return dict(info, state="offline_ready", unverified=summary["unverified_gates"])
    if not ticket.is_file() or ticket.read_text() != key:
        stop("stage_required_or_selection_changed")
    if args.phase == "accept" and not approved(ready):
        # Claim before dispatch. A crash, timeout or exhausted quota must
        # never turn a repeated invocation into another billable attempt.
        live = work / "live.json"
        try:
            live.touch(exist_ok=False)
        except FileExistsError:
            stop("live_attempt_already_started")
        result = csm("executors", "verify", name, "--mode", "live", *flags, *opts,
                     "--timeout", "5m", "--step-timeout", "90s", report=live)
        if not result["summary"]["ok"]:
            stop("acceptance_failed")
        ready = readiness(flags)
    if not approved(ready):
        stop("live_acceptance_required")
    if args.phase == "accept":
        return dict(info, state="accepted")
    csm("plugins", "install", "--verified", "--from", str(store / name))
    published = describe([], refresh=True)
    if published["digest"] != policy["digest"] or published["description"] != policy["description"]:
        stop("published_policy_needs_maintenance")
    if not approved(readiness([])):
        stop("published_binding_needs_maintenance")
    preview([], "published-preview.json")
    return dict(info, state="published")


if __name__ == "__main__":
    os.umask(0o077)
    try:
        print(json.dumps(main()))
    except (OSError, ValueError, KeyError, TypeError) as exc:
        stop("invalid_input_or_csm_response", kind=type(exc).__name__)
