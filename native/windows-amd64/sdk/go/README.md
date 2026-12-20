# Go Executor Plugin SDK

The SDK implements CEPP v2 in a standalone Go module. It requires Go 1.27.2. Windows implementations use the pinned golang.org/x/sys module. Cache that dependency with `go mod download` before working offline.

| Package | High-level helpers | Composable primitives |
| --- | --- | --- |
| `cepp` | Stage a private package with `cepp.StagePackage`, build and write a manifest | Wire types, strict JSON objects, bounded NDJSON framing, SemVer |
| `isolation` | Build a minimal environment, create a private step temp directory | Path overlap checks, no-follow file reads, private writes, `isolation.SnapshotPathsTiered` and diffs |
| `auth` | Inspect local prerequisites, create a launch redactor, stage initial auth | Bounded file reads, dotenv filtering, literal text and JSON redaction, streaming writes |
| `resources` | Verify a snapshot and stage private session copies | Per-file and per-tree digest verification, MCP decoding, atomic writes |
| `plugin` | Serve a handler over stdio, run a target CLI, probe its version | Strict config decoding, cancellation listening, event emission, inherited lock access |
| `plugintest` | Run developer self-checks via `CheckBasics` | Pipe and subprocess harnesses, deterministic fake CLIs |

Plugins implement [CEPP v2](../../docs/cepp-v2.md). The SDK helpers are optional. A custom dispatch loop can use the wire codec, own its own event and cancellation handling, or run the target itself. An adapter with native credential refresh can use the local auth and redaction primitives while controlling its own staging and refresh policy.

## Reference plugin

The [reference plugin](examples/refplugin) is a simulated offline target that demonstrates all five auth modes, verified resource staging, streaming output, and the three CEPP session actions. `--stage-package` uses `cepp.StagePackage` to create or check `0700` package directories, install the entry as a `0700` single-link regular file, and write the `0600` manifest. Stage into a fresh package under an existing parent. `--write-manifest` is available when the executable is already in the package's `bin/` directory.

```sh
cd sdk/go
scratch="$(mktemp -d)"
GOWORK=off go build -o "$scratch/refplugin" ./examples/refplugin
"$scratch/refplugin" --stage-package "$scratch/package"
csm plugins install --from "$scratch/package" --plugins-dir "$scratch/plugins"
csm plugins verify refplugin --plugins-dir "$scratch/plugins"
```

The reference login command creates local sample state. For CLI-only offline verification, build with `-ldflags='-X main.authProfile=none'` to declare only credential-free execution. The full profile illustrates `auth_file` with an explicit source and simulates an OS credential helper with a HOME-independent `native_ambient` fixture. Its executable `SideEffectProbes` fixture writes a marker to `SideEffectDir` if executed.

## Auth selection and proxy transport

Choose `auth_file` when reusing CLI auth requires staging a host credential file into the isolated config home. A file-based adapter can declare:

```go
cepp.AuthContract{
    SupportedModes:      []cepp.AuthMode{cepp.AuthFile},
    DefaultMode:         cepp.AuthFile,
    DefaultAuthFileHint: "~/.<cli>/auth.json",
}
```

Core expands `~/` against the real home and passes the absolute `AuthSource`. Use it even when the adapter is running in a synthetic `VerificationHome`. Use `native_ambient` only when the target can reuse auth through an OS keychain, credential helper, or another mechanism that survives `HOME` and config-home redirection without reading the redirected personal config directory. The selected auth mode applies to both synthetic-home and real-home verification turns.

CSM can pass validated, credential-free proxy settings through `LaunchEnv` on a run or live executor verification. An explicit top-level `proxy` object in the selected config overrides the launch environment. Those settings are `proxy.http_proxy`, `proxy.https_proxy`, `proxy.all_proxy`, and `proxy.no_proxy`. `isolation.IsProxyEnvName` and `isolation.ValidateSafeProxyEnvValue` identify credential-free proxy entries. CSM tool network restrictions still apply.

## Redacting logs and events

Register every credential the target can echo, including values read from staged auth or granted in `launch_env`. `auth.NewLaunchRedactor` treats launch values as secrets unless the key is a standard proxy name and its value passes `isolation.ValidateSafeProxyEnvValue`. `isolation.ExtractSecretValues` collects all nonempty JSON string values by default. When a known credential format contains confirmed non-secret fields, use `isolation.ExtractSecretValuesWithOptions` or `auth.NewLaunchRedactorWithOptions` with exact root-relative dotted `ExcludeJSONPaths`, such as `auth_mode` or `entries.0.label`. Exclusions apply only to the selected string values.

`auth.RedactingWriter` matches literal substrings across writes and chooses the longest match at each position. It retains only the longest trailing suffix that is a proper prefix of a registered secret. A complete JSONL line with no unfinished credential match is emitted immediately, even with long credentials registered. Register any base64, URL-encoded, or escaped variants that the target can emit. Call `Close` (often via `defer`) or `Flush` on success and error exits. Flush ends the current input segment, so use it only at boundaries where a secret cannot span two segments.

`plugin.RunCLI` redacts stdout and stderr before sending bytes to private log files, callbacks, or returned tails. `EventEmitter` redacts message fields and serializes events with the final result. Use `auth.Redactor.AgentOutput` for handler-generated text and structured output. A process killed with `SIGKILL` cannot flush its tail.

## Process lifetime and the execution lock

Use `plugin.RunCLI` to launch the target CLI. Keep the inherited execution lock open for the lifetime of the process tree. `plugin.InheritedLockFD()` returns a caller-owned duplicate. Closing that duplicate leaves the original open.

On Unix, `CSM_EXEC_LOCK_FD` normally identifies FD 3. By default the CLI remains in the plugin's process group. During cancellation the runner signals the CLI leader and the Host supervises the group. With `SeparateProcessGroup`, the runner sends the group `SIGINT` and escalates to `SIGKILL` after the grace period. A surviving descendant that still holds the lock blocks recovery.

On Windows, `CSM_EXEC_LOCK_FD` contains a decimal Windows handle value. Each launch passes a fresh inherited handle to the selected child. The Host checks for live write handles using Windows sharing rules. It starts the child suspended, assigns it to a kill-on-close Job Object, and then resumes it. Launch fails if job assignment fails. The SDK always uses a nested job for the target CLI, including when `SeparateProcessGroup` is false. Cancellation terminates that job and its descendants without requiring a console.

Process supervision only manages lifetime. Filesystem and network restrictions require separate OS enforcement.

For offline tests, `plugintest.FakeCLI.Build` writes a POSIX shell script on Unix. On Windows it uses the local Go compiler with module downloads disabled to build a standalone `fake-cli.exe`.

## Module versions and developer checks

Versioned releases use module tags of the form `sdk/go/v0.x.y`. For a local checkout, add a `replace` in the consumer's `go.mod` and use `GOWORK=off` to verify module isolation.

```go
require github.com/GilbertXD/CSM/sdk/go v0.0.0

replace github.com/GilbertXD/CSM/sdk/go => /absolute/path/to/CSM/sdk/go
```

The external consumer test uses this local replace workflow. Release publication uses the module tag.

`plugintest` is a developer-side convenience. CSM Core owns admission, compatibility decisions, acceptance, and verification records.

Return `CLIVersion` evidence from `CheckReadiness` by probing the available target binary. Cover every protected path with token-bearing canaries. For an executable startup hook, supply actual `SideEffectProbes`. For a CLI that only loads configuration, omit executable probes and set `StartupConfigPath` to the exact synthetic-home-relative path of a protected canary. Confirm its setting affects normal startup in a disposable HOME and does not affect an isolated launch. The report identifies this narrower coverage. Omitting both routes still fails for real plugins.

Require repeatable local positive and negative controls for each declared side-effect probe. Use fresh, disposable synthetic environments with no real user configuration, credentials, model requests, or quota. Observe the marker under an unisolated invocation within the synthetic environment, then verify that the equivalent isolated invocation leaves the marker absent. These results are adapter self-test evidence. `plugintest.CheckBasics` probes readiness, version, run preparation, and fixtures. It exercises `SessionContinue` in the original `SessionDataDir` when the adapter supports resume and returns a session ID. Use `resources.WriteStable` for files that are staged on repeated turns.

## Host acceptance

Use scratch offline verification to catch invalid fixtures and conflicts between instance and run resources before any model turn. One `csm executors verify <name> --mode live` invocation combines checks in a shared turn with at most one additional turn for continuation or ambient authentication. A turn may include several provider requests. `--timeout` controls the overall deadline, `--step-timeout` controls each turn (`90s` live or `15s` offline by default), and `Policy.IdleTimeout` is independent.

G2 reports the adapter's relative `canary_paths` and `side_effect_probe_paths` separately from Host observations about the isolated turn. The Host checks side effects and streams session files within the session root, including large files, within byte, entry, and time budgets. It checks symlink targets without following them and inspects Unix sockets and FIFOs by path only. Local controls establish that the declared probes exercise the real CLI's auto-loading behavior.

G3 fully snapshots the declared synthetic protected paths with SHA-256 content hashes and mode checks for regular files. Live verification also fully hashes declared and selected real auth state and uses `isolation.SnapshotPathsTiered` for the real protected tree. Regular files up to `256 KiB` are eligible for content hashing within the `64 MiB` budget. Other regular files receive POSIX metadata fingerprints, and symlinks record link targets. Required auth state is hashed regardless of the budget. Core reports coverage counts and the observation window. A protected-tree traversal limit or unreadable entry leaves the check `unverified` and prevents an OK summary.

`isolation.SnapshotPathsTiered` fingerprints Unix sockets and FIFOs using POSIX `Lstat` metadata and counts them in `SpecialMetadataEntries`. The snapshot never connects to sockets, opens FIFOs, or reads live IPC traffic. Sockets and FIFOs are rejected within `AlwaysHashPaths` and by non-tiered `isolation.SnapshotPaths`. A detected change during capture invalidates the snapshot and returns an error matching `isolation.ErrSnapshotConcurrentMutation` via `errors.Is`.

G3 reports `special_metadata_fingerprinted` for the real protected tree. The Host retries concurrent mutations during protected-tree capture up to twice. If the tree stays unstable, the check remains `unverified`. Changes between completed captures fail G3. A filesystem diff alone cannot determine whether the adapter or a concurrent host process caused them.

### Selecting the sandbox owner

Declare `EnvironmentContract.SandboxOwner` using `cepp.SandboxNative`, `cepp.SandboxHost` or `cepp.SandboxConfiguration`. Test native startup inside the host's protected environment in readiness. For host delegation, check `ExecuteRunParams.HostSandbox` before accepting any execution, including continuation. Use the target's documented delegation protocol on every turn. Report the fixed `workspace-write` or `read-only` boundary with native and network isolation flags false. Do not silently substitute a less restrictive mode.

CSM currently provides host enforcement on macOS only. The Host applies the resolved execution policy. New real plugin tasks normally allow networking. When tool networking is disabled, the delegated sandbox denies direct connections except for configured loopback proxy ports. Tools can reach those ports too. See the [runtime guide](https://github.com/GilbertXD/CSM/blob/main/docs/runtime.md#执行环境和协作契约). Test with temporary state and local listeners.

### Credential and request lifetime

Set `EnvironmentContract.SessionAuthFiles` to the exact session-relative paths of temporary credential copies. The Host clears these files at entry and exit, and can reclaim abandoned copies under a run lock. Omit persistent history, login sources and user-owned paths. Stage credentials again on continuation.

On macOS the Host protects the real `~/.codex` against writes by CEPP plugins and descendants, including control calls. G3 skips whole-tree comparison for that protected directory while retaining synthetic state, selected credentials and other declared paths. A legacy native plugin can fail the local composition probe with exit 71. Keep the existing installation intact and verify a separate candidate with compatible ownership.

For a real executor, full live acceptance shares one turn across independent canary, tool, layer and authentication checks. At most one additional turn checks continuation or native ambient authentication. The Host tests fresh session allocation and lock-aware cleanup locally. A turn may contain several upstream requests. When the adapter declares `provider_request_limit`, it must enforce at most five upstream requests on the combined turn and one on the additional turn. A report with `provider_request_limit=0` has no adapter-enforced bound. Check authorization and cost before invoking an unbounded CLI.

Declare `Capabilities.ProviderRequestLimit` only if the adapter enforces `Policy.MaxProviderRequests` before dispatch, including retries. Return `FailureRequestBudget` for a local cap, `FailureAuthRejected` for a confirmed credential rejection, and `FailureModelUnavailable` for a provider model denial. Use `OutcomePausedLimit` and `FailurePausedLimit` for provider quota exhaustion. Keep secret values out of failures.

## Describing model and effort choices

Implement the optional `plugin.PolicyDescriber` alongside the existing handler. The [reference handler](examples/refplugin/handler.go) uses the same validated `cepp.DescribePolicyResult` in the descriptor and local checks. Apply `Model.Accepts` and `EffortFor(model).Accepts` to requested overrides. Empty strings mean no override. Never translate open rules into claims of account eligibility. The SDK answers with method-not-found when the interface is absent. See the [wire contract](../../docs/cepp-v2.md#optional-local-policy-description).
