# Executor compatibility checklist

## Read-only diagnosis

1. Capture the CSM version, selected executor or instance, and applicable policy. Read `executors inspect` or `instances inspect` for the configured binary and `version_support`. Identify the exact binary selected by the adapter. Different installation sources or executable paths can report different builds of the same CLI.
2. Use `executors check <executor> --preflight=false` or `instances check <name> --preflight=false` with the applicable settings. Save the `cli_version` values for `binary_path`, `binary_sha256`, `raw`, `normalized`, `status`, and `reason`, along with the exit code. If a run is affected, use `runs inspect --run-id <id>` to compare its saved version and digest without starting the CLI.
3. Inspect version and help output from the resolved executable with temporary private config and session paths, a clean working directory, and an allowlisted environment. Keep credentials and proxy variables out of discovery probes. Compare the adapter's arguments, prompt input, event names and fields, result format, session and recovery behavior, usage counters, and isolation settings against the installed CLI. Use offline fixtures or redacted existing events for protocol evidence. If a behavior requires live execution to verify, record the gap and obtain authorization before spending quota.
4. Use SemVer 2.0.0 precedence for comparisons, including numeric prerelease identifiers. For example, `1.2.3-alpha.2` precedes `1.2.3-alpha.17`, and both precede `1.2.3`. Treat another prerelease or build metadata variant as a separate verification candidate. Record observed security enforcement for each capability. Report absent or unverified enforcement as `false`.

| Status | Meaning |
| --- | --- |
| `verified` | The exact version matches a verified entry and passes the compatibility rules. |
| `unknown` | The probe returned a valid SemVer with no verified entry. Readiness fails. A single new run can be explicitly authorized with `--allow-unverified-cli`. |
| `incompatible` | The version matches an exclusion or falls below the declared minimum. Readiness and runs fail closed. |
| `probe_failed` | The executable or version command failed, timed out, or returned invalid output. Readiness and runs fail closed. |

Use the following fields in the report. Omit credential values, raw private logs, and personal config contents.

| Field | Evidence to report |
| --- | --- |
| Target | Executor, selected instance if applicable, CSM revision, resolved binary path, and SHA-256 when available |
| Compatibility | Sanitized raw and normalized versions, declared rules, observed status, command exit code, and reason |
| Findings | Each changed or unverified flag, event, or runtime behavior, with a safe reproduction or evidence reference |
| Capabilities | Boolean values for the affected capabilities and evidence of observed enforcement |
| Outcome | Read-only diagnosis or authorized repair, plus scope, blockers, and verification still needed |

## Authorized repair verification

1. Work on `maintain/<executor>-v<version>`. Preserve the shared interfaces, security defaults, and test expectations. Add adapter fixtures for the observed protocol change. Exercise `contracttest.Run` and `contracttest.RunRegistration` with offline version and readiness cases, including fail-closed behavior.
2. Run `go test -race -count=1 ./...`, `go vet ./...`, and compile the adapter's tagged smoke tests. Build an experimental binary from that branch and invoke it by absolute path. Keep the stable executable on `PATH` intact.
3. With authorized credentials and a bounded task, exercise the exact resolved binary using temporary workspace, config, and session directories. For an unknown version, use the adapter's tagged real smoke test or, with explicit authorization for that candidate, launch the experimental CSM binary once with `--allow-unverified-cli` in a disposable instance and run state directory. Verify the workspace result independently, confirm the expected event and session behavior, and compare the before and after inventory and digests of the personal files that should remain untouched.
4. Record the date, adapter revision, exact version, resolved path and binary SHA-256, commands, actual workspace and protocol observations, and capabilities verified by that smoke test. Use that evidence to add only the tested version to `VerifiedVersions`. Rebuild, confirm `cli_version.status: verified` on the experimental binary, and rerun offline checks. Report failures or missing smoke evidence as blockers to verification.
