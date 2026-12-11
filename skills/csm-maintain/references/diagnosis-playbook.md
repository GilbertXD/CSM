# Diagnosis playbook

## CLI and verification decision matrix

| `cli_version.status` | `verification_status` | Diagnosis and action |
| --- | --- | --- |
| `verified` | active/valid | Check plugin and instance readiness; avoid disturbing a valid record during scratch candidate proof. |
| `verified` | stale | Offline diagnose and regression test; authorized formal upgrade then one live verify. |
| not `verified` | any | Fail closed; identify CLI drift and inspect exact probe reason before proposing repair. |
| any | missing/failed | Treat as unaccepted; offline checks first, then only authorized live acceptance. |

`VerifiedVersions` is a plugin-side compatibility declaration. Host acceptance is stored separately in a `VerificationRecord`; offline verify cannot turn runtime gates into accepted gates for a non-simulated plugin.

## CLI drift checklist

- Capture `csm version`, binary path, `--version`, and relevant `--help` output in a disposable isolated directory.
- Compare command shape, flags, prompt/input behavior, output format, auth prerequisites, isolation controls, resource paths, and error/limit behavior with plugin assumptions.
- Keep credential values out of context. Diagnosis and offline checks make no live calls and perform no auth refresh.
- Reconfirm `manifest.name` matches the inspected plugin before any source edit.

## Rollback and rebinding checklist

1. Before formal upgrade, preserve a clean package containing `plugin.json` and `bin/...` in private scratch storage.
2. If acceptance fails after upgrade, restore through `csm plugins install --from "$backup_pkg" --upgrade`.
3. Run `csm plugins verify <name>`, then `csm executors inspect <name>` and `csm executors check <name>`.
4. Failed verify intentionally replaces `.verifications/<name>.json`; never copy that directory by hand. Re-run formal live verification if formal runs need an accepted record.

## Report formats

**Diagnosis:** plugin and source paths; CLI path/version/digest; `cli_version.status`; `verification_status`; affected gates; observed evidence; proposed scope; no secrets.

**Repair:** authorization received; branch; changed files; offline test results; scratch checks; backup location; formal upgrade and live acceptance result; rollback/rebinding result; affected instance checks; remaining limitations; no secrets.
