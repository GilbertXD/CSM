# Diagnosis playbook

## CLI and verification decision matrix

| `cli_version.status` | `verification_status` | Diagnosis and action |
| --- | --- | --- |
| `verified` | `status=valid && ok=true` | Check plugin and instance readiness. Preserve the accepted record during scratch candidate proof. |
| `verified` | `status=valid && ok=false` | The binding matches and acceptance failed or is incomplete. Inspect gate evidence before proposing an authorized retry. |
| `verified` | stale | Offline diagnose and regression test; one authorized scratch verification then verified promotion. |
| not `verified` | any | Fail closed; identify CLI drift and inspect exact probe reason before proposing repair. |
| any | missing/failed | Treat as unaccepted; offline checks first, then only authorized live acceptance. |

`VerifiedVersions` is a plugin-side compatibility declaration. Host acceptance is stored separately in a `VerificationRecord`; offline verify cannot turn runtime gates into accepted gates for a non-simulated plugin.

`csm run --allow-unverified-env` is a user-only, single-run override recorded in `run.json`. It is mutually exclusive with `--require-live-verified`, leaves `.verifications/<name>.json` untouched, and grants no approval to later default runs. Maintain must never use it to bypass acceptance or claim verification.

## CLI drift checklist

- Capture `csm version`, binary path, `--version`, and relevant `--help` output in a disposable isolated directory.
- Compare command shape, flags, prompt/input behavior, output format, auth prerequisites, isolation controls, resource paths, and error/limit behavior with plugin assumptions.
- For proxy or config failures, start with `csm config validate`. It reports the selected file path and unknown keys. Check the top-level `proxy` object in `~/.csm/config.json` and the validated values in `csm config show`. The keys are `proxy.http_proxy`, `proxy.https_proxy`, `proxy.all_proxy`, and `proxy.no_proxy`. Configured values feed CLI-to-model transport while tool network isolation applies.
- For delayed streaming events, check whether the adapter emits complete lines and uses the prefix-aware `auth.RedactingWriter`. The writer holds only trailing bytes that could start an unfinished credential match.
- Keep credential values out of context. Diagnosis and offline checks make no live calls and perform no auth refresh.
- Reconfirm `manifest.name` matches the inspected plugin before any source edit.

## Verification failure evidence

Inspect `failed_gates`, `unverified_gates`, `host_observed`, and `limitations`. Offline G2 validates fixture confinement, token coverage and startup fixtures before runtime. A CLI with only configuration discovery may identify an actual protected, token-bearing canary via `startup_config_path`. Verify that the setting changes startup in scratch and is ignored under isolation. Report the absence of executable hook coverage. Runtime failures can include `failure_kind`, `exit_code`, `timed_out`, `idle_timed_out`, a bounded redacted `stderr_tail`, and `probe_output_error`. G3 records `snapshot_error` when a snapshot cannot complete.

When CLI discovery or adapter isolation changes, rerun repeatable local controls for the declared probes in fresh disposable synthetic environments with no real config, auth, or model quota. For executable probes, the positive control invokes the CLI without adapter isolation within the disposable environment and requires the expected marker. The negative control exercises the equivalent isolated invocation and requires successful execution with an empty marker directory. Keep those adapter self-test results separate from the Host's G2 evidence. `adapter_reported` lists fixture paths, while `host_observed` documents the exercised isolated turn and root-confined session scan. The scan inspects Unix sockets and FIFOs by path only.

Check `environment_contract.sandbox_owner`, local `native_sandbox` or `host_sandbox` results and host read-only restrictions before live use. An owner change requires a newly verified package. A delegated target must use the same external policy on initial and resumed turns. A conflicting sandbox can prevent the target from launching tools. Preserve the previous installation and report which requirement failed. Do not remove required permissions controls or treat a redirected HOME as enforced write denial.

G3 checks `synthetic_home_full` and adds `real_host_auth_state` and `real_host_protected_tree` in live mode. Synthetic protected paths and real auth state use full regular-file SHA-256 and mode checks. The real protected tree hashes files up to `256 KiB` within a `64 MiB` content budget and checks larger or over-budget files by mode, inode, size, `mtime_ns`, `ctime_ns`, and link count. Required auth content is hashed regardless of the budget. Symlinks record their link targets. `special_metadata_fingerprinted` counts Unix sockets and FIFOs fingerprinted by POSIX metadata. CSM leaves sockets unconnected and FIFOs unopened. Live IPC traffic is outside the snapshot scope.

A protected-tree traversal limit or unreadable entry leaves the check unverified and blocks `summary.ok`. CSM retries `isolation.ErrSnapshotConcurrentMutation` during real protected-tree capture up to twice. Persistent instability also leaves the check unverified. A `snapshot_diff` between completed captures records unexpected changes and fails G3. A filesystem diff alone cannot determine whether they came from an isolation leak or a concurrent host background process. Users may pause processes sharing the protected paths before retrying. CSM leaves them running and preserves the protected scope. Review coverage counts and the observation window along with the other integrity checks.

For a real executor, full live acceptance shares one turn across independent canary, tool, layer and authentication checks. At most one additional turn checks continuation or native ambient authentication. The Host tests fresh session allocation and lock-aware cleanup locally. A turn may contain several upstream requests. When the adapter declares `provider_request_limit`, it must enforce at most five upstream requests on the combined turn and one on the additional turn. A report with `provider_request_limit=0` has no adapter-enforced bound. Check authorization and cost before invoking an unbounded CLI.

## Rollback and rebinding checklist

1. Stage candidates with `cepp.StagePackage` for a `0700` package directory, `bin` directory, and entry binary, and a `0600` manifest. On Windows, use the native `.exe` and the SDK’s private NTFS permissions. Before formal upgrade, preserve the current clean package in private scratch storage.
2. If acceptance fails after upgrade, first save the redacted JSON report in private storage. Restore through `csm plugins install --from "$backup_pkg" --upgrade`. Never remove the existing plugin as part of a failed upgrade.
3. Run `csm plugins verify <name>`, then `csm executors inspect <name>` and `csm executors check <name>`.
4. The latest attempt is separate from prior bound approvals. Inspect the restored binding and reverify only when necessary. Never copy verification files manually.

## Report formats

**Diagnosis:** plugin and source paths; CLI path/version/digest; `cli_version.status`; `verification_status`; `csm executors audit <name>` three-layer verdict (`basic_usable`, `completeness_audit.status`, `unimplemented`, `unknown`, `failed`); affected gates; observed evidence; proposed scope; no secrets.

**Repair:** authorization received; branch; changed files; offline test results; scratch checks; backup location; formal upgrade and live acceptance result; rollback/rebinding result; affected instance checks; remaining limitations; no secrets.
