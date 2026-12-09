# CSM

CSM coordinates planning, building, verification, and review through an Eino graph. All roles use mock agents by default. Select the Codex CLI Executor or Daphnis CLI Executor for real Builder work, or the Fake Executor to exercise a simulated Builder subprocess. Antigravity (`agy`) can act as the external Planner and Reviewer. The Verifier defaults to mock mode. Command mode runs trusted local commands without a model.

CSM P7c uses `StorageSchemaVersion = 8`, `GraphVersion = "csm-p7c-v1"`, and `SkillProtocolVersion = "p7c"`. Runs from schemas `1` through `7` remain visible in `csm runs list` with `compatible: false`. Status, resume, and recovery reject those runs. Start a new run after upgrading from those schemas.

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

Confirm that `command -v` resolves the installed binary. Match `skill_protocol_version: "p7c"` to the installed `csm` skill, and verify that help exposes `executors`, `instances`, `config`, and `runs`. Check the executor's capabilities before requesting sandbox or session features. For a local Git build, compare `commit` with `git rev-parse HEAD` in the checkout used for installation. Sync the CLI, skills, and references from the intended revision if they differ.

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
│   ├── inspect --run-id <id>
│   ├── verification --run-id <id>
│   ├── checkpoints --run-id <id>
│   ├── diff --run-id <id> [--from <base|cp-XXX>] [--to <head|cp-XXX>]
│   ├── recover --run-id <id> [--to-pause | --abort]
│   └── cleanup --run-id <id> [--discard-dirty]
├── run --task <requirement> [--workspace-mode <direct|worktree>]
├── status --run-id <id>
└── resume --run-id <id> --interrupt-id <id> [--rollback-to <base|cp-XXX>]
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

`executors inspect` and `instances inspect` show the adapter's static `version_support`. The corresponding `check` commands run an isolated version probe on an available executable and attach a `cli_version` report with the resolved binary path, SHA-256, version, compatibility status, and diagnostic. `--preflight=false` keeps the version check active while disabling the upstream connectivity check. Executor and instance discovery, run listing, `version`, and `help` launch no subprocesses. `status` and `runs inspect` use local Git for attached worktree integrity checks and skip executor probes.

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

Select a workspace with `--workspace`. Real executors default to `worktree` inside a Git repository and require explicit `--workspace-mode direct` for a non-Git directory. Fake and mock Builders default to `direct`. Fake supports explicit `--workspace-mode worktree` on a Git repository with at least one commit. Mock Builders reject worktree mode.

With Git on `PATH`, CSM creates `<run_dir>/worktree` on branch `csm/<run_id>` from the source repository's committed `HEAD`. CSM leaves the source checkout's files and index alone. If that checkout is dirty, CSM warns on stderr and reports `main_repo_dirty_at_start` and `main_repo_dirty_count`. The new checkout starts with committed content. Worktree creation requires a committed `HEAD`.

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

At `review_required`, give `interrupt.reviewer_input` and independent evidence about the workspace to `agy`. Use the new pause's ID as `reviewer_interrupt_id`. For a worktree run, the reviewer input includes the active code checkpoint, and `csm runs diff` exposes the Git patch for independent review.

```sh
csm resume --run-id health-check --interrupt-id "$reviewer_interrupt_id" \
  --decision approve --summary "Independent review confirms the acceptance criteria"
```

Use `revise` with `--feedback` to rework the current plan or `replan` to request a new version. Each resume takes one response source. Use `--plan-file`, `--review-json`, or `--review-file` for structured payloads. Use `--abort` with optional `--reason` to end a pause. An executor starts a new session for each build by default. Pass `--builder-session-action=continue` on a resume that triggers Builder work when you intend to reuse a saved session and the executor supports continuation.

Submitting a plan or choosing `revise` or `replan` requires the pinned CLI. A version, binary path, or digest mismatch, an incompatible version, or a failed probe rejects the resume before CSM updates the run or checkpoint. Approval and abort skip the executor probe. Managed worktree approval still requires a clean checkout at the expected commit. To discard an interrupted worktree run, abort it first via `resume --abort`, then run `csm runs cleanup`.

## Verify with trusted commands

```sh
csm run --task "Add a health check" --builder-instance dev --workspace "$PWD" \
  --verifier-mode command --verify-cmd 'go test -C service ./...' \
  --verify-cmd 'go vet ./...' --verify-timeout 2m
csm runs verification --run-id <id>
```

Use `--verify-spec` with a JSON object, array, or file for structured commands such as `{"id":"tests","kind":"test","argv":["go","test","./..."],"timeout_ms":120000,"allow_skip":false}`. Command kinds are `test`, `lint`, `build`, and `custom`. A spec can set a workspace-relative `workdir` and permitted `env` entries. CLI commands are locked for the entire run. A Planner can append commands with `verification_commands`. A repeated ID is rejected. Builder `commands_run` is a self-report and supplies no verification evidence.

The Verifier executes argv directly and rejects shell entrypoints and shell metacharacters in `--verify-cmd`. Direct `go test` receives `-json` and `-count=1` when absent, after a leading `-C` or `--C` that must stay inside the workspace. The report records both original and effective argv. Verification runs all commands unless canceled or halted by an environment or integrity failure. Disallowed skips and zero completed Go tests fail even with exit 0. An individual package with `[no test files]` is allowed when the command executes tests in another package. Set `allow_skip: true` when that command may skip tests or execute zero tests. Anti-Skip observes reported outcomes and cannot establish that tests retained their coverage.

Command failure, timeout, disallowed skip, or zero tests can trigger Verification Repair. Each repair starts a new Builder session by default. `--verify-repair-session-action continue` requires a saved session and executor resume capability. Review Repair defaults to a new session and honors an explicit Builder session override on the triggering `resume` only.

Private reports are SHA-256 checked and bind the attempt to its plan version, command set, and, in worktree mode, to its checkpoint and commit. A detected verification mutation fails with `verification_worktree_mutated` and preserves the checkout and report without using a repair attempt. Pre/post checks cannot continuously observe immutability. Ignored files, temporary changes, external paths, and processes that escape their process group may go unobserved. Structured argv, private `HOME` and `TMPDIR`, and credential filtering provide process hygiene without OS sandboxing or network isolation. Tests can access host files and the network.

Worktree delivery reloads the saved passing report and checks the plan, locked commands, checkpoint, and final commit. Direct mode runs the same commands and reports `git_commit_bound: false` and `verified_commit: ""`. Direct mode has no Git commit binding or final delivery gate. Use `status` or `runs inspect` for the verifier configuration and latest report reference, and `runs verification` for report history.

## Review, roll back, and clean up code

During a worktree run, CSM owns commits, branch changes, resets, and worktree management. The Builder edits files. CSM checks the registered worktree, branch, `HEAD`, `.git` identity, and Git operation state before and after Builder execution. A Git history or checkout change fails with `git_state_violation`, even when the Builder restores the original branch or commit and the reflog shows the change.

`checkpoint.bin`, `run.json`, and `trace.jsonl` track workflow progress. Git commits, private refs under `refs/csm/<run_id>/checkpoints/<cp-ID>`, and `checkpoints.json` track code. Every newly created checkpoint — including an empty-diff checkpoint pointing to its existing commit — is pinned atomically via a create-only private ref (`git update-ref <ref> <sha> ""`) so rolled-back and historical checkpoints remain reachable from Git GC even after reflog expiry, worktree cleanup, or manual deletion of `csm/<run_id>`. Publication proceeds in four steps: (1) create the Git commit if files changed, (2) create the private checkpoint ref without overwriting, (3) atomically write `checkpoints.json` with `git_ref`, and (4) atomically update `run.json` with the manifest digest and expected Git `HEAD`. Missing, repointed, or orphan checkpoint refs, a corrupted manifest, or a drifted checkout fail closed before resume marks the run as running without auto-repairing audit records.

```sh
csm runs checkpoints --run-id health-check
csm runs diff --run-id health-check --from base --to head
csm resume --run-id health-check --interrupt-id "$reviewer_interrupt_id" \
  --decision replan --summary "Try a simpler implementation" --rollback-to cp-001
```

`runs checkpoints` shows checkpoint and rollback records. `runs diff` returns a patch and diff statistics. Its endpoints default to `base` and `head`, and either endpoint accepts a checkpoint ID. Use `--rollback-to base` or an active checkpoint ID with a replan decision. CSM resets the managed worktree before planning and marks superseded code checkpoints `rolled_back`. Plan history, quotas, workflow steps, and resume counts keep advancing.

A completed worktree run reports `delivery.branch`, `delivery.final_commit`, `delivery.worktree_clean`, and cumulative `delivery.diff_stat`. The Mock Verifier reports `verification_mode: "mock"`, `code_verified: false`, and no verified commit. The Command Verifier requires `final_commit == verified_commit` before worktree delivery.

### Builder retries and recovery

Worktree runs default to one environment retry and one protocol retry. Set `--max-env-retries` and `--max-protocol-retries` independently, and use `--retry-backoff` to set the cancelable environment retry delay (default `1s`). Direct mode defaults both limits to zero and rejects positive values. Idle timeouts and Executor-classified transient transport failures can use the environment budget. CLI result format errors use the protocol budget. Authentication, configuration, policy, binary, version, cancellation, run timeouts, and Git ownership faults stop immediately. Both retry budgets are independent of verification repair, review repair, and replanning. Exhaustion reports `env_retry_budget_exhausted` or `protocol_retry_budget_exhausted`, with exit 2.

Managed failures save a private `failed.patch` (up to 4 MiB) and `failed-attempt.json` beside the step intent and usage. The record includes a SHA-256 of the saved bytes and a status of `complete`, `truncated`, `empty`, or `capture_failed`. CSM keeps patch bytes out of model prompts and workflow checkpoints. Automatic retries require durable capture, exclusive Git ownership, and release of all inherited Executor locks before rolling back to the recorded HEAD. Retryable terminal failures and permanent faults preserve dirty files on disk. A Git ownership violation can prevent capture.

An Executor usage limit pauses the run with exit 10 and an interrupt ID. In worktree mode CSM preserves the failed attempt and restores a clean checkout before committing the pause. After the limit clears, run `csm resume --run-id <id> --interrupt-id <id> --resume-build`, or use `--abort` with the same identifiers. Builder retry, usage-limit resume, and re-execution after crash recovery use a new session. Verification repair keeps its explicit session policy during ordinary execution. Direct mode can pause without Git rollback or managed patch capture.

`csm runs cleanup --run-id <id>` requires a terminal run, the run lock, released Executor locks, and an owned, registered secondary worktree at the recorded HEAD with intact private refs. Cleanup preserves the delivery branch, checkpoint refs, and run history. Add `--discard-dirty` to remove a dirty checkout only after terminal failure, abort, or budget exhaustion. For a paused run, use `resume --abort` before cleanup.

Run `csm runs recover --run-id <id>` to diagnose an abandoned running run. `--to-pause` restores a committed pause only when neither the Builder nor the Verifier allocated an attempt, the clean worktree and private refs are intact, and the checkpoint, trace, and pause metadata match the committed boundary. Recovery appends an audit event and preserves the Eino checkpoint. For other abandoned runs, use `--abort` after the Executor lock clears. Abort preserves the checkout and captures crash evidence where Git ownership is intact.

The recovery assessment reports `process_detection_scope: inherited_exec_lock`. A held `exec.lock` identifies a live Executor or a descendant retaining its inherited descriptor, independent of PID reuse. A detached descendant can close the descriptor (including through `FD_CLOEXEC`) and leave the process group with `setsid`, then survive without detection. The lock provides positive process detection. OS-level containment is required to prove absence of arbitrary descendants.

A Git worktree supplies a separate checkout and shares Git data. It provides no OS sandbox. An executor with host access can still modify the source checkout and host files. Code rollback operates on tracked files and uses the target ignore rules when cleaning untracked files. A hard reset can replace ignored paths that obstruct tracked files, and worktree cleanup removes ignored files inside the checkout. Checkpoints store submodule commit references. Git rollback covers managed tracked and non-ignored changes. Ignored files, submodule contents, host files, MCP side effects, and Executor `SessionDataDir` state fall outside this guarantee.

## Find runs and read usage

```sh
csm runs list --status interrupted --limit 10
csm status --run-id health-check
csm runs inspect --run-id health-check
```

Use the same state root across invocations. CSM selects `--state-dir`, then `CSM_STATE_DIR`, then `~/.csm/runs`. `runs list` sorts by latest update and then by run ID, and reports the matching count before applying the limit. It includes older or damaged runs with per-entry compatibility, readability, lock, and error information. `runs inspect` is an alias for `status`. Resume accepts runs with status `interrupted` or `paused_limit` and requires the matching interrupt ID. A crashed run can remain `running` with `active_lock: false`.

In the inspection response, `token_usage.last_step` is the most recent allocated executor step, and `token_usage.steps` includes earlier steps in order. `token_usage.run_total` sums known steps once per step ID and reports `scope: "executor_only"`. Review `completeness` alongside the counters. It is `complete` when all executor steps have usage, `partial` when some do, `unknown` when none do, and `none` when no executor step was allocated. `uncached_input_known` indicates whether uncached input could be derived for the observed usage. Reasoning tokens are part of output tokens. Fake Executor counts are simulated, and model usage from external `agy` roles requires separate reporting.

The run directory holds `run.json`, `trace.jsonl`, its lock, and any Eino checkpoint. Worktree runs also hold `checkpoints.json` and expose `workspace_spec`, the active `code_checkpoint`, and `delivery` when available in status and inspection. Each executor step has a separate `artifacts/step-NNN-<executor>` directory with `intent.json` and, after the attempt, `usage.json` when recorded. Preserve the privacy of raw logs and results, which can contain credentials. [Storage and checkpoint details](docs/architecture.md#filesystem-consistency).

## Output and exit codes

Structured commands write a single JSON response to stdout. Workflow diagnostics go to stderr with `[CSM]` for real executors and `[MOCK]` for simulated work. The transitive Sonic dependency may emit a startup warning about its Go 1.27 JSON fallback.

| Exit | Meaning |
| --- | --- |
| 0 | Workflow completed or the command succeeded |
| 1 | Invalid input, failed readiness check, or workflow or command error |
| 2 | Run aborted or exhausted a workflow, retry, or step budget |
| 10 | Waiting for an external response or Builder usage-limit resume |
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

The regular suite uses offline fixtures and a local Git CLI for worktree tests. The tagged commands above compile the optional Codex and Daphnis real smoke tests without running them. [Architecture](docs/architecture.md).
