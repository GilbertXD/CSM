# CSM

CSM coordinates planning, building, verification, and review through an Eino graph. All roles use mock agents by default. Select the Codex CLI Executor or Daphnis CLI Executor for real Builder work, or the Fake Executor to exercise a simulated Builder subprocess. Antigravity (`agy`) can act as the external Planner and Reviewer. The Verifier uses a mock agent.

CSM P6.5 uses `StorageSchemaVersion = 5`, `GraphVersion = "csm-p5-v1"`, and `SkillProtocolVersion = "p6.5"`. Runs from schemas `1` through `4` remain visible in `csm runs list` with `compatible: false`. Start a new run after upgrading from those schemas.

## Install or update

Use Go 1.27.2 or later. For an offline build, populate the local Go module cache with the dependencies in `go.mod` before building.

From the CSM checkout you want to use, install the CLI into a directory on the `PATH` used to launch `agy`.

```sh
mkdir -p "$HOME/.local/bin"
go build -buildvcs=true -o "$HOME/.local/bin/csm" ./cmd/csm
export PATH="$HOME/.local/bin:$PATH"
```

Sync the Antigravity plugin manifest and all three skills from the same checkout. Use `csm` to operate workflows, `csm-expand` to add and validate executor adapters, and `csm-maintain` to diagnose compatibility and make authorized repairs. The example uses `~/.gemini/config/plugins/csm` as the plugin directory. Use your configured Antigravity plugin directory if it differs.

```sh
csm_plugin_dir="$HOME/.gemini/config/plugins/csm"
mkdir -p "$csm_plugin_dir/skills/csm" "$csm_plugin_dir/skills/csm-expand/references" \
  "$csm_plugin_dir/skills/csm-maintain/references"
install -m 0644 plugin.json "$csm_plugin_dir/plugin.json"
install -m 0644 skills/csm/SKILL.md "$csm_plugin_dir/skills/csm/SKILL.md"
install -m 0644 skills/csm-expand/SKILL.md "$csm_plugin_dir/skills/csm-expand/SKILL.md"
install -m 0644 skills/csm-expand/references/executor-contract.md \
  "$csm_plugin_dir/skills/csm-expand/references/executor-contract.md"
install -m 0644 skills/csm-maintain/SKILL.md "$csm_plugin_dir/skills/csm-maintain/SKILL.md"
install -m 0644 skills/csm-maintain/references/compatibility-checklist.md \
  "$csm_plugin_dir/skills/csm-maintain/references/compatibility-checklist.md"
```

Use the same `PATH` in the shell or environment that launches Antigravity, then start a fresh `agy` session to load the skills. Run these checks in that environment after installation and after each update.

```sh
command -v csm
csm version
csm help --json
csm executors inspect codex
```

Confirm that `command -v` resolves the installed binary. Match `skill_protocol_version: "p6.5"` to the installed `csm` skill, and verify that help exposes `executors`, `instances`, `config`, and `runs`. Check the executor's capabilities before requesting sandbox or session features. For a local Git build, compare `commit` with `git rev-parse HEAD` in the checkout used for installation. Sync the CLI, skills, and references from the intended revision if they differ.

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
├── instances
│   ├── list
│   ├── create --name <name> --executor <type>
│   ├── inspect <name>
│   ├── check <name>
│   └── remove <name>
├── config
│   ├── init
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

## Configure executor defaults

CSM reads configuration from `--config`, then `CSM_CONFIG`, then `~/.csm/config.json`. A missing default file uses built-in defaults. The file supplies defaults for new runs. Start with `csm config init`, which creates a private template and refuses to replace an existing file. Executor registry entries define each section and its flags, including the legacy `codex` section and `--codex-*` overrides.

```sh
csm config init
csm config show
csm config validate
csm executors list
csm executors inspect codex
csm executors check codex --workspace "$PWD" --codex-preflight=false
```

Use `config show` to see the resolved paths, sources, and non-sensitive settings. Use `config validate --config <file>` to check JSON, supported fields, executor settings, timeouts, and proxy URLs without embedded credentials. Discover config keys with `csm help --json`. See the [Codex runtime configuration example](docs/architecture.md#runtime-configuration).

Codex resolves from a configured binary path, `PATH`, or the macOS desktop app when available. Supply `OPENAI_API_KEY` in the environment or let Codex use an isolated copy of `~/.codex/auth.json`. Set an alternate source file with `--codex-auth-source` or the `codex.auth_source` config key. Credential contents belong in the environment or auth file.

The config commands use local checks. Readiness can also test upstream connectivity when preflight is enabled. `live_auth_verified: false` means live authentication, token validity, and quota remain unverified. Codex tools run with `workspace-write`, approval mode `never`, and tool network isolation. The Codex CLI itself connects to the model service.

Daphnis resolves from a configured binary path (`--daphnis-bin`), `PATH`, or `~/.local/bin/daphnis`. Supply the active provider's API key via an environment variable (`DEEPSEEK_API_KEY`, `MIMO_API_KEY`, or `--auth-env-var`), or let CSM copy a provider-filtered `0600` subset of `~/.daphnis/.env` (or `--daphnis-auth-source`) into the isolated session home. Unrelated vendor keys are excluded from the copied `.env` and child environment. Daphnis does **not** provide an OS-level filesystem sandbox (`native_sandbox: false`, `sandbox_mode: "none"`) or OS tool network isolation (`network_isolation: false`, `approval_mode: "full"`), and fails closed if a run requires either. Built-in web search/fetch tools are disabled by default (`--no-web`). See [Daphnis CLI Executor](docs/architecture.md#daphnis-cli-executor) for its capability matrix and live-verification status.

## Builder CLI compatibility

`executors inspect` and `instances inspect` show the adapter's static `version_support`. The corresponding `check` commands run an isolated version probe on an available executable and attach a `cli_version` report with the resolved binary path, SHA-256, version, compatibility status, and diagnostic. `--preflight=false` keeps the version check active while disabling the upstream connectivity check. Executor and instance list and inspect commands, run list and inspect commands, `status`, `version`, and `help` launch zero external CLI processes.

| Status | Meaning and behavior |
| --- | --- |
| `verified` | The exact version matches the adapter's verified list and passes its compatibility rules. Readiness and new runs accept it. |
| `unknown` | The probe returned a valid SemVer without a verified match. Readiness rejects it. A new run accepts it only with explicit `--allow-unverified-cli` authorization. |
| `incompatible` | The version matches an exclusion or falls below the supported minimum. Readiness and runs reject it. |
| `probe_failed` | The executable or version command failed, timed out, or returned invalid output. Readiness and runs reject it. |

CSM compares minimum versions by SemVer 2.0.0 precedence. For example, `1.2.3-alpha.2` precedes `1.2.3-alpha.17`, and both precede `1.2.3`. Verified entries match the full parsed version, including prerelease and build metadata. Use `csm-maintain` to assess a new version against the exact installed binary.

CSM pins the version output, resolved path, binary SHA-256 for external CLIs, and any per-run authorization in `builder_cli_version`. `status` and `runs inspect` read the saved pin. The opt-in belongs to the individual run and the exact CLI it recorded. CSM rechecks that pin before any resume that can invoke the Builder and before each Builder step.

The pre-launch check leaves a time-of-check to time-of-use (TOCTOU) window between the probe and `execve`. The binary or other execution inputs can change in that window. The version snapshot does not constitute an immutable execution environment snapshot.

## Manage Builder instances

Create named instances to use separate models, reasoning effort, proxies, auth sources, and skills with the same executor.

```sh
csm instances create --name dev --executor codex \
  --builder-model "$CSM_DEV_MODEL" --builder-effort high \
  --auth-env-var CSM_DEV_API_KEY --codex-https-proxy http://proxy.example:8080
csm instances list
csm instances inspect dev
csm instances check dev --workspace "$PWD" --preflight=false
csm run --task "Add a health check" --builder-instance dev --workspace "$PWD"
```

Instances live under `~/.csm/instances/<name>/`. Pass `--instances-dir <directory>` to use a different root. Edit the instance's `config.json` to change its settings, then run `instances check`. Store only auth environment variable names or file references in the definition. `instances remove dev` checks the run directory selected by `--state-dir`, `CSM_STATE_DIR`, or the default and refuses to remove an instance referenced by an actively locked run.

Use `--skills-dir <directory>` on create to import and enable skills, or enable `resources.skills_enabled` and install them under the instance's `skills/<skill-name>/` directory. Each skill needs a `SKILL.md` with YAML `name` and `description` frontmatter. Use regular files for supporting material. CSM copies and verifies skills from the run snapshot into the isolated Codex session home, so the Builder only receives the selected instance's managed skills and Codex's bundled skills there.

Use `--mcp-file <file>` to attach a schema v1 `mcp.json` declaration. It supports `stdio` and `http` server descriptions and environment variable names in `env_vars`. Credential values and URLs with embedded credentials are rejected. Codex and Fake have `managed_mcp: false` and reject enabling MCP before execution. Daphnis supports `managed_mcp: true` but keeps it disabled by default (`allow_managed_mcp: false`, `mcp_enabled: false`, `--no-mcp`): enabling it requires explicitly setting both `--mcp-enabled` and `--daphnis-allow-managed-mcp` (`allow_managed_mcp: true`), and `http` MCP servers also require `--builder-network-access`. Enabled Daphnis MCP servers execute with host user privileges without OS filesystem sandbox or network isolation.

When starting a run, mandatory executor security policy takes precedence over explicit CLI settings, the instance definition, global config defaults, and executor defaults in that order. `--builder-instance` selects the executor and implies executor mode. CSM saves the effective configuration, auth references, and SHA-256 resource manifest before starting the graph. Resume reads those run-local snapshots even after the original instance changes or is removed. Integrity failures prevent resume.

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
  --builder-instance dev --workspace "$PWD"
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

Submitting a plan or choosing `revise` or `replan` requires the pinned CLI. A version, binary path, or digest mismatch, an incompatible version, or a failed probe rejects the resume before CSM updates the run or checkpoint. A valid review `approve` or `--abort` completes without probing and tolerates a missing or upgraded executable.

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

Structured commands write a single JSON response to stdout. Workflow diagnostics go to stderr with `[CSM]` for real executors and `[MOCK]` for simulated work. The transitive Sonic dependency may emit a startup warning about its Go 1.27 JSON fallback.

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
go test -tags daphnissmoke -c -o /dev/null ./internal/executor/daphnis
go vet ./...
go build ./cmd/csm
```

The regular suite uses offline fixtures. The tagged commands above compile the optional Codex and Daphnis real smoke tests without running them. [Architecture](docs/architecture.md).
