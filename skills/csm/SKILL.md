---
name: csm
description: Check CSM connectivity and run simulated orchestration tasks with mock agents.
---

# CSM

Run `csm` or `csm ping` to check connectivity. Parse stdout and confirm exit code 0 and `{"status":"ok","name":"CSM"}`.

Run `csm run --task "Simulate adding a health check"` to execute a mock workflow. Pass arguments directly as an argument list where possible. When using a shell, quote task text and paths so they are passed as single values.

- Use `--task-id` to supply a task identifier.
- Set both rework limits with `--max-rework`. Use `--max-verify-reworks` and `--max-review-reworks` for individual overrides, `--max-replans` for replanning, and `--max-steps` for graph steps. Zero disables a rework or replan loop.
- Use `--timeout 30s` to bound graph execution. SIGINT or SIGTERM requests cancellation.
- Use `--mock-scenario` to select `happy_path` (default), `verify_rework`, `review_revise`, `replan`, `verify_budget_exhausted`, `review_budget_exhausted`, `replan_budget_exhausted`, `builder_error`, or `slow`. Pass a JSON file path or inline JSON object with `--mock-config` to replace the scenario with a custom script.

Capture stdout, stderr, and the process exit code separately. Parse stdout as one JSON object even when the process exits nonzero. Use `status`, `error`, `state`, and `trace` for factual reporting. CSM writes its `[MOCK]` diagnostics to stderr.

| Exit | Report |
| --- | --- |
| 0 | Completed mock workflow |
| 1 | Failed, with the error message and node if available |
| 2 | Controlled stop, with the specific budget or graph step status |
| 124 | Timed out |
| 130 | Canceled |

Confirm `simulated: true` and `executor_mode: "mock"` when reporting a workflow result. Describe the planning, changes, verification, and approval as simulated. Report real file changes or test results only when you have independent evidence of that work. If the process fails to launch or stdout cannot be parsed, report the observed failure and any available diagnostics.
