# CSM orchestration architecture

## Boundaries

| Package | Responsibility |
| --- | --- |
| `internal/workflow` | Typed role inputs and outputs, business state, request and result validation, interrupt payloads, and trace types |
| `internal/mockagent` | Mock implementations, per-call scripts, delays, errors, scenario presets, and mock call cursors |
| `internal/executor` | Role-independent contract, policy and session validation, subprocess lifetime and streams, and redaction |
| `internal/executor/codex` | Codex CLI command, isolated credentials and sessions, connectivity preflight, and JSONL result handling |
| `internal/executor/daphnis` | Daphnis CLI command, provider-filtered `.env` and session isolation, managed skills/opt-in MCP, connectivity preflight, and JSONL result handling |
| `internal/executor/fake` | Scripted Fake Executor and built-in subprocess worker |
| `internal/executor/registry` and `internal/executor/builtins` | Executor metadata, version probing and compatibility, adapter hooks, and registration of compiled-in types |
| `internal/instance` | Private instance definitions, skill and MCP validation, and run-local resource copies |
| `internal/executor/contracttest` | Shared conformance tests using controlled adapter fixtures |
| `internal/roleadapter` | Builder prompts, pre-launch version verification, step allocation, and translation from executor results to workflow state |
| `internal/orchestration` | Eino graph compilation, LocalState, routing, callbacks, interrupt handling, and checkpoint resume |
| `internal/workspace` | Git repository inspection, managed worktree identity checks, code commits, diffs, rollback, and cleanup |
| `internal/storage` | Run directories, atomic writes, workflow snapshots, code manifests, process locks, run listing, and step usage |
| `internal/cli` and `cmd/csm` | Registry-backed command specs, discovery, worktree lifecycle, instance management, workflow commands, signal handling, and JSON output |

Eino imports live in `internal/orchestration`. The executor core uses the Go standard library. Its subpackages build on that contract independently of workflow and Eino. The workspace package uses the Go standard library and the local Git CLI. A package import test checks these boundaries.

## CLI discovery and versioning

`CommandSpec` defines the command tree, aliases, usage, exit codes, and examples. Its `FlagSpec` entries build the real Go `FlagSet` for each command. Text help and deterministic `help --json` read those same flag registrations for names, types, defaults, and descriptions. JSON help also publishes required flags and dotted `config_schema` keys derived from executor registrations. Help exits before dispatch, so asking for help on a workflow command requires no workspace, config, or run state.

`csm version` uses Go build metadata for the version, revision, and toolchain. It reports `StorageSchemaVersion = 8`, `GraphVersion = "csm-p7c-v1"`, `SkillProtocolVersion = "p7c"`, default paths including `default_instances_dir`, and registered executor names. Sync the binary and Antigravity plugin from the same revision. Install all three skill directories, including `csm-expand/references` and `csm-maintain/references`. Use `csm` for workflow operation, `csm-expand` for adapter development, and `csm-maintain` for compatibility diagnosis and authorized repair. Start a fresh `agy` session after syncing and check the protocol and available capabilities in that environment. [CLI and plugin installation](../README.md#install-or-update).

The compiled-in registry collects `Registration` values from the adapter packages. Registrations declare the roles, capabilities, security defaults, config schema, flags, and `VersionSupport` for one executor type. Hooks validate and apply configuration, inspect local prerequisites, probe versions, check readiness, and build executors. Optional run preparation pins local runtime references before the run starts. The CLI and instance store consume the same registry, and tests can inject an alternate registry.

`executors list`, `executors inspect`, `instances list`, `instances inspect`, `runs list`, `version`, and `help` launch no subprocesses. `status` and its alias `runs inspect` use local Git to check attached worktrees and skip executor probes. Executor and instance inspection report static `version_support`. `config init` exclusively publishes a private template, and `config show` and `config validate` use the same loader as new runs. Readiness and inspection leave live authentication, token validity, and quota unverified.

### Builder CLI compatibility

`ProbeVersion` resolves the executable path and applies the adapter's rules to the controlled probe. The registry streams the executable through SHA-256 and reports it as `binary_sha256` (`BinarySHA256`). It invokes the fixed version command in a dedicated process group and kills the group on timeout or cancellation. The deadline is at most three seconds. The child receives private `0700` HOME and TMPDIR directories and a minimal environment without credentials, personal config paths, or proxy settings. The probe rejects stdout larger than 8 KiB and caps sanitized raw output at 256 bytes. Built-in simulated executors can report their embedded version directly.

| State | Rule |
| --- | --- |
| `probe_failed` | A required probe could not run, exited unsuccessfully, timed out, or returned empty or invalid version output. |
| `incompatible` | A valid SemVer matches `IncompatibleVersions` or falls below `MinVersion`. |
| `verified` | A valid SemVer matches `VerifiedVersions` and passes the exclusion and minimum checks. |
| `unknown` | The probe succeeded and the version has no verified match. |

The minimum uses SemVer 2.0.0 precedence, including numeric ordering within prereleases and prerelease ordering before the corresponding release. Explicit lists match full parsed versions, including prerelease and build metadata. Codex declares only `0.171.0` and Daphnis declares only `0.2.0` as verified. Record new verified entries only after isolated real smoke tests for the exact resolved binary. [Maintenance skill](../skills/csm-maintain/SKILL.md).

`executors check` and `instances check` probe after the binary availability check, include a structured `cli_version` diagnostic, and require `verified`. When other readiness checks pass, preflight may also test upstream connectivity. `csm run` requires a verified CLI by default. A new run can explicitly authorize an `unknown` version with `--allow-unverified-cli`, and stores that authorization with the exact version, path, and digest. `incompatible` and `probe_failed` always reject the run.

## Builder instances

An instance definition lives at `~/.csm/instances/<name>/config.json` or under the selected `--instances-dir`. The schema version is `1`. Its fields identify the registered executor and Builder role, describe the execution policy and auth selectors, and contain the adapter's validated `executor_config` object and resource switches. User config and flags must satisfy the executor's mandatory security settings. The CLI merges explicit flags, instance values, global config, and executor defaults in that precedence order.

`instances create` validates a private staged directory before publishing it, and refuses duplicate names. `instances list` reports corrupt definitions per entry. `instances inspect` reads the definition, effective config, available skills, and MCP summary. `instances check` also invokes the adapter's readiness hook. `instances remove` checks active locks in the selected state root and preserves historical runs. The start path holds a shared instance store lock through publication of the initial run metadata, and removal takes the exclusive lock before consulting active run locks.

An optional `skills/` directory contains individual skills and their supporting files. Each skill provides `SKILL.md` with YAML `name` and `description` frontmatter. Resource validation rejects hidden names, invalid paths, symlinks, and hard links. A run snapshots enabled skills and records the SHA-256 of each relative path's file content. Codex verifies the manifest and installs fresh regular files in the isolated `$CODEX_HOME/skills/` at each step. It keeps its bundled `.system` directory and clears stale managed skills. `HOME` and `CODEX_HOME` both point at `SessionDataDir`, so the host `~/.codex/skills` and `~/.agents/skills` are excluded.

Optional `mcp.json` uses schema version `1` and safe server names. A `stdio` server has a command and optional arguments. An `http` server has an HTTP(S) URL. Both can declare environment variable names through `env_vars`. The schema rejects unknown fields, embedded URL credentials, and plaintext credential fields. CSM persists the declaration, digest, and server names for inspection and integrity validation. Codex and Fake report `ManagedMCP=false` and reject requests to enable MCP before subprocess launch. Daphnis reports `ManagedMCP=true` but keeps managed MCP disabled by default (`allow_managed_mcp=false` and `mcp_enabled=false`, passing `--no-mcp`); running MCP on Daphnis requires explicit opt-in (`--daphnis-allow-managed-mcp` and `--mcp-enabled`), enforces a reserved-variable denylist on `env_vars`, requires `network_access=true` for `http` servers, and executes MCP servers without OS sandbox or network isolation.

## Executor contract

`Executor` exposes `Name`, `Capabilities`, `Preflight`, and `Execute`. The workflow selects a role mode such as `executor` independently of the executor name, such as `fake`. The Builder adapter supplies the prompt, workspace, execution directories, policy, session reference, and managed resource snapshot. It uses the same interface for the initial build, verifier rework, reviewer rework, and replanning.

Mock roles exercise graph behavior through in-process scripts. The Fake Executor drives a real child process to exercise execution and persistence behavior. Its work remains simulated. Its default security boundary reports native sandbox enforcement and network isolation as false. The Codex CLI Executor and Daphnis CLI Executor perform real Builder work (Codex with `workspace-write` and tool network isolation; Daphnis without OS sandbox or tool network isolation). The Mock Verifier provides simulated verification, and real Builder self-reports need independent verification.

`ExecuteResult.Reported` carries unverified agent claims, including the summary, files changed, and commands run. `Observed` carries framework execution facts such as the step ID, exit code, timings, artifacts, security boundary, session, and token usage. A successful result has `OK=true`, `OutcomeCompleted`, `FailureNone`, and a nil Go error. Each non-success has `OK=false`, an outcome and failure kind, and a matching `*ExecutionError`. Timeout errors unwrap to `context.DeadlineExceeded`, and cancellation unwraps to `context.Canceled`. The Builder adapter leaves the workflow build result empty on failure and records the failed step, artifact paths, redacted stderr tail, exit code, session, and usage on `error.diagnostics` when a step has been allocated. Orchestration preserves the error code in state and trace, including `protocol_error`, `policy_unsupported`, `env_error`, `paused_limit`, and `idle_timeout`.

Executor policy declares required native sandbox and network isolation capabilities. Unsupported requirements fail closed before execution. Every Builder execution defaults to `new`, including rework with a saved session. The Builder adapter uses `continue` or `recover_turn` only when explicitly configured. `continue` requires a saved session and session resume capability. `recover_turn` requires a session ID, matching recovery key, and interrupted-turn recovery capability.

A workflow resume re-enters a checkpointed graph node. On `csm resume`, `--builder-session-action` can override the run policy to `new` or `continue` for that invocation. With `continue`, Builder executions use the session reference from workflow state to reuse agent state in `SessionDataDir`. The invocation's choice is recorded in each step intent. When the flag is omitted, CSM uses the pinned run policy, which defaults to `new`.

The Unix subprocess runtime streams bounded stdout lines and retains a bounded stderr tail. Only effective-progress events reset the idle timer. Ordinary logs still contribute to the observed log count. A bounded event queue keeps callbacks independent of pipe draining and cancellation. The runtime uses a dedicated process group and sends `SIGINT`, then `SIGKILL` after a brief grace period. These signals manage process lifetime. Filesystem and network isolation require separate OS enforcement. The Fake Executor worker also detects owner death and terminates its process group.

### Add an executor

1. Implement `internal/executor/<name>/<name>.go`. Implement the four contract methods, validate policy and session requests, and translate agent output into the matching result and error. Reuse `executor.RunProcess` for local binaries. Report capabilities and enforcement based on the adapter's actual behavior.
2. Add `internal/executor/<name>/<name>_test.go`. Run `contracttest.Run` with a factory and controlled scenario hooks. The suite always exercises preflight, result and error agreement, timeout, idle progress, process cleanup, credential redaction, and directory isolation. Each capability branch tests support or fail-closed behavior.
3. Implement the registry hooks, including `VersionSupport` and `ProbeVersion`, and add the evidence-backed registration to `internal/executor/builtins`. Run `contracttest.RunRegistration` with valid and rejected config and flag fixtures and controlled offline version and readiness requests. The suite checks metadata, config and flag behavior, Build agreement, local inspection, policy support, deterministic and cancelable version probes, and fail-closed readiness.

The Eino graph uses the same Builder interface for each adapter. The [`csm-expand` skill](../skills/csm-expand/SKILL.md) guides `agy` through CLI discovery, adapter implementation, both frozen contract suites, and acceptance with an experimental binary, an isolated Instance, and a controlled real smoke test.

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
| `run.json` | Commit point for workflow state, run and role metadata, trace and checkpoint integrity, and the current code checkpoint pointers |
| `checkpoints.json` | Code checkpoint and rollback history for a managed worktree run |
| `worktree/` | The linked checkout used for Builder execution and local review |

CSM writes a checkpoint first when Eino pauses, then writes the trace and commits `run.json` last. Each write uses a temporary file in the destination directory, a file sync, an atomic rename, and a directory sync. Status, resume, and recovery reject schemas `1` through `5` and incompatible graph versions. Start a fresh run after a storage or graph version mismatch. Readers also validate trace SHA-256, sequence continuity, event count, and last sequence. An interrupted snapshot requires its matching final interrupt event and a non-empty checkpoint with the recorded SHA-256. A read that straddles file publication can reject the mixed snapshot.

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

The code update leaves the workflow checkpoint and trace alone. A subsequent workflow snapshot preserves the latest code pointers. Readers verify the manifest digest, base commit, active chain head, and latest active checkpoint against `run.json`. For a live checkout, resume, rollback, and cleanup strictly check its expected `HEAD`, Git registration, branch, identity, clean state, and private checkpoint refs (requiring every recorded `git_ref` to match its `commit_sha` and rejecting any orphan ref under `refs/csm/<run_id>/checkpoints/` left by an incomplete publication or tampering). Resume rejects a mismatch before `MarkRunning` without auto-repairing or fabricating audit records. Schemas 1 through 7 are listed as incompatible and fail closed on status, resume, and recovery.

`status` and `runs inspect` read saved evidence without subprocesses. For interrupted and eligible terminal runs they check the checkout fingerprint and inspect loose or packed Git refs directly when available. The fingerprint includes ignored files in the checkout. For reftable repositories, inspection checks the saved table fingerprint. Git maintenance can change that fingerprint. Live Git operations validate the actual refs. `runs checkpoints` and `runs diff` use live Git checks where applicable. While a run is running, failed, timed out, canceled, or paused on a limit, readers rely on the committed state so diagnostic artifacts remain accessible. `runs list` reads saved state and lock information without opening the worktree.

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

The runner invokes structured argv directly and denies shell entrypoints, unsafe Go execution flags, and dangerous or credential-bearing environment keys. It resolves workdirs and leading Go `-C` or `--C` destinations against the workspace, including symlinks. Direct `go test` gets `-json` and `-count=1` if absent, immediately after the leading chdir option when present and before package, flag, or test-argument suffixes. Original and effective argv are saved. The runner uses private `HOME` and `TMPDIR`, an allowlisted environment, bounded private logs, and a process group with interrupt and kill cleanup. These controls provide process hygiene without OS sandboxing or network isolation. Tests can access host files and the network.

Go JSON output provides executed, passed, failed, skipped, and no-test-package counts or identities. A successful exit with disallowed skips or zero executed Go tests fails. A no-test package is allowed if another package executes tests. Individual command specs can set `allow_skip`. Other test commands can report recognizable text skip markers. Anti-Skip provides observability without proving tests retained their coverage.

The default policy runs all commands in declared order. Parent cancellation, environment failure, and integrity failure stop the remaining commands. In worktree mode, CSM checks clean state, active HEAD, Git state, and private checkpoint refs before verification and at command boundaries. A mutation records `worktree_mutated` evidence and terminates with `verification_worktree_mutated`. The checkout is preserved and Verify Repair quota remains unchanged. These checks sample boundaries. Ignored files, temporary changes, external paths, and processes escaping their group may escape observation.

Only command failure, timeout, disallowed skip, and zero tests consume Verification Repair quota. The Builder receives bounded redacted feedback from observed command results. Verification Repair starts a new session unless `--verify-repair-session-action continue` was pinned and the saved session and executor capability support it. Review Repair defaults to a new session, with the explicit per-resume Builder session override retained.

Each executed attempt has a private `artifacts/verify-NNN` directory with `0600` raw logs and an atomic `report.json`. A reference in `run.json` binds the report digest to the attempt ID, checkpoint ID, verified commit, plan version, and command-set digest. Status and resume verify the latest reference and report invariants. `runs verification` checks each persisted report and reads the latest reference without subprocesses. Before delivery, worktree mode reloads the evidence and validates its invariants, plan, command set, and checkpoint again. Only a passing report bound to the active final commit allows verified delivery. Revise and replan require fresh verification. Direct mode discloses its lack of Git binding and delivery gate.

### Executor directories and credentials

| Contract directory | Path under the run | Lifetime |
| --- | --- | --- |
| `InstanceConfigDir` | `executors/<instance>/config` | Shared configuration for this executor instance |
| `SessionDataDir` | `executors/<instance>/sessions` | Session state retained across build steps and graph resumes for explicit reuse |
| `StepArtifactDir` | `artifacts/step-NNN-<executor>` | Exclusive directory for a single execution attempt |

Under the run lock, the store creates the step directory exclusively, writes its `intent.json`, and publishes the next sequence and last step ID in `run.json` before launch. The intent contains the run and step IDs, sequence, executor, workspace, execution mode, session action, and timestamp. A process crash can leave the intent and partial logs for inspection. A later run uses its own run ID and artifact history.

Run and executor directories use `0700`, and framework files use `0600`. Before invoking the graph, CSM persists the selected executor and instance, workspace, non-sensitive Builder policy, adapter-validated `builder_config`, `builder_auth` references, `builder_resources` manifest, and `builder_cli_version`. The CLI version pin includes the resolved path, binary SHA-256 when recorded, raw and normalized versions, compatibility status, declared verified versions, and any per-run authorization. The store includes it in `builder_snapshot_sha256`, validates the digest and resource copies on resume, and rejects changes to committed Builder settings. Status and run inspection read the stored snapshot. The source instance and global config may change or disappear between segments. The session reference and step cursor track execution progress separately.

`BuilderExecutorAdapter` verifies the pin again at the start of each Builder step before preflight, step allocation, and subprocess launch. The remaining time-of-check to time-of-use (TOCTOU) window spans the probe through `execve`. The binary and other execution inputs can change in that interval, so the version pin does not constitute an immutable execution environment snapshot.

The runtime treats the environment as launch-only data. It redacts non-empty credential values identified by sensitive environment key names from events, captured stderr diagnostics, and error summaries. Adapters redact agent-reported fields before they enter workflow metadata. Raw stdout and stderr logs and agent result files preserve the subprocess bytes, which may contain credentials. Apply the same access restrictions to copies of those artifacts.

### Executor token accounting

The Builder adapter forwards usage from both successful and failed allocated steps to storage. Storage atomically publishes a private `usage.json` in the existing artifact directory. Each file is keyed to the step intent, so retrying a write replaces that step's observation. Workflow state retains the latest successful observation or failure diagnostics with additive counters.

Status derives `token_usage.steps` from unique intents in allocation order and exposes the latest entry as `last_step`. A matching saved build observation or failure diagnostic can supply counts when an individual usage record is missing. For older steps whose usage was never persisted, only their allocations are known.

`run_total` sums the known entries and reports the numbers of known, unknown, and total steps. Completeness is `complete` when every step has usage, `partial` when at least one known and one unknown step exist, `unknown` when only unknown steps exist, and `none` when the run has no allocations. Uncached input is derived when total input and cached input are consistent. The aggregate flags uncached input as known when every contributing known step has a valid uncached count. Reasoning output is a subset of output tokens. The scope is `executor_only`, which covers the Codex Builder's observations and the Fake Executor's simulated counts. Usage by external Planner and Reviewer processes, including `agy`, is outside this scope.

## Codex CLI Executor

Select a named Codex instance with `--builder-instance <name> --workspace <directory>` or select Codex directly with `--builder-executor codex`. CSM uses the same Builder adapter and subprocess runtime as the Fake Executor. The adapter interprets Codex JSONL for turn state, thread ID, progress, and token usage. It validates the final JSON against the Builder result schema. Ordinary reconnect and model-refresh messages leave the effective-progress timer alone. Repeated upstream transport failures end the attempt with an environment error. After a completed turn and a valid result, a short grace period lets Codex exit.

The adapter prefers explicit turn usage. Cumulative snapshots update counters by maximum, and repeated observations never add a second copy of the same counts. During continuation, the adapter can subtract a pre-turn baseline or use step-level usage such as `last_token_usage`. A continued session whose only evidence is a session total without a baseline has unknown step usage. The adapter also reads `reasoning_output_tokens` or the fallback `output_tokens_details.reasoning_tokens` when available.

### Codex home and artifacts

- `InstanceConfigDir` contains the CSM-managed output-schema template.
- `SessionDataDir` is the private per-run `CODEX_HOME`. It retains Codex sessions across Builder steps and separate CLI invocations. An explicit continuation uses `codex exec resume <thread_id>` with the current sandbox policies and requires a matching thread ID in the events. Missing sessions, failed turns, and invalid results end the attempt.
- `StepArtifactDir` contains the prompt's output schema, result JSON, pre-launch intent, usage record, and raw logs. It also has a private `tmp/` passed as `TMPDIR` and exposed to tools as a writable directory.

Codex receives an allowlisted environment with isolated `HOME`, `CODEX_HOME`, and `TMPDIR`. Supply `OPENAI_API_KEY` in the launch environment to use API key authentication. For OAuth, CSM defaults to the desktop `~/.codex/auth.json` or accepts a source path via `--codex-auth-source`. It copies the file atomically as a regular `0600` file and rejects a symlink at the isolated destination. New steps reuse the private copy so a Codex refresh can update its own credentials. The copy shares the upstream account and account-level limits. When present, CSM can also copy the desktop model cache.

The adapter enforces `workspace-write`, approval mode `never`, and `sandbox_workspace_write.network_access=false` for tool calls. The Codex CLI itself still needs upstream access for model requests and may need it for OAuth refresh. It ignores user configuration and execution policy rules and disables extension features on the command line. Project `AGENTS.md` remains enabled by default under the same sandbox settings. Use `--codex-disable-project-docs` to set `project_doc_max_bytes=0`.

### Runtime configuration

CSM reads `--config`, then `CSM_CONFIG`, then `~/.csm/config.json` if present. Flags override values from the selected file. Validation rejects malformed JSON, unknown fields, invalid instance names and timeouts, and proxy URLs with embedded credentials. This example configures an HTTPS proxy and an explicit binary.

```json
{
  "builder_model": "your-codex-model",
  "builder_effort": "high",
  "codex": {
    "instance_name": "codex",
    "binary_path": "/path/to/codex",
    "proxy": {
      "https_proxy": "http://proxy.example:8080",
      "no_proxy": "localhost,.internal.example"
    },
    "preflight_enabled": true,
    "preflight_timeout_ms": 15000,
    "allow_project_docs": true
  }
}
```

The binary resolves from an explicit path, Codex on `PATH`, or the macOS desktop CLI if available. The optional `auth_source` field is a path to the source credential file. Additional proxy fields are `http_proxy` and `all_proxy`. CSM publishes the resolved binary, proxy settings, model, effort, auth source path, and preflight and project-doc settings in `run.json`. Resume restores those settings. Keep credentials in the launch environment or source file. CSM leaves unselected host proxy variables out of the child environment.

Preflight uses the configured child proxy environment to check TCP and applicable proxy tunneling and TLS before launch. Its default deadline is 15 seconds. It uses `OPENAI_BASE_URL` when supplied, with an upstream default based on the authentication mode. Use `--codex-preflight=false` to disable the check. Default tests use a controlled subprocess and in-memory proxy connections. The real Codex smoke test uses host authentication and can consume tokens. The tagged suite includes `TestRealCodexMultiInstanceSkillsAndConfig`, which checks separate skill inventories and workspace mutations. Run the tagged tests explicitly with `go test -tags codexsmoke -run '^TestRealCodex' ./internal/executor/codex`.

## Daphnis CLI Executor

Select a named Daphnis instance with `--builder-instance <name> --workspace <directory>` or select Daphnis directly with `--builder-executor daphnis`. The adapter reuses the shared Builder adapter and subprocess runtime, streams Daphnis JSONL events (`cli.started`, `turn.started`, `model.*`, `tool.*`, `turn.finished`, `cli.result`), extracts `cli.result.output_text` and cumulative usage (including `cached_prompt_tokens` and `reasoning_tokens`), and classifies process and protocol errors without silently falling back to a fresh session when continuation fails.

### Daphnis capabilities and verification status

| Capability | Declared | Mechanism & Limits | Verification status |
| --- | --- | --- | --- |
| `NativeSandbox` | `false` | Daphnis provides no OS filesystem sandbox (`sandbox_mode: "none"`). Requests with `RequireNativeSandbox=true` or non-`none` sandbox mode fail closed with `policy_unsupported`. | Verified (offline contract & policy tests) |
| `NetworkIsolation` | `false` | Daphnis provides no OS network isolation for tool subprocesses or MCP servers (`network_isolated: false`). Built-in web tools default to `--no-web`, but shell tools are not network-isolated. Requests with `RequireNetworkIsolation=true` fail closed with `policy_unsupported`. | Verified (offline contract & policy tests) |
| `OutputSchema` | `false` | Daphnis CLI does not accept a structured output schema flag. | Verified (offline) |
| `SessionResume` | `true` | Explicit continuation via `daphnis run --session <id>` (`SessionActionContinue`); missing or mismatched session IDs fail closed. | Verified (offline contract + real smoke `TestRealDaphnisCLI`) |
| `InterruptedTurnRecovery` | `true` | Turn recovery via `daphnis run --session <id> --continue\|--retry --recovery-key <key>` (`SessionActionRecoverTurn`) without stdin prompt. | Offline stub/contract verified only; **not yet verified against a real live interrupted turn or `FAILED_USER` (`--retry`) run** |
| `StreamingEvents` | `true` | Live JSONL progress, tool activity, output deltas, and diagnostics; only effective progress resets the idle timer. | Verified (offline contract + real smoke) |
| `PausedLimit` | `true` | Maps `cli.result.status == "PAUSED_LIMIT"` (exit code 3) to `OutcomePausedLimit` / `FailurePausedLimit`. | Offline stub/contract verified only; **not yet verified against a real live usage-limit pause** |
| `ManagedSkills` | `true` | Verifies SHA-256 digests and stages skills into isolated `$DAPHNIS_HOME/skills/` + `skills.json` (`always`), purging stale skills each step. | Verified (offline + real smoke `TestRealDaphnisManagedSkillsAndMCP`) |
| `ManagedMCP` | `true` | **Disabled by default** (`allow_managed_mcp: false`, `mcp_enabled: false`, `--no-mcp`, stale `mcp.json` purged). Requires explicit opt-in via both `--mcp-enabled` and `--daphnis-allow-managed-mcp` (`allow_managed_mcp: true`). Translates schema v1 `mcp.json` into isolated `$DAPHNIS_HOME/mcp.json` (`state: "on_demand"`). `http` (`streamable_http`) servers additionally require `network_access: true`. | `stdio` MCP verified (offline + real smoke `TestRealDaphnisManagedSkillsAndMCP`); **`http` (`streamable_http`) MCP transport and `mimo` provider are not yet verified in live runs** |

### Daphnis isolation and security boundaries

- **Directories**: `InstanceConfigDir` holds an empty `0600` `config.toml` passed via `DAPHNIS_CONFIG` so personal Daphnis config is ignored. `SessionDataDir` is set as both `DAPHNIS_HOME` and `HOME` (`0700`) and stores `sessions/`, staged `skills/` + `skills.json`, opt-in `mcp.json`, and any filtered `0600` `.env`. `StepArtifactDir` holds `last-message.txt` (`-o`), private `tmp/` (`TMPDIR`), step intent, usage, and raw logs. Execution directories must not overlap each other, the workspace, host `~/.daphnis`, or host `~/.agents`.
- **Environment and `.env` allowlisting**: Daphnis runs with `PYTHONNOUSERSITE=1` and a strict allowlisted `BaseEnv`. Only the single active provider's API key (`DEEPSEEK_API_KEY` or `MIMO_API_KEY`) and validated base URL are forwarded; `TAVILY_API_KEY` is forwarded only when `network_access=true`. When copying `~/.daphnis/.env` or `--daphnis-auth-source` into `SessionDataDir/.env`, CSM parses and filters the file to only the active provider's allowlisted keys (plus `TAVILY_API_KEY` only if `network_access=true`), excluding unrelated vendor credentials and personal proxy entries. Explicit `--auth-env-var` selectors do not fall back to host `~/.daphnis/.env`.
- **Managed MCP security boundary**: Enabled MCP servers execute under the host user's privileges without OS filesystem sandbox or network isolation, and may perform arbitrary local execution or outbound network access (bypassing `--no-web`). `prepareMCP` validates server names against `MCPServerNames`, rejects credential flags/URLs, blocks `http` MCP when `network_access=false`, and blocks reserved system, loader, isolation, proxy, TLS, and provider environment variable names in `env_vars`.
- **Smoke tests**: Run tagged live tests explicitly with `go test -tags daphnissmoke -run '^TestRealDaphnis' ./internal/executor/daphnis` (uses authorized credentials and consumes model tokens).
