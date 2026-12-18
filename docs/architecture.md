# CSM orchestration architecture

CSM currently has two execution paths. The [fixed workflow](#graph-and-state) uses a single Builder and Eino checkpoints. The experimental [task plan](orchestration.md) uses Git-backed task and check DAGs with its own persisted state. Both use the same executor interface. The [orchestration refactor](orchestration-refactor-plan.md) describes future work.

## Versioned task graphs

`run --plan` uses graph `csm-task-plan-v1`. [Storage](../internal/storage/taskplan.go) uses schema 14 for Plan v1 and 15 for Plan v2, which supports `resource_refs`. [Schema 16](../internal/cli/plan_retention.go) takes precedence if the current plan or its history declares `revalidate_with`, or if the Run retains candidate records or result markers. A pending candidate requires verification on the new integration commit before approval. See the [runtime guide](runtime.md#文件归属与返工).

The task and check DAGs are validated separately. [Eino](../internal/orchestration/taskplan.go) passes completion signals along the dependency edges using `AllPredecessor`. The [CLI scheduler](../internal/cli/plan_scheduler.go) maintains readiness, concurrency limits and invalidation generations. Static `groups` remain a compatibility preview. The scheduler admits ready tasks in declaration order subject to global and executor limits. A failed check invalidates the target and its descendants. A new Eino pass can start while independent work is still running. A second attempt on the same task waits for its previous receipt. The coordinator serializes state publication and budget reservations under a run lock. Executor calls release the coordinator mutex and run in separate managed worktrees. Each join gets a fresh checkout. Verification reserves the shared Git refs while checking repository integrity. Already dispatched Builders can continue working in their own checkouts. Commands are selected by trusted ID, with full coverage required before review.

A single atomic run record holds the plan revision, configuration snapshots, task and attempt state, ref history, command report references and human decisions. Recovery reconstructs the DAG from this record. Native sessions remain task-local. An unfinished dispatch or command intent blocks automatic replay. Validated task deltas can be applied to a changed base when the declared inputs are identical. Git conflicts preserve the contributing worktrees. The final gate reloads report digests, checks command and commit bindings, and checks worktree identity and private refs.

The fixed workflow retains its existing storage 12/13 reader and Eino checkpoints. Keep the matching host, plugin binaries, credentials and state root for pending runs. Check that a rollback binary supports the specific storage schema and graph of each pending Run. Do not rewrite version fields. See the [operator guide](orchestration.md).

## Boundaries

| Package | Responsibility |
| --- | --- |
| `internal/workflow` | Typed role inputs and outputs, business state, request and result validation, interrupt payloads, and trace types |
| `internal/mockagent` | Mock implementations, per-call scripts, delays, errors, scenario presets, and mock call cursors |
| `internal/executor` | Role-independent contract, policy and session validation, JSON format and schema checks, subprocess lifetime and streams, and redaction |
| `internal/executor/fake` | Scripted Fake Executor and built-in subprocess worker |
| `internal/executor/teststub` | Non-simulated executor for offline tests |
| `sdk/go/cepp` | CEPP v2 wire types, strict JSON-RPC decoding, and bounded NDJSON framing |
| `sdk/go/isolation` | Path and environment validation, private file operations, and scoped integrity checks |
| `sdk/go/auth`, `resources`, and `plugin` | Credential handling, verified resources, plugin stdio runtime, and target CLI execution |
| `sdk/go/plugintest` | Developer-side CEPP harness and self-checks |
| `internal/executor/acceptance` | Framework-owned environment and auth verification gates |
| `internal/executor/pluginhost` | Locked plugin store, static discovery, live RPC adapters, and process supervision |
| `internal/executor/registry` and `internal/executor/builtins` | Executor metadata, version probing and compatibility, adapter hooks, and registration of compiled-in types |
| `internal/resources` | Versioned resource library, references and integrity checks |
| `internal/permission` and `internal/dispatchbudget` | Effective permission checks and dispatch reservations |
| `internal/usage` | Usage aggregation, coverage and cost estimates |
| `internal/verifier` | Trusted command execution, input pinning and reports |
| `internal/instance` | Private instance definitions, skill and MCP validation, and run-local resource copies |
| `internal/executor/contracttest` | Shared conformance tests using controlled adapter fixtures |
| `internal/roleadapter` | Builder prompts and report schema, business validation, pre-launch verification of plugin and target CLI identities, step allocation, and translation to workflow state |
| `internal/orchestration` | Eino graph compilation for both paths, plus fixed-workflow LocalState, routing, callbacks, interrupts and checkpoint resume |
| `internal/workspace` | Git repository inspection, managed worktree identity checks, code commits, diffs, rollback, and cleanup |
| `internal/storage` | Run directories, atomic writes, workflow snapshots, code manifests, process locks, run listing, and step usage |
| `internal/cli` and `cmd/csm` | Command parsing, discovery, execution setup, signal handling and JSON output. The CLI also owns task-plan scheduling, rework, recovery and delivery |

Eino imports live in `internal/orchestration`. The executor core uses the Go standard library. Its subpackages build on that contract independently of workflow and Eino. The workspace package uses the Go standard library and the local Git CLI. A package import test checks these boundaries. Core imports CEPP and isolation directly from the standalone SDK and shares credential redaction, SemVer, version probing, and MCP declaration validation. The Host retains plugin admission, compatibility evaluation, acceptance, and verification record signing and persistence. [Go Executor Plugin SDK](../sdk/go/README.md)

## CLI discovery and versioning

`CommandSpec` defines the command tree, aliases, usage, exit codes, and examples. Its `FlagSpec` entries build the real Go `FlagSet` for each command. Text help and deterministic `help --json` read those same flag registrations for names, types, defaults, and descriptions. JSON help also publishes required flags and dotted `config_schema` keys derived from executor registrations. Help exits before dispatch, so asking for help on a workflow command requires no workspace, config, or run state.

New fixed workflows use storage schema `13` and graph `csm-m01.4-v1`. The skill protocol is `m01.5` and the executor protocol is `cepp/v2` with manifest schema `2`. [`csm version`](../internal/cli/help.go) reports the build revision, both graph identifiers, supported task-plan storage versions, resource schema, skill and executor protocols, executor names and default paths. Version and help derive executor metadata from static discovery.

The CLI selects the configuration file from `--config`, then `CSM_CONFIG`, then `~/.csm/config.json`. Use `csm config show` to check sources and `csm config validate` to check the selected settings.

The Registry combines the built-in `fake` executor with independently installed CEPP plugins. Discovery verifies each manifest and entry digest and records failures per entry. The command tree and flag parser are independent of installed executors. Use `--executor-config <json-or-file>` on `run`, `executors check`, `instances create`, and `instances check`. For a run or check, configuration layers apply from lowest to highest precedence as executor defaults, `config.json`, named instance configuration when applicable, and `--executor-config`. The command merges objects recursively and validates the effective configuration with the selected executor.

The plugin directory comes from `--plugins-dir`, `CSM_PLUGINS_DIR`, or `~/.csm/plugins` in order. `csm plugins list` reports healthy and invalid entries, `inspect` reads the static manifest and checks integrity, and `verify` also checks the live CEPP handshake. Use `csm plugins install --from <dir>` to install and add `--upgrade` to replace an existing plugin. Install and upgrade publish a verified staging directory under the store lock. `csm plugins remove <name>` and upgrades consult active run locks in the selected `--state-dir`. [CEPP v2 specification](cepp-v2.md)

`version`, `help --json`, `plugins list`, `plugins inspect`, `executors list`, `instances list`, and `config init` launch zero plugin processes. `executors list` reports installed entry integrity and manifest declarations for plugins. Use `executors check` or `instances check` for live readiness evidence. `instances list` validates saved JSON, recognized configuration types from the manifest, and instance policy statically. `config init` writes manifest defaults into a private template. `executors inspect` and `instances inspect` can call live plugin inspection. `status` and `runs inspect` read saved execution evidence without probing executors.

### Executor CLI compatibility

For external executors, `version/probe` returns the target CLI's path, digest and version evidence from a dedicated short-lived plugin process. The Host hashes the resolved CLI file independently and applies the manifest's compatibility rules. Built-in simulated executors can report their embedded version directly. Readiness checks leave authentication and quota claims subject to the checks actually performed.

| State | Rule |
| --- | --- |
| `probe_failed` | A required probe could not run, exited unsuccessfully, timed out, or returned empty or invalid version output. |
| `incompatible` | A valid SemVer matches `IncompatibleVersions` or falls below `MinVersion`. |
| `verified` | A valid SemVer matches `VerifiedVersions` and passes the exclusion and minimum checks. |
| `unknown` | The probe succeeded and the version has no verified match. |

The minimum uses SemVer 2.0.0 precedence, including numeric ordering within prereleases and prerelease ordering before the corresponding release. Explicit lists match full parsed versions, including prerelease and build metadata. Record new verified entries only after isolated real smoke tests for the exact resolved binary. [Maintenance skill](../skills/csm-maintain/SKILL.md).

`executors check` and `instances check` report local readiness by default. They probe the target version after confirming binary availability, report a structured `cli_version` diagnostic, and require `verified`. Default checks make zero real model requests and report `live_auth_verified: false`. `csm run` requires a verified CLI by default. A new run can explicitly authorize an `unknown` version with `--allow-unverified-cli`, and stores that authorization with the exact version, path, and digest. `incompatible` and `probe_failed` always reject the run.

A plugin-backed run stores both `builder_plugin` and `builder_cli_version` in its integrity-checked snapshot. The first pins the manifest and plugin entry. The second pins the target CLI version, path and binary SHA-256. Resume and each Builder step verify both identities. `csm status` and `csm runs inspect` expose both pins. Schema versions `1` through `11` remain readable in `runs list` with `compatible: false`. Fixed-workflow resume and recovery accept schemas 12 and 13 with the same graph. See [transport across processes](#transport-across-processes) for schema 12.

## Executor instances

An instance definition lives at `~/.csm/instances/<name>/config.json` or under the selected `--instances-dir`. `instance.SchemaVersion = 3` defines a registered executor, its execution policy, auth selection, validated `executor_config`, and resource switches. Schema `1` and `2` definitions remain on disk and appear as invalid in `instances list`. Both inspection and opening the instance reject them.

`instances create` takes `--model`, `--effort`, `--idle-timeout`, `--sandbox-mode`, `--approval-mode`, `--network-access`, `--session-action`, `--require-native-sandbox`, and `--require-network-isolation`. Workflow entry points keep their Builder flags, including `--builder-model` and `--builder-effort` on `run` and `--builder-session-action` on `resume`. For new runs the CLI applies explicit workflow flags, instance values, global `default_model` and `default_effort`, and executor defaults in that precedence order and enforces mandatory executor security settings. The global config loader rejects `builder_model` and `builder_effort`.

`instances create` validates a private staged directory before publishing it, and refuses duplicate names. `instances list` reports corrupt definitions per entry. `instances inspect` reads the definition, effective config, available skills, and MCP summary. `instances check` also invokes the adapter's readiness hook. `instances remove` checks active locks in the selected state root and preserves historical runs. The start path holds a shared instance store lock through publication of the initial run metadata, and removal takes the exclusive lock before consulting active run locks.

An optional `skills/` directory contains individual skills and their supporting files. Each skill provides `SKILL.md` with YAML `name` and `description` frontmatter. Resource validation rejects hidden names, invalid paths, symlinks, and hard links. A run snapshots enabled skills and records the SHA-256 of each relative path's file content. The selected executor must support managed skills for the run to enable them. Fake rejects managed skills.

Optional `mcp.json` uses schema version `1` and safe server names. A `stdio` server has a command and optional arguments. An `http` server has an HTTP(S) URL. Both can declare environment variable names through `env_vars`. The schema rejects unknown fields, embedded URL credentials, and plaintext credential fields. CSM persists the declaration, digest, and server names for inspection and integrity validation. Fake reports `ManagedMCP=false` and rejects requests to enable MCP before subprocess launch.

### Authentication and three-layer assembly

Select `none`, `native_ambient`, `auth_file`, `env_var`, or `isolated_login` with `--auth-mode` and the matching credential reference flags. `isolated_login` defaults to `~/.csm/auth/<executor>`. The Host validates auth homes against the user's home, declared protected paths, and execution paths. An adapter's `SupportsNativeAuthRefresh` describes a capability. A caller authorizes that capability with `--allow-auth-refresh` for one of the eligible modes, and it defaults to false. An explicit run selector combined with a named instance must match the instance's auth selection.

Use `csm instances update` to edit a preset for future selections. The [resource library](../internal/resources/store.go) defaults to `~/.csm/resources`. Select resources using repeatable `--resource-ref` flags for one Builder or `resource_refs` on Plan v2 Builder nodes. [Resource selection](../skills/csm/SKILL.md#task-skills-and-managed-resources) describes how to check the pinned versions.

The Executor's native configuration is the first layer. The optional Instance adds persistent policy, config, `prompt.md`, skills, and MCP declarations. `instances create --system-instruction` or `--system-instruction-file` saves a private UTF-8 prompt. The Run adds temporary instructions, rules, skills, and MCP through `--run-instructions`, `--run-instructions-file`, `--run-rules-dir`, `--run-skills-dir`, and `--run-mcp-file`. Run resources also work with a directly selected Executor.

CSM combines Instance and Run resources deterministically in `executors/<scope>/config/`. `instructions.md` contains the Instance prompt followed by the Run instructions. Duplicate Skill or MCP server names fail with `resource_conflict`. `assembly.json` records provenance and digests. CSM verifies the snapshot on resume and before and after execution, forwards the managed inputs through CEPP, and loads MCP variable values only from the verified declaration and allowed keys. The workspace remains available for native project rules and contains no CSM assembly files.

### Executor environment verification

`csm executors verify <name>` runs eight gates for the declared contract, personal configuration isolation, Host integrity, native tools, layered assembly, session and run separation, auth reuse, and fail-closed validation. The Host materializes canaries and side-effect probes supplied by the adapter, bounds integrity checks to declared protected paths, and records Host observations and adapter reports in separate fields with scope and limitations. Auth state exemptions apply only when supported and explicitly authorized. Offline mode is the default and makes zero real model calls. A check without evidence stays `unverified`. Use `--mode live` for isolated live probes, or use `--live-auth` with `executors check` or `instances check`.

The plugin store saves the record under `.verifications/` with private permissions. It binds the plugin manifest and entry digests, target CLI path, digest and version, effective config digest, auth mode, and refresh authorization. Inspection and readiness report `valid`, `stale`, or `missing`. Upgrade and removal invalidate saved records. By default, a non-simulated CEPP Builder requires a current passing record and otherwise fails with `executor_unverified_environment`. `--require-live-verified` additionally requires a successful live auth probe. The fixed workflow can record an explicit `--allow-unverified-env` override in its immutable Builder snapshot. Write isolation is checked separately. Insufficient enforcement requires explicit per-Run authorization for the named executor via `--allow-weak-isolation NAME`. The [runtime guide](runtime.md#执行环境和协作契约) describes the macOS Host boundary.

A successful live plugin verification without a separate audit file [persists evidence from the gates](../internal/cli/executors.go). [Capability evaluation](../internal/cli/audit.go) distinguishes the covered capabilities from untested ones. For example, evidence for stdio MCP does not establish HTTP MCP support. Use `csm executors audit NAME` for the current assessment. Ordinary dispatch checks the binding without automatically running live acceptance.

## Executor contract

`Executor` exposes `Name`, `Capabilities`, `Preflight`, and `Execute`. `ExecuteRequest` carries the prompt, optional `SystemInstruction`, workspace, execution directories, policy, session reference, managed resource snapshot, and optional `OutputSchema`. `RequireOutputSchema` requests fail-closed behavior before launch. An unsupported requirement yields `policy_unsupported`, and an absent required schema or malformed supplied schema yields `env_error`. The Builder adapter uses this interface for the initial build, verifier rework, reviewer rework, and replanning.

Mock roles exercise graph behavior through in-process scripts. The Fake Executor drives a real child process to exercise execution and persistence behavior. Its work remains simulated. Its default security boundary reports native sandbox enforcement and network isolation as false. The Mock Verifier provides simulated verification, and real Builder self-reports need independent verification.

`ExecuteResult.Output` is an optional `*AgentOutput` carrying unverified `Text` or `Structured` JSON. Structured output passes through three layers.

1. `ValidateJSONPayload` enforces the byte limit and checks for a single UTF-8 JSON value with unique object keys, preserving exact integer and exponent tokens.
2. `ValidateOutputSchema` checks the caller's schema before launch. `ValidateStructuredOutput` checks the payload against the supported JSON Schema keywords, including types and nullable unions, properties, required fields, additional properties, enum values, and nested array items.
3. The role adapter interprets the result. `BuilderExecutorAdapter` owns the Builder schema and report fields. It requires a non-blank summary, handles `completed`, `blocked`, and `failed`, and marks the redacted report `unverified: true`. An executor without schema capability can supply a non-blank UTF-8 text summary within the 4 MiB limit.

`OutputSchema` governs output format only. Native sandbox and network isolation require independent enforcement, and the Verifier uses independent evidence for Builder claims.

`ExecuteResult.Observed` carries framework execution facts such as the step ID, exit code, timings, artifacts, security boundary, session, and token usage. A successful execution has `OK=true`, `OutcomeCompleted`, `FailureNone`, and a nil Go error. Each unsuccessful execution has `OK=false`, an outcome and failure kind, and a matching `*ExecutionError`. Timeout errors unwrap to `context.DeadlineExceeded`, and cancellation unwraps to `context.Canceled`. Orchestration leaves the workflow build result empty on failure and records the failed step, artifact paths, redacted stderr tail, exit code, session, and usage on `error.diagnostics` when a step has been allocated. It preserves error codes in state and trace, including `protocol_error`, `policy_unsupported`, `env_error`, `paused_limit`, and `idle_timeout`.

Executor policy declares required native sandbox and network isolation capabilities. Unsupported requirements fail closed before execution. The fixed workflow defaults to `new`, including rework with a saved session. Task plans have their own [verification repair policy](orchestration.md#返工与恢复). The Builder adapter uses `continue` or `recover_turn` only when explicitly configured. `continue` requires a saved session and session resume capability. `recover_turn` requires a session ID, matching recovery key, and interrupted-turn recovery capability.

A workflow resume re-enters a checkpointed graph node. On `csm resume`, `--builder-session-action` can override the run policy to `new` or `continue` for that invocation. With `continue`, Builder executions use the session reference from workflow state to reuse agent state in `SessionDataDir`. The invocation's choice is recorded in each step intent. When the flag is omitted, CSM uses the pinned run policy, which defaults to `new`.

The Unix subprocess runtime streams bounded stdout lines and retains a bounded stderr tail. Only effective-progress events reset the idle timer. Ordinary logs still contribute to the observed log count. A bounded event queue keeps callbacks independent of pipe draining and cancellation. The runtime uses a dedicated process group and sends `SIGINT`, then `SIGKILL` after a brief grace period. These signals manage process lifetime. Filesystem and network isolation require separate OS enforcement. The Fake Executor worker also detects owner death and terminates its process group.

### Add an executor

1. Implement the CEPP v2 methods using the language and target CLI of your choice. Go adapters can use the standalone SDK and reference plugin. Declare the supported capabilities, security defaults, and verified CLI versions in `plugin.json`.
2. Build an independent executable or supply an executable script, compute its entry SHA-256, and package it under `bin/` with the manifest.
3. Stage the package in a private plugin store. Follow the [onboarding guide](../skills/csm-expand/SKILL.md) for handshake, local readiness, authorized verification and publication of the verified package. The repository exercises this path with a standalone SDK consumer and independent Go and Python fixtures. [CEPP v2 specification](cepp-v2.md)

## Graph and state

The fixed workflow roles are Planner, Builder, Verifier, and Reviewer. The host supplies external Planner and Reviewer responses through CLI interrupts. Eino v0.9.23 compiles a `compose.NewGraph[graphSignal, workflow.State]` named `csm_orchestration`. `compose.AnyPredecessor` lets a node run when any incoming path becomes active, including after a loop. Fixed transitions use `AddEdge`. The verifier and reviewer use `AddBranch` with `compose.NewGraphBranch` to choose one successor each.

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

This section describes fixed workflows. Task plans use the [task graph record](#versioned-task-graphs) and reconstruct scheduling state on resume.

The state root is selected by `--state-dir`, then `CSM_STATE_DIR`, then `~/.csm/runs`. Each run gets a new directory under that root. CSM validates the ID before resolving the directory and refuses to reuse an existing path.

| File | Contents |
| --- | --- |
| `run.lock` | Stable lock file protected by a non-blocking exclusive Unix `flock` during execution |
| `checkpoint.bin` | Raw Eino checkpoint bytes, present once the graph has paused |
| `trace.jsonl` | One ordered JSON trace event per line |
| `run.json` | Commit point for workflow state, run and role metadata, trace and checkpoint integrity, and the current code checkpoint pointers |
| `checkpoints.json` | Code checkpoint and rollback history for a managed worktree run |
| `worktree/` | The linked checkout used for Builder execution and local review |

CSM writes a checkpoint first when Eino pauses, then writes the trace and commits `run.json` last. Each write uses a temporary file in the destination directory, a file sync, an atomic rename, and a directory sync. Run directories from schemas `1` through `11`, including P7c (`csm-p7c-v1`) and M01.1 (`csm-m01-v1`), stay on disk and appear in `runs list` with `compatible: false`. The `status`, `runs inspect`, `resume`, and `runs recover` commands reject those schemas and incompatible graph versions. Start a fresh run after a storage or graph version mismatch. Readers also validate trace SHA-256, sequence continuity, event count, and last sequence. An interrupted snapshot requires its matching final interrupt event and a non-empty checkpoint with the recorded SHA-256. A read that straddles file publication can reject the mixed snapshot.

Resume parses IDs and payload syntax, acquires the lock, checks the committed snapshot, and validates the response against its pending interrupt. These steps leave run files unchanged on failure. CSM publishes `running` in `run.json` before calling Eino. While that process runs, status can report the active lock and the last committed trace. The operating system releases the lock if the process is killed. A leftover `running` snapshot and every terminal status are ineligible for resume.

On a Builder-capable resume, the CLI re-probes before `MarkRunning`. This covers `plan_required`, `builder_paused_limit` with `--resume-build`, and the review decisions `revise` and `replan`. The probe must succeed and match the pinned raw and normalized version, resolved path, and recorded binary SHA-256. An incompatible version or a failed probe rejects the request. Rejections leave the committed metadata, checkpoint, and quotas intact. An explicit abort or `approve` at a review pause skips probing and binary checks. Managed worktree approval still verifies the clean checkout at its expected commit. Paused worktree runs must be aborted into the terminal `aborted` status before calling `runs cleanup`.

`runs list` returns an empty list for an absent state root. It checks each run independently and probes locks without waiting or creating files. Legacy versions, unreadable metadata, broken traces, and publication races are reported on the affected entry. A readable older snapshot has `compatible: false`. Each entry reports the executor type and `builder_instance` when present. Running snapshots remain visible, with `active_lock` distinguishing an execution that holds its lock from an unlocked snapshot. Stray files and directories without run markers are ignored. The list filters by status, sorts by `updated_at` descending and then by run ID ascending, and reports the match count before applying a limit. `runs inspect` shares the handler and flag definitions of `status`.

### Managed worktrees and code checkpoints

The CLI resolves `--workspace-mode` using the Builder mode and the executor registration's `Simulated` flag. A real executor defaults to `worktree` on a Git repository and requires explicit `direct` outside Git. Simulated executors default to `direct` and can opt into `worktree`. Mock Builders use `direct` and reject `worktree`.

CSM resolves the repository root and committed `HEAD`, inspects its porcelain status, and creates `<run_dir>/worktree` on `csm/<run_id>`. The Builder executes in that linked checkout. Source edits stay in the source checkout. A dirty source produces a stderr warning, and `workspace_spec` records `main_repo_dirty_at_start` and `main_repo_dirty_count`. A Git repository without a committed `HEAD` fails worktree setup. The saved workspace spec pins the repository root, branch, worktree path, gitdir, and base commit in `builder_snapshot_sha256`.

The generic `workflow.CodeManager` connects the graph to the CLI worktree manager. Before Builder execution it checks the clean secondary worktree, its Git registration and attached branch, the regular `.git` file and gitdir identity, the expected `HEAD`, and the absence of in-progress Git operations. After execution it also compares Git identity and reflog snapshots so it can detect history or checkout changes that were reversed before the Builder returned. A Git violation fails the Builder node with `git_state_violation` before verification. A failed Builder leaves its changes outside the checkpoint chain.

Workflow checkpoints track plan versions and history, quotas, step and resume counts, and the executor step cursor. Code checkpoints track commits on the managed branch and their manifest records. Each successful Builder step gets a checkpoint ID, even when no files changed. The record carries the execution mode, plan version, executor step ID, commit and parent, and diff statistics. The reviewer receives the latest active checkpoint.

Code publication proceeds under the run lock in four steps.

1. Create the Git commit in the managed worktree if files changed (an empty diff keeps the current commit SHA).
2. Create a private GC-protecting Git ref `refs/csm/<run_id>/checkpoints/<cp-ID>` using create-only `git update-ref <ref> <sha> ""` (covering both non-empty commits and empty-diff checkpoints pinning their existing commit) and verify it resolves strictly to `<sha>`.
3. Atomically replace `checkpoints.json` with a `0600` file recording `git_ref` alongside commit metadata.
4. Atomically update `run.json` with `code_checkpoints_sha256`, `last_code_checkpoint_id`, and `expected_worktree_head`.

The code update leaves the workflow checkpoint and trace alone. A subsequent workflow snapshot preserves the latest code pointers. Readers verify the manifest digest, base commit, active chain head, and latest active checkpoint against `run.json`. For a live checkout, resume, rollback, and cleanup strictly check its expected `HEAD`, Git registration, branch, identity, clean state, and private checkpoint refs (requiring every recorded `git_ref` to match its `commit_sha` and rejecting any orphan ref under `refs/csm/<run_id>/checkpoints/` left by an incomplete publication or tampering). Resume rejects a mismatch before `MarkRunning` without auto-repairing or fabricating audit records.

`status` and `runs inspect` read saved evidence without subprocesses. For interrupted and eligible terminal runs they check the checkout fingerprint and inspect loose or packed Git refs directly when available. The fingerprint includes ignored files in the checkout. For reftable repositories, inspection checks the saved table fingerprint. Git maintenance can change that fingerprint. Live Git operations validate the actual refs. `runs checkpoints` and `runs diff` use live Git checks where applicable. For running, failed, timed out, canceled and retry-exhausted runs, [inspection](../internal/cli/runs.go) relies on the committed state so diagnostic artifacts remain accessible. `runs list` reads saved state and lock information without opening the worktree.

When a review chooses replan and budget remains, `--rollback-to base` or an active checkpoint ID resets the managed worktree under the run lock before the planner runs. Git resets the tracked tree and removes untracked files with `git clean -fd`, while preserving all historical `refs/csm/<run_id>/checkpoints/*` refs so rolled-back commits survive reflog expiry and `git gc --prune=now`. CSM marks superseded code checkpoints `rolled_back`, records the rollback, and publishes the new active head. The same workflow history and counters continue into the next plan.

`runs checkpoints` reads the manifest. `runs diff` compares commit objects, defaulting to `base` through the active `head`. `runs cleanup` requires the run lock, released Executor locks, an allowed terminal status, the recorded branch and HEAD, and intact private checkpoint refs and secondary worktree registration. It removes exactly `<run_dir>/worktree` and preserves `csm/<run_id>`, private checkpoint refs, and artifacts. `--discard-dirty` is restricted to terminal failure, abort, and exhaustion. Interrupted and usage-limit pauses require `resume --abort` before cleanup. Abandoned running runs require explicit recovery. Diffs can still read pinned commit objects after cleanup and after manual branch deletion.

## Builder faults and crash recovery

Adapters propagate structured `Retryable` evidence for transient upstream TLS, TCP, proxy, stream, and server failures. Idle timeouts are recoverable through the environment budget. Invalid CLI results use the separate protocol budget. Unknown errors, authentication, policy, binary, version, run timeouts, cancellation, and Git state violations fail immediately. Environment and protocol retry counters are separate from verification, review, and replan counters. Every launched attempt has fresh intent and usage artifacts. Retries count against `MaxSteps`, and an environment retry uses a cancelable backoff. Direct mode disallows automatic retries.

The worktree manager records a bounded binary Git patch using a temporary index and keeps the actual index intact. The patch is capped at 4 MiB and saved with permissions `0600`. The corresponding private record tracks the base commit, failure, changed paths, SHA-256 of the saved bytes, rollback, and `complete`, `truncated`, `empty`, or `capture_failed` status. Failed captures block rollback. Divergent staged and unstaged versions of a path and nested repository content can make a single patch insufficient. Patch bytes stay out of prompts and Eino state. Rollback requires the Executor to have exited, released process locks, Git ownership, and saved evidence. Terminal failures preserve dirty files. Git rollback excludes ignored files, host files, MCP side effects, submodule contents, and `SessionDataDir` state.

A usage-limit fault becomes a native Eino `builder_paused_limit` interrupt with `paused_limit` status and exit 10. In worktree mode, pause publication follows evidence capture and rollback. `--resume-build` starts a new session, as do automatic retries and the first Builder re-execution after recovery. `--abort` terminates a pause without running the Builder. Direct mode can pause without Git rollback. Ordinary verification repair and review repair keep their existing session policies.

`MarkRunning` atomically records the prior pause, step and verifier cursors, active checkpoint and HEAD, and a digest of the committed pause metadata. `runs recover` holds `run.lock` and diagnoses an abandoned running run without writes by default. `--to-pause` requires matching cursors and no extra step or verify directories, clean managed Git state, intact refs without orphans, and matching checkpoint, trace, pending interrupt, and latest verification evidence. This proves recovery crossed no Builder or Verifier allocation boundary. Recovery preserves quotas, steps, usage, and audit history and appends `crash_recovered` without editing `checkpoint.bin`. `--abort` records `crash_aborted` and `run_finished`, preserves available crash evidence, and leaves cleanup subject to its normal ownership checks.

The Executor's inheritable `exec.lock` uses an open file description to detect the immediate child or any descendant retaining the descriptor. `process.json` records PID, process group, and start time for diagnosis. The lock outcome is independent of PID reuse. Recovery, rollback, and cleanup fail closed on a held lock. `RecoveryAssessment` reports `process_detection_scope: inherited_exec_lock`. A detached descendant can close inherited descriptors (including via `FD_CLOEXEC`) and use `setsid` to leave the original process group. Proving its absence requires OS-level containment.

The delivery summary records the branch, final commit, clean worktree check, cumulative diff, and limitations. Mock verification records `verification_mode: "mock"` and `code_verified: false`. Command verification compares `delivery.final_commit` to the persisted report’s `verified_commit` before completing the graph.

A Git worktree provides a separate checkout with shared Git data. It provides no OS sandbox. An executor with host access can still edit the source checkout, shared Git data, or external files. Rollback uses the target commit's ignore rules, and a hard reset can replace ignored paths that obstruct tracked files. Cleanup removes ignored files inside the checkout. Code checkpoints preserve Git submodule references, while submodule contents and files outside the worktree remain outside checkpoint recovery.

### Command verification and delivery

`internal/verifier` is an LLM-free process runner. It has no workflow or Eino dependency. `internal/roleadapter` connects it to the graph and storage. CLI `--verify-spec` and repeatable `--verify-cmd` supply CLI-locked argv. Storage includes the configuration in the immutable run snapshot. `Plan.verification_commands` may append uniquely identified commands. Builder self-reports never supply commands or evidence. A canonical SHA-256 covers the ordered merged command set.

The runner invokes structured argv directly and denies shell entrypoints, unsafe Go execution flags, and dangerous or credential-bearing environment keys. It resolves workdirs and leading Go `-C` or `--C` destinations against the workspace, including symlinks. Direct `go test` gets `-json` and `-count=1` if absent, immediately after the leading chdir option when present and before package, flag, or test-argument suffixes. Original and effective argv are saved. The runner uses private `HOME` and `TMPDIR`, an allowlisted environment, bounded private logs, and a process group with interrupt and kill cleanup. On macOS, [Git-bound command verification](../internal/verifier/verifier.go) restricts writes to the private HOME, TMPDIR and `/dev/null`. Direct mode and other platforms lack this write restriction. Tests can read host files and access the network. Both workflows [pin supported external script and file arguments](runtime.md#run-级验收) to the Run.

Go JSON output provides executed, passed, failed, skipped, and no-test-package counts or identities. A successful exit with disallowed skips or zero executed Go tests fails. A no-test package is allowed if another package executes tests. Individual command specs can set `allow_skip`. Other test commands can report recognizable text skip markers. Anti-Skip provides observability without proving tests retained their coverage.

The default policy runs all commands in declared order. Parent cancellation, environment failure, and integrity failure stop the remaining commands. In worktree mode, CSM checks clean state, active HEAD, Git state, and private checkpoint refs before verification and at command boundaries. A mutation records `worktree_mutated` evidence and terminates with `verification_worktree_mutated`. The checkout is preserved and Verify Repair quota remains unchanged. These checks sample boundaries. Ignored files, temporary changes, external paths, and processes escaping their group may escape observation.

Only command failure, timeout, disallowed skip, and zero tests consume Verification Repair quota. The Builder receives bounded redacted feedback from observed command results. Verification Repair starts a new session unless `--verify-repair-session-action continue` was pinned and the saved session and executor capability support it. Review Repair defaults to a new session, with the explicit per-resume Builder session override retained.

Each executed attempt has a private `artifacts/verify-NNN` directory with `0600` raw logs and an atomic `report.json`. A reference in `run.json` binds the report digest to the attempt ID, checkpoint ID, verified commit, plan version, and command-set digest. Status and resume verify the latest reference and report invariants. `runs verification` checks each persisted report and reads the latest reference without subprocesses. Before delivery, worktree mode reloads the evidence and validates its invariants, plan, command set, and checkpoint again. Only a passing report bound to the active final commit allows verified delivery. Revise and replan require fresh verification. Direct mode discloses its lack of Git binding and delivery gate.

### Executor directories and credentials

| Contract directory | Path under the run | Lifetime |
| --- | --- | --- |
| `InstanceConfigDir` | `executors/<scope>/config` | Immutable resource snapshot for the run |
| `SessionDataDir` | `executors/<scope>/sessions/env-NNN` | Private native runtime state for one Session |
| `StepArtifactDir` | `artifacts/step-NNN-<executor>` | Exclusive directory for a single execution attempt |

Under the run lock, the store creates the step directory and its `0700` `tmp/`, writes the step's `intent.json`, and publishes the allocation cursors in `run.json` before launch. A `new` action allocates an empty session directory. `continue` and `recover_turn` reuse the Host-bound `env_id`, recorded in the intent as `session_env_id`. Session directories may hold credentials and stay outside resource snapshots and artifact exports. A process crash can leave the intent and partial logs for inspection. Recovery checks the session allocation cursor alongside the step and verifier cursors.

Run and executor directories use `0700`, and framework files use `0600`. Before invoking the graph, CSM persists the selected executor and instance, workspace, non-sensitive Builder policy, adapter-validated `builder_config`, `builder_auth` references, `builder_resources` manifest, and the binary pins. The `builder_cli_version` pin includes the resolved path, binary SHA-256 when recorded, raw and normalized versions, compatibility status, declared verified versions, and any per-run authorization. Plugin-backed runs also store `builder_plugin` with the plugin and protocol versions and both installed digests. The store includes both pins in `builder_snapshot_sha256`, validates the digest and resource copies on resume, and rejects changes to committed Builder settings. The source instance and global config may change or disappear between segments. The session reference and step cursor track execution progress separately.

`BuilderExecutorAdapter` verifies the pin again at the start of each Builder step before preflight, step allocation, and subprocess launch. The remaining time-of-check to time-of-use (TOCTOU) window spans the probe through `execve`. The binary and other execution inputs can change in that interval, so the version pin does not constitute an immutable execution environment snapshot.

The runtime treats the environment as launch-only data. It redacts non-empty credential values identified by sensitive environment key names from events, captured stderr diagnostics, and error summaries. Adapters redact agent-reported fields before they enter workflow metadata. Raw stdout and stderr logs and agent result files preserve the subprocess bytes, which may contain credentials. Apply the same access restrictions to copies of those artifacts.

### Executor token accounting

The Builder adapter forwards usage from both successful and failed allocated steps to storage. Storage atomically publishes a private `usage.json` in the existing artifact directory. Each file is keyed to the step intent, so retrying a write replaces that step's observation. Workflow state retains the latest successful observation or failure diagnostics with additive counters.

Status derives `token_usage.steps` from unique intents in allocation order and exposes the latest entry as `last_step`. A matching saved build observation or failure diagnostic can supply counts when an individual usage record is missing. For older steps whose usage was never persisted, only their allocations are known.

`run_total` sums the known entries and reports the numbers of known, unknown, and total steps. Completeness is `complete` when every step has usage, `partial` when at least one known and one unknown step exist, `unknown` when only unknown steps exist, and `none` when the run has no allocations. Uncached input is derived when total input and cached input are consistent. The aggregate flags uncached input as known when every contributing known step has a valid uncached count. Reasoning output is a subset of output tokens. The scope is `executor_only`, which covers executor usage observations, including the Fake Executor's simulated counts. Usage by external Planner and Reviewer processes, including `agy`, is outside this scope.

## Transport across processes

Schema 13 binds a validated, credential-free proxy selection to the private Builder snapshot. An empty object records direct transport. A resumed Builder uses that snapshot even after global defaults change. Status discloses enabled state and consistency only.

Schema 12 has no transport snapshot. For a real Builder, `transport_unknown` leaves the interrupt pending. Add `--confirm-transport-from <original-config.json>` to the same resume command only when the original proxy selection is known. Use a file containing `{}` to explicitly confirm no proxy. Only proxy fields are imported. Migration and the transition to running share one locked metadata publication. Approval and abort require no confirmation or target probe. Keep matching plugins and CLI binaries available for unfinished runs.

## Pre-launch decisions

Both checks, preview and launch resolve each policy field using explicit flag, nonempty instance setting, global default and adapter evidence in order. An explicitly empty flag stops inheritance. The launch policy contains only overrides. The effective view also shows inferred fixed values and known defaults. Only a confirmed conflict with a global effort preference permits omission. Model conflicts, instance requirements and explicit conflicts fail closed. Unknown or passthrough values remain subject to adapter and upstream checks.

Static brief discovery reads manifests and historical records only. Local inspection can explicitly refresh an optional [CEPP declaration](cepp-v2.md#optional-local-policy-description). Its binding covers the plugin, target CLI, normalized config and auth selection. Readiness, environment acceptance and evidence from an individual run have different scopes. Verification still uses the controlled fixture resources, timeout, disabled tool networking and request budget. The model and effort alone do not invalidate a binding.

Preview checks source resources, prospective run and session paths, checkout and branch conflicts before reserving a run. It neither allocates a session nor invokes Eino or Verifier. The real run compares assembly digests and repeats runtime checks. On macOS, the launcher denies writes to declared personal paths for control calls and descendants. Explicitly authorized refresh exceptions apply only to the corresponding state in eligible launches. New real plugin tasks generally permit networking unless restricted by policy. When the Host disables tool networking, configured loopback proxy ports can still be reachable by tools.
