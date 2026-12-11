---
name: csm-maintain
description: Diagnose and repair installed CEPP v2 plugins with read-only diagnosis and explicitly authorized upgrades.
---

# Maintain a CSM plugin

See [the diagnosis playbook](references/diagnosis-playbook.md) for symptom-to-evidence mapping and recovery guidance.

Use the installed CSM CLI and CEPP v2. Never edit CSM Core or read credential plaintext/secret environment values into model context.

## Stage 1 — Read-only diagnosis (default)

Run `csm config validate` and `csm version`. Inspect the installed plugin with `csm plugins inspect <name>` and `csm plugins verify <name>`. Use `csm executors inspect <name>` (or `csm instances inspect <inst>`) and local readiness with `csm executors check <name> --workspace "$tmp"`. For a connectivity failure, check the explicit `proxy` object in `~/.csm/config.json`. If a run is affected, use `csm runs inspect --run-id <id>`. Compare target CLI `--version` and `--help` in a disposable isolated directory. Keep diagnosis read-only and use local probes with auth refresh disabled.

An accepted verification binding requires `status=valid && ok=true`. A matching binding with `status=valid && ok=false` records failed or incomplete acceptance. `csm run --allow-unverified-env` is a user-only override pinned in `run.json` for one run. It conflicts with `--require-live-verified`, leaves `.verifications/<name>.json` untouched, and grants no approval to later default runs. Maintain must never use it to bypass acceptance.

Locate source read-only in this order: user-specified path; `~/.csm/plugin-src/<name>`; path in `~/.csm/plugin-src/<name>.source`; current directory if it matches `<name>`; otherwise stop and ask. Verify `manifest.name` matches `csm plugins inspect <name>` before editing. Never change installed plugins during diagnosis.

Return a structured diagnosis and repair proposal, then stop for explicit user authorization.

## Stage 2 — Authorized repair and offline regression

After authorization, work on branch `maintain/<name>-v<version>` in the plugin source repository when Git-backed. If CLI security or isolation regressed, set the affected capability to `false` and fail closed. If a Core or CEPP v2 contract gap prevents repair, stop and report the exact gap. Add offline `FakeCLI` regression coverage. For delayed streaming output, check that the adapter uses the prefix-aware `auth.RedactingWriter`, which releases bytes that cannot be part of an unfinished match. Run `GOWORK=off go vet ./...` and `GOWORK=off go test -race -count=1 ./...`.

When a repair or target CLI change can affect probe discovery or isolation, require repeatable local positive and negative controls for the declared `SideEffectProbes` in disposable synthetic environments. Use no real user config, credentials, or model quota. Record them as adapter self-test evidence and report Host acceptance separately.

## Stage 3 — Scratch checks, backup, upgrade, rollback

Bump `plugin_version`, compile the entry, and use `cepp.StagePackage` or equivalent to stage a fresh private package. Run `csm plugins install --from "$pkg" --plugins-dir "$scratch/plugins"`, then `csm plugins verify <name> --plugins-dir "$scratch/plugins"`. Use `--config "$scratch/config.json"` with `csm executors check <name> --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"` and `csm executors verify <name> --mode offline --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"`. Require `failed_gates: []`. For a non-simulated adapter, the offline report can still exit 1 with `summary.ok: false` and unverified runtime gates.

Before touching `~/.csm/plugins/<name>`, snapshot a restorable clean package (`plugin.json` and `bin/...`) into private scratch storage. Use the installer for replacements. One live verification can execute multiple real model turns across G2, G4, G5, G6, and G7. `--timeout` sets the overall deadline and `--step-timeout` sets the per-turn budget (`90s` live or `15s` offline by default). Minimize live verification runs according to formal status.

- If formal `verification_status` is stale or otherwise unaccepted, or `cli_version.status != verified` on the upgraded CLI, with explicit authorization run `csm plugins install --from "$pkg" --upgrade`, `csm plugins verify <name>`, and one `csm executors verify <name> --mode live` in the formal store.
- If an accepted formal `VerificationRecord` must remain untouched during candidate proof, first run one live verify in scratch. After confirmation, upgrade and run formal `--mode live` to bind the formal store record.

Save the redacted verification JSON to private storage before rollback. For G3, inspect the full synthetic and real auth checks and the tiered protected-tree counts, including `special_metadata_fingerprinted` for Unix sockets and FIFOs. Persistent `isolation.ErrSnapshotConcurrentMutation` after bounded retries, an unreadable entry, or a limit leaves the real protected-tree check unverified and blocks acceptance. Changed snapshots fail G3. The filesystem evidence alone cannot attribute a change to the adapter or to a concurrent host process.

Never remove an existing plugin after a failed upgrade. Restore using `csm plugins install --from "$backup_pkg" --upgrade`, run `csm plugins verify <name>`, then use `csm executors inspect <name>` and `csm executors check <name>` to assess restored `verification_status`. Failed verification replaces the saved record. Re-verify the restored plugin if formal runs need an accepted record.

## Stage 4 — Re-check instances and report

Run `csm instances check <inst>` on affected instances. Report diagnosis, changes, tests, store and verification status, rollback/rebinding state, and limitations without secret plaintext.
