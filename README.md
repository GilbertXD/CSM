# CSM

CSM coordinates planning, building, verification, and review through a cyclic Eino graph. By default, all four roles use mock agents. Antigravity (`agy`) can act as External Planner, External Reviewer, or both by responding to a paused run from another process. P3 adds a subprocess-backed Fake Executor for the Builder. The Fake Executor simulates agent work, and the Verifier still uses a mock agent.

P3 uses storage schema version `2` and graph version `csm-p3-v1`. CSM rejects older runs, including P2 checkpoints with schema `1` and graph `csm-p2-v1`. Start a fresh run with P3.

## Build and run

Use Go 1.27.2 and Eino v0.9.23. For offline builds, make Eino and its transitive modules available in the local Go module cache.

```sh
go build -o ./csm ./cmd/csm
./csm
./csm ping
./csm run --task "Simulate adding a health check" --task-id health-check --mock-scenario verify_rework
```

Both connectivity commands print `{"status":"ok","name":"CSM"}` to stdout and exit with code 0.

## Run options

| Flag | Behavior |
| --- | --- |
| `--task` | Required task description |
| `--task-id` | Optional task identifier. CSM generates one if omitted. |
| `--run-id` | Optional storage identifier. CSM generates one if omitted and rejects existing IDs. |
| `--state-dir` | Run storage root. Overrides `CSM_STATE_DIR` and the default `~/.csm/runs`. |
| `--planner-mode` | `mock` (default) or `external` |
| `--reviewer-mode` | `mock` (default) or `external` |
| `--builder-mode` | `mock` (default) or `executor` |
| `--builder-executor` | Required with executor mode. P3 supports `fake`. |
| `--workspace` | An existing directory, required with executor mode |
| `--builder-idle-timeout` | Maximum time without effective executor progress. Accepts Go durations. Zero disables it. |
| `--require-native-sandbox` | Require native sandbox enforcement. An executor without this capability fails closed. |
| `--require-network-isolation` | Require network isolation. An executor without this capability fails closed. |
| `--builder-approval-mode` | Requested executor approval mode, saved with the run policy |
| `--fake-executor-scenario` | Scripted subprocess behavior. Defaults to `happy_path`. |
| `--max-rework` | Sets both rework limits. Each individual flag takes precedence over this value. |
| `--max-verify-reworks` | Verification rework limit, default 4 |
| `--max-review-reworks` | Review rework limit, default 3 |
| `--max-replans` | Replan limit, default 2 |
| `--max-steps` | Completed graph node limit across the entire run, default 64 |
| `--timeout` | Graph execution timeout as a Go duration such as `500ms` or `30s`. The default of zero disables the deadline. |
| `--mock-scenario` | Named preset, default `happy_path` |
| `--mock-config` | Inline JSON object or path to a JSON file. A supplied config replaces the preset. |

Rework and replan limits accept zero. The graph step limit must be positive. Ctrl-C and SIGTERM cancel the run.

Presets are `happy_path`, `verify_rework`, `review_revise`, `replan`, `verify_budget_exhausted`, `review_budget_exhausted`, `replan_budget_exhausted`, `builder_error`, and `slow`.

```sh
./csm run --task "Simulate a flaky check" \
  --mock-config '{"verifier":{"calls":[{"outcome":"fail"}]},"builder":{"delay_ms":20}}'
```

Config keys are `planner`, `builder`, `verifier`, and `reviewer`. Each accepts `delay_ms`, `default_outcome`, and an ordered `calls` array. An entry can override `delay_ms` or `outcome`, or set an `error` message. The planner and builder accept `success`. The verifier accepts `pass` and `fail`, and the reviewer accepts `approve`, `revise`, and `replan`. If `default_outcome` is omitted, CSM uses the first outcome listed for the role.

## Fake Executor

```sh
./csm run --task "Exercise the builder subprocess" --builder-mode executor \
  --builder-executor fake --workspace "$PWD" --builder-idle-timeout 5s
```

Mock agents run workflow scripts in-process. The Fake Executor re-executes the compiled CSM binary to exercise the Executor contract with stdin, streamed events, result files, and persisted sessions. It reports `simulated: true` and sets its native sandbox and network isolation capabilities to false. Process-group signals provide lifecycle cleanup. Actual security isolation requires separate enforcement by the executor.

Use `protocol_error`, `env_error`, `paused_limit`, `idle_timeout`, or `slow` to exercise alternate subprocess behavior. The `idle_timeout` scenario uses a 500 ms idle timeout when the flag is omitted. Only effective progress resets the idle timer.

The Builder's `reported` section contains unverified claims such as files changed and commands run. Its `observed` section records framework facts such as exit code, artifact paths, session identity, and the reported enforcement boundary. At the Go boundary, a successful `ExecuteResult` has `OK=true`, `OutcomeCompleted`, `FailureNone`, and a nil error. Failures return `OK=false` with a matching `*ExecutionError`. New executors can use the shared contract suite and CLI integration points. [Executor contract and adapter integration](docs/architecture.md#executor-contract).

## External Planner and Reviewer

```sh
./csm run --run-id health-check --task "Add a health check" \
  --planner-mode external --reviewer-mode external
./csm status --run-id health-check
```

Exit 10 means the workflow is waiting for the external role. Use the current `interrupt.interrupt_id` from stdout. A `plan_required` interrupt carries `interrupt.planner_input` with the requirement, target plan version, and any previous plan or feedback. The Planner submits a summary and at least one non-blank step. Set `planner_interrupt_id` to that interrupt ID before running the following command.

```sh
./csm resume --run-id health-check --interrupt-id "$planner_interrupt_id" \
  --plan-json '{"summary":"Add a health endpoint","steps":["Implement the endpoint","Test the response"],"acceptance_criteria":["The endpoint returns HTTP 200"]}'
```

A `review_required` interrupt carries `interrupt.reviewer_input` with the current plan, the Builder output, and the mock verification output. The Reviewer supplies a decision and a summary. Set `reviewer_interrupt_id` from the current pause before submitting the decision.

```sh
./csm resume --run-id health-check --interrupt-id "$reviewer_interrupt_id" \
  --decision approve --summary "The simulated build satisfies the plan"
```

Use `revise` to request build and verification rework on the current plan, or `replan` to request the next plan version. Pass instructions with `--feedback`. Follow each new pause using its new interrupt ID. You can also submit planner output with `--plan-file`, or use `--review-json` or `--review-file` with a JSON object containing `decision`, `summary`, and optional `feedback`. Planner JSON accepts a plan object or a `{"plan":{...}}` object. Supply one response source per resume. Use `--abort` with optional `--reason` to terminate at either pause.

Both `status` and `resume` require `--run-id` and accept `--state-dir`. Resume also requires `--interrupt-id` and accepts `--timeout` for that invocation. Valid run IDs contain 1–64 ASCII letters, digits, underscores, or hyphens and start with a letter or digit.

Each executor build on `csm run` or `csm resume` starts a new session by default, including rework. On `csm resume`, pass `--builder-session-action=continue` to reuse the saved Builder session for that invocation. Continuation requires a saved session and an executor that supports it. Pass `--builder-session-action=new` to request the default explicitly.

## Run storage

Each run has a directory under the state root. CSM publishes `run.json` after writing `trace.jsonl` and any Eino `checkpoint.bin`. It validates storage and graph versions, SHA-256 hashes, trace order, and the pending interrupt before resuming. A non-blocking `run.lock` prevents concurrent execution of the same run.

`csm status` reports `status`, `active_lock`, the last committed `state` and `trace`, and any pending `interrupt`. Treat only `status: "interrupted"` as ready for an external response. A rejected response leaves the pause and its quotas intact. A process crash during execution can leave `status: "running"` with `active_lock: false`. That run ID cannot be resumed.

Executor runs also report the saved selection, workspace, policy, builder session, and step cursor. Under the run directory, each executor has persistent configuration in `executors/<executor>/config` (`InstanceConfigDir`) and session files in `executors/<executor>/sessions` (`SessionDataDir`). Each invocation gets a fresh `artifacts/step-NNN-<executor>` (`StepArtifactDir`) with an `intent.json` written before launch. CSM uses `0700` run and executor directories and `0600` files. Runtime environment values stay out of run metadata and step intents. Redaction protects structured event and error messages and executor summaries. Raw logs and result artifacts can contain credentials, so handle them as private files.

## Output and exits

`csm run` and `csm resume` write one JSON result to stdout. It includes `run_id`, `task_id`, `role_modes`, `resume_count`, `interrupt`, `state`, `trace`, and `error` alongside `ok`, `status`, `simulated`, `executor_mode`, and `disclaimer`. All-mock runs use `executor_mode: "mock"`. An executor Builder with mock Planner and Reviewer uses `"executor"`. Runs with an external role use `"hybrid"`. An interruption has `error: null` and ends its trace segment with `interrupted`. The next segment begins with `resumed`, and `run_finished` records a terminal outcome. The step budget counts completed nodes, including the finalizer. Pauses preserve the remaining node budget across processes.

CSM writes human-readable `[MOCK]` diagnostics to stderr. The transitive Sonic v1.15.0 dependency may also emit a startup warning about its Go 1.27 fallback to `encoding/json`.

| Exit | Status |
| --- | --- |
| 0 | `completed`, successful `ping`, or a valid `status` snapshot |
| 1 | Validation, lock, storage, compatibility, setup, or execution error |
| 2 | `verify_rework_budget_exhausted`, `review_rework_budget_exhausted`, `replan_budget_exhausted`, `max_steps_exceeded`, `paused_limit`, or `aborted` |
| 10 | `interrupted` and waiting for an external response |
| 124 | `timed_out` with error code `timed_out` or `idle_timeout` |
| 130 | `canceled` |

## Test

```sh
go vet ./...
go test -v ./...
go test -race ./...
go build ./cmd/csm
```

[Architecture](docs/architecture.md) covers graph routing, Eino checkpoint serialization, and cross-process consistency.
