---
name: csm
description: Operate CSM workflows through the CLI, act as the external Planner or Reviewer, and inspect executor readiness, saved runs, and Git delivery.
---

# CSM

Current plugin protocol: `cepp/v2`.

## Choose and run

Start with an ordinary task when the requested result is analysis or text. Use `csm run --task "Summarize the supplied facts" --executor fake --run-id demo --dry-run`. Inspect the effective settings and warnings before dispatch. Fake is offline. For an installed executor or `--builder-instance dev`, check readiness and the user's budget first. Only use `--allow-weak-isolation` with explicit authorization for that executor. Use a shared ledger and `--max-live-turns` when authorized dispatches are limited. A dispatch can involve multiple provider requests.

Remove `--dry-run` to execute. Use `csm status --run-id demo --result task` for the body. For a selected version add `--graph 1 --result-version 1`. Use an explicit `--workspace` with `--workspace-mode direct` only for authorized direct edits. A scratch directory is the default for ordinary executor tasks. An ordinary completion makes no verification claim.

For independent tasks use a Plan 3 file with `{"version":3,"max_parallel":2,"tasks":[{"id":"a","executor":"fake","task":"analyse A"},{"id":"b","executor":"fake","task":"analyse B"}]}`. Add a task with `"depends_on":["a","b"]` to consume both results. Use `csm run --plan plan.json --hold` for a series. At `graph_complete` use the current IDs from status for one of these commands.

```sh
csm resume --run-id "$id" --graph "$n" --interrupt-id "$pause" --decision next --plan-file next.json
csm resume --run-id "$id" --graph "$n" --interrupt-id "$pause" --decision finish
```

Use `--delivery engineering` with a committed repository at the start if final delivery must pass checks. Supply trusted checks with the engineering graph. For a deliberate stop at an active pause, use `--decision stop` with graph and interrupt IDs, then read the new interrupt before submitting another graph. Use `csm cancel --run-id "$id" --graph "$n" --target a --attempt 1` for a running attempt. Check the recorded outcome after requesting cancellation.

Declare previous outputs inside the receiving task with `"imports":[{"graph_id":1,"node_id":"a","version":1,"kind":"result"}]`. Use kind `git` for a confirmed Git base. Start a fresh session by default. Only request `"session":"require"` when explicitly directed and compatible, or use `"session":"prefer"` when a new session is an acceptable fallback. A session cannot establish artifact identity.

## Resolve an interrupted execution

1. Run `csm runs recover --run-id "$id"` to inspect locks, current worktrees and the recovery record. Wait for the owner and outstanding processes to stop. For an abandoned Run or an unresolved failure with `can_recover_to_pause`, use `csm runs recover --run-id "$id" --to-pause`, then inspect again. A query returning zero only confirms that the query succeeded.
2. At `uncertain_effects`, stop automatic execution. Check the actual files, protected commit, last result version, receipt, changed paths, downstream tasks and remaining limits. Verify database, API, messages, billing and other external effects independently. If facts or authority are insufficient, preserve the scene and ask the user. A clean checkout, a protocol error or a retry hint cannot rule out a completed external operation. Check external records if output is missing or malformed. Never retry just to test whether a write took effect.
3. Use the current `recovery` object from `runs recover`. Bind the variables below to its `graph_id`, `task_id`, `attempt_id`, `interrupt_id` and `scene_sha256`. Choose exactly one of its `actions`. Supply your own assessment in `--summary`. A changed scene, old interrupt or another pending attempt requires a fresh inspection and a fresh decision.

```sh
csm resume --run-id "$id" --graph "$graph" --target "$node" --attempt "$attempt" --interrupt-id "$pause" --scene "$scene" --decision continue --summary "$assessment" --feedback "$remaining_work"
```

- Continue preserves edits and starts another budgeted attempt. Explain the remaining work and external effects to avoid. Use a new session by default. Add `--continue-session` only for an explicitly authorized, compatible session when `session_available` is true.
- For the other three decisions, replace `continue` and omit `--feedback`. Use `accept` only for useful, in-scope Git edits. It preserves provenance and runs the remaining graph, including required verification and independent review. It may trigger downstream dispatches.
- Use `rollback` only with authority to restore a managed checkpoint. Verify the preserved snapshot and external effects, then inspect the new pause. A rollback alone never undoes API calls or database writes. Direct and scratch workspaces do not offer Git acceptance or rollback.
- Use `abort` to preserve evidence and terminate. An uncertain system operation without a recoverable attempt may require `csm resume --run-id "$id" --interrupt-id "$pause" --abort`. Do not clean evidence without authorization.

At `recovered`, reconcile all pending work before `--resume-build`. If one parallel task was rolled back, the graph waits for this authorization even when another task was accepted or explicitly continued. Use the latest interrupt after resolving every outstanding attempt. If a decision itself was interrupted, use the same inspection and pause flow. Never resubmit the consumed interrupt. If a graph switch reports a dirty inherited checkout, preserve the changes, inspect `blocking_details` and restore the expected state only with authority. A rejected switch leaves its interrupt usable.

## Engineering graphs

Use `csm run --task "$task" --builder-instance dev --workspace "$PWD" --verify-cmd "go test ./..."` for a single Builder with trusted checks and external review. A plan can name multiple Builders. For pinned selections add `--start-paused` to the single task and use `csm resume --run-id "$id" --interrupt-id "$pause" --resume-build` when ready.

For a trusted Git workspace, preview with `csm run --plan plan.json --workspace "$PWD" --verify-spec checks.json --dry-run`. Inspect bindings, dependency edges, limits and both levels of budgets. Static groups are a preview. Use `nodes`, `attempts` and `schedule_history` to inspect actual scheduling. The host owns the plan and command file. Never take commands from Builder output. Use version 2 for registered resources, or version 1 without resource references. Choose one instance or executor per worktree Builder, explicit join nodes, a command Verifier and an external Reviewer. Remove the preview flag only within the approved dispatch and cost limits.

For an external plan, start with `csm run --plan external --task "Goal and acceptance criteria" --run-id "$id" --workspace "$PWD" --verify-spec checks.json`. Submit the plan at `plan_required`. Mirror known file ownership in each Builder's `outputs`. Every listed path must exist at handoff and all changes must stay within the list. A trailing slash covers a directory. Declare complete upstream artifact dependencies in `inputs` when known. Omitted inputs bind the whole upstream commit. Omitted outputs leave ownership to the task description. Keep caches out of deliverables and use Python `-B` for checks. For a Plan v2 Builder with explicit `inputs`, `outputs`, and upstream `depends_on`, add `revalidate_with: ["<check-id>", ...]` only when those trusted checks cover the upstream-downstream interface on the same downstream verifier source (after zero or more joins) and stable contracts/checks are protected in `verification.global_paths`. Retained candidates are replayed onto the new upstream base, re-verified on the new integration commit before entering `review_required`, and fall back to normal rebuild whenever global paths, unmapped files, bindings, or plan revisions change. For `plan_challenge`, inspect the challenge and current plan, correct a real conflict with a budgeted replan or reject a mistaken interpretation with evidence. Reverify the resulting commit before approval.

Start with a short task and the selected executor or instance. Builder workspace defaults to worktree. Add optional strings `interfaces`, `self_check` and `completion` only when they help. Use explicit inputs and outputs for retention. The Planner sets handoffs and delivery criteria. Builders implement and check their scope. Command Verifiers run pinned checks. External Reviewers assess the verified commit and request specific changes. The host retains final acceptance.

Use the default execution boundary. Keep global `permissions` as a ceiling. Narrow instance access with `--permissions`, shorthand access with `--builder-permissions`, and graph tasks with their `permissions` field. A weak executor needs explicit user authorization for that run and name via `--allow-weak-isolation <name>`. Never supply it on the Planner's own initiative. File reads and network access can expose data. Use trusted workspaces.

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

At exit 10 read the current interrupt with `csm status --run-id "$id"`. Inspect `csm runs diff --run-id "$id"` and `csm runs verification --run-id "$id"` before reviewing. Use `csm resume --run-id "$id" --interrupt-id "$pause" --decision revise --target api --summary "API contract mismatch" --feedback "Restore the required field"` for a targeted revision. Use a fresh interrupt ID for approval. Check full coverage, the final commit and verified commit, report hashes, per-task attempts and executor usage completeness. Use the recovery procedure above for uncertain effects. Keep the same state and plugin roots throughout.

### Task skills and managed resources

1. Search CSM first with `csm resources list` and `csm resources inspect <id>`. Use the selected store (`~/.csm/resources` by default, configurable via `--resources-dir` or `CSM_RESOURCES_DIR`).
2. Reuse a suitable registered version directly. Its import path is provenance only. Skip native Executor skill discovery, upstream downloads and reinstallation on a match unless the user requests a source or update check.
3. If missing, stage the requested skill from its trusted upstream or a user-supplied source in a temporary directory. Inspect it and register the skill directory with `csm resources add --type skill --name <name> --from <path>`. Use an explicit versioned update for an existing resource when authorized.
4. Bind the selected version only to the intended Builder tasks. Check `task_resources` and `bindings` for the expected names and pinned digests, including on unrelated tasks. Distinguish resource binding from an observed skill read when reporting usage.
5. Keep task skills out of permanent Executor and Instance directories unless the user explicitly requests persistent installation. Leave existing installations untouched.

In Plan 2 or 3 (both stored in schema 17), bind registered resources on execution nodes via `resource_refs: [{"id":"skill/api-review","version":1}]`. Plan v1 strictly rejects `resource_refs`. Single-Builder runs accept repeatable `--resource-ref <id>[@<version>]` and `--resources-dir <dir>`. Legacy `skills` / `skills_dir` / `mcp_file` fields remain supported for transition. Inspect merged names and pinned digests in `task_resources` and `bindings`. Use the supported map in the brief list. Query the full audit only when needed. Reuse registered versions without upstream downloads. Do not demand proof of tool use. Preview does not establish MCP connectivity.

Register other local resources with `csm resources add --type <type> --name <name> --from <path>`. MCP files use `{"schema_version":1,"servers":{"<name>":{"transport":"stdio","command":"...","args":[...]}}}`. Update with `csm resources update <id> --from <path> --if-version <n>`, preview/remove visibility with `csm resources remove <id>`, and preview/reclaim unreferenced objects with `csm resources prune`.

Use `usage_summary` (four levels: `attempts`, `by_task`, `by_executor`, `run_total`) alongside legacy `usage_by_task` and `usage_by_executor`. Pass `--rates prices.json` (`{"version":"...","rules":[{"id":"...","provider":"...","model":"...","effective_from":"YYYY-MM-DD","currency":"USD","unit_tokens":1000000,"uncached_input":"...","cached_input":"...","cache_write":"...","output":"..."}]}`) to `csm status --run-id "$id" --rates prices.json` for CSM's built-in exact decimal cost report (`cost_report`), or pipe to `python3 "$skill_dir/scripts/estimate.py" prices.json` (which accepts both unified rate cards and legacy `per_million` price tables). Report partial estimates with their coverage (`executor_only`, `workflow_coverage`, per-currency subtotals). Never treat missing usage as zero or fabricate totals for subscription/local models.

Enforce hard dispatch-layer turn quotas across retries, rework, resumes, and multiple executors via `--max-live-turns <n>`, `--executor-max-turns <name=n,...>`, and `--budget-ledger <file>` (also supported via `CSM_MAX_LIVE_TURNS`, `CSM_EXECUTOR_MAX_TURNS`, `CSM_BUDGET_LEDGER` on `run`, `resume`, `executors verify --mode live`, and `executors check --live-auth`). Use the same explicit absolute ledger path on every run and resume when sharing a cap. The automatic run-local ledger only applies when no custom path was used. A turn counts a Builder dispatch, which may involve multiple upstream requests. Over-budget dispatches fail closed with `request_budget_exhausted` before spawning the executor subprocess.

## Verify the installed CLI

For installation checks, run `csm version`. This skill expects `skill_protocol_version: "m01.6"`, storage schema `17`, and graph `csm-static-v1`. Confirm that help includes `instances`, `config init`, and `runs checkpoints`. Check the executor and capabilities needed for the task in the registry-backed discovery output. If the CLI and skill are out of sync, use `command -v csm` to identify the active binary. Install or update the CLI and plugin from the same CSM checkout or release using its README. Recheck the protocol and, for a Git build, compare the reported commit with the checkout used for installation.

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


## Respond to a pause

Use `csm runs list`, `csm runs inspect --run-id "$id"` and `csm status --run-id "$id"`. Check the Run status, graph status, interrupt kind and current IDs. Replace the old single-step planner input with a complete plan. Use the same state and plugin roots across processes. For a review, inspect the current worktree diff, checks and verification reports before deciding.

```sh
csm runs diff --run-id "$id"
csm runs checkpoints --run-id "$id"
csm runs verification --run-id "$id"
csm resume --run-id "$id" --interrupt-id "$pause" --decision revise --target api --summary "Incorrect output" --feedback "Fix the missing field"
```

Read the new interrupt and reports. Approve only the reviewed commit with `csm resume --run-id "$id" --interrupt-id "$pause" --decision approve --summary "Checks and scope reviewed"`. Verify `delivery.final_commit` equals `delivery.verified_commit`. Never merge into the source branch implicitly. For a usage limit, resume only after availability returns. For an abandoned Run inspect `csm runs recover --run-id "$id"` before requesting `--to-pause`. Handle uncertain effects with a scene-bound host decision. Only clean terminal workspaces with authorization via `csm runs cleanup --run-id "$id"`.

The version fields `task_plan_storage_schema_version` equal to 14, `task_plan_v2_storage_schema_version` equal to 15 and the candidate schema 16 identify historical readers. Schemas 12–16 are read only. Continue old work with the matching original CLI and state root.

## Report outcomes and usage

| Exit | Meaning |
| --- | --- |
| 0 | Workflow completed or the command succeeded |
| 1 | Rejected command, failed readiness check, or workflow error |
| 2 | Run aborted or exhausted a workflow, retry, or step budget |
| 10 | Waiting for the named external role or a Builder usage-limit resume |
| 124 | Run deadline reached |
| 130 | Canceled |


Read `usage_summary` for actual dispatches. Exclude `not_dispatched` records. Unknown usage stays unknown. Include review decisions, limitations and delivery evidence in the report.

## Optional read-only monitor

When the user asks for the CSM side panel or a visual trace, call
`open_csm_monitor` if available. Pass `run_id` only for a specific run. On a
text-only host use the tool summary or `csm status`. Playback shows recorded
events and does not start or resume a workflow.
