# CSM orchestration architecture

## Boundaries

| Package | Responsibility |
| --- | --- |
| `internal/workflow` | Typed role inputs and outputs, business state, request and result validation, interrupt payloads, and trace types |
| `internal/mockagent` | Mock implementations, per-call scripts, delays, errors, scenario presets, and mock call cursors |
| `internal/executor` | Role-independent contract, policy and session validation, subprocess lifetime and streams, and redaction |
| `internal/executor/fake` | Scripted Fake Executor and built-in subprocess worker |
| `internal/executor/contracttest` | Shared conformance tests using controlled adapter fixtures |
| `internal/roleadapter` | Builder prompts, step allocation, and translation from executor results to workflow state |
| `internal/orchestration` | Eino graph compilation, LocalState, routing, callbacks, interrupt handling, and checkpoint resume |
| `internal/storage` | Run directories, atomic writes, version and integrity validation, and process locks |
| `internal/cli` and `cmd/csm` | Run, status, and resume commands, payload decoding, process signals, JSON output, diagnostics, and exit codes |

Eino imports live in `internal/orchestration`. The executor core uses the Go standard library. Its subpackages build on that contract independently of workflow and Eino. A package import test checks these boundaries.

## Executor contract

`Executor` exposes `Name`, `Capabilities`, `Preflight`, and `Execute`. The workflow selects a role mode such as `executor` independently of the executor name, such as `fake`. The Builder adapter supplies the prompt, workspace, execution directories, policy, and session reference. It uses the same interface for the initial build, verifier rework, reviewer rework, and replanning.

Mock roles exercise graph behavior through in-process scripts. The Fake Executor drives a real child process to exercise execution and persistence behavior. Its work remains simulated. Its default security boundary reports native sandbox enforcement and network isolation as false. The Verifier remains mock in P3, so even an executor run carries the simulation disclaimer.

`ExecuteResult.Reported` carries unverified agent claims, including the summary, files changed, and commands run. `Observed` carries framework execution facts such as the step ID, exit code, timings, artifacts, security boundary, and session. A successful result has `OK=true`, `OutcomeCompleted`, `FailureNone`, and a nil Go error. Each non-success has `OK=false`, an outcome and failure kind, and a matching `*ExecutionError`. Timeout errors unwrap to `context.DeadlineExceeded`, and cancellation unwraps to `context.Canceled`. The Builder adapter returns an empty workflow output on failure. Orchestration preserves the error code in state and trace, including `protocol_error`, `policy_unsupported`, `env_error`, `paused_limit`, and `idle_timeout`.

Executor policy declares required native sandbox and network isolation capabilities. Unsupported requirements fail closed before execution. Every Builder execution defaults to `new`, including rework with a saved session. The Builder adapter uses `continue` or `recover_turn` only when explicitly configured. `continue` requires a saved session and session resume capability. `recover_turn` requires a session ID, matching recovery key, and interrupted-turn recovery capability.

A workflow resume re-enters a checkpointed graph node. On `csm resume`, `--builder-session-action` accepts `new` (the default) or `continue` for that invocation. With `continue`, Builder executions use the session reference from workflow state to reuse agent state in `SessionDataDir`. The invocation's choice is recorded in each step intent. Each subsequent resume defaults to `new`.

The Unix subprocess runtime streams bounded stdout lines and retains a bounded stderr tail. Only effective-progress events reset the idle timer. Ordinary logs still contribute to the observed log count. A bounded event queue keeps callbacks independent of pipe draining and cancellation. The runtime uses a dedicated process group and sends `SIGINT`, then `SIGKILL` after a brief grace period. These signals manage process lifetime. Filesystem and network isolation require separate OS enforcement. The Fake Executor worker also detects owner death and terminates its process group.

### Add an executor

1. Implement `internal/executor/<name>/<name>.go`. Implement the four contract methods, validate policy and session requests, and translate agent output into the matching result and error. Reuse `executor.RunProcess` for local binaries. Report capabilities and enforcement based on the adapter's actual behavior.
2. Add `internal/executor/<name>/<name>_test.go`. Run `contracttest.Run` with a factory and controlled scenario hooks. The suite always exercises preflight, result and error agreement, timeout, idle progress, process cleanup, credential redaction, and directory isolation. Each capability branch tests support or fail-closed behavior.
3. Add the selector for the new executor in `internal/cli/cli.go` and cover its selection and persisted behavior in `internal/cli/cli_test.go`. The existing `BuilderExecutorAdapter` supplies prompts, session routing, and step allocation to any implementation of the contract. Document the new CLI name and any required options in `README.md` and `skills/csm/SKILL.md`.

These are the integration points for the Codex adapter in P4 and for future autonomous Daphnis adaptation experiments. The Eino graph uses the same Builder interface for each adapter.

## Graph and state

Eino v0.9.23 compiles a `compose.NewGraph[graphSignal, workflow.State]` named `csm_orchestration`. `compose.AnyPredecessor` lets a node run when any incoming path becomes active, including after a loop. Fixed transitions use `AddEdge`. The verifier and reviewer use `AddBranch` with `compose.NewGraphBranch` to choose one successor each.

```mermaid
flowchart LR
    start([START]) --> planner --> builder --> verifier
    verifier -->|Pass| reviewer
    verifier -->|Rework| builder
    verifier -->|Budget exhausted| finalize
    reviewer -->|Approve or budget exhausted| finalize
    reviewer -->|Revise| builder
    reviewer -->|Replan| planner
    finalize --> finish([END])
```

Each node is a named `compose.InvokableLambda`. A small edge signal identifies its predecessor. The role nodes construct concrete inputs from business state and store accepted outputs for the next role. The finalizer emits a cloned `workflow.State` as the graph output.

`WithGenLocalState` initializes `*workflow.State` from the invocation context on a fresh run. On resume, Eino restores LocalState from the checkpoint. Nodes and branches access that authoritative state through `compose.ProcessState`, then synchronize a snapshot back to the invocation. On interruption, CSM takes the authoritative snapshot from `compose.ExtractInterruptInfo`. The persisted JSON state supplies a status view and a fallback for outcomes that occur before Eino restores the graph.

Each invocation has its own state, trace collector, and component instances. A successful replan records the next version, clears prior build, verification, and review results, and keeps independent plan history entries. Mock agent instances snapshot their consumed call indices into `run.json`. Resume creates new component instances from the persisted configuration and cursors.

## Routing, limits, and observability

- Verification failure can consume one verification rework and send feedback to the builder. A passing verification moves to review.
- A review revision can consume one review rework and send feedback to the builder. A replan can consume one replan and send feedback to the planner. Approval moves to the finalizer.
- Each budget is checked before scheduling a loop. Zero allows no loops for that route. Exhaustion sets a route-specific terminal status and sends the current state to the finalizer. Rework counters are cumulative across plan versions, with the total equal to the sum of both rework counters.
- One completed graph node consumes one step, including the finalizer. `node_finished` increments the trace's `completed_steps`. A pause leaves its node unfinished, and that node counts once when its rerun completes. The legacy `steps_executed` field counts node starts, including rerun attempts.
- Eino applies `compose.WithRuntimeMaxSteps` per invocation. CSM subtracts previously completed steps from the original max before resuming. If the remaining budget is zero or negative, CSM returns `max_steps_exceeded` without invoking Eino. A successful Planner, Builder, Verifier, Reviewer, and finalizer path consumes five steps in either mode.
- A per-run `callbacks.Handler`, built with `callbacks.NewHandlerBuilder` and provided via `compose.WithCallbacks`, records node starts, finishes, errors, and timings. The lambda wrappers emit lifecycle callbacks with `compose.WithLambdaCallbackEnable(true)`. Graph and branch code emit route selections and state updates. A mutex protects event order and timestamps. The optional diagnostic hook feeds CLI stderr.
- The interrupted result has `status: "interrupted"` and `error: null`. Its segment ends with `interrupted`. Resume keeps all prior events and starts the next numbered segment with `resumed`. Sequence numbers increase across segments. The node wrapper skips its error callback for interrupt and abort signals, and CSM filters those signals in the graph callback handler. Only terminal outcomes emit `run_finished`.
- Components receive the invocation context. Node errors, deadlines, cancellation, and exhausted step limits terminate the run with its latest state and trace.

## Interrupts, checkpoints, and resume

The Planner and Reviewer can run in `mock` or `external` mode. An external node builds a typed request from LocalState, then returns `compose.StatefulInterrupt` with the request and a small node state containing the node name and target plan version. Eino provides the root interrupt ID. CSM exposes it with the typed request as `interrupt` in CLI JSON.

The next invocation loads the checkpoint with `compose.WithCheckPointID(runID)` and passes the reply using `compose.ResumeWithData(ctx, interruptID, payload)`. Eino reruns the waiting node. The node uses `compose.GetInterruptState` to recover its saved position and `compose.GetResumeContext` to retrieve the typed reply. An entry without resume data re-interrupts before changing business state. A valid reply updates LocalState and continues through the same Eino edges and branches used in mock mode. An explicit abort terminates with `aborted`.

The graph installs a filesystem-backed `compose.CheckPointStore` with `compose.WithCheckPointStore`. Eino v0.9.23 uses its default `serialization.InternalSerializer` to persist graph state, node inputs, channels, and interrupt state. Initialization registers `workflow.State`, `graphSignal`, `workflow.PendingInterrupt`, `nodeInterruptState`, and `workflow.ResumePayload` once with `schema.RegisterName`. The serialized checkpoint supplies the execution position. The JSON snapshot and trace supply the public workflow view.

## Filesystem consistency

The state root is selected by `--state-dir`, then `CSM_STATE_DIR`, then `~/.csm/runs`. Each run gets a new directory under that root. CSM validates the ID before resolving the directory and refuses to reuse an existing path.

| File | Contents |
| --- | --- |
| `run.lock` | Stable lock file protected by a non-blocking exclusive Unix `flock` during execution |
| `checkpoint.bin` | Raw Eino checkpoint bytes, present once the graph has paused |
| `trace.jsonl` | One ordered JSON trace event per line |
| `run.json` | Commit point containing schema and graph versions, run and role metadata, limits, mock cursors, state snapshot, pending interrupt, and SHA-256 hashes and trace counters |

CSM writes a checkpoint first when Eino pauses, then writes the trace and commits `run.json` last. Each write uses a temporary file in the destination directory, a file sync, an atomic rename, and a directory sync. P3 requires `StorageSchemaVersion = 2` and `GraphVersion = "csm-p3-v1"`. Readers reject mismatches, including schema `1` and graph `csm-p2-v1`, and require a fresh run. Readers also validate trace SHA-256, sequence continuity, event count, and last sequence. An interrupted snapshot requires its matching final interrupt event and a non-empty checkpoint with the recorded SHA-256. A read that straddles file publication can reject the mixed snapshot.

Resume parses IDs and payload syntax, acquires the lock, checks the committed snapshot, and validates the response against its pending interrupt. These steps leave run files unchanged on failure. CSM publishes `running` in `run.json` before calling Eino. While that process runs, status can report the active lock and the last committed trace. The operating system releases the lock if the process is killed. A leftover `running` snapshot and every terminal status are ineligible for resume.

### Executor directories and credentials

| Contract directory | Path under the run | Lifetime |
| --- | --- | --- |
| `InstanceConfigDir` | `executors/<executor>/config` | Shared configuration for this executor instance |
| `SessionDataDir` | `executors/<executor>/sessions` | Session state retained across build steps and graph resumes for explicit reuse |
| `StepArtifactDir` | `artifacts/step-NNN-<executor>` | Exclusive directory for a single execution attempt |

Under the run lock, the store creates the step directory exclusively, writes its `intent.json`, and publishes the next sequence and last step ID in `run.json` before launch. The intent contains the run and step IDs, sequence, executor, workspace, execution mode, session action, and timestamp. A process crash can leave the intent and partial logs for inspection. A later run uses its own run ID and artifact history.

Run and executor directories use `0700`, and framework files use `0600`. Only the non-sensitive policy, selected executor, workspace, scenario, session reference, and step cursor are persisted from the executor configuration. The runtime treats the environment as launch-only data. It redacts non-empty credential values identified by sensitive environment key names from events, captured stderr diagnostics, and error summaries. Adapters redact agent-reported fields before they enter workflow metadata. Raw stdout and stderr logs and agent result files preserve the subprocess bytes, which may contain credentials. Apply the same access restrictions to copies of those artifacts.
