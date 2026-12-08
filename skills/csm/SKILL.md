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

Capture stdout, stderr, and the process exit code separately. Parse stdout as one JSON object even when the process exits nonzero. Use `status`, `error`, `state`, and `trace` for factual reporting. CSM writes diagnostics to stderr with `[CSM]` for Codex runs and `[MOCK]` for mock and Fake Executor runs.

## Exercise the Fake Executor

Use `csm run --task "Exercise the builder subprocess" --builder-mode executor --builder-executor fake --workspace <existing-directory>`. Mock agents exercise workflow behavior with in-process scripts. The Fake Executor tests the role-independent Executor contract with a real child process and simulated agent work. It can use `--fake-executor-scenario` with `happy_path`, `protocol_error`, `env_error`, `paused_limit`, `idle_timeout`, or `slow`.

Use `--builder-idle-timeout 5s` to bound time without effective progress. The Fake Executor reports native sandbox and network isolation capabilities as false. Either `--require-native-sandbox` or `--require-network-isolation` therefore yields `policy_unsupported`. Process-group cleanup manages lifecycle. OS sandbox enforcement requires a capable adapter.

The Builder's `reported` section is unverified self-report. Its `observed` section records execution facts such as exit code, session, artifact paths, and security boundary. In Go, a successful Executor result is completed with `OK=true` and nil error. Each unsuccessful result carries a matching `*ExecutionError`. In CLI JSON, use the precise workflow error code, including `idle_timeout` or `paused_limit`.

Executor storage has three directories per run. `InstanceConfigDir` stores shared configuration. `SessionDataDir` keeps sessions across steps and resumes. `StepArtifactDir` holds a unique step's logs, result, and pre-launch `intent.json`. CSM persists the selection, workspace, non-sensitive policy, and session metadata. Treat raw logs and raw results as private because they can contain credentials. Events, diagnostic tails, and summaries apply credential redaction.

P4 requires storage schema `3` and graph version `csm-p4-v1`. Start a fresh run if CSM rejects an older schema or graph version.

When adding an executor, implement the contract in `internal/executor/<name>/<name>.go` and run `contracttest.Run` against controlled fixtures in `<name>_test.go`. Add its selection in `internal/cli/cli.go` and test it in `internal/cli/cli_test.go`. The shared Builder adapter handles workflow integration. [Architecture and integration details](../../docs/architecture.md#add-an-executor).

## Run a Codex Builder with external agy roles

Start CSM with External Planner (`agy`), Codex Builder, Mock Verifier, and External Reviewer (`agy`).

```sh
csm run --task "Implement the requested change" --run-id feature-run \
  --planner-mode external --builder-executor codex --workspace /path/to/workspace \
  --reviewer-mode external
```

When CSM pauses at `plan_required`, use the Planner input as the task for `agy` and ask it to write the plan JSON. Resume with the current interrupt ID and `--plan-file`. CSM runs the Codex Builder and Mock Verifier, then pauses at `review_required`. Give `agy` the Reviewer input and the evidence it needs to assess the change. Resume with the review JSON or decision flags. The Codex Builder performs real code execution. The Mock Verifier provides simulated verification.

Set `--builder-model` and `--builder-effort` or put `builder_model` and `builder_effort` in `~/.csm/config.json`. Select a different config with `--config` or `CSM_CONFIG`. The `codex` object accepts `binary_path`, `auth_source`, `proxy` with `http_proxy`, `https_proxy`, `all_proxy`, and `no_proxy`, `preflight_enabled`, `preflight_timeout_ms`, and `allow_project_docs`. The corresponding CLI overrides are `--codex-bin`, `--codex-auth-source`, `--codex-http-proxy`, `--codex-https-proxy`, `--codex-all-proxy`, `--codex-no-proxy`, `--codex-preflight`, `--codex-preflight-timeout`, and `--codex-disable-project-docs`. Use URLs without embedded credentials. CSM persists the resolved settings for cross-process resume.

Supply `OPENAI_API_KEY` via the process environment or use the default private copy of `~/.codex/auth.json`. An explicit auth source is a path. Keep API keys and credential contents out of configuration, prompts, and review payloads.

Each Builder invocation starts a fresh Codex session by default. If the user requests continuation, pass `--builder-session-action=continue` on the resume command that triggers the next Builder step. CSM uses the saved thread ID from that run and reports a failure if continuation fails. Examine `error.diagnostics` for the exit code, redacted stderr tail, usage, session, and private artifact paths.

## Act as Planner or Reviewer

For a new run, choose `--planner-mode external`, `--reviewer-mode external`, or both as requested. Omitted roles default to mock. The Builder can use the Codex or Fake Executor, and the Verifier uses a mock agent. A run with an external role reports `executor_mode: "hybrid"` and `simulated: true`. If the user supplies an existing run ID, begin with `csm status`.

1. Use the latest result or `csm status --run-id <run-id>` to obtain the current `interrupt`. Proceed only when `status` is `interrupted` and use that interrupt's exact `interrupt_id`.
2. For `plan_required`, read `planner_input` and prepare a plan for the supplied requirement and plan version. If a previous plan and feedback are present, address the feedback in the new plan. Submit JSON with a non-blank `summary`, at least one non-blank entry in `steps`, and any `acceptance_criteria`. Use `csm resume --run-id <run-id> --interrupt-id <interrupt-id> --plan-json '<JSON>'` or supply the JSON path with `--plan-file`.
3. For `review_required`, read `reviewer_input` and assess the plan with the supplied build output and mock verification result. Treat executor self-reports as unverified. Submit `--decision approve|revise|replan` with `--summary` and optional `--feedback`, or use `--review-json` or `--review-file` with one object containing those fields. `revise` reworks the current plan. `replan` requests a new plan version.
4. At either pause, use `--abort` with optional `--reason` when directed to stop. An abort uses its own resume command with no plan or review flags.
5. Follow each new pause with its newly issued interrupt ID. On a rejected response, inspect the JSON error and use `status` to confirm the current pause before correcting the payload. A lock error means another command is operating on the run. A valid status of `running` with `active_lock: false` is ineligible for resume.

Each executor build starts a new session by default, including builds triggered by rework. When the user requests continuation, pass `--builder-session-action=continue` on that `csm resume` invocation. Continuation requires a saved Builder session in a compatible executor. Use `--builder-session-action=new` to select the default explicitly.

Each successful resume extends the existing trace with a new segment beginning at `resumed`. Use `completed_steps` for the cumulative step budget. A pause leaves `error: null` and consumes no completed step for the waiting node. Quotas and mock script positions carry across resumes.

## Report the result

| Exit | Report |
| --- | --- |
| 0 | Completed workflow, successful connectivity check, or readable status snapshot |
| 1 | Rejected command or failure, with the error message and node if available |
| 2 | Aborted or stopped by an executor usage limit or a workflow budget |
| 10 | Interrupted and waiting for the identified external role |
| 124 | Timed out, including an `idle_timeout` |
| 130 | Canceled |

Use `role_modes` to report which roles were external. Describe Mock Agent and Fake Executor work and mock verification as simulated, including in hybrid runs. Report real file changes or test results only when you have independent evidence of that work. If the process fails to launch or stdout cannot be parsed, report the observed failure and any available diagnostics.
