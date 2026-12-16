# CSM

By default, CSM runs the Planner, Builder, Verifier, and Reviewer roles in a fixed Eino graph. All roles default to mock mode. Antigravity Desktop (`agy`) is the external Planner and can also act as the external Reviewer. The Fake Executor (`fake`) is the sole built-in executor and runs a simulated agent in a subprocess. The Verifier can run trusted local commands in command mode.

CSM M01.5 uses `StorageSchemaVersion = 13`, `GraphVersion = "csm-m01.4-v1"`, `SkillProtocolVersion = "m01.5"`, `instance.SchemaVersion = 3`, and plugin protocol `cepp/v2`. Schema 12 remains readable. Schemas 1–11 appear as incompatible in `csm runs list`.

## Experimental task plans

Use `csm run --plan plan.json --verify-spec checks.json --workspace "$PWD" --dry-run` to preview a Git-backed task graph. Remove `--dry-run` to dispatch. The host supplies trusted commands and the final review. Task plans use storage 14 (Plan v1) or storage 15 (Plan v2 with `resource_refs`) and graph `csm-task-plan-v1`. The single-Builder versions above stay unchanged.

Manage reusable skills, MCP declarations, rules, and instructions under `~/.csm/resources` (`--resources-dir` / `CSM_RESOURCES_DIR`) with `csm resources list|inspect|add|update|remove|prune`. Audit executor completeness read-only with `csm executors audit <name>`, enforce hard dispatch-layer turn caps across retries, rework, and executors with `--max-live-turns` / `--executor-max-turns` / `--budget-ledger`, and compute exact decimal token costs with `csm status --run-id <id> --rates rates.json`.

For a complete two-Builder Plan v2 example, see the [CSM skill](skills/csm/SKILL.md#experimental-multi-executor-plans). See the [executor release report](docs/executor-capabilities-resource-report.md) for version-specific limits and validation evidence.

See the [offline walkthrough](docs/orchestration.md), [development plan](docs/orchestration-plan.md) and [acceptance record](docs/orchestration-report.md).

Read the [execution and evidence contract](docs/runtime.md) for the write boundary, optional task fields, and frozen verifier inputs. Task plans dispatch on dependency readiness. Inspect `nodes`, `schedule_history` and `bindings.<id>.resolution.effective_permissions` in Core status. See the [runtime guide and forum regression](docs/runtime.md) for permission profiles, enforcement limits and timing comparisons.

## Use an installed executor

```sh
csm executors list --brief
csm run --dry-run --builder-executor "$name" --workspace "$PWD" --task "$task"
```

Remove `--dry-run` to execute after reviewing any warnings. Run includes the same checks, so preview is optional. Real Builders default to a managed worktree based on committed HEAD. Choose a command verifier for independent evidence. Use `--builder-model` or `--builder-effort` for exact requests, or save a preference in an instance. See the [usage skill](skills/csm/SKILL.md) for single-attempt budgets and delivery checks.

## Install or update

Use Go 1.27.2 or later. For an offline build, populate the local Go module cache with the dependencies in `go.mod` before building.

From the CSM checkout you want to use, install the CLI into a directory on the `PATH` used to launch `agy`.

```sh
mkdir -p "$HOME/.local/bin"
go build -buildvcs=true -o "$HOME/.local/bin/csm" ./cmd/csm
export PATH="$HOME/.local/bin:$PATH"
```

Sync the Antigravity plugin manifest and all three skills from the same checkout. Use `csm` to operate workflows, `csm-expand` to build CEPP v2 plugins, and `csm-maintain` to diagnose compatibility and make authorized repairs. The example uses `~/.gemini/config/plugins/csm` as the plugin directory. Use your configured Antigravity plugin directory if it differs.

```sh
csm_plugin_dir="$HOME/.gemini/config/plugins/csm"
mkdir -p "$csm_plugin_dir/skills/csm/scripts" "$csm_plugin_dir/skills/csm-expand/references" \
  "$csm_plugin_dir/skills/csm-expand/scripts" \
  "$csm_plugin_dir/skills/csm-maintain/references"
install -m 0644 plugin.json "$csm_plugin_dir/plugin.json"
install -m 0644 skills/csm/SKILL.md "$csm_plugin_dir/skills/csm/SKILL.md"
install -m 0644 skills/csm/scripts/estimate.py "$csm_plugin_dir/skills/csm/scripts/estimate.py"
install -m 0644 skills/csm-expand/SKILL.md "$csm_plugin_dir/skills/csm-expand/SKILL.md"
install -m 0644 skills/csm-expand/scripts/onboard.py "$csm_plugin_dir/skills/csm-expand/scripts/onboard.py"
install -m 0644 skills/csm-expand/references/sdk-and-research-guide.md \
  "$csm_plugin_dir/skills/csm-expand/references/sdk-and-research-guide.md"
install -m 0644 skills/csm-maintain/SKILL.md "$csm_plugin_dir/skills/csm-maintain/SKILL.md"
install -m 0644 skills/csm-maintain/references/diagnosis-playbook.md \
  "$csm_plugin_dir/skills/csm-maintain/references/diagnosis-playbook.md"
rm -f "$csm_plugin_dir/skills/csm-expand/references/executor-contract.md" \
  "$csm_plugin_dir/skills/csm-maintain/references/compatibility-checklist.md"
```

Use the same `PATH` in the shell or environment that launches Antigravity, then start a fresh `agy` session to load the skills. Run these checks in that environment after installation and after each update.

```sh
command -v csm
csm version
csm help --json
csm executors inspect fake
```

Confirm that `command -v` resolves the installed binary. Match `skill_protocol_version: "m01.5"` to the installed `csm` skill, and verify that help exposes `plugins`, `executors`, `instances`, `config`, and `runs`. Check the executor's capabilities before requesting sandbox or session features. For a local Git build, compare `commit` with `git rev-parse HEAD` in the checkout used for installation. Sync the CLI, skills, and references from the intended revision if they differ.

### Codex desktop and CLI

Use the same `csm` binary on the host PATH. With a Codex CLI that supports local
plugin marketplaces, run from the checkout with a new directory under an
existing parent. The installer copies the three shared skills, guides and onboarding script.
Keep the directory available while the marketplace is registered.

```sh
./packaging/codex/install.sh "$HOME/csm-marketplace"
codex plugin list --marketplace csm-local --json
```

Start a new desktop chat and ask CSM to list executors. The host handles any
external planning or review. Use separate `CSM_CONFIG`, `CSM_PLUGINS_DIR`,
`CSM_STATE_DIR` and `--instances-dir` paths for isolated tests. The Codex plugin
distributes skills only. It does not provision executor instances or credentials.

To uninstall or before staging an updated copy, run `codex plugin remove csm@csm-local`
and `codex plugin marketplace remove csm-local`. These commands leave CSM run
history and the original marketplace directory in place.

## Connect an installed agent

Ask the host to use [csm-expand](skills/csm-expand/SKILL.md) with the target CLI, required capabilities, and any cost or isolation constraints. Both hosts use the same workflow. Its Python 3 helper handles discovery and binding reuse, offline staging, one authorized acceptance attempt and verified publication. Each phase is a separate command. Only acceptance may contact a model. The host fills gaps in the [minimum contract](skills/csm-expand/references/sdk-and-research-guide.md#minimum-contract) and keeps target-specific code outside CSM. The guide also covers invoking the CLI directly without Python.

Optional features can stay disabled. A fresh session or plain text output can be sufficient. Check required workspace tools, authentication and isolation before spending quota. Report any limits on enforcement. A configuration-only startup test must identify a real tested file and discloses reduced coverage.

## Discover the CLI

```text
csm
├── ping
├── version
├── help [--json] [command [subcommand]]
├── plugins
│   ├── list
│   ├── inspect <name>
│   ├── verify <name>
│   ├── install --from <package>
│   └── remove <name>
├── executors
│   ├── list
│   ├── inspect <name>
│   ├── check <name>
│   └── verify <name> [--mode <offline|live>] [--timeout <duration>] [--step-timeout <duration>]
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

`csm` with no arguments and `csm ping` both print `{"status":"ok","name":"CSM"}` and exit 0. Use `csm --help`, `csm -h`, or help for a specific command such as `csm executors check --help`. Use `csm help --json` for the complete command and configuration contract or `csm help --json run` for a single command. See [the Go SDK guide](sdk/go/README.md) and [CEPP v2 protocol](docs/cepp-v2.md) for plugin implementation details. Help describes flags, types, defaults, required values, examples, and exit codes.

## Configure executor defaults

CSM reads configuration from `--config`, then `CSM_CONFIG`, then `~/.csm/config.json`. The top-level `default_model` and `default_effort` apply to new runs when the instance and workflow flags leave them unspecified. CSM rejects the old `builder_model` and `builder_effort` keys. A missing default file uses built-in defaults. Start with `csm config init`, which creates a private template and refuses to replace an existing file. Executor registry entries define their configuration sections and flags. CSM rejects settings for unregistered executors. Top-level `model` and `effort` in user-supplied executor JSON are reserved. Move those preferences to instance policy, global defaults or the corresponding run flags before launching new tasks. Saved execution snapshots remain unchanged.

```sh
csm config init
csm config show
csm config validate
csm executors list
csm executors inspect fake
csm executors check fake --workspace "$PWD"
```

Use `csm config show` to see the resolved paths, sources, and non-sensitive settings. Use `csm config validate --config <file>` to check the JSON and supported settings. Configuration errors identify the selected file and unknown keys. Discover config keys with `csm help --json`.

The launch environment supplies credential-free proxy settings by default. For a legacy override, add a top-level `proxy` object to `~/.csm/config.json`. All four fields are optional and appear in config show and validate when set.

```json
{
  "proxy": {
    "http_proxy": "http://proxy.example:3128",
    "https_proxy": "http://proxy.example:3128",
    "all_proxy": "socks5h://proxy.example:1080",
    "no_proxy": "localhost,127.0.0.1,.internal.example"
  }
}
```

Use credential-free `http`, `https`, `socks5`, or `socks5h` URLs and comma-separated bypass entries without whitespace. CSM forwards the configured uppercase and lowercase proxy variables for `csm run`, `csm executors verify --mode live`, and `csm executors check --live-auth`. Network access defaults to open for new real plugin tasks unless restricted. Tools can share this transport.

## Verify an executor environment

Start with `csm executors verify <name> --mode offline`. Offline checks catch missing startup fixtures in G2 and conflicts between instance and run resources in G8. Inspect the report on exit 1. For non-simulated plugins, `failed_gates: []` can accompany runtime gates marked `unverified` and `summary.ok: false`.

Local `check` and offline verification make no model calls. An authorized `check --live-auth` uses at most one no-tools challenge and never grants full approval. Explicit credential rejection invalidates the matching approval. Timeouts and request limits on the challenge do not revoke it.

For a real executor, full live acceptance shares one turn across independent canary, tool, layer and authentication checks. At most one additional turn checks continuation or native ambient authentication. The Host tests fresh session allocation and lock-aware cleanup locally. A turn may contain several upstream requests. When the adapter declares `provider_request_limit`, it must enforce at most five upstream requests on the combined turn and one on the additional turn. A report with `provider_request_limit=0` has no adapter-enforced bound. Check authorization and cost before invoking an unbounded CLI. Use `--timeout` for the overall deadline and `--step-timeout` for each turn. The per-turn defaults are 90s live and 15s offline.

```sh
csm executors verify "$name" --mode live --timeout 15m --step-timeout 90s
```

On macOS the Host protects the real `~/.codex` against writes by CEPP plugins and descendants, including control calls. G3 skips whole-tree comparison for that protected directory while retaining synthetic state, selected credentials and other declared paths. A legacy native plugin can fail the local composition probe with exit 71. Keep the existing installation intact and verify a separate candidate with compatible ownership.

The [sandbox decision table](skills/csm-expand/references/sdk-and-research-guide.md#sandbox-ownership) distinguishes native, host and configuration-only isolation. Use the onboarding helper's `--isolation` argument to require a particular owner. The macOS host sandbox restricts control writes to private scratch. Execution permits private session and step state plus workspace edits in `workspace-write` mode, excluding root-level `.git`, `.codex` and `.agents`. Read access outside the workspace remains possible. Direct networking is off by default. Explicit proxy settings must point to loopback with a port. Tools share those exceptions. Explicit tool network access opens networking. Tasks requiring native enforcement or guaranteed tool network isolation reject this backend.

G3 checks declared protected paths in the synthetic home with full SHA-256 content and mode snapshots for regular files. Live verification also fully hashes declared and selected real auth state. The real protected tree uses SHA-256 and metadata for files up to `256 KiB` within a `64 MiB` content budget, and metadata fingerprints for larger or over-budget files. Required auth state gets full hashing regardless of the budget. The report includes file counts for both tiers and the observable snapshot window. A traversal limit or unreadable entry leaves `real_host_protected_tree` unverified and blocks `summary.ok`. Unexpected mutations fail G3. Authorized native refresh can exempt changes only within declared auth state paths when the adapter also supports native refresh. Failure details such as `failure_kind`, `stderr_tail`, `snapshot_error`, and `probe_output_error` are available in the report after scratch cleanup.

Adapter authors can use `cepp.StagePackage` for private package staging and `auth.RedactingWriter` to release safe bytes immediately during streaming. See the [Go SDK guide](sdk/go/README.md).

### Publishing a candidate

Install the package in a private scratch plugin store. Run offline checks and one authorized live verification there with the intended configuration and authentication selection. Publish using `csm plugins install --verified --from "$scratch/plugins/$name"`. Add `--upgrade` to replace an installed version. The installer rechecks the package, handshake and CLI digest, and transfers passing evidence under the destination lock. Create persistent instances only after successful publication. A paused quota checkpoint protects its pinned plugin against replacement and removal.

The latest diagnostic report remains in `.verifications/<name>.json`. Earlier decisions are indexed by the plugin, CLI identity, effective configuration and authentication selector. Equivalent configurations share evidence. A clean offline inspection preserves live approval while a failed gate blocks that binding. Credential values are never part of the index. Use local readiness to detect missing credentials. A model override can still be unavailable to the account. A `model_unavailable` result requires reviewing the selected model, without automatic model switching or retry.

## Builder CLI compatibility

`executors inspect` and `instances inspect` show the adapter's static `version_support`. The corresponding `check` commands run an isolated version probe on an available executable and attach a `cli_version` report with the resolved binary path, SHA-256, version, compatibility status, and diagnostic. CEPP readiness uses local probes. Explicit `--live-auth` checks only authentication. Use `verify --mode live` for full acceptance. Run listing, `version`, and `help` skip executor probes. `status` and `runs inspect` use local Git for attached worktree integrity checks and skip executor probes.

| Status | Meaning and behavior |
| --- | --- |
| `verified` | The exact version matches the adapter's verified list and passes its compatibility rules. Readiness and new runs accept it. |
| `unknown` | The probe returned a valid SemVer without a verified match. Readiness rejects it. A new run accepts it only with explicit `--allow-unverified-cli` authorization. |
| `incompatible` | The version matches an exclusion or falls below the supported minimum. Readiness and runs reject it. |
| `probe_failed` | The executable or version command failed, timed out, or returned invalid output. Readiness and runs reject it. |

CSM compares minimum versions by SemVer 2.0.0 precedence. For example, `1.2.3-alpha.2` precedes `1.2.3-alpha.17`, and both precede `1.2.3`. Verified entries match the full parsed version, including prerelease and build metadata. Use `csm-maintain` to assess a new version against the exact installed binary.

CSM pins the version output, resolved path, binary SHA-256 for external CLIs, and any per-run authorization in `builder_cli_version`. `status` and `runs inspect` read the saved pin. The opt-in belongs to the individual run and the exact CLI it recorded. CSM rechecks that pin before any resume that can invoke the Builder and before each Builder step.

The pre-launch check leaves a time-of-check to time-of-use (TOCTOU) window between the probe and `execve`. The binary or other execution inputs can change in that window. The version snapshot does not constitute an immutable execution environment snapshot.

## Manage executor instances

Create named instances to save separate configurations for the same executor.

```sh
csm instances create --name dev --executor fake --sandbox-mode none
csm instances list
csm instances inspect dev
csm instances check dev --workspace "$PWD" --preflight=false
csm run --task "Add a health check" --builder-instance dev --workspace "$PWD"
```

Instances live under `~/.csm/instances/<name>/`. Pass `--instances-dir <directory>` to use a different root. `instances create` accepts `--model`, `--effort`, `--idle-timeout`, `--sandbox-mode`, `--approval-mode`, `--network-access`, `--session-action`, `--require-native-sandbox`, and `--require-network-isolation`. Current definitions use schema `3`. Schemas `1` and `2` appear as invalid and fail on inspection or use. Store only auth environment variable names or file references in the definition. `instances remove dev` checks the run directory selected by `--state-dir`, `CSM_STATE_DIR`, or the default and refuses to remove an instance referenced by an actively locked run.

Managed skills require an executor that supports them. For those executors, `--skills-dir <directory>` imports and enables skills during instance creation. Each skill needs a `SKILL.md` with YAML `name` and `description` frontmatter. CSM snapshots enabled skills into the run directory and verifies their digests. Fake rejects managed skills.

Use `--mcp-file <file>` to attach a schema v1 `mcp.json` declaration. It supports `stdio` and `http` server descriptions and environment variable names in `env_vars`. Credential values and URLs with embedded credentials are rejected. Fake accepts MCP declarations for inspection and rejects requests to enable MCP execution.

When starting a run, mandatory executor security policy takes precedence over explicit CLI settings, the instance definition, global config defaults, and executor defaults in that order. Workflow commands use role-specific flags such as `--builder-instance`, `--builder-model`, `--builder-effort`, and `--builder-session-action` where supported. `--builder-instance` selects the executor and implies executor mode. CSM saves the effective configuration, auth references, and SHA-256 resource manifest before starting the graph. Resume reads those run-local snapshots even after the original instance changes or is removed. Integrity failures prevent resume.

## Executor output

Executors and instances are role-independent. An adapter can request structured output through `ExecuteRequest.OutputSchema` and read unverified text or JSON from `ExecuteResult.Output` (`AgentOutput`). Layer 1 checks that the output is one bounded JSON value. Layer 2 checks it against the caller's schema. Layer 3 applies role-specific rules in the adapter, such as requiring a non-empty Builder summary and interpreting the Builder's status. Executors without schema support can return text when the caller permits it.

`OutputSchema` governs output format only. Sandbox and network isolation require separate enforcement. Use the Verifier and independent review to substantiate the Builder's claims.

## Start and resume a run

Select a workspace with `--workspace`. Fake and mock Builders default to `direct`. Fake supports explicit `--workspace-mode worktree` on a Git repository with at least one commit. Mock Builders reject worktree mode.

With Git on `PATH`, CSM creates `<run_dir>/worktree` on branch `csm/<run_id>` from the source repository's committed `HEAD`. CSM leaves the source checkout's files and index alone. If that checkout is dirty, CSM warns on stderr and reports `main_repo_dirty_at_start` and `main_repo_dirty_count`. The new checkout starts with committed content. Worktree creation requires a committed `HEAD`.

Use the mock workflow to exercise graph behavior or Fake to exercise the Builder subprocess.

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

To use a Fake Builder instance with external `agy` roles, select the workspace and role modes on the initial run.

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

Private reports are SHA-256 checked and bind the attempt to its plan version, command set, and, in worktree mode, to its checkpoint and commit. A detected verification mutation fails with `verification_worktree_mutated` and preserves the checkout and report without using a repair attempt. Pre/post checks cannot continuously observe immutability. Ignored files, temporary changes, external paths, and processes that escape their process group may go unobserved. On macOS, Git-bound verification limits file writes to private HOME and TMPDIR. Direct mode and other platforms retain process hygiene only. Tests can access host files and the network.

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
go vet ./...
go build ./cmd/csm
```

The regular suite uses offline fixtures and a local Git CLI for worktree tests. The CLI tests inject a non-simulated executor to exercise real subprocess behavior with controlled fixtures. [Architecture](docs/architecture.md).

## Optional CSM Monitor

The read-only MCP App lists the 30 newest compatible runs. For task plans, select a DAG node or timeline bar to inspect waits, attempts, resource bindings, permissions, usage and delivery evidence. Set `CSM_MONITOR_RATES` on the server to a trusted rate card path to include Core cost estimates. Fixed workflows retain role and trace replay. It polls every five seconds
while visible and stops polling during replay. A running workflow can have only
a previous committed trace. The panel never infers uncommitted steps.

Use Node 20+, npm and the installed CLI on PATH. Build from the repository root.

```sh
npm --prefix monitor ci
npm --prefix monitor run build
npm --prefix monitor test
node monitor/dist/server.mjs --snapshot RUN_ID > monitor-snapshot.html
```

The optional snapshot contains the selected run's display data only. Treat identifiers, permission scopes, resource names and delivery metadata as private. Open it locally
for offline replay. The MCP App uses the same CSM environment as its server.
Set CSM_STATE_DIR for the host process when working with another state root.

- **Codex**. Follow the uninstall steps above for an older csm-local package,
  then run `./packaging/codex/install.sh "$HOME/csm-monitor-market" --monitor`
  with a fresh directory. Keep the marketplace and Node installation available.
  In a new chat request `open_csm_monitor`. Display depends on host support for
  local MCP Apps. The tool also returns a text summary.
- **Antigravity**. Add the following to the plugin directory created by the
  Antigravity install steps, then reload the plugin. The host expands PLUGIN_ROOT
  and can open CSM Monitor via its side panel menu.

```sh
mkdir -p "$csm_plugin_dir/monitor/dist"
cp monitor/dist/server.mjs monitor/dist/monitor.html "$csm_plugin_dir/monitor/dist/"
cp monitor/mcp_config.json "$csm_plugin_dir/mcp_config.json"
```

Uninstalling the optional Antigravity surface only requires removing these
three copied files. Preserve any existing server entries when integrating with
a custom mcp_config.json.

## Transport across processes

Schema 13 binds a validated, credential-free proxy selection to the private Builder snapshot. An empty object records direct transport. A resumed Builder uses that snapshot even after global defaults change. Status discloses enabled state and consistency only.

Schema 12 has no transport snapshot. For a real Builder, `transport_unknown` leaves the interrupt pending. Add `--confirm-transport-from <original-config.json>` to the same resume command only when the original proxy selection is known. Use a file containing `{}` to explicitly confirm no proxy. Only proxy fields are imported. Migration and the transition to running share one locked metadata publication. Approval and abort require no confirmation or target probe. Keep matching plugins and CLI binaries available for unfinished runs.
