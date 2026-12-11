# SDK and research guide

## Adapter Fact Sheet

Record the resolved binary path, SHA-256, raw version output, normalized SemVer, and probe environment. For each observation include mechanism and evidence.

| Area | Record |
| --- | --- |
| Binary/version | Path, digest, raw output, SemVer |
| Background processes | Daemon and IPC behavior under redirected homes, and evidence that any foreground flag such as `--no-daemon` keeps the launch isolated |
| Auth modes (5) | Each mode's observed behavior; keep refresh capability separate from authorization |
| Isolation (5) | Mechanism, enforcement evidence, `protected_host_paths`, side-effect probes |
| Capabilities (11) | Value and evidence for each declared capability |
| Resources | Layer 1/2/3 staging; confirm Git worktree untouched |
| Errors/limits | Mapping to CEPP outcomes, including timeout and usage limit |

Use `false` for unsupported or unverified behavior. A help flag alone is not enforcement evidence. Never include credential plaintext or secret environment values.

## Side-effect probe controls

In Stage 1, empirically identify the target CLI's auto-loaded entrypoints and the invocation that discovers them. Use a private disposable `HOME`, `TMPDIR`, and workspace with a minimal environment. Use synthetic config and credentials and exercise a local CLI path that makes zero model requests and consumes no quota. The simulated reference plugin uses `.reference/startup.sh` because its own target implements that hook. Never copy it as a generic probe path for a real CLI.

In Stage 2, encode the following controls as repeatable local tests for every declared `SideEffectProbes` path. Start each control with clean synthetic state and an empty `SideEffectDir`.

1. **Positive control.** Invoke the target without adapter isolation, still inside the disposable environment. Confirm that the actual declared entrypoint runs and writes its expected marker to `SideEffectDir`.
2. **Negative control.** Invoke the same target and exercise the same path through the adapter's isolation mechanism. Require successful execution and an empty `SideEffectDir`.

Record the entrypoint, invocation, and results in the Adapter Fact Sheet. A missing positive marker leaves the fixture contract unproven. These are adapter self-tests. Host acceptance observes the isolated turn and its outputs with the supplied fixtures. The controls establish that the supplied fixture paths correspond to actual auto-loading behavior.

## Auth and API transport

- For `auth_file`, declare `DefaultMode: cepp.AuthFile` and set `DefaultAuthFileHint` to the target's real-home credential path, for example `~/.<cli>/auth.json`. Core expands `~/` against the real home and supplies the absolute `AuthSource`, including when G2–G6 run with a synthetic `VerificationHome`. Stage that source into private session state as needed. G7 uses the same auth selection with the real home.
- For `native_ambient`, verify the target can authenticate under redirected `HOME` and config-home through a native mechanism such as an OS keychain or credential helper. Choose `auth_file` when reuse requires reading and staging a file from the personal config directory.
- If model API connectivity requires a proxy, configure `proxy.http_proxy`, `proxy.https_proxy`, `proxy.all_proxy`, or `proxy.no_proxy` in the top-level `proxy` object in `~/.csm/config.json`. Proxy URLs support `http`, `https`, `socks5`, and `socks5h` and must be credential-free. Use comma-separated hosts, IP addresses, or CIDR prefixes in `no_proxy`. Check the file with `csm config validate`. Core supplies the configured uppercase and lowercase variables through `LaunchEnv` during `csm run`, `csm executors verify <name> --mode live`, and `csm executors check <name> --live-auth`. Tool network isolation still applies.

## SDK package map

- `cepp`: CEPP v2 types and package staging. `cepp.StagePackage` creates or checks private `0700` package directories, copies the executable as a `0700` single-link file, and writes `plugin.json` as `0600`. `cepp.BuildManifest` and `cepp.WriteManifest` are available for custom layouts.
- `isolation`: protected paths, `isolation.SnapshotPathsTiered`, `isolation.ErrSnapshotConcurrentMutation`, and `isolation.ValidateSafeProxyEnvValue`. `isolation.ExtractSecretValuesWithOptions` accepts exact dotted `ExcludeJSONPaths` for confirmed non-secret JSON strings. With default options, every JSON string value is eligible for redaction.
- `auth`: local prerequisites and redacted output. `auth.RedactingWriter` emits safe bytes immediately and buffers only a suffix that could start an unfinished secret match. Register escaped or encoded variants that the target can echo.
- `resources`: verified snapshot loading and session staging with `resources.LoadSnapshot` and `resources.StageToSession`. Use `resources.WriteStable` for files staged on each turn, and test `SessionContinue` against the original `SessionDataDir`.
- `plugin`: serving, CLI process management, binary version probing, handlers, fixture providers (`Serve`, `RunCLI`, `ProbeBinaryVersion`).
- `plugintest`: local harness, fake CLI, and basic checks. `plugintest.CheckBasics` exercises `ProbeVersion`, `CheckReadiness` with `CLIVersion`, `PrepareRun`, `VerifyFixtures`, and same-directory continuation when supported and a session ID is returned.

Use SDK helpers where they fit the target. Inspect installed module docs with `go doc github.com/GilbertXD/CSM/sdk/go/<package>` and locate the module or examples with `go list -m -f '{{.Dir}}' github.com/GilbertXD/CSM/sdk/go`. The reference plugin in `sdk/go/examples/refplugin` exposes `--stage-package <dir>`.

## Verification evidence

Run scratch offline checks with `--config "$scratch/config.json"`. Inspect `failed_gates` and G2 diagnostics for missing probes, fixture errors, and build failures before requesting live acceptance. One live `verify` invocation can make multiple real model turns across G2, G4, G5, G6, and G7. Its `--timeout` covers the verification context, while `--step-timeout` budgets each turn (`90s` live or `15s` offline by default). The idle timeout remains a separate policy setting.

G2 lists relative `canary_paths` and `side_effect_probe_paths` under `adapter_reported` without contents. Under `host_observed`, `session_scan` records the root-confined streaming scan's file, byte, symlink, and special-entry counts. It checks symlink target text without following links and inspects Unix sockets and FIFOs by path only. IPC contents are outside its scope. Incomplete scans fail G2.

For G3, synthetic protected paths receive full SHA-256 content and mode checks for regular files. Live verification adds full hashing for real auth state and walks the real protected tree, hashing eligible files and recording POSIX metadata for the rest. `special_metadata_fingerprinted` counts Unix sockets and FIFOs. CSM never connects to or reads those entries, and live IPC traffic is outside the snapshot scope. CSM retries a concurrent protected-tree capture up to twice. Persistent instability, a traversal limit, or an unreadable entry leaves `real_host_protected_tree` unverified with `summary.ok: false`. Completed snapshots that differ outside authorized auth refresh fail G3. Such diffs can reflect isolation leaks or concurrent host activity. Users may pause background apps sharing the protected paths and retry. CSM never terminates them or narrows `protected_host_paths` to make verification pass.

For live verification failure, preserve redacted diagnostics in private storage before removing a newly installed onboarding candidate. Use the target store's pre-Stage 3 `csm plugins list` to establish that the candidate was absent and the post-cleanup listing to verify the result. Preserve pre-existing plugins and any candidate the user explicitly asked to keep.

`csm run --allow-unverified-env` authorizes a single user-selected run and is recorded in `run.json`. It is mutually exclusive with `--require-live-verified`. It leaves `.verifications/<name>.json` untouched and grants no approval to later default runs. Expand must never use the override to bypass acceptance or claim verification.
