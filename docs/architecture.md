# CSM orchestration architecture

## Boundaries

| Package | Responsibility |
| --- | --- |
| `internal/workflow` | Typed role inputs and outputs, business state, request and result validation, interrupt payloads, and trace types |
| `internal/mockagent` | Mock implementations, per-call scripts, delays, errors, scenario presets, and mock call cursors |
| `internal/orchestration` | Eino graph compilation, LocalState, routing, callbacks, interrupt handling, and checkpoint resume |
| `internal/storage` | Run directories, atomic writes, version and integrity validation, and process locks |
| `internal/cli` and `cmd/csm` | Run, status, and resume commands, payload decoding, process signals, JSON output, diagnostics, and exit codes |

Eino imports live in `internal/orchestration`. Component implementations depend on the workflow interfaces, so a component can run in a unit test or another host without Eino. A package import test checks this boundary.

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

CSM writes a checkpoint first when Eino pauses, then writes the trace and commits `run.json` last. Each write uses a temporary file in the run directory, a file sync, an atomic rename, and a directory sync. Readers validate storage schema version `1`, graph version `csm-p2-v1`, trace SHA-256, sequence continuity, event count, and last sequence. An interrupted snapshot also requires its matching final interrupt event and a non-empty checkpoint with the recorded SHA-256. A read that straddles file publication can reject the mixed snapshot.

Resume parses IDs and payload syntax, acquires the lock, checks the committed snapshot, and validates the response against its pending interrupt. These steps leave run files unchanged on failure. CSM publishes `running` in `run.json` before calling Eino. While that process runs, status can report the active lock and the last committed trace. The operating system releases the lock if the process is killed. A leftover `running` snapshot and every terminal status are ineligible for resume.
