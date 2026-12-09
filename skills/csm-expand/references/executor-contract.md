# CSM Executor contract

In the checkout, read `internal/executor/{types.go,policy.go,proc.go,registry/registry.go,registry/version.go}` and the two suites under `internal/executor/contracttest/`. Implement against those interfaces and their tests. The Executor and its fixtures must be independent of workflow and Eino.

## Executor and execution results

| Method | Adapter responsibility |
| --- | --- |
| `Name() string` | Return the registered name. |
| `Capabilities() executor.Capabilities` | Return the same nine booleans as the registration. Each true capability needs empirical evidence and an implemented path. |
| `Preflight(context.Context, executor.PreflightRequest) error` | Validate policy, workspace, and local prerequisites. Use a bounded, explicitly controllable upstream check if one is implemented. Report missing executable as `FailureBinaryNotFound`. |
| `Execute(context.Context, executor.ExecuteRequest) (executor.ExecuteResult, error)` | Apply policy and session checks before launch, run in the requested workspace, and translate process and protocol outcomes. |

`Capabilities` covers `NativeSandbox`, `NetworkIsolation`, `OutputSchema`, `SessionResume`, `InterruptedTurnRecovery`, `StreamingEvents`, `PausedLimit`, `ManagedSkills`, and `ManagedMCP`. Reject unsupported requirements with `FailurePolicyUnsupported` before creating subprocess artifacts or launching a child. Reuse `executor.ValidatePolicy`, `executor.ValidateSecurityDefaults`, and `executor.ValidateSessionRequest` for the shared checks.

A completed result has `OK=true`, `OutcomeCompleted`, `FailureNone`, and a nil error. On failure, return `OK=false` with an outcome, failure kind, and diagnostic consistent with the returned `*executor.ExecutionError`. Timeout and cancellation errors unwrap to the corresponding context errors. An exit code of zero still requires validation of the agent's result. Reject malformed or incomplete results with a protocol failure.

`Reported` contains agent claims such as its summary, changed files, and commands. Sanitize those fields before returning them. `Observed` contains framework measurements and verified protocol facts, including timing, exit code, artifacts, enforced security settings, session references, and usage when known. Keep unknown usage unknown. Continue only with the supplied session ID. For failed continuation, return the failure from that attempt without launching a new session. Recovery requires the matching session ID and recovery key.

## Subprocess and isolation

- Pass the binary and arguments to `executor.RunProcess` in `executor.ProcessRequest`. It sends `Prompt` through stdin and owns bounded stream processing, cancellation, timeouts, process-group cleanup, and private logs.
- Set `BaseEnv` explicitly to an allowlist. A nil value inherits the parent environment. `Policy.Env` is overlaid by `RunProcess`, so filter or consume those overrides before passing the request. Apply native sandbox and network controls through mechanisms the CLI actually enforces.
- `ClassifyLine` receives raw stdout and returns an event and a progress boolean. Mark only meaningful progress so incidental logs leave the idle deadline intact. `ClassifyStderrLine` may run concurrently with stdout classification and its events never count as progress. Keep both callbacks prompt.
- Keep `InstanceConfigDir`, `SessionDataDir`, and `StepArtifactDir` distinct from each other, from the workspace, and from personal directories. Use `0700` directories and regular `0600` files. Copy required credentials into private regular files without symlinks; when a credential source file (such as a `.env` file) may hold multiple providers or unrelated keys, filter the copy to only the active provider's allowlisted keys and reject unrelated vendor secrets. Scope skills and MCP to the requested managed resources and verify skill digests before exposing files. When managed MCP runs without OS sandbox or network isolation, keep it disabled by default, require explicit opt-in, reject reserved/system/provider environment variable names in `env_vars`, and report its security limitations in `SecurityBoundary.Notes`.
- Use `executor.NewRedactor` for agent reports, events, and error diagnostics. It discovers sensitive values by environment variable name, so supply known credentials from other sources under sensitive keys for redaction. Raw subprocess logs can contain secrets. Keep them private and out of shared evidence.

## Registration hooks

Declare the name, roles, summary, capabilities, security defaults, config schema, `VersionSupport`, and any flags. Flag defaults use `string`, `bool`, or `time.Duration` and have unique valid names.

| Hook | Behavior |
| --- | --- |
| `DefaultConfig` and `ValidateConfig` | Supply and validate non-sensitive JSON objects. Use `registry.DecodeConfig` to reject malformed JSON, invalid object shapes, unknown members, and duplicate members. Return errors that omit untrusted values. |
| `ApplyFlagOverrides` | Apply typed overrides keyed by the declared names without the `--` prefix. Keep the base bytes intact and preserve the config when the map is empty. Validate the result. |
| `InspectLocal` | Report the binary source, effective config, and local auth prerequisites with zero external process launches. Keep credentials out of the report. |
| `ProbeVersion` | Resolve the same executable the adapter would launch, report its version and SHA-256, honor cancellation, and classify the result with `registry.EvaluateCompatibility`. |
| `Check` | Honor `CheckRequest.Preflight` and return a named readiness report with individual checks. A non-nil `ConfigError` produces a failed `config` check. Probe the available binary's version and record it with `ReadinessReport.AddCLIVersion`. Only `verified` passes. Keep `LiveAuthVerified` false. |
| `Build` | Validate the raw config and `BuildOptions.Auth` before returning an executor that agrees with registration metadata. Store credential references only. |
| `PrepareRun` and `RunWorker` | Optional hooks for pinning local runtime references on a new run or dispatching a built-in worker. Resume builds from the pinned settings. |

### Version support

- Use `registry.ProbeBinaryVersion` with the adapter's fixed version arguments and a strict extractor for the CLI's version output. The shared probe hashes the resolved executable and uses private temporary directories, a minimal environment, bounded output, and a process-group deadline. Keep the report deterministic and secret-free.
- A real adapter needs at least one valid entry in `VerifiedVersions`. Run a direct, isolated real smoke test against the exact resolved binary before declaring the first entry and registering the adapter. Record the path, SHA-256, version, and observed results. Keep evidence for separately resolved binaries and prerelease or build variants distinct.
- Use `registry.ParseSemVer` and `registry.CompareSemVer` for SemVer 2.0.0 precedence. Numeric prerelease components compare numerically, and a prerelease precedes the corresponding release. Explicit verified and incompatible entries match the full parsed version, including build metadata. Declare `MinVersion` and `IncompatibleVersions` only when supported by evidence.
- `EvaluateCompatibility` returns `probe_failed` for missing or invalid reports and failed commands, `incompatible` for a blocked version, `verified` for an evidence-backed match, and `unknown` for the remaining valid versions. Both readiness commands require `verified`. CSM authorizes an `unknown` version only through a new run's explicit opt-in, which is pinned to that run.

## Frozen test suites

- `contracttest.Run` takes `SuiteConfig.New` and `Configure`. Use a controlled subprocess with the same capability profile across scenarios. Program the fixture for success, malformed output, execution failure, noisy idle output, a spawned grandchild, credential echo, and the applicable session and usage-limit scenarios. Supply both grandchild hooks and the directory-use check. Use `CredentialEnv` for synthetic secret tests. For continuation and recovery, return the SHA-256 digest of the persisted initial prompt in the summary so the suite can verify state reuse.
- `contracttest.RunRegistration` takes `RegistrationSuiteConfig.Registration` and optional config, flag, auth, and version fixtures. Supply representative accepted and rejected inputs. Set `ForbiddenSubstrings` to synthetic values that rejection errors must omit. Provide a complete `OfflineCheckRequest` with a verified version and use `VersionFixtures` for `unknown`, `probe_failed`, and applicable `incompatible` cases. The suite validates version metadata, repeated and canceled probes, structured `cli_version` diagnostics, and fail-closed readiness. It also derives policy expectations from the declared capabilities and security defaults. Run it serially because it sets synthetic credentials in the test environment.
- Keep both suites in default test runs. Use the tagged real smoke test to demonstrate CLI behavior, file mutation, and personal-directory isolation with controlled live execution.
