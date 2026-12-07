# CSM orchestration architecture

## Boundaries

| Package | Responsibility |
| --- | --- |
| `internal/workflow` | Typed inputs and outputs for four component interfaces, serializable business state, request and result contracts, and trace types |
| `internal/mockagent` | Mock implementations, per-call scripts, delays, errors, and scenario presets |
| `internal/orchestration` | Graph compilation, state access, routing policy, callback handling, and terminal results |
| `internal/cli` and `cmd/csm` | Flag validation, component selection, process signals, JSON output, diagnostics, and exit codes |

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

`WithGenLocalState` binds the run's state from the invocation context. Nodes and branches read and update it through `compose.ProcessState`. One compiled runnable can serve concurrent invocations, each with its own state, trace, and stateful component instances. A successful replan records the next plan version and clears prior plan results. The plan history keeps independent snapshots. State holds JSON data and structured errors. Runtime objects such as components and callbacks live in the invocation context.

## Routing, limits, and observability

- Verification failure can consume one verification rework and send feedback to the builder. A passing verification moves to review.
- A review revision can consume one review rework and send feedback to the builder. A replan can consume one replan and send feedback to the planner. Approval moves to the finalizer.
- Each budget is checked before scheduling a loop. Zero allows no loops for that route. Exhaustion sets a route-specific terminal status and sends the current state to the finalizer. Rework counters are cumulative across plan versions, with the total equal to the sum of both rework counters.
- Eino enforces `compose.WithRuntimeMaxSteps`. Each executed graph node uses one step in this topology, including the finalizer. The engine maps `compose.ErrExceedMaxSteps` to `max_steps_exceeded`.
- A per-run `callbacks.Handler`, built with `callbacks.NewHandlerBuilder` and provided via `compose.WithCallbacks`, records node starts, finishes, errors, and timings. The lambda wrappers emit lifecycle callbacks with `compose.WithLambdaCallbackEnable(true)`. Graph and branch code emit route selections and state updates. A mutex protects event order and timestamps. The optional diagnostic hook feeds CLI stderr.
- The engine records a terminal status and a `run_finished` event for every returned run. When Eino returns early because of a node error, deadline, cancellation, or step limit, the engine uses the current state and trace to produce the result without invoking additional role nodes. Components receive the invocation context and must cooperate with cancellation.

## Connecting real executors

1. Add adapters that implement the relevant `workflow.Planner`, `workflow.Builder`, `workflow.Verifier`, or `workflow.Reviewer` interface. Keep Codex CLI and Daphnis v0.2.0 subprocess arguments, output parsing, and lifecycle handling inside those adapters.
2. Map each tool's result into the typed workflow output. For example, the verifier returns pass or fail with feedback, and the reviewer returns approve, revise, or replan. Return an error when the executor fails to run or cannot produce a usable result. Carry context deadlines and cancellation to the subprocess.
3. Update CLI component construction to supply the real adapters and corresponding `ExecutorMode` and `Simulated` metadata. Keep the mock factory and presets available for deterministic testing. Existing graph edges and quota policy can serve those adapters through the same interfaces.

## Interrupts, checkpoints, and resume

Business state is JSON-serializable, which makes it suitable as the graph's business payload for an Eino checkpoint. Eino checkpoints also contain pending node inputs, channels, and interruption metadata. A CSM result or trace alone cannot restore graph execution.

A future phase can configure a persistent `compose.CheckPointStore` with `WithCheckPointStore` and verify serialization of the complete checkpoint with the default or a custom `compose.Serializer` supplied via `WithSerializer`. Custom types held in interfaces, such as state and graph input in the checkpoint, need stable serialization identities. Keep checkpoint and graph schema versions compatible and test round trips across processes.

For a deliberate Antigravity pause, the orchestration layer can return `compose.Interrupt` or `compose.StatefulInterrupt` at a safe node boundary. The stateful variant stores the component's resumption payload, which the rerun receives through `GetInterruptState`. CSM would expose the checkpoint and interrupt IDs to Antigravity, bind a new runtime context, and invoke the graph with `WithCheckPointID` plus a context prepared by `compose.Resume` or `compose.ResumeWithData`. Restored Eino state must also become the authoritative source for later CSM result snapshots. Node wrappers and status handling would need to recognize interruption as a resumable outcome.

This release runs in one process without checkpoint persistence or a resume command. Component instances, mock call positions, and the trace collector live in memory. A cross-process resume needs a policy for restoring those positions and preserving trace continuity, consistent quota and step accounting across invocations, and idempotency for executor side effects when an interrupted node is rerun. OS signal cancellation and timeouts terminate the current run.
