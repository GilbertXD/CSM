---
name: csm-maintain
description: Diagnose and repair installed CEPP v2 plugins with read-only diagnosis and explicitly authorized upgrades.
---

# Maintain a CSM plugin

See [the diagnosis playbook](references/diagnosis-playbook.md) for symptom-to-evidence mapping and recovery guidance.

Use the installed CSM CLI and CEPP v2. Never edit CSM Core or read credential plaintext/secret environment values into model context.

## Stage 1 — Read-only diagnosis (default)

This stage performs zero writes, live calls, and auth refresh. Run `csm version`, `csm plugins inspect <name>`, `csm plugins verify <name>`, `csm executors inspect <name>` (or `csm instances inspect <inst>`), and `csm executors check <name> --workspace "$tmp"` without `--live-auth`. If a run is affected, also run `csm runs inspect --run-id <id>`. Compare target CLI `--version` and `--help` in a disposable isolated directory against plugin assumptions.

Locate source read-only in this order: user-specified path; `~/.csm/plugin-src/<name>`; path in `~/.csm/plugin-src/<name>.source`; current directory if it matches `<name>`; otherwise stop and ask. Verify `manifest.name` matches `csm plugins inspect <name>` before editing. Never change installed plugins during diagnosis.

Return a structured diagnosis and repair proposal, then stop for explicit user authorization.

## Stage 2 — Authorized repair and offline regression

After authorization, work on branch `maintain/<name>-v<version>` in the plugin source repository when Git-backed. If CLI security/isolation regressed, set the affected capability to `false` and fail closed. If a Core or CEPP v2 contract gap prevents repair, stop and report the exact gap. Add offline `FakeCLI` regression coverage; run `GOWORK=off go vet ./...` and `GOWORK=off go test -race -count=1 ./...`.

## Stage 3 — Scratch checks, backup, upgrade, rollback

Bump `plugin_version`, rebuild `<pkg>/bin/<name>`, and regenerate `plugin.json` via `--write-manifest`. Pass scratch offline checks first: `csm plugins install --from "$pkg" --plugins-dir "$scratch/plugins"`, `csm plugins verify <name> --plugins-dir "$scratch/plugins"`, `csm executors check <name> --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"`, then `csm executors verify <name> --mode offline --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"`. Inspect JSON and require `failed_gates: []`; non-simulated runtime gates remain unverified, `summary.ok: false`, exit 1.

Before touching `~/.csm/plugins/<name>`, snapshot a restorable clean package (`plugin.json` and `bin/...`) into a private scratch backup directory. Never hand-edit the installed directory. Minimize live calls according to formal status:

- If formal `verification_status` is `stale` or `cli_version.status != verified` on the upgraded CLI, with explicit authorization run `csm plugins install --from "$pkg" --upgrade`, `csm plugins verify <name>`, and one `csm executors verify <name> --mode live` in the formal store.
- If a valid formal `VerificationRecord` must remain untouched during candidate proof, first run one live verify in scratch. After confirmation, upgrade and run formal `--mode live` to bind the formal store record.

On formal verification failure, restore using `csm plugins install --from "$backup_pkg" --upgrade`, run `csm plugins verify <name>`, then inspect `csm executors inspect <name>` and `csm executors check <name>` to assess restored `verification_status`. Core intentionally overwrites `.verifications/<name>.json` after failed verify, so old approvals cannot mask failure. Never hand-copy `.verifications/`; re-verify the restored plugin if formal runs need it.

## Stage 4 — Re-check instances and report

Run `csm instances check <inst>` on affected instances. Report diagnosis, changes, tests, store and verification status, rollback/rebinding state, and limitations without secret plaintext.
