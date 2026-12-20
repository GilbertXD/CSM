# Engineering graphs

Use the same Core, plugin store and state root as the active Run. In a release replace every `csm` below with the absolute path to the package’s `bin/csm` (`bin/csm.exe` on Windows).

For a trusted Git workspace, preview with `csm run --plan plan.json --workspace "$PWD" --verify-spec checks.json --dry-run`. Inspect bindings, dependency edges, limits and both levels of budgets. Static groups are a preview. Use `nodes`, `attempts` and `schedule_history` to inspect actual scheduling. The host owns the plan and command file. Never take commands from Builder output. Use version 2 for registered resources, or version 1 without resource references. Choose one instance or executor per worktree Builder, explicit join nodes, a command Verifier and an external Reviewer. Remove the preview flag only within the approved dispatch and cost limits.

For an external plan, start with `csm run --plan external --task "Goal and acceptance criteria" --run-id "$id" --workspace "$PWD" --verify-spec checks.json`. Submit the plan at `plan_required`. Mirror known file ownership in each Builder's `outputs`. Every listed path must exist at handoff and all changes must stay within the list. A trailing slash covers a directory. Declare complete upstream artifact dependencies in `inputs` when known. Omitted inputs bind the whole upstream commit. Omitted outputs leave ownership to the task description. Keep caches out of deliverables and use Python `-B` for checks. For a Plan v2 Builder with explicit `inputs`, `outputs`, and upstream `depends_on`, add `revalidate_with: ["<check-id>", ...]` only when those trusted checks cover the upstream-downstream interface on the same downstream verifier source (after zero or more joins) and stable contracts/checks are protected in `verification.global_paths`. Retained candidates are replayed onto the new upstream base, re-verified on the new integration commit before entering `review_required`, and fall back to normal rebuild whenever global paths, unmapped files, bindings, or plan revisions change. For `plan_challenge`, inspect the challenge and current plan, correct a real conflict with a budgeted replan or reject a mistaken interpretation with evidence. Reverify the resulting commit before approval.

Start with a short task and the selected executor or instance. Builder workspace defaults to worktree. Add optional strings `interfaces`, `self_check` and `completion` only when they help. Use explicit inputs and outputs for retention. The Planner sets handoffs and delivery criteria. Builders implement and check their scope. Command Verifiers run pinned checks. External Reviewers assess the verified commit and request specific changes. The host retains final acceptance.

Use the default execution boundary. Keep global `permissions` as a ceiling. Narrow instance access with `--permissions`, shorthand access with `--builder-permissions`, and graph tasks with their `permissions` field. A weak executor needs explicit user authorization for that run and name via `--allow-weak-isolation <name>`. Never supply it on the Planner's own initiative. File reads and network access can expose data. Use trusted workspaces.

Run snapshots include absolute script arguments with supported extensions. Mark other absolute file arguments using `input_args` (zero-based argv positions). Use tracked relative paths for multi-file checks. Resubmit the verification spec on replan to adopt new external inputs.

The same check ID must appear in the trusted command file, `verification.checks` and the verifier node. A join uses `kind` without `role`. Only the verifier specifies `checks`. A reviewer sets `executor` to `external`. This example uses a trusted `checks.json` containing `[{"id":"both","kind":"custom","argv":["ls","left.txt","right.txt"]}]`. Replace the executor names, tasks and check with the actual acceptance criteria. Add `resource_refs` only on selected Builder nodes.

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
    {"id":"left","role":"builder","executor":"your-cli","task":"Write left.txt","outputs":["left.txt"],"workspace":"worktree"},
    {"id":"right","role":"builder","executor":"your-cli","task":"Write right.txt","outputs":["right.txt"],"workspace":"worktree"},
    {"id":"merge","kind":"join","depends_on":["left","right"]},
    {"id":"verify","role":"verifier","depends_on":["merge"],"checks":["both"]},
    {"id":"review","role":"reviewer","executor":"external","depends_on":["verify"]}
  ]
}
```
