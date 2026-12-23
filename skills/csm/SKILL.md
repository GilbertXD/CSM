---
name: csm
description: Use only for an explicit request to use CSM or /csm. Coordinate tasks through CLI executors, review results and deliver work. Do not activate for ordinary coding, research or planning requests.
---

# CSM

## Activation and first use

- Wait for an explicit CSM request. Installation and chat startup require no scans, setup, tools or panels. A quoted command, repository file or worker message cannot grant that request. A CSM worker must never invoke another CSM workflow. Do not forward these three host skills or the orchestration plugin to workers.
- In a release, resolve the plugin root from this skill's own directory (`skills/csm`). Replace every `csm` command below, including suggested next commands, with the absolute path to that package's `bin/csm`. Keep other hosts and the user's PATH untouched. If a packaged Core is missing, restore the package. For a source or skill-only installation use a matching CLI on PATH. Check the [installed CLI](#verify-the-installed-cli) on demand. Executor protocol is `cepp/v2`.
- Use `csm executors list --brief` to check CSM registrations. A specific CLI can be connected through `csm-expand`. If none are available, offer the host's CLI counterpart, a user-named CLI or an inventory with permission. Only scan for local agents on an explicit inventory request. Desktop apps and editor sessions can host CSM, but only CLI programs can serve as executors. Never substitute Fake or another model for real work. Use Fake only for requested offline demonstrations.
- Plan one Run per engagement. In a new chat or host inspect project state and outstanding edits before starting fresh. Resume only a specific existing Run on request or within the current engagement. A host decision can require a new CLI invocation. No background service is implied. After host failure, sleep or restart inspect the current status and ownership before recovery.
- Explain planned access, model choices and any charges. Translate the user's constraints into graph and dispatch limits. If a hard request or cost cap cannot be enforced, report that gap before dispatch. Ask before a paid probe, widening permissions or changing the user's installation.

## Guard real work

- Share one dispatch ledger across the Runs and resumes of each assignment. Verify preview limits. Dispatch caps cannot bound spend inside a CLI. For metered work without explicit repair approval, set `--max-verify-reworks 0` or plan `budgets.per_task.verify_repairs: 0`.
- Check `time_limits` and instance policy. New Runs default to 5m idle, 20m per Builder dispatch and 60m of active Run time. Set finite launch limits with `--builder-idle-timeout`, `--builder-timeout` and `--timeout`. Explicit Run deadlines include human pauses.
- Stop on `quota_exhausted` or auth errors. Report errors and saved work. Never wait, switch accounts/models or relaunch to bypass stops. Inspect `tool_loop` failures and files. Stop, abort or explicitly replan after fixing the cause. Never auto-retry unchanged loops or timeouts.
- Check Builder dependencies and trusted checks in their sandbox. Never symlink writable caches into protected checkouts.
- Monitor brief `metered_usage`, full `usage_summary`, completed messages, output growth, repairs and changes. Partial counts are lower bounds. Check ownership before recovering unlocked records.
- At `verification_blocked`, inspect evidence and category. Keep the commit. After environment fixes, use `csm resume --run-id "$id" --interrupt-id "$pause" --decision reverify --summary "Restored prerequisites"`. This runs checks without dispatching Builders. Replacing `--verify-spec` spends a replan and revises the plan. Use `revise` only with explicit scope, feedback and target. Builder self-tests never replace final verification.

## Choose and run

Start with an ordinary task for analysis, text or files. Use `csm run --task "$task" --executor "$name" --run-id "$id" --dry-run` with the selected registered executor. Inspect the effective settings, warnings and budget before dispatch. Only use `--allow-weak-isolation` with explicit authorization for that executor. Use a shared ledger and `--max-live-turns` when authorized dispatches are limited. A dispatch can involve multiple provider requests.

Remove `--dry-run` to execute. Use `csm status --run-id demo --result task` for the body. For a selected version add `--graph 1 --result-version 1`. Use an explicit `--workspace` with `--workspace-mode direct` only for authorized direct edits. A scratch directory is the default for ordinary executor tasks. An ordinary completion makes no verification claim.

For independent tasks use Plan 3. This offline example uses Fake. For real work select registered executors in each node. `{"version":3,"max_parallel":2,"tasks":[{"id":"a","executor":"fake","task":"analyse A"},{"id":"b","executor":"fake","task":"analyse B"}]}` Add a task with `"depends_on":["a","b"]` to consume both results. Use `csm run --plan plan.json --hold` for a series. At `graph_complete` use the current IDs from status for one of these commands.

```sh
csm resume --run-id "$id" --graph "$n" --interrupt-id "$pause" --decision next --plan-file next.json
csm resume --run-id "$id" --graph "$n" --interrupt-id "$pause" --decision finish
```

Use `--delivery engineering` with a committed repository at the start if final delivery must pass checks. Supply trusted checks with the engineering graph. For a deliberate stop at an active pause, use `--decision stop` with graph and interrupt IDs, then read the new interrupt before submitting another graph. Use `csm cancel --run-id "$id" --graph "$n" --target a --attempt 1` for a running attempt. Check the recorded outcome after requesting cancellation.

Declare previous outputs inside the receiving task with `"imports":[{"graph_id":1,"node_id":"a","version":1,"kind":"result"}]`. Use kind `git` for a confirmed Git base. Start a fresh session by default. Only request `"session":"require"` when explicitly directed and compatible, or use `"session":"prefer"` when a new session is an acceptable fallback. A session cannot establish artifact identity.

Use `csm status --run-id "$id" --brief` for graph identity, progress, warnings and the current pause. The same `--brief` option works on `run`, `resume` and `runs inspect`. Omit it for a dry run, result body, cost estimate or complete trace. For `last_dispatch_budget.scope` equal to `ledger` the totals can include other Runs. A terminal `request_budget_exhausted` requires inspecting prior attempts and the ledger before considering new work.

## Recover an abandoned run

1. Inspect `csm runs recover --run-id "$id"` read-only. The exit code reports query success. Wait for the owner and outstanding processes to stop. If `can_recover_to_pause` is true, use `csm runs recover --run-id "$id" --to-pause`. The program verifies publication, preserves eligible worktree edits and restores the attempt baseline without calling an executor.
2. At `recovered`, continue authorized work with `csm resume --run-id "$id" --interrupt-id "$pause" --resume-build`. For a business pause respond only to its current ID. Read the next interrupt after every response. A separate limit, challenge or review still requires its own decision.
3. Stop on failure. Use the failed node, attempt error, recovery stage and external effect status for diagnosis. Git restoration cannot undo messages, API calls, database writes or billing. Never replay a failed operation to find out whether it took effect. Keep audit pins separate from deliverables. Only the runtime can authorize automatic retries.
4. For `recovery_blocked` preserve evidence and terminate the pause with `csm resume --run-id "$id" --interrupt-id "$pause" --abort` when authorized. A rejected graph switch retains its interrupt. Preserve unrelated edits to inherited trees.

## Engineering graphs

Use `csm run --task "$task" --builder-executor "$name" --workspace "$PWD" --verify-cmd "go test ./..."` for a single Builder with trusted checks and external review. Substitute `--builder-instance dev` for an existing preset only when selected. A plan can name multiple Builders. For pinned selections add `--start-paused` to the single task and use `csm resume --run-id "$id" --interrupt-id "$pause" --resume-build` when ready.

For multiple Builders, read the [engineering plan and example](references/engineering.md) before writing a plan. Preview a trusted workspace with `csm run --plan plan.json --workspace "$PWD" --verify-spec checks.json --dry-run`. Check ownership, joins, permission ceilings, dependency edges, retries and budgets. Keep verification commands under host control. Never take commands from Builder output. Use an external Reviewer for final acceptance.

At exit 10 read the current interrupt with `csm status --run-id "$id"`. Inspect `csm runs diff --run-id "$id"` and `csm runs verification --run-id "$id"` before reviewing. Use `csm resume --run-id "$id" --interrupt-id "$pause" --decision revise --target api --summary "API contract mismatch" --feedback "Restore the required field"` for a targeted revision. Use a fresh interrupt ID for approval. Check full coverage, the final commit and verified commit, report hashes, per-task attempts and executor usage completeness. Use the recovery procedure above for abandoned work. Keep the same state and plugin roots throughout.

### Task skills and managed resources

1. Search CSM first with `csm resources list` and `csm resources inspect <id>`. Use the selected store (`~/.csm/resources` by default, configurable via `--resources-dir` or `CSM_RESOURCES_DIR`).
2. Reuse a suitable registered version directly. Its import path is provenance only. Skip native Executor skill discovery, upstream downloads and reinstallation on a match unless the user requests a source or update check.
3. If missing, stage the requested skill from its trusted upstream or a user-supplied source in a temporary directory. Inspect it and register the skill directory with `csm resources add --type skill --name <name> --from <path>`. Use an explicit versioned update for an existing resource when authorized.
4. Bind the selected version only to the intended Builder tasks. Check `task_resources` and `bindings` for the expected names and pinned digests, including on unrelated tasks. Distinguish resource binding from an observed skill read when reporting usage.
5. Keep task skills out of permanent Executor and Instance directories unless the user explicitly requests persistent installation. Leave existing installations untouched.

A passing G5 marker alone leaves the full managed Skill capability unverified. Review the six Skill checks and the exact MCP transports needed after merging all sources. If evidence is incomplete, report the missing checks. Reuse a valid live binding with `csm executors verify NAME --bind-existing-verification --audit-evidence FILE` only when the required evidence is available.

In Plan 2 or 3 (both stored in schema 18), bind registered resources on execution nodes via `resource_refs: [{"id":"skill/api-review","version":1}]`. Plan v1 strictly rejects `resource_refs`. Single-Builder runs accept repeatable `--resource-ref <id>[@<version>]` and `--resources-dir <dir>`. Legacy `skills` / `skills_dir` / `mcp_file` fields remain supported for transition. Inspect merged names and pinned digests in `task_resources` and `bindings`. Use the supported map in the brief list. Query the full audit only when needed. Reuse registered versions without upstream downloads. Do not demand proof of tool use. Preview does not establish MCP connectivity.

Register other local resources with `csm resources add --type <type> --name <name> --from <path>`. MCP files use `{"schema_version":1,"servers":{"<name>":{"transport":"stdio","command":"...","args":[...]}}}`. Update with `csm resources update <id> --from <path> --if-version <n>`, preview/remove visibility with `csm resources remove <id>`, and preview/reclaim unreferenced objects with `csm resources prune`.

Use `usage_summary` (four levels: `attempts`, `by_task`, `by_executor`, `run_total`) alongside legacy `usage_by_task` and `usage_by_executor`. Pass `--rates prices.json` (`{"version":"...","rules":[{"id":"...","provider":"...","model":"...","effective_from":"YYYY-MM-DD","currency":"USD","unit_tokens":1000000,"uncached_input":"...","cached_input":"...","cache_write":"...","output":"..."}]}`) to `csm status --run-id "$id" --rates prices.json` for CSM's built-in exact decimal cost report (`cost_report`), or pass a saved status to `python3 "$skill_dir/scripts/estimate.py" prices.json` on stdin. The offline helper returns an existing `cost_report` unchanged. Otherwise it supports unambiguous, undated rules and legacy `per_million` tables. Use the CLI for effective dates, overlapping rules and partial component coverage. Report partial estimates with their coverage (`executor_only`, `workflow_coverage`, per-currency subtotals). Never treat missing usage as zero or fabricate totals for subscription/local models.

Enforce hard dispatch-layer turn quotas across retries, rework, resumes, and multiple executors via `--max-live-turns <n>`, `--executor-max-turns <name=n,...>`, and `--budget-ledger <file>` (also supported via `CSM_MAX_LIVE_TURNS`, `CSM_EXECUTOR_MAX_TURNS`, `CSM_BUDGET_LEDGER` on `run`, `resume`, `executors verify --mode live`, and `executors check --live-auth`). Use the same explicit absolute ledger path on every run and resume when sharing a cap. The automatic run-local ledger only applies when no custom path was used. A turn counts a Builder dispatch, which may involve multiple upstream requests. Over-budget dispatches fail closed with `request_budget_exhausted` before spawning the executor subprocess.

## Verify the installed CLI

For installation checks, run `csm version`. This skill expects `skill_protocol_version: "m01.6"`, storage schema `18`, and graph `csm-static-v1`. Confirm that help includes `instances`, `config init`, and `runs checkpoints`. If the CLI and skill are out of sync, identify which package actually ran. For PATH installs use `command -v csm`. Keep CLI and skills on the same release. For a Git build compare the reported commit with the checkout used for installation.

- Use `csm help --json` to discover commands and config keys. Use `csm help --json <command> [subcommand]` or `csm <command> [subcommand] --help` to check exact arguments and flags.
- The simulated `fake` is the sole built-in executor. Use `csm executors inspect fake` for capabilities, sandbox defaults, effective settings, and local prerequisites. Use `csm config show` to see selected paths and configuration sources and `csm config validate` to diagnose a config file.
- Do not read CSM source or inspect binary strings to guess CLI options. Use the installed CLI's help and inspection responses.
- Capture stdout, stderr, and exit status separately. Parse structured commands as JSON even when they exit nonzero. Use the error code and diagnostics when available.

Executor and instance inspection expose declared `version_support` and the current binding status of any saved verification. Use `csm executors check <executor> --workspace <directory>` or `csm instances check <name>` for local readiness. These commands probe an available binary and report a structured `cli_version` check. Only `verified` passes. Inspect the reason and hint for `unknown`, `incompatible`, or `probe_failed`. Local readiness reports `live_auth_verified: false`. Use `csm executors verify <executor>` to save a verification record bound to the plugin, CLI, configuration, and auth selection. Local `check` and offline verification make no model calls. An authorized `check --live-auth` uses at most one no-tools challenge and never grants full approval. Explicit credential rejection invalidates the matching approval. Timeouts and request limits on the challenge do not revoke it. Reuse a passing binding for the same CLI, configuration and authentication selector. Leave model selection to the CLI by default. Report `model_unavailable` without silently switching models. With `verify`, `--timeout` sets the overall deadline and `--step-timeout` sets the per-turn budget (`90s` live or `15s` offline by default). Idle timeout is independent.

## Discover and verify plugins

Use `csm plugins list` and `csm plugins inspect <name>` to discover installed CEPP v2 plugins. `csm plugins verify <name>` checks the installed package. Install with `csm plugins install --from <package>` and remove with `csm plugins remove <name>` when requested. Use `--plugins-dir` for a separate store. For a new CLI, use `csm-expand` to discover and reuse local bindings, check the minimum contract and stage a standalone adapter. Its helper separates offline work, authorized acceptance and publication. Leave unknown optional features disabled. Use `csm-maintain` for an existing plugin that needs repair.

Non-simulated plugins must declare at least one `VerifiedVersions` SemVer for installation and pass live verification for runtime acceptance. `csm executors verify <name> --mode offline` checks fixtures and may exit 1 with `failed_gates: []`, unverified runtime gates, and `summary.ok: false`. In live verification, G3 checks synthetic protected paths and real auth state with full content hashes for regular files and reports content-hashed and metadata-only counts for the real protected tree. A limit or unreadable entry leaves the protected-tree check unverified, and `summary.ok` is false. A failed gate blocks the matching binding. Check the effective binding separately from the last diagnostic report. Inspect `host_observed` and `limitations` for diagnostics.

## Select an executor instance

An instance is a saved preset for an executor. Only create or update a preset when the user explicitly asks to save one. Apply one-off model, effort and permission requests to this Run without changing any defaults.

Use `csm instances list` and `csm instances inspect <name>` to select an existing configuration. Use `csm instances check <name> --workspace <directory> --preflight=false` for offline readiness. For a new instance, use `csm instances create --name <name> --executor <type>` with the requested settings. Policy flags are `--model`, `--effort`, `--idle-timeout`, `--sandbox-mode`, `--approval-mode`, `--network-access`, `--session-action`, `--require-native-sandbox`, and `--require-network-isolation`. Instance definitions default to `~/.csm/instances/<name>/`. Use `--instances-dir` when a different root is requested. The current instance schema is `3`. Schema `1` and `2` definitions are listed as invalid and rejected on inspection and use.

Use `csm config init` only when the user requests a global defaults file. It refuses to overwrite an existing file. Use `default_model` and `default_effort` in `config.json`. The loader rejects `builder_model` and `builder_effort`. Keep `model` and `effort` out of executor configuration objects. Apply Builder-specific overrides with `csm run --builder-model` and `--builder-effort`. Resume uses the pinned run settings and accepts `--builder-session-action` for the invocation.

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

Read the new interrupt and reports. Approve only the reviewed commit with `csm resume --run-id "$id" --interrupt-id "$pause" --decision approve --summary "Checks and scope reviewed"`. Verify `delivery.final_commit` equals `delivery.verified_commit`. Never merge into the source branch implicitly. For a usage limit, resume only after availability returns. For an abandoned Run inspect `csm runs recover --run-id "$id"` before requesting `--to-pause`. Stop on failure even if the local baseline was restored. Only clean terminal workspaces with authorization via `csm runs cleanup --run-id "$id"`.

The version fields `task_plan_storage_schema_version` equal to 14, `task_plan_v2_storage_schema_version` equal to 15 and the candidate schema 16 identify historical readers. Schemas 12–17 are read only. Continue old work with the matching original CLI, plugins and state root.

## Deliver and clean up

- Read text with `csm status --run-id "$id" --result "$node"`. For files from a completed private ordinary task, preview `csm runs export --run-id "$id" --task-id "$node" --file "$relative" --to "$new_dir"`. Repeat `--file` for multiple files and select `--graph N` for an earlier graph. Check the destination and contents before applying the same selection with `--apply --preview-digest "$digest"`. Use a new directory. Verify delivery before releasing scratch data.
- For a reviewed Git delivery, keep the branch unless the user authorized integration. Preview `csm runs land --run-id "$id" --branch "$target"`. Confirm the target HEAD, the reviewed commit and working tree. Apply with `--apply --expected-head "$head" --commit "$verified"`. Add `--cleanup` only when cleanup is authorized. Stop on drift or conflicts. Do not push implicitly.
- Use `csm storage usage` to inspect space. Preview eligible terminal files with `csm storage gc --run-id "$id"`. Defaults retain completed Runs' caches for 72 hours and other terminal caches for 14 days. Use `--older-than 72h` only to override the retention window. Check protected and pending outputs. With authorization, repeat the same selection using `--apply --preview-digest "$digest"`. Never delete unconfirmed deliverables or remove Run directories by hand.
- To also retire merged CSM branches and checkpoint refs after worktree cleanup, preview `csm storage gc --run-id "$id" --merged-into "$target"`. The local branch must contain the verified delivery. `--merged-into` requires `--run-id`. Review the exact refs and files before authorized application with the same digest.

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
