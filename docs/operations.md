# Operating CSM

[English quick start](../README.md) · [中文操作指南](orchestration.md) · [Architecture](architecture.md) · [Plugin protocol](cepp-v2.md)

A **Run** owns the delivery requirement, overall limits and deadline. A **graph** holds the fixed plan for one stage. A node can have several **attempts**. Published results are versioned independently of attempts. Use the graph ID when reading a node name that also appears in another graph.

## Set up a local rehearsal

Run these shell blocks in order from the CSM checkout, in one fresh terminal. They use the Fake subprocess, Git, `cmp` and Python 3. No credentials are needed. The shell function checks for the expected exit code 10 and fails if the command returned something else. The files stay under the printed temporary directory.

```sh
set -eu
demo="$(mktemp -d "${TMPDIR:-/tmp}/csm.XXXXXXXX")"
printf 'Rehearsal directory %s\n' "$demo"
export CSM_CONFIG="$demo/config.json" CSM_STATE_DIR="$demo/runs"
export CSM_PLUGINS_DIR="$demo/plugins" CSM_RESOURCES_DIR="$demo/resources"
printf '{}\n' > "$CSM_CONFIG"
go build -o "$demo/csm" ./cmd/csm
expect_csm_pause() {
  code=0
  "$demo/csm" "$@" || code=$?
  test "$code" -eq 10
}
read_csm_pause() {
  python3 -c 'import json,sys; p=json.load(open(sys.argv[1]))["interrupt"]; assert p["kind"]==sys.argv[2]; print(p["interrupt_id"])' "$1" "$2"
}
```

## Pass results between graphs

The first plan runs two independent tasks. A comparison waits for both. The second graph reuses the local name `a` and explicitly imports version 1 of the comparison. The earlier `a` stays in graph 1. Fake returns scripted text, so the exercise tests orchestration and persistence without testing the quality of a comparison.

```sh
cat > "$demo/first.json" <<'JSON'
{"version":3,"max_parallel":2,"tasks":[
  {"id":"a","executor":"fake","task":"Assess option A"},
  {"id":"b","executor":"fake","task":"Assess option B"},
  {"id":"compare","executor":"fake","task":"Compare the results","depends_on":["a","b"]}
]}
JSON
cat > "$demo/next.json" <<'JSON'
{"version":3,"tasks":[
  {"id":"a","executor":"fake","task":"Review the comparison",
   "imports":[{"graph_id":1,"node_id":"compare","version":1,"kind":"result"}]}
]}
JSON
expect_csm_pause run --run-id survey --plan "$demo/first.json" --hold --brief > "$demo/one.json"
first="$(read_csm_pause "$demo/one.json" graph_complete)"
expect_csm_pause resume --run-id survey --graph 1 --interrupt-id "$first" \
  --decision next --plan-file "$demo/next.json" --brief > "$demo/two.json"
second="$(read_csm_pause "$demo/two.json" graph_complete)"
"$demo/csm" status --run-id survey --graph 1 --result compare --result-version 1
"$demo/csm" resume --run-id survey --graph 2 --interrupt-id "$second" --decision finish --brief
```

Expect a completed Run with four executor steps across two graphs. `status --brief` shows the current graph and cumulative executor usage. `status --graph 1 --brief` scopes usage to graph 1 and marks that graph as archived. Omit `--brief` for the full plan and trace. A result's `source` can be -1 when it has no Git worktree.

A `git` import identifies a protected commit. To continue a compatible session from the immediately preceding graph, request `session: "require"` inside the import. Use `"prefer"` only when a new session is acceptable. A session cannot replace a versioned input. Use `--delivery engineering` and a committed workspace on the **first** graph if the Run must end with engineering approval.

## Review a Git delivery

The [fixture](../internal/cli/testdata/orchestration) gives two Fake instances different names. The sample repository already contains the expected files. Fake leaves them in place. Git integration, independent commands and the review transitions run locally. Only use automatic approval with this controlled fixture.

```sh
fixture="$PWD/internal/cli/testdata/orchestration"
git init -q "$demo/source"
mkdir "$demo/source/server" "$demo/source/client"
cp "$fixture/contract.md" "$fixture/expected.txt" "$demo/source/"
cp "$fixture/expected.txt" "$demo/source/server/value.txt"
cp "$fixture/expected.txt" "$demo/source/client/value.txt"
git -C "$demo/source" add .
git -C "$demo/source" -c user.name=Demo -c user.email=demo@local commit -qm Contract
for name in pi-dev hermes-dev; do
  "$demo/csm" instances create --instances-dir "$demo/instances" --name "$name" --executor fake
done
"$demo/csm" run --plan "$fixture/plan.json" --workspace "$demo/source" \
  --verify-spec "$fixture/checks.json" --instances-dir "$demo/instances" --dry-run > "$demo/preview.json"
expect_csm_pause run --run-id demo --plan "$fixture/plan.json" --workspace "$demo/source" \
  --verify-spec "$fixture/checks.json" --instances-dir "$demo/instances" --brief > "$demo/review.json"
review="$(read_csm_pause "$demo/review.json" review_required)"
"$demo/csm" runs diff --run-id demo
expect_csm_pause resume --run-id demo --interrupt-id "$review" --decision revise \
  --target api --summary "Check API output" --feedback "Confirm final LF in server/value.txt." \
  --brief > "$demo/revised.json"
revised="$(read_csm_pause "$demo/revised.json" review_required)"
test "$review" != "$revised"
"$demo/csm" runs verification --run-id demo > "$demo/checks.json"
python3 - "$demo/checks.json" "$demo/revised.json" <<'PY'
import json, sys
reports = json.load(open(sys.argv[1]))["reports"]
commit = json.load(open(sys.argv[2]))["interrupt"]["commit"]
assert commit and len(reports) == 3
assert all(r["passed"] and r["verified_commit"] == commit for r in reports)
PY
"$demo/csm" resume --run-id demo --interrupt-id "$revised" --decision approve \
  --summary "Both files match the contract and all three checks passed." --brief > "$demo/approved.json"
python3 - "$demo/approved.json" <<'PY'
import json, sys
run = json.load(open(sys.argv[1]))
delivery = run["delivery"]
assert run["status"] == "completed"
assert delivery["verified_commit"] == delivery["final_commit"]
print(delivery["final_commit"])
PY
"$demo/csm" runs cleanup --run-id demo
```

The revision targets `api`, so `client` should have one attempt and `api` two. No files changed during the simulated revision. The existing checks still cover the same commit. Cleanup removes managed worktrees and native session state while keeping branches, protected refs, reports and the Run record. Keep the source repository available for Git evidence.

For real work, bind trusted commands separately through `--verify-spec`. Review the exact diff and corresponding reports before approving. An ambiguous failure needs a new plan. A change with a unique owner may be repaired locally within its budget. A retained downstream patch is a candidate until the required checks pass on the new integration commit.

After approval, a user can request [local fast-forward integration](landing.md) and [selective cleanup](storage.md). For ordinary private task files, use [file export](storage.md#export-and-cleanup).

## Respond to a pause

In a completed single-task graph, `--brief` includes a `next` command to read the published result. It names both the graph and the task. During a pause the same field describes the available decisions. Treat it as guidance, especially if it contains placeholders or alternatives. For a multi-task graph, use `status --graph N --result ID` with the node ID from the plan.

Read the decoded value of `next` (for example, `jq -r .next pause.json`). Raw JSON adds another level of escaping to quoted paths. Review the command and substitute your local binary if you built it outside `PATH`. A Run-wide pause can have an empty `interrupt.task_id`. A task's `--task-id` becomes its `node_id` in a result. `result.body` identifies the stored body. Use the top-level `text` and `structured` fields for its contents.

A pause is durable. Read `csm status --run-id "$id" --brief` and use the current `interrupt_id`. A second exit 10 means another decision is pending. Inspect the new interrupt even when it names the same node. Use the same state root, instance and plugin locations whenever required.

| Kind | What the host does |
| --- | --- |
| `plan_required` | Supply a complete file with `--plan-file` for the first graph. When a submitted graph needs replanning, review the failed checks and use `--decision replan --summary "…" --plan-file …`. Only the host can replace the trusted check specification |
| `task_ready` or `recovered` | Review the pinned bindings or the recovery assessment. Continue authorized work with `--resume-build` |
| `review_required` | Compare `runs diff` and `runs verification` for the same commit. Approve with a summary or revise one target with a summary and feedback |
| `merge_conflict` or a plan challenge | Inspect the paths and evidence. Revise only a known owner or send a revised plan with the original budget |
| `paused_limit` | Wait for the provider limit to clear, then use `--resume-build`. Required session imports remain required |
| `graph_complete` | Pass the current `--graph N` and choose `next` with a new plan, or `finish` when delivery requirements are met |
| `graph_stopped` | Inspect the stopped graph and select an explicit next graph. A stopped graph alone cannot establish delivery |

Use `csm resume --run-id "$id" --interrupt-id "$pause" --abort` to terminate an authorized pause. For a running graph, `csm status --run-id "$id" --brief` exposes `graph_id` and an `active_attempts` map from node ID to attempt number. Use those values in `csm cancel --run-id "$id" --graph N --target NODE --attempt A`. A successful request lets the owner stop the process and record the final result. Check status again before acting. Already published independent results remain available. A `canceled`, `aborted` or `timed_out` Run is terminal. Inspect `results` and `nodes` in the full status, read published outputs with `--graph N --result NODE` and check for side effects before deciding whether to start a new Run.

## Recover without replaying work

1. Inspect `csm runs recover --run-id "$id"`. Read `active_lock`, `residual_process_active` and `blocking_reasons`. A successful query can still report an active owner or a surviving child. Only interpret the Git checks when `checked_worktrees` is positive.
2. Wait for the owner and residual processes to stop. Preserve user edits. Check the evidence, protected references and bound dispatch ledger before taking over.
3. When `can_recover_to_pause` allows it, use `csm runs recover --run-id "$id" --to-pause`. Eligibility permits reconciliation. It does not guarantee a new pause. This command checks published results and eligible managed worktrees without launching a model. A dispatched ordinary task with no published result and no managed baseline can end in `failed` with its charge preserved.
4. Read the new state. Use the current interrupt for a business pause. A failed restore, an ambiguous external effect or a blocked recovery requires inspection. A clean checkout cannot show whether an executor incurred charges or changed a remote system.

Only schema 18 is writable. For a paused Run in schemas 12–17, retain the original state root and use the matching CLI and plugins. Never edit the version or digest to force a resume. A new Run starts a separate history.

## Read the budget

- `max_parallel` and `executor_limits` bound simultaneous work. The plan's attempt and repair budgets bound workflow decisions. `--max-live-turns` and `--executor-max-turns` gate dispatches, including retries and rework. An explicit Run budget also counts Fake.
- `--budget-ledger FILE` shares cumulative limits among processes and Runs. The lower positive limit wins. A reservation is charged before launch and stays charged after uncertain outcomes. Only a confirmed pre-launch failure releases it. Keep the ledger and lock file intact.
- `last_dispatch_budget` is the last recorded observation. Its `scope` is `ledger` for a shared file, so it can include other Runs. `executor_usage.total_steps` counts executor steps in the indicated Run or graph. A Run rejected before its first dispatch can show zero steps beside a full ledger.
- `max_steps_exceeded` with `error.code` equal to `request_budget_exhausted` is terminal. Check earlier work before starting another Run. In `runs list`, `error_code` describes an execution failure and `error` describes a problem reading the record. `finished_at` records the first terminal save for new Runs.
- A single dispatch can contain several provider requests. Use `status --rates FILE` for dated or overlapping rules. Check completeness, currency and rate coverage on the resulting `cost_report`. The offline `estimate.py` helper uses normalized dispatch counters with simple tables, or returns an existing report unchanged. External planning and review are outside the executor totals.

## Check the execution boundary

Use `csm executors list --brief`, then `csm executors inspect NAME`, `csm executors check NAME` and `csm executors audit NAME`. A local readiness check makes no model request. Only run live authentication or verification with authorization. Provide credential references through a supported auth mode and keep values out of arguments, plans and run logs.

If you see `policy_unavailable`, run `csm executors inspect NAME --refresh-policy` with the same configuration and auth selection. Refreshing the declaration does not call a model. For `csm executors verify NAME --mode offline`, check `summary.failed_gates` and `summary.unverified_gates` separately. Without a controlled offline fixture a plugin may pass G1 and leave G2–G8 unverified. This returns exit 1 even with no failed gate. Live verification requires separate authorization.

A passing environment verification covers the checks actually observed. The G5 assembly probe establishes marker delivery. Skill admission also requires evidence for discovery, body reads, companion files, subset selection, conflict detection and cross-task isolation. A stdio MCP probe cannot authorize HTTP. With a matching valid live record and additional evidence, use `csm executors verify NAME --bind-existing-verification --audit-evidence FILE`. This binds evidence without repeating live turns. See [verification and capability assessment](architecture.md#executor-environment-verification).

Inspect the effective sandbox, network policy, write locations and approval mode in the dry run. A Git worktree shares repository metadata. A plugin can have different native and host-enforced controls. Decline any weaker isolation that the user has not authorized for that executor and Run.

Registered resources have immutable versions. Compare the selected and current versions with `resources inspect ID --version N --brief`. Omit `--brief` for provenance, content previews and individual references. Use `resources update ID --from PATH --if-version N` to reject stale changes. `resources remove ID` previews a visibility change. `resources prune` previews physical reclamation. Supply the correct `--instances-dir` and `--state-dir` to both commands. Roots outside that scope are unknown. Resolve scan errors before applying. Review the preview and pass its digest to `resources prune --apply --preview-digest DIGEST`. Never use a different state root to work around a blocked scan.

Pruning retains the last version number for a removed ID. Registering the same ID again uses the next number, so an earlier `--if-version` cannot overwrite the new content. Reclaimed versions are unavailable. Pinned historical objects remain readable while retained.
