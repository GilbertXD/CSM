# CSM

CSM coordinates planning, building, verification, and review through a cyclic Eino graph. This release uses mock agents. A completed run means the simulated review approved its input. CSM performs no real code changes or verification in this mode.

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
| `--task-id` | Optional task identifier. The engine generates one if omitted. |
| `--max-rework` | Sets both rework limits. Each individual flag takes precedence over this value. |
| `--max-verify-reworks` | Verification rework limit, default 4 |
| `--max-review-reworks` | Review rework limit, default 3 |
| `--max-replans` | Replan limit, default 2 |
| `--max-steps` | Eino graph step limit, default 64 |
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

## Output and exits

`csm run` writes one JSON result to stdout on every outcome, including argument errors. The result includes `ok`, `simulated`, `executor_mode`, `disclaimer`, `task_id`, `status`, `state`, `trace`, and `error`. Use the trace's `node_sequence` and ordered `events` to inspect how the run reached its terminal status. CSM's human-readable diagnostics carry a `[MOCK]` prefix on stderr. The transitive Sonic v1.15.0 dependency may also emit a startup warning on stderr about its Go 1.27 fallback to `encoding/json`.

| Exit | Status |
| --- | --- |
| 0 | `completed` |
| 1 | `failed` due to validation, setup, or node execution |
| 2 | `verify_rework_budget_exhausted`, `review_rework_budget_exhausted`, `replan_budget_exhausted`, or `max_steps_exceeded` |
| 124 | `timed_out` |
| 130 | `canceled` |

## Test

```sh
go vet ./...
go test -v ./...
go test -race ./...
go build ./cmd/csm
```

[Architecture](docs/architecture.md) covers graph routing, component integration, and checkpoint readiness.
