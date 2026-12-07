---
name: csm
description: Run CSM workflows and act as the external Planner or Reviewer at a resumable checkpoint.
---

# CSM

Run `csm` or `csm ping` to check connectivity. Parse stdout and confirm exit code 0 and `{"status":"ok","name":"CSM"}`.

Run `csm run --task "Simulate adding a health check"` to execute a mock workflow. Pass arguments directly as an argument list where possible. When using a shell, quote task text and paths so they are passed as single values.

- Use `--task-id` to supply a task identifier and `--run-id` to choose a unique run identifier. CSM generates any omitted ID. Keep the run ID to look up or resume the workflow.
- Use the same state root across processes. CSM uses `--state-dir`, then `CSM_STATE_DIR`, then `~/.csm/runs`.
- Set both rework limits with `--max-rework`. Use `--max-verify-reworks` and `--max-review-reworks` for individual overrides, `--max-replans` for replanning, and `--max-steps` for graph steps. Zero disables a rework or replan loop.
- Use `--timeout 30s` on `run` or `resume` to bound that invocation. SIGINT or SIGTERM requests cancellation.
- Use `--mock-scenario` to select `happy_path` (default), `verify_rework`, `review_revise`, `replan`, `verify_budget_exhausted`, `review_budget_exhausted`, `replan_budget_exhausted`, `builder_error`, or `slow`. Pass a JSON file path or inline JSON object with `--mock-config` to replace the scenario with a custom script.

Capture stdout, stderr, and the process exit code separately. Parse stdout as one JSON object even when the process exits nonzero. Use `status`, `error`, `state`, and `trace` for factual reporting. CSM writes its `[MOCK]` diagnostics to stderr.

## Act as Planner or Reviewer

For a new run, choose `--planner-mode external`, `--reviewer-mode external`, or both as requested. Omitted roles default to mock. Builder and Verifier remain mock. A run with an external role reports `executor_mode: "hybrid"` and `simulated: true`. If the user supplies an existing run ID, begin with `csm status`.

1. Use the latest result or `csm status --run-id <run-id>` to obtain the current `interrupt`. Proceed only when `status` is `interrupted` and use that interrupt's exact `interrupt_id`.
2. For `plan_required`, read `planner_input` and prepare a plan for the supplied requirement and plan version. If a previous plan and feedback are present, address the feedback in the new plan. Submit JSON with a non-blank `summary`, at least one non-blank entry in `steps`, and any `acceptance_criteria`. Use `csm resume --run-id <run-id> --interrupt-id <interrupt-id> --plan-json '<JSON>'` or supply the JSON path with `--plan-file`.
3. For `review_required`, read `reviewer_input` and assess the plan with the supplied mock build and verification results. Submit `--decision approve|revise|replan` with `--summary` and optional `--feedback`, or use `--review-json` or `--review-file` with one object containing those fields. `revise` reworks the current plan. `replan` requests a new plan version.
4. At either pause, use `--abort` with optional `--reason` when directed to stop. An abort uses its own resume command with no plan or review flags.
5. Follow each new pause with its newly issued interrupt ID. On a rejected response, inspect the JSON error and use `status` to confirm the current pause before correcting the payload. A lock error means another command is operating on the run. A valid status of `running` with `active_lock: false` is ineligible for resume.

Each successful resume extends the existing trace with a new segment beginning at `resumed`. Use `completed_steps` for the cumulative step budget. A pause leaves `error: null` and consumes no completed step for the waiting node. Quotas and mock script positions carry across resumes.

## Report the result

| Exit | Report |
| --- | --- |
| 0 | Completed workflow, successful connectivity check, or readable status snapshot |
| 1 | Rejected command or failure, with the error message and node if available |
| 2 | Aborted or stopped by a rework, replan, or graph step limit |
| 10 | Interrupted and waiting for the identified external role |
| 124 | Timed out |
| 130 | Canceled |

Use `role_modes` to report which roles were external. Describe mock builds and verification as simulated, including in hybrid runs. Report real file changes or test results only when you have independent evidence of that work. If the process fails to launch or stdout cannot be parsed, report the observed failure and any available diagnostics.
