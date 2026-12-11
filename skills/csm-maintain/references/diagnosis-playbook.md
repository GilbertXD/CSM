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
- For proxy or config failures, start with `csm config validate`. It reports the selected file path and unknown keys. Check the top-level `proxy` object in `~/.csm/config.json` and the validated values in `csm config show`. The keys are `proxy.http_proxy`, `proxy.https_proxy`, `proxy.all_proxy`, and `proxy.no_proxy`. Configured values feed CLI-to-model transport while tool network isolation applies.
- For delayed streaming events, check whether the adapter emits complete lines and uses the prefix-aware `auth.RedactingWriter`. The writer holds only trailing bytes that could start an unfinished credential match.
- Keep credential values out of context. Diagnosis and offline checks make no live calls and perform no auth refresh.
- Reconfirm `manifest.name` matches the inspected plugin before any source edit.

## Verification failure evidence

Inspect `failed_gates`, `unverified_gates`, `host_observed`, and `limitations`. Offline G2 validates fixture confinement, token coverage, and non-simulated side-effect probes before runtime. Runtime failures can include `failure_kind`, `exit_code`, `timed_out`, `idle_timed_out`, a bounded redacted `stderr_tail`, and `probe_output_error`. G3 records `snapshot_error` when a snapshot cannot complete.

G3 checks `synthetic_home_full` and adds `real_host_auth_state` and `real_host_protected_tree` in live mode. Synthetic protected paths and real auth state use full regular-file SHA-256 and mode checks. The real protected tree hashes files up to `256 KiB` within a `64 MiB` content budget and checks larger or over-budget files by mode, inode, size, `mtime_ns`, `ctime_ns`, and link count. Required auth content is hashed regardless of the budget. Symlinks record their link targets. A protected-tree traversal limit or unreadable entry leaves the check unverified and blocks `summary.ok`. Review the content-hashed and metadata-only counts and the before-and-after snapshot window in the report. If a separate integrity check fails, G3 fails.

One authorized `csm executors verify <name> --mode live` run can execute multiple real model turns at G2, G4, G5, G6, and G7. Set `--timeout` for the entire verification or `--step-timeout` for each turn (`90s` live and `15s` offline by default). Check the adapter idle timeout separately when output stops.

## Rollback and rebinding checklist

1. Stage candidates with `cepp.StagePackage` for a `0700` package directory, `bin` directory, and entry binary, and a `0600` manifest. Before formal upgrade, preserve the current clean package in private scratch storage.
2. If acceptance fails after upgrade, restore through `csm plugins install --from "$backup_pkg" --upgrade`.
3. Run `csm plugins verify <name>`, then `csm executors inspect <name>` and `csm executors check <name>`.
4. Failed verify intentionally replaces `.verifications/<name>.json`; never copy that directory by hand. Re-run formal live verification if formal runs need an accepted record.

## Report formats

**Diagnosis:** plugin and source paths; CLI path/version/digest; `cli_version.status`; `verification_status`; affected gates; observed evidence; proposed scope; no secrets.

**Repair:** authorization received; branch; changed files; offline test results; scratch checks; backup location; formal upgrade and live acceptance result; rollback/rebinding result; affected instance checks; remaining limitations; no secrets.
