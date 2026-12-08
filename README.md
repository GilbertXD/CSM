# CSM

CSM coordinates planning, building, verification, and review through an Eino graph. All roles use mock agents by default. Select the Codex CLI Executor for real Builder work, or the Fake Executor to exercise a simulated Builder subprocess. Antigravity (`agy`) can act as the external Planner and Reviewer. The Verifier uses a mock agent.

CSM P4.5 uses storage schema `3` and graph `csm-p4-v1`. Existing P4 runs with those versions remain readable, and interrupted runs remain eligible for resume. Start a new run when moving from schemas `1` or `2`.

## Install or update

Use Go 1.27.2 or later. For an offline build, populate the local Go module cache with the dependencies in `go.mod` before building.

From the CSM checkout you want to use, install the CLI into a directory on the `PATH` used to launch `agy`.

```sh
mkdir -p "$HOME/.local/bin"
go build -buildvcs=true -o "$HOME/.local/bin/csm" ./cmd/csm
export PATH="$HOME/.local/bin:$PATH"
```

Install the Antigravity plugin manifest and CSM skill from the same checkout. The example uses `~/.gemini/config/plugins/csm` as the plugin directory. Use your configured Antigravity plugin directory if it differs.

```sh
csm_plugin_dir="$HOME/.gemini/config/plugins/csm"
mkdir -p "$csm_plugin_dir/skills/csm"
install -m 0644 plugin.json "$csm_plugin_dir/plugin.json"
install -m 0644 skills/csm/SKILL.md "$csm_plugin_dir/skills/csm/SKILL.md"
```

Use the same `PATH` in the shell or environment that launches Antigravity, then start a fresh `agy` session to load the skill. Run these checks in that environment after installation and after each update.

```sh
command -v csm
csm version
csm help --json
csm executors inspect codex
```

Confirm that `command -v` resolves the installed binary. Match `skill_protocol_version: "p4.5"` to the installed skill, and verify that help exposes `executors`, `config`, and `runs`. Check the executor's capabilities before requesting sandbox or session features. For a local Git build, compare `commit` with `git rev-parse HEAD` in the checkout used for installation. Install both the CLI and skill from the intended revision if they differ.

## Discover the CLI

```text
csm
├── ping
├── version
├── help [--json] [command [subcommand]]
├── executors
│   ├── list
│   ├── inspect <name>
│   └── check <name>
├── config
│   ├── show
│   └── validate
├── runs
│   ├── list
│   └── inspect --run-id <id>
├── run --task <requirement>
├── status --run-id <id>
└── resume --run-id <id> --interrupt-id <id>
```

`csm` with no arguments and `csm ping` both print `{"status":"ok","name":"CSM"}` and exit 0. Use `csm --help`, `csm -h`, or help for a specific command such as `csm executors check --help`. Use `csm help --json` for the complete command and configuration contract or `csm help --json run` for a single command. Help describes flags, types, defaults, required values, examples, and exit codes.

## Configure a Codex Builder

CSM reads configuration from `--config`, then `CSM_CONFIG`, then `~/.csm/config.json`. A missing default file uses built-in defaults. For a new run, CLI overrides take precedence over file settings. Resume uses the settings persisted by the run.

```sh
csm config show
csm config validate
csm executors list
csm executors inspect codex
csm executors check codex --workspace "$PWD" --codex-preflight=false
```

Use `config show` to see the resolved paths, sources, and non-sensitive settings. Use `config validate --config <file>` to check JSON, supported fields, the Codex instance name, timeouts, and proxy URLs without embedded credentials. Discover config keys with `csm help --json`. See the [Codex runtime configuration example](docs/architecture.md#runtime-configuration).

Codex resolves from a configured binary path, `PATH`, or the macOS desktop app when available. Supply `OPENAI_API_KEY` in the environment or let Codex use an isolated copy of `~/.codex/auth.json`. Set an alternate source file with `--codex-auth-source` or the `codex.auth_source` config key. Credential contents belong in the environment or auth file.

`executors list`, `executors inspect`, and the config commands use local checks. `executors check` can also test upstream connectivity when preflight is enabled. `live_auth_verified: false` means live authentication, token validity, and quota remain unverified. Codex tools run with `workspace-write`, approval mode `never`, and tool network isolation. The Codex CLI itself connects to the model service.

## Start and resume a run

Try the mock workflow or simulated Fake Executor before using a real Builder.

```sh
csm run --task "Simulate adding a health check" --mock-scenario verify_rework
csm run --task "Exercise the Builder subprocess" --builder-executor fake --workspace "$PWD"
```

Mock presets include `happy_path`, `verify_rework`, `review_revise`, `replan`, `verify_budget_exhausted`, `review_budget_exhausted`, `replan_budget_exhausted`, `builder_error`, and `slow`. Use `--mock-config` with an inline JSON object or a file to supply a script.

```sh
csm run --task "Simulate a flaky check" \
  --mock-config '{"verifier":{"calls":[{"outcome":"fail"}]},"builder":{"delay_ms":20}}'
```

Script keys are `planner`, `builder`, `verifier`, and `reviewer`. Each accepts `delay_ms`, `default_outcome`, and ordered `calls`. Each call can set `delay_ms`, `outcome`, or `error`. Planner and Builder success uses `success`. The Verifier uses `pass` and `fail`, and the Reviewer uses `approve`, `revise`, and `replan`.

To use a Codex Builder with external `agy` roles, select the workspace and role modes on the initial run.

```sh
csm run --run-id health-check --task "Add a health check" \
  --planner-mode external --reviewer-mode external \
  --builder-executor codex --workspace "$PWD"
csm runs inspect --run-id health-check
```

Exit 10 means CSM is waiting for an external role. Use the current `interrupt.interrupt_id` from each pause. Give `interrupt.planner_input` to `agy` when the kind is `plan_required`. Submit a plan with a non-blank `summary` and at least one non-blank entry in `steps`. Include `acceptance_criteria` as appropriate. The `planner_interrupt_id` variable below holds the ID from that pause.

```sh
csm resume --run-id health-check --interrupt-id "$planner_interrupt_id" \
  --plan-json '{"summary":"Add a health endpoint","steps":["Implement the endpoint","Test the response"],"acceptance_criteria":["The endpoint returns HTTP 200"]}'
```

At `review_required`, give `interrupt.reviewer_input` and independent evidence about the workspace to `agy`. Use the new pause's ID as `reviewer_interrupt_id`. The Mock Verifier and the Builder's self-report need independent review.

```sh
csm resume --run-id health-check --interrupt-id "$reviewer_interrupt_id" \
  --decision approve --summary "Independent review confirms the acceptance criteria"
```

Use `revise` with `--feedback` to rework the current plan or `replan` to request a new version. Each resume takes one response source. Use `--plan-file`, `--review-json`, or `--review-file` for structured payloads. Use `--abort` with optional `--reason` to end a pause. An executor starts a new session for each build by default. Pass `--builder-session-action=continue` on a resume that triggers Builder work when you intend to reuse a saved session and the executor supports continuation.

## Find runs and read usage

```sh
csm runs list --status interrupted --limit 10
csm status --run-id health-check
csm runs inspect --run-id health-check
```

Use the same state root across invocations. CSM selects `--state-dir`, then `CSM_STATE_DIR`, then `~/.csm/runs`. `runs list` sorts by latest update and then by run ID, and reports the matching count before applying the limit. It includes older or damaged runs with per-entry compatibility, readability, lock, and error information. `runs inspect` is an alias for `status`. Resume requires `status: "interrupted"` and the matching interrupt ID. A crashed run can remain `running` with `active_lock: false`.

In the inspection response, `token_usage.last_step` is the most recent allocated executor step, and `token_usage.steps` includes earlier steps in order. `token_usage.run_total` sums known steps once per step ID and reports `scope: "executor_only"`. Review `completeness` alongside the counters. It is `complete` when all executor steps have usage, `partial` when some do, `unknown` when none do, and `none` when no executor step was allocated. `uncached_input_known` indicates whether uncached input could be derived for the observed usage. Reasoning tokens are part of output tokens. Fake Executor counts are simulated, and model usage from external `agy` roles requires separate reporting.

The run directory holds `run.json`, `trace.jsonl`, its lock, and any Eino checkpoint. Each executor step has a separate `artifacts/step-NNN-<executor>` directory with `intent.json` and, after the attempt, `usage.json` when recorded. Preserve the privacy of raw logs and results, which can contain credentials. [Storage and checkpoint details](docs/architecture.md#filesystem-consistency).

## Output and exit codes

Structured commands write a single JSON response to stdout. Workflow diagnostics go to stderr with `[CSM]` for Codex and `[MOCK]` for simulated work. The transitive Sonic dependency may emit a startup warning about its Go 1.27 JSON fallback.

| Exit | Meaning |
| --- | --- |
| 0 | Workflow completed or the command succeeded |
| 1 | Invalid input, failed readiness check, or workflow or command error |
| 2 | Aborted or reached an executor usage limit or workflow budget |
| 10 | Interrupted and waiting for an external response |
| 124 | Timed out, including `idle_timeout` |
| 130 | Canceled |

## Test

```sh
go test -race -count=1 ./...
go test -tags codexsmoke -c -o /dev/null ./internal/executor/codex
go vet ./...
go build ./cmd/csm
```

The regular suite uses offline fixtures. The tagged command above compiles the optional Codex smoke test without running it. [Architecture](docs/architecture.md).
