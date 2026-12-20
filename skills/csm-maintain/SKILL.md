---
name: csm-maintain
description: Only when explicitly asked to diagnose or repair an installed CSM CLI executor adapter. Start with read-only diagnosis and require authorization for upgrades.
---

# Maintain a CSM plugin

See [the diagnosis playbook](references/diagnosis-playbook.md) for symptom-to-evidence mapping and recovery guidance.

Check only the requested executor. Never run at installation, on startup or inside a CSM worker. Its CEPP v2 adapter is a separate installation. Keep the CSM host plugin, Core and other adapters unchanged. Never read credential plaintext or secret environment values into model context.

Use the absolute `bin/csm` (`bin/csm.exe` on Windows) under the release root two levels above this skill's directory (`skills/csm-maintain`) for every command. If that binary is unavailable, restore the matching package. Use a matching CLI on PATH for source or skill-only installs.

For an interrupted Run, read `csm runs recover --run-id "$id"` before diagnosing plugin issues. Preserve the current binding, worktrees, receipt, budget ledger and private session. Only the task host should request `--to-pause` for abandoned work. Distinguish verified or restored baselines from unconfirmed external effects. A failed node stays failed. A plugin upgrade or another diagnostic execution cannot resolve an unknown external effect.

## Stage 1 — Read-only diagnosis (default)

Run `csm config validate` and `csm version`. Inspect the installed plugin with `csm plugins inspect <name>` and `csm plugins verify <name>`. Run read-only `csm executors audit <name>` to check three-layer contract, capability, and completeness status (`basic_usable`, `completeness_audit.ok`, `unimplemented`, `unknown`, `failed`) without launching the plugin. Use `csm executors inspect <name>` (or `csm instances inspect <inst>`) and local readiness with `csm executors check <name> --workspace "$tmp"`. For a connectivity failure, check the explicit `proxy` object in `~/.csm/config.json`. If a run is affected, use `csm runs inspect --run-id <id>`. Compare target CLI `--version` and `--help` in a disposable isolated directory. Keep diagnosis read-only and use local probes with auth refresh disabled.

An accepted verification binding requires `status=valid && ok=true`. A matching binding with `status=valid && ok=false` records failed or incomplete acceptance. `csm run --allow-unverified-env` is a user-only override pinned in `run.json` for one run. It conflicts with `--require-live-verified`, leaves `.verifications/<name>.json` untouched, and grants no approval to later default runs. Maintain must never use it to bypass acceptance.

Locate source read-only in this order: user-specified path; `~/.csm/plugin-src/<name>`; path in `~/.csm/plugin-src/<name>.source`; current directory if it matches `<name>`; otherwise stop and ask. Verify `manifest.name` matches `csm plugins inspect <name>` before editing. Never change installed plugins during diagnosis.

For diagnosis alone, report the findings and stop. For a missing CLI or login, explain how to supply the path or sign in locally. Ask before installing dependencies. Proceed with repairs already authorized by the user.

For m01.6 and storage 18, compare `policy_status` with `verification_status`. Use the same config and auth selection. A stale or invalid description needs a local `csm executors inspect <name> --refresh-policy` after diagnosis. This writes only policy evidence. Then use `csm run --dry-run --task "Check default settings" --builder-executor <name> --workspace "$repo"`. A model or effort change alone needs no paid re-verification. Keep schema 12–17 pauses with their exact Core, adapter and CLI until finished. Inventory custom state roots before upgrading.

## Stage 2 — Authorized repair and offline regression

After authorization, work on branch `maintain/<name>-v<version>` in the plugin source repository when Git-backed. If CLI security or isolation regressed, set the affected capability to `false` and fail closed. If a Core or CEPP v2 contract gap prevents repair, stop and report the exact gap. Add offline regression coverage using a fake target CLI. Run the adapter's own tests.

Only for a Go repair, check the adapter's pinned SDK and required compiler. The matching release includes `sdk/go`. Set `GOTOOLCHAIN=local` and `GOWORK=off` in the build process. In PowerShell use `$env:GOTOOLCHAIN = 'local'` and `$env:GOWORK = 'off'`. For delayed streaming output, check that the adapter uses the prefix-aware `auth.RedactingWriter`, which releases bytes that cannot be part of an unfinished match. Run `go vet ./...` and `go test -count=1 ./...`. Include `-race` when supported by the target and compiler.

When a repair or target CLI change can affect probe discovery or isolation, require repeatable local positive and negative controls for executable startup probes or the declared `startup_config_path` in disposable synthetic environments. Use no real user config, credentials, or model quota. Record them as adapter self-test evidence and report Host acceptance separately.

## Stage 3 — Scratch checks, backup, upgrade, rollback

Bump `plugin_version`, compile the entry, and use `cepp.StagePackage` or equivalent to stage a fresh private package. Run `csm plugins install --from "$pkg" --plugins-dir "$scratch/plugins"`, then `csm plugins verify <name> --plugins-dir "$scratch/plugins"`. Use `--config "$scratch/config.json"` with `csm executors check <name> --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"` and `csm executors verify <name> --mode offline --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"`. Require `failed_gates: []`. For a non-simulated adapter, the offline report can still exit 1 with `summary.ok: false` and unverified runtime gates.

Keep a restorable private backup of the installed package. Local `check` and offline verification make no model calls. An authorized `check --live-auth` uses at most one no-tools challenge and never grants full approval. Explicit credential rejection invalidates the matching approval. Timeouts and request limits on the challenge do not revoke it.

For a real executor, full live acceptance shares one turn across independent canary, tool, layer and authentication checks. At most one additional turn checks continuation or native ambient authentication. The Host tests fresh session allocation and lock-aware cleanup locally. A turn may contain several upstream requests. When the adapter declares `provider_request_limit`, it must enforce at most five upstream requests on the combined turn and one on the additional turn. A report with `provider_request_limit=0` has no adapter-enforced bound. Check authorization and cost before invoking an unbounded CLI.

Run the authorized `csm executors verify <name> --mode live --plugins-dir "$scratch/plugins" --config "$scratch/config.json" --workspace "$scratch/repo"` (add `--audit-evidence "$scratch/evidence.json"` when binding capability audit records) with the intended auth selector. Preserve the redacted JSON. Stop on failure and leave the existing plugin and instances intact. When all applicable gates pass, publish with `csm plugins install --verified --from "$scratch/plugins/$name" --upgrade`. Confirm `csm executors audit <name>` on the destination store. A paused usage-limit run keeps its plugin pinned until resumed or aborted. Do not force replacement.

Evaluate task-specific requirements separately. A G5 marker covers assembly only. Skill admission checks discovery, body reads, companion files, subset selection, conflict detection and cross-task isolation. Confirm MCP by transport. For additional evidence on the same valid live binding, use `csm executors verify NAME --bind-existing-verification --audit-evidence FILE` with the matching configuration and auth selector.

Verify the formal binding with a local check using the same configuration. Do not repeat paid verification for an unchanged binding. If restoration becomes necessary after publication, use the backup and the rollback procedure in the diagnosis playbook. Never remove an existing plugin during repair.

## Stage 4 — Re-check instances and report

Run `csm instances check <inst>` on affected instances. Never create or change a saved instance unless explicitly requested. Report diagnosis, changes, tests, store and verification status, rollback/rebinding state, and limitations without secret plaintext.
