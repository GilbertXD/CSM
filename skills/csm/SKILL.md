---
name: csm
description: Operate CSM workflows through the CLI, act as the external Planner or Reviewer, and inspect executor readiness, saved runs, and Git delivery.
---

# CSM

Current plugin protocol: `cepp/v2`.

## Experimental multi-executor plans

Check `csm version` for `task_plan_graph_version` equal to `csm-task-plan-v1`. Plan v1 uses `task_plan_storage_schema_version` equal to 14. Plan v2 uses `task_plan_v2_storage_schema_version` equal to 15, and Plan v2 with `revalidate_with` uses `task_plan_revalidate_storage_schema_version` equal to 16 so older CLIs cannot mis-deliver unvalidated candidates. Confirm the selected schema in the dry run. The fixed-workflow instructions below apply to the default single Builder. Use `csm instances update dev --description "Go developer"` to edit an existing preset. Edits affect future selections.

For a trusted Git workspace, preview with `csm run --plan plan.json --workspace "$PWD" --verify-spec checks.json --dry-run`. Inspect bindings, dependency edges, limits and both levels of budgets. Static groups are a preview. Use `nodes`, `attempts` and `schedule_history` to inspect actual scheduling. The host owns the plan and command file. Never take commands from Builder output. Use version 2 for registered resources, or version 1 without resource references. Choose one instance or executor per worktree Builder, explicit join nodes, a command Verifier and an external Reviewer. Remove the preview flag only within the approved dispatch and cost limits.

For an external plan, start with `csm run --plan external --task "Goal and acceptance criteria" --run-id "$id" --workspace "$PWD" --verify-spec checks.json`. Submit the plan at `plan_required`. Mirror known file ownership in each Builder's `outputs`. Every listed path must exist at handoff and all changes must stay within the list. A trailing slash covers a directory. Declare complete upstream artifact dependencies in `inputs` when known. Omitted inputs bind the whole upstream commit. Omitted outputs leave ownership to the task description. Keep caches out of deliverables and use Python `-B` for checks. For a Plan v2 Builder with explicit `inputs`, `outputs`, and upstream `depends_on`, add `revalidate_with: ["<check-id>", ...]` only when those trusted checks cover the upstream-downstream interface on the same downstream verifier source (after zero or more joins) and stable contracts/checks are protected in `verification.global_paths`. Retained candidates are replayed onto the new upstream base, re-verified on the new integration commit before entering `review_required`, and fall back to normal rebuild whenever global paths, unmapped files, bindings, or plan revisions change. For `plan_challenge`, inspect the challenge and current plan, correct a real conflict with a budgeted replan or reject a mistaken interpretation with evidence. Reverify the resulting commit before approval.

Start with a short task and the selected executor or instance. Builder workspace defaults to worktree. Add optional strings `interfaces`, `self_check` and `completion` only when they help. Use explicit inputs and outputs for retention. The Planner sets handoffs and delivery criteria. Builders implement and check their scope. Command Verifiers run pinned checks. External Reviewers assess the verified commit and request specific changes. The host retains final acceptance.

Use the default execution boundary. Keep global `permissions` as a ceiling. Legacy `--permissions` and `--builder-permissions` narrow access. A weak executor needs explicit user authorization for that run and name via `--allow-weak-isolation <name>`. Never supply it on the Planner's own initiative. File reads and network access can expose data. Use trusted workspaces.

Run snapshots include absolute script arguments with supported extensions. Mark other absolute file arguments using `input_args` (zero-based argv positions). Use tracked relative paths for multi-file checks. Resubmit the verification spec on replan to adopt new external inputs.

The same check ID must appear in the trusted command file, `verification.checks` and the verifier node. A join uses `kind` without `role`. Only the verifier specifies `checks`. A reviewer sets `executor` to `external`. This example uses a trusted `checks.json` containing `[{"id":"both","kind":"custom","argv":["ls","left.txt","right.txt"]}]`. Replace the instance names, tasks and check with the actual acceptance criteria. Add `resource_refs` only on selected Builder nodes.

```json
{
  "version": 2,
  "max_parallel": 2,
  "budgets": {
    "run": {"max_attempts": 3, "max_replans": 0},
    "per_task": {"review_repairs": 1, "verify_repairs": 0, "protocol_retries": 0, "env_retries": 0}
  },
  "verification": {"checks": [{"id":"both"}]},
  "tasks": [
    {"id":"left","role":"builder","instance":"dev","task":"Write left.txt","outputs":["left.txt"],"workspace":"worktree"},
    {"id":"right","role":"builder","instance":"dev","task":"Write right.txt","outputs":["right.txt"],"workspace":"worktree"},
    {"id":"merge","kind":"join","depends_on":["left","right"]},
    {"id":"verify","role":"verifier","depends_on":["merge"],"checks":["both"]},
    {"id":"review","role":"reviewer","executor":"external","depends_on":["verify"]}
  ]
}
```

At exit 10 read the current interrupt with `csm status --run-id "$id"`. Inspect `csm runs diff --run-id "$id"` and `csm runs verification --run-id "$id"` before reviewing. Use `csm resume --run-id "$id" --interrupt-id "$pause" --decision revise --target api --summary "API contract mismatch" --feedback "Restore the required field"` for a targeted revision. Use a fresh interrupt ID for approval. Check full coverage, the final commit and verified commit, report hashes, per-task attempts and executor usage completeness. Stop on uncertain effects. Keep the same state and plugin roots throughout.

### Task skills and managed resources

1. Search CSM first with `csm resources list` and `csm resources inspect <id>`. Use the selected store (`~/.csm/resources` by default, configurable via `--resources-dir` or `CSM_RESOURCES_DIR`).
2. Reuse a suitable registered version directly. Its import path is provenance only. Skip native Executor skill discovery, upstream downloads and reinstallation on a match unless the user requests a source or update check.
3. If missing, stage the requested skill from its trusted upstream or a user-supplied source in a temporary directory. Inspect it and register the skill directory with `csm resources add --type skill --name <name> --from <path>`. Use an explicit versioned update for an existing resource when authorized.
4. Bind the selected version only to the intended Builder tasks. Check `task_resources` and `bindings` for the expected names and pinned digests, including on unrelated tasks. Distinguish resource binding from an observed skill read when reporting usage.
5. Keep task skills out of permanent Executor and Instance directories unless the user explicitly requests persistent installation. Leave existing installations untouched.

In Plan v2 (`version: 2`, persisted as task plan schema 15), bind registered resources on Builder nodes via `resource_refs: [{"id":"skill/api-review","version":1}]`. Plan v1 strictly rejects `resource_refs`. Single-Builder runs accept repeatable `--resource-ref <id>[@<version>]` and `--resources-dir <dir>`. Legacy `skills` / `skills_dir` / `mcp_file` fields remain supported for transition. Inspect merged names and pinned digests in `task_resources` and `bindings`. Use the supported map in the brief list. Query the full audit only when needed. Reuse registered versions without upstream downloads. Do not demand proof of tool use. Preview does not establish MCP connectivity.

Register other local resources with `csm resources add --type <type> --name <name> --from <path>`. MCP files use `{"schema_version":1,"servers":{"<name>":{"transport":"stdio","command":"...","args":[...]}}}`. Update with `csm resources update <id> --from <path> --if-version <n>`, preview/remove visibility with `csm resources remove <id>`, and preview/reclaim unreferenced objects with `csm resources prune`.

Use `usage_summary` (four levels: `attempts`, `by_task`, `by_executor`, `run_total`) alongside legacy `usage_by_task` and `usage_by_executor`. Pass `--rates prices.json` (`{"version":"...","rules":[{"id":"...","provider":"...","model":"...","effective_from":"YYYY-MM-DD","currency":"USD","unit_tokens":1000000,"uncached_input":"...","cached_input":"...","cache_write":"...","output":"..."}]}`) to `csm status --run-id "$id" --rates prices.json` for CSM's built-in exact decimal cost report (`cost_report`), or pipe to `python3 "$skill_dir/scripts/estimate.py" prices.json` (which accepts both unified rate cards and legacy `per_million` price tables). Report partial estimates with their coverage (`executor_only`, `workflow_coverage`, per-currency subtotals). Never treat missing usage as zero or fabricate totals for subscription/local models.

Enforce hard dispatch-layer turn quotas across retries, rework, resumes, and multiple executors via `--max-live-turns <n>`, `--executor-max-turns <name=n,...>`, and `--budget-ledger <file>` (also supported via `CSM_MAX_LIVE_TURNS`, `CSM_EXECUTOR_MAX_TURNS`, `CSM_BUDGET_LEDGER` on `run`, `resume`, `executors verify --mode live`, and `executors check --live-auth`). Use the same explicit absolute ledger path on every run and resume when sharing a cap. The automatic run-local ledger only applies when no custom path was used. A turn counts a Builder dispatch, which may involve multiple upstream requests. Over-budget dispatches fail closed with `request_budget_exhausted` before spawning the executor subprocess.

## Choose and run

Use `csm executors list --brief` to select a real executor by its task summary. Treat limits and last verification as historical evidence. If a task names the executor, use it directly. Work in a Git repository with a committed HEAD. A standard run creates a separate worktree. Deliver the branch, verified commit and diff. The source checkout stays unchanged.

```sh
csm run --builder-executor "$name" --workspace "$PWD" --task "$task" \
  --verifier-mode command --verify-cmd "$check" \
  --max-env-retries 0 --max-protocol-retries 0 --max-rework 0 --max-replans 0
```

Pass one complete command string per `--verify-cmd`, e.g. `--verify-cmd "grep -Fxq 'Ready for review' CHANGELOG.md"`. Repeat the flag for independent checks. Use literal arguments. Never interpolate command substitutions, pipes or redirections into checks. Your shell can evaluate them before launch and freeze an unrelated result into the plan. Run a program that reads the file at verification time, such as `--verify-cmd "awk 'END {exit (NR != 1)}' CHANGELOG.md"` for a line count. For arguments with shell metacharacters use **instead** `--verify-spec '{"id":"content","kind":"custom","argv":["grep","-Fq","A & B","CHANGELOG.md"]}'`. In worktree verification, **HEAD already contains the change**. Capture the original commit or bytes before launch if comparing against the base. Keep plans and temporary files outside the source checkout.

Use `--dry-run` to validate complex arguments before launch. A local argument rejection with no run, steps or dispatch can be corrected. An external Planner pause precedes the first Builder attempt. When an executor is required, never substitute a host edit or commit. If blocked, preserve the evidence and report the blocker.

Use a trusted check appropriate to the task. For a single paid attempt keep the four limits above, even on worktrees. One attempt may involve several provider requests. Never repeat an uncertain dispatch. Use `--planner-mode external` when you are the Planner, and follow the interrupt instructions below. Keep CLI-locked verification commands out of your plan unless adding distinct checks. For exit 10, read the interrupt before acting.

Leave model and effort unspecified unless requested. Use `--builder-model` and `--builder-effort` for exact overrides. Read `effective` and `warnings` on the initial response, including a Planner pause. A fixed model can be supplied by the adapter. Unsupported global effort can be omitted with a warning. Never clear an explicit request to work around a rejection.

For diagnosis, add `--dry-run` to the run or use `csm executors inspect <name>`. Read `blocker`, `deferred_checks`, and `unchecked`. Check an instance with `csm instances check <name>`. Both check commands accept unprefixed policy options. Refresh a stale binding locally with `csm executors inspect <name> --refresh-policy` or `csm instances inspect <name> --refresh-policy` for the matching selection. These commands require no model calls. A local refresh cannot authorize paid execution.

## Verify the installed CLI

For installation checks, run `csm version`. This skill expects `skill_protocol_version: "m01.5"`, storage schema `13`, and graph `csm-m01.4-v1`. Confirm that help includes `instances`, `config init`, and `runs checkpoints`. Check the executor and capabilities needed for the task in the registry-backed discovery output. If the CLI and skill are out of sync, use `command -v csm` to identify the active binary. Install or update the CLI and plugin from the same CSM checkout or release using its README. Recheck the protocol and, for a Git build, compare the reported commit with the checkout used for installation.

- Use `csm help --json` to discover commands and config keys. Use `csm help --json <command> [subcommand]` or `csm <command> [subcommand] --help` to check exact arguments and flags.
- The simulated `fake` is the sole built-in executor. Use `csm executors inspect fake` for capabilities, sandbox defaults, effective settings, and local prerequisites. Use `csm config show` to see selected paths and configuration sources and `csm config validate` to diagnose a config file.
- Do not read CSM source or inspect binary strings to guess CLI options. Use the installed CLI's help and inspection responses.
- Capture stdout, stderr, and exit status separately. Parse structured commands as JSON even when they exit nonzero. Use the error code and diagnostics when available.

Executor and instance inspection expose declared `version_support` and the current binding status of any saved verification. Use `csm executors check <executor> --workspace <directory>` or `csm instances check <name>` for local readiness. These commands probe an available binary and report a structured `cli_version` check. Only `verified` passes. Inspect the reason and hint for `unknown`, `incompatible`, or `probe_failed`. Local readiness reports `live_auth_verified: false`. Use `csm executors verify <executor>` to save a verification record bound to the plugin, CLI, configuration, and auth selection. Local `check` and offline verification make no model calls. An authorized `check --live-auth` uses at most one no-tools challenge and never grants full approval. Explicit credential rejection invalidates the matching approval. Timeouts and request limits on the challenge do not revoke it. Reuse a passing binding for the same CLI, configuration and authentication selector. Leave model selection to the CLI by default. Report `model_unavailable` without silently switching models. With `verify`, `--timeout` sets the overall deadline and `--step-timeout` sets the per-turn budget (`90s` live or `15s` offline by default). Idle timeout is independent.

## Discover and verify plugins

Use `csm plugins list` and `csm plugins inspect <name>` to discover installed CEPP v2 plugins. `csm plugins verify <name>` checks the installed package. Install with `csm plugins install --from <package>` and remove with `csm plugins remove <name>` when requested. Use `--plugins-dir` for a separate store. For a new CLI, use `csm-expand` to discover and reuse local bindings, check the minimum contract and stage a standalone adapter. Its helper separates offline work, authorized acceptance and publication. Leave unknown optional features disabled. Use `csm-maintain` for an existing plugin that needs repair.

Non-simulated plugins must declare at least one `VerifiedVersions` SemVer for installation and pass live verification for runtime acceptance. `csm executors verify <name> --mode offline` checks fixtures and may exit 1 with `failed_gates: []`, unverified runtime gates, and `summary.ok: false`. In live verification, G3 checks synthetic protected paths and real auth state with full content hashes for regular files and reports content-hashed and metadata-only counts for the real protected tree. A limit or unreadable entry leaves the protected-tree check unverified, and `summary.ok` is false. A failed gate blocks the matching binding. Check the effective binding separately from the last diagnostic report. Inspect `host_observed` and `limitations` for diagnostics.

## Select an executor instance

Use `csm instances list` and `csm instances inspect <name>` to select an existing configuration. Use `csm instances check <name> --workspace <directory> --preflight=false` for offline readiness. For a new instance, use `csm instances create --name <name> --executor <type>` with the requested settings. Policy flags are `--model`, `--effort`, `--idle-timeout`, `--sandbox-mode`, `--approval-mode`, `--network-access`, `--session-action`, `--require-native-sandbox`, and `--require-network-isolation`. Instance definitions default to `~/.csm/instances/<name>/`. Use `--instances-dir` when a different root is requested. The current instance schema is `3`. Schema `1` and `2` definitions are listed as invalid and rejected on inspection and use.

Use `csm config init` to create a global defaults file when needed. It refuses to overwrite an existing file. Use `default_model` and `default_effort` in `config.json`. The loader rejects `builder_model` and `builder_effort`. Keep `model` and `effort` out of executor configuration objects. Apply Builder-specific overrides with `csm run --builder-model` and `--builder-effort`. Resume uses the pinned run settings and accepts `--builder-session-action` for the invocation.

Credential-free proxy settings come from the launch environment by default. The legacy top-level `proxy` object overrides them. Set the applicable `proxy.http_proxy`, `proxy.https_proxy`, `proxy.all_proxy`, and `proxy.no_proxy` values, then run `csm config validate`. Proxy URLs must be credential-free. Tool network restrictions still apply.

Existing Instance presets may include `skills/<skill-name>/SKILL.md`. CSM assembles these with task resources into a Run-local snapshot for supported executors. Store auth selectors as environment variable names or local file references. Read the declared MCP server names and runtime support in `instances inspect` before enabling managed MCP. Use `csm instances remove <name>` with the applicable state root when asked to remove an instance. CSM checks for actively locked runs.

## Start or find a run

Use the same state directory across processes. Resolution order is `--state-dir`, `CSM_STATE_DIR`, then `~/.csm/runs`. Use `csm runs list --status interrupted` to find pauses and `csm runs inspect --run-id <id>` to read a run and its saved `builder_cli_version` and `builder_plugin`. `csm status` accepts the same flags. A crashed run can remain `running` with `active_lock: false`. Resume an interrupted run using its current interrupt ID and its pinned run settings. Instance edits or removal leave that snapshot independent. Integrity errors block resume. Run directories for schemas `1` through `11`, including P7c (`csm-p7c-v1`) and M01.1 (`csm-m01-v1`), stay on disk and appear in `runs list` with `compatible: false`. The `status`, `runs inspect`, `resume`, and `runs recover` commands reject those runs. Start a new run for the current protocol.

The workflow has fixed Planner, Builder, Verifier, and Reviewer roles. The current host (Antigravity Desktop or Codex) handles external planning and review. To assign a named Fake instance to the Builder and use the host for both external roles, select the existing workspace and keep the resulting run ID.

```sh
csm run --task "Implement the requested change" --run-id feature-run \
  --planner-mode external --builder-instance dev --workspace "$PWD" \
  --reviewer-mode external
```

Replace `dev` with the selected instance name. Use only the external role modes the user requests. Omitted roles default to mock. Choose `--builder-executor fake` for simulated subprocess work, or use `csm run --task <requirement>` for a wholly mock workflow.

Fake and a mock Builder default to `direct`. Fake accepts explicit `--workspace-mode worktree` on a repository with a commit, and a mock Builder rejects it.

CSM creates `<run_dir>/worktree` on `csm/<run_id>` from the source repository's committed `HEAD`. Worktree mode requires Git and a committed base. CSM warns on stderr about source edits and records `main_repo_dirty_at_start` and `main_repo_dirty_count`. The new checkout contains the committed files. A Git worktree provides a separate checkout and shares Git data. It provides no OS sandbox, and executors with host access can still read and write source and host files.

An executor run requires a verified CLI by default. If the user explicitly authorizes the detected `unknown` version for this run, pass `csm run --allow-unverified-cli`. CSM pins the authorization to the run's observed version, resolved path, and binary SHA-256. `incompatible` and `probe_failed` always block the run. Use `csm-maintain` to diagnose compatibility.

## Interpret executor output

Executors and instances are role-independent. An adapter can request a response format with `ExecuteRequest.OutputSchema`. The Executor returns text or structured JSON in `AgentOutput`. CSM checks JSON format first, checks the caller's schema second, and applies role-specific rules such as Builder status and summary in the role adapter third. The schema governs output format only. Check sandbox and network enforcement separately, and use independent evidence for unverified Builder claims.

## Select verification commands

Use `--verifier-mode command` when the workflow should verify code with trusted local commands. Supply repeatable `--verify-cmd 'go test ./...'` flags or `--verify-spec checks.json` with a JSON command object or array. Each command has `id`, `kind` (test, lint, build or custom), and `argv` (a string array), with optional `workdir`, `timeout_ms`, `allow_skip`, and `env`. Set `--verify-timeout` for the default per-command timeout. Commands execute directly through argv. Shell entrypoints, shell operators in command shorthand, unsafe Go flags, and credential environment variables are rejected.

An external Planner can add `verification_commands` to the plan. Use distinct IDs and keep the entire CLI-locked set on every replan. Never derive verification commands or evidence from Builder `commands_run`. Direct Go tests receive `-json` and `-count=1` after any leading workspace-contained `-C` or `--C`. The report includes the original and effective argv, test counts, and changed test files. A reported skip or zero overall Go tests triggers repair unless the command explicitly sets `allow_skip: true`. A package with no tests can coexist with packages that run tests. Anti-Skip observes reported behavior and cannot establish test coverage.

Command verification uses private home and temp directories with credential-filtered environment variables. On macOS Git-bound commands can write only to their private home and temporary directories. Other command modes retain observation only. Tests can access host files and the network. Worktree checks observe two boundaries and may miss ignored, temporary, or external files, and descendants that escape the process group. For `verification_worktree_mutated`, preserve the dirty checkout and report. CSM fails the run without cleaning, resetting, or consuming Verify Repair quota.

Command failure, command timeout, disallowed skip, and zero tests can trigger Verification Repair. Verification Repair starts a new Builder session by default. To request continuation, set `--verify-repair-session-action continue` when starting the run. This requires a saved session and Executor resume capability. Review Repair starts a new session unless explicitly overridden on the triggering `resume`.

## Respond to a pause

1. Read `interrupt` in the latest JSON result or `runs inspect` response. Use `interrupt.interrupt_id` from that pause and keep the run ID separate.
2. For `plan_required`, read the `planner_input`, including any previous plan and feedback. Produce a plan JSON object with a non-blank `summary`, at least one non-blank entry in `steps`, and any `acceptance_criteria`. Write the plan outside the checkout and submit it with `csm resume --run-id <id> --interrupt-id <id> --plan-file "$plan_path"`.
3. For `review_required`, read the `reviewer_input` and independent workspace evidence. For a managed worktree, use the saved `code_checkpoint` and `csm runs diff --run-id <id>` to inspect changes. Submit `--review-file review.json` with `decision`, `summary`, and optional `feedback`. You can also pass `--decision`, `--summary`, and `--feedback` to `resume`. Use `approve` to finish, `revise` to rework the current plan, or `replan` to request a new plan.
4. Follow each new pause with its own interrupt ID. For a rejected response, re-read the pause before retrying. Use a dedicated `resume --abort` invocation with the run and interrupt IDs when asked to abort.

Submitting a plan or choosing `revise` or `replan` requires the pinned CLI version and binary, including the recorded SHA-256. A version, path, or digest change, an incompatible version, or a failed probe blocks resume before CSM writes run state. A prior opt-in applies only to the exact pinned CLI. Approval and abort skip the executor version probe. Managed worktree approval still requires the expected clean checkout. To discard a paused worktree run, abort it first via `resume --abort`, then run `csm runs cleanup`.

To roll back code when replanning, pass `--rollback-to base` or `--rollback-to cp-001` with a `replan` decision. Use `csm runs checkpoints --run-id <id>` to find active targets. Rollback resets the managed checkout before planning, marks superseded checkpoints `rolled_back`, and preserves plan history, quotas, trace events, step counts, and resume counts.

Every executor build starts a fresh session by default. For requested continuation, pass `--builder-session-action=continue` on the resume that triggers the next Builder step. It requires a saved session and an executor with session resume capability. For a failed attempt, inspect `error.diagnostics` for the exit code, redacted stderr, session, and private artifact paths.

## Review and clean up Git delivery

Leave commits, branch changes, resets, and worktree management to CSM during the run. A Builder Git history or checkout change can fail the run with `git_state_violation`. For an integrity error, report the CLI error and preserve the saved run and Git state for diagnosis.

Read `delivery.branch`, `delivery.final_commit`, `delivery.worktree_clean`, and the cumulative `delivery.diff_stat` for a completed worktree run. The Mock Verifier reports `code_verified: false`. For Command Verifier delivery, confirm `code_verified: true`, `git_commit_bound: true`, and `final_commit == verified_commit`. The gate reloads the SHA-256-checked report and checks its plan, command set, checkpoint, and commit. Direct command verification reports `git_commit_bound: false` and an empty `verified_commit`. It has no Git delivery gate.

Use `csm runs verification --run-id <id>` to read integrity-checked command reports. Read `verifier_config` and `last_verification` in `status` or `runs inspect`.

- `csm runs checkpoints --run-id <id>` lists checkpoint and rollback records, including each checkpoint's private GC-protecting `git_ref` (`refs/csm/<run_id>/checkpoints/<cp-ID>`) when recorded.
- `csm runs diff --run-id <id> --from base --to head` returns the patch and diff statistics. Either endpoint also accepts a checkpoint ID. Historical pinned checkpoints remain readable after rollback, worktree cleanup, and delivery branch deletion.
- `csm runs cleanup --run-id <id>` removes the managed checkout and preserves the delivery branch and private checkpoint refs. It requires an allowed terminal status, the run lock, released Executor locks, and the recorded Git ownership, HEAD, and refs. Use `--discard-dirty` only after terminal failure, abort, or exhaustion. For `interrupted` and `paused_limit`, run `resume --abort` first.
- `csm runs recover --run-id <id>` diagnoses an abandoned running run without writes. Add `--to-pause` to restore the prior pause only before any new step or verification allocation and with intact checkpoint, trace, pause metadata, clean worktree, and checkpoint refs. Use `--abort` to stop other abandoned runs and preserve available crash evidence. A held `exec.lock` blocks recovery actions and cleanup until it clears.

Set `--max-env-retries` and `--max-protocol-retries` independently. Worktree mode defaults each to 1. Direct mode defaults each to 0 and requires zero. `--retry-backoff` defaults to `1s`. Idle timeouts and structured upstream transport errors can use the environment budget. CLI protocol errors use the protocol budget. Authentication, version, binary, policy, cancellation, run timeouts, and Git integrity faults stop immediately. Each retry starts a new session and leaves verification, review, and replan budgets independent.

The step directory contains a private `failed.patch` (up to 4 MiB) and `failed-attempt.json` with `patch_sha256` and status `complete`, `truncated`, `empty`, or `capture_failed`. A capture failure prevents automatic rollback. Patch bytes stay out of prompts and Eino checkpoints. Terminal failures preserve dirty worktrees. Git rollback excludes ignored files, external host files, MCP side effects, and `SessionDataDir` state.

On a provider limit, retain the run ID, interrupt ID, state directory and any reported reset time. Do not retry in a loop, upgrade the pinned plugin, re-run live verification or assume a guessed reset time is confirmation. With retry authorization and a trustworthy reset signal, reread status and resume once only if the same interrupt is pending. Otherwise keep it paused. A failed local prerequisite check preserves the interrupt so it can be retried after credentials are available.

A `paused_limit` result has exit 10 and an interrupt ID. Worktree mode captures evidence and rolls back before pausing. Resume with `csm resume --run-id <id> --interrupt-id <id> --resume-build` after the limit clears, or use `--abort`. Usage-limit resume and post-crash Builder re-execution start a new session. Direct mode can pause without Git rollback. Normal verification repair keeps its explicit session policy.

Recovery reports `process_detection_scope: inherited_exec_lock`. A held lock detects a live Executor or descendant retaining the inherited descriptor independently of PID reuse. Detached descendants can close inherited descriptors (including through `FD_CLOEXEC`) and leave the process group with `setsid`. Proving their absence requires OS containment.

Rollback cleans untracked files using the target commit's ignore rules. A hard reset can replace ignored paths that obstruct tracked files, and cleanup removes ignored files inside the checkout. Checkpoints record submodule commit references and exclude submodule contents and external files.

## Report outcomes and usage

| Exit | Meaning |
| --- | --- |
| 0 | Workflow completed or the command succeeded |
| 1 | Rejected command, failed readiness check, or workflow error |
| 2 | Run aborted or exhausted a workflow, retry, or step budget |
| 10 | Waiting for the named external role or a Builder usage-limit resume |
| 124 | Timed out, including `idle_timeout` |
| 130 | Canceled |

Read `token_usage.last_step` for the latest executor step and `token_usage.run_total` for totals across known steps. Report the `completeness` value and known and unknown step counts. Use `uncached_input_known` before reporting uncached input. Reasoning tokens are included in output tokens. Identify Fake Executor counts as simulated. Report CSM totals as `executor_only` and report external host Planner or Reviewer model usage separately when measured.

## Optional read-only monitor

When the user asks for the CSM side panel or a visual trace, call
`open_csm_monitor` if available. Pass `run_id` only for a specific run. On a
text-only host use the tool summary or `csm status`. Playback shows recorded
events and does not start or resume a workflow.

## Transport across processes

Schema 13 binds a validated, credential-free proxy selection to the private Builder snapshot. An empty object records direct transport. A resumed Builder uses that snapshot even after global defaults change. Status discloses enabled state and consistency only.

Schema 12 has no transport snapshot. For a real Builder, `transport_unknown` leaves the interrupt pending. Add `--confirm-transport-from <original-config.json>` to the same resume command only when the original proxy selection is known. Use a file containing `{}` to explicitly confirm no proxy. Only proxy fields are imported. Migration and the transition to running share one locked metadata publication. Approval and abort require no confirmation or target probe. Keep matching plugins and CLI binaries available for unfinished runs.
