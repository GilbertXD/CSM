---
name: csm-expand
description: Add a CSM Executor adapter for an installed coding-agent CLI, verify the shared contracts, and validate a named Instance with an isolated real smoke test.
---

# Expand CSM with an Executor

Work directly in the CSM checkout.

## Prerequisites and frozen contracts

- Find the repository root with `git rev-parse --show-toplevel` and confirm that its `go.mod` declares `module github.com/GilbertXD/CSM`. Use the Go toolchain declared there and a populated offline module cache.
- Create a dedicated Git feature branch with `git switch -c`. Keep commits on that branch and never commit directly to `main`, auto-merge, or push to `main`.
- Limit production source edits to the new `internal/executor/<name>/` package and one registration in `internal/executor/builtins/builtins.go`. Choose a name usable as a Go package name and build tag prefix.
- Never modify, weaken, or bypass either suite in `internal/executor/contracttest/` or the shared contracts in `internal/executor/{types.go,policy.go,proc.go,registry/}`, and never edit production code in `internal/{workflow,storage,orchestration,roleadapter,instance,cli}/` to accommodate a specific executor. If a public contract gap blocks integration, stop and report the relevant symbol, observed behavior, and failing requirement.
- **Fixed-registry test exception**: If an existing repository test outside `internal/executor/contracttest/` fails solely because it hardcodes a fixed compiled-in executor name list or count (not a behavioral or contract regression), you may update that test to verify extensible registry consistency (comparing against `builtins.NewRegistry()` while retaining checks on required built-in executors and without weakening assertions). Record the exact failing test evidence and change rationale in the final report.
- Use an already installed target CLI. Keep personal config, credentials, and sessions untouched. Use authorized credentials through an environment variable name or local source reference, and keep credential values out of commands, configs, and reports.

## 1. Discover the CLI and record its capabilities

Use `command -v`, `--version`, `--help`, subcommand help, and installed documentation to identify the exact binary, version, and invocation. Probe behavior in a disposable workspace with isolated config and session paths. Verify how the CLI receives prompts, emits structured results and streamed events, reports usage, continues sessions, handles interrupted turns and usage limits, resolves auth, and enforces file and network restrictions. Record safe commands and observed results. Reserve calls that use live credentials or model quota for authorized, bounded probes.

Record the resolved binary path, SHA-256, raw version output, and normalized SemVer. Distinguish binaries discovered through different paths and installation sources. Use SemVer precedence for prerelease and minimum comparisons, and require smoke evidence for each exact version in `VerifiedVersions`, including its prerelease and build metadata.

Record a matrix with the observed mechanism, evidence, and a boolean for every field below. Use `false` for unsupported or unverified behavior. Check isolation by observing enforcement in a controlled probe. A flag or help entry alone establishes only that the option exists.

| Field | Evidence for `true` |
| --- | --- |
| `NativeSandbox` | Native enforcement of the required filesystem boundary |
| `NetworkIsolation` | Enforcement of the declared network boundary on agent tools |
| `OutputSchema` | CLI support for passing a structured output schema and validating the resulting output |
| `SessionResume` | Successful continuation of the selected session with persisted state |
| `InterruptedTurnRecovery` | Recovery of the specific interrupted turn using its saved reference |
| `StreamingEvents` | Machine-readable events observed while the process is still running |
| `PausedLimit` | An unambiguous usage-limit pause the adapter can report to CSM |
| `ManagedSkills` | Loading the verified CSM skills snapshot from isolated runtime storage |
| `ManagedMCP` | Execution with the requested CSM-managed MCP configuration in isolation |

## 2. Implement the adapter

Read the [executor contract reference](references/executor-contract.md) before writing the adapter. Use existing registrations and controlled subprocess fixtures in the checkout to understand the interface.

Implement the interface and registration hooks in `internal/executor/<name>/`. Reuse `executor.RunProcess` with a non-nil, allowlisted `BaseEnv` and filter environment overrides before launch. Isolate config, sessions, and artifacts in separate directories. Use `0700` private directories and regular `0600` files, including private copies of any authorized credential file. Use copies in place of credential symlinks.

Use strict `registry.DecodeConfig` and `executor.NewRedactor`. Keep agent claims in `Reported` and execution facts in `Observed`. Validate policy and session actions before launch. Return a typed failure if `SessionActionContinue` fails. Keep `LiveAuthVerified` false in local inspection and readiness.

Implement `VersionSupport` and `ProbeVersion`. Use the shared controlled version probe and compatibility evaluator. Include a structured `cli_version` readiness check that passes for `verified` and fails for `unknown`, `incompatible`, and `probe_failed`.

## 3. Verify and register

Use a self-executing test binary as the CLI stub. Exercise `contracttest.Run` and add adapter tests for isolation, file permissions, credential redaction, and failure to continue without a fresh-session fallback. Keep the default tests deterministic and offline.

Add `smoke_real_test.go` with `//go:build <name>smoke` and cases named with the `TestReal` prefix. Exercise the adapter directly in a temporary Git workspace before registering it. With authorization for credentials and model usage, verify actual workspace edits and compare the before and after file inventory, modes, and content digests of personal config, auth, and sessions. Keep those snapshots private. Set `executor_name` to the registry name before running the commands from the CSM root.

```sh
adapter_package="./internal/executor/$executor_name"
smoke_tag="${executor_name}smoke"
go test -tags "$smoke_tag" -c -o /dev/null "$adapter_package"
go test -v -count=1 -tags "$smoke_tag" -run '^TestReal' "$adapter_package"
```

Add the tested version to `VerifiedVersions` after the isolated smoke passes for that binary path and digest. Finish the mandatory `contracttest.RunRegistration` coverage using the extended version fixtures and register the adapter in `internal/executor/builtins/builtins.go`. The suite checks valid version support, deterministic and secret-free probes, cancellation, and fail-closed readiness. Supply offline `--version` behavior for a verified version and fixtures for unknown and failed probes. Cover incompatible versions when the adapter declares an exclusion or minimum. If the required smoke evidence is unavailable, report the blocker to registration.

```sh
go test -race -count=1 ./...
go vet ./...
```

Search all Go sources, including new files, for calls to `Skip`, `Skipf`, or `SkipNow` on test handles. Require zero calls. The race suite includes `TestEinoImportBoundary`. Check imports in the tagged source too. Eino imports are confined to `internal/orchestration`, and the executor packages must also avoid `internal/workflow`.

Review the diff against the allowed scope and commit the verified adapter and registration on the feature branch before building the experimental binary.

## 4. Validate an isolated binary and Instance

Build an experimental CSM binary and invoke it by absolute path. Keep the installed `csm` on `PATH` intact during acceptance. Set `instance_name` to the intended Instance name.

```sh
scratch="$(mktemp -d)"
csm_experimental="$scratch/csm"
go build -buildvcs=true -o "$csm_experimental" ./cmd/csm
git init -q "$scratch/repo"
printf '{}\n' > "$scratch/config.json"

"$csm_experimental" executors list --config "$scratch/config.json"
"$csm_experimental" executors inspect "$executor_name" --config "$scratch/config.json"
"$csm_experimental" executors check "$executor_name" --config "$scratch/config.json" \
  --workspace "$scratch/repo" --preflight=false
```

Compare discovery output with the capability matrix and require `cli_version.status: verified` for the tested executable. Use the experimental binary's command help to supply the adapter settings needed for readiness. Read individual check results for missing binary or auth prerequisites.

Create the test Instance first in the isolated store below. Supply any required `--executor-config`, adapter flags, and auth selectors in the create command. Verify its selection, effective config, and readiness.

```sh
"$csm_experimental" instances create --name "$instance_name" --executor "$executor_name" \
  --instances-dir "$scratch/instances"
"$csm_experimental" instances inspect "$instance_name" --instances-dir "$scratch/instances"
"$csm_experimental" instances check "$instance_name" --instances-dir "$scratch/instances" \
  --config "$scratch/config.json" --workspace "$scratch/repo" --preflight=false
```

Run a bounded end-to-end workflow with authorized credentials and model usage. Check the CLI version and digest saved by `runs inspect` against the smoke evidence.

```sh
"$csm_experimental" run --builder-instance "$instance_name" --instances-dir "$scratch/instances" \
  --config "$scratch/config.json" --state-dir "$scratch/runs" --workspace "$scratch/repo" \
  --timeout=2m --max-rework=0 --max-replans=0 \
  --task 'Create csm-smoke.txt with the single line csm smoke. Leave all other files unchanged.'
```

Inspect the file and Git status independently of the agent summary. Confirm the real Builder result and its observed exit, workspace, session, and artifact facts as applicable. A workflow can include simulated roles alongside a real Builder. Check the Builder's own result and the actual file contents.

After acceptance, create the requested Instance in its destination store with the verified settings and usable local references. Repeat `instances inspect` and `instances check` against that store. If an isolation or auth prerequisite is missing, report the concrete blocker and preserve mandatory security policy.

## 5. Report the outcome

Report the branch and commit, changed files, all nine capability values with evidence and limitations, offline verification results, and real smoke observations or blockers. Include the tested version, resolved target binary path and SHA-256, the experimental binary path, and the created Instance name, store, executor, and readiness result. Identify any work that remains unverified and keep credentials out of the report.
