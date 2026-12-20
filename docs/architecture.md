# CSM orchestration architecture

[Operator guide](operations.md) · [中文运行手册](runtime.md) · [Documentation index](README.md)

## Versioned task graphs

All new Runs use graph `csm-static-v1` and storage schema 18. The CLI translates shorthand into Plan 3. Plan 1 and 2 still require trusted commands, Git and review. An external Planner supplies a complete graph at an interrupt. A new graph may start only after an explicit boundary. The old graph, contract and evidence remain addressable.

## Boundaries

| Package | Responsibility |
| --- | --- |
| `internal/workflow` | Typed role inputs and outputs, business state, request and result validation, interrupt payloads, and trace types |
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
| `internal/execruntime` | One authorized execution, intent and receipt, fault classification, redaction and usage |
| `internal/roleadapter` | Builder prompt and result contract, plan challenges |
| `internal/orchestration` | Static Eino graph, attempt admission, checks, reuse, repair, approval, delivery and recovery |
| `internal/workspace` | Git repository inspection, managed worktree identity checks, code commits, diffs, rollback, and cleanup |
| `internal/storage` | Run directories, atomic writes, workflow snapshots, code manifests, process locks, run listing, and step usage |
| `internal/cli` and `cmd/csm` | Parse input, resolve bindings and policy, handle signals, query evidence and render responses |

## CLI discovery and versioning

`CommandSpec` defines the command tree, aliases, usage, exit codes, and examples. Its `FlagSpec` entries build the real Go `FlagSet` for each command. Text help and deterministic `help --json` read those same flag registrations for names, types, defaults, and descriptions. JSON help also publishes required flags and dotted `config_schema` keys derived from executor registrations. Help exits before dispatch, so asking for help on a workflow command requires no workspace, config, or run state.

Skill protocol `m01.6` targets schema 18. Version fields for schemas 14–16 describe historical formats. The CLI can read 12–17 and refuses mutation. Retain the matching binaries, plugins and state roots for old work.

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

A plugin-backed node pins the manifest, plugin entry, target CLI path, normalized version and binary SHA-256. The runtime checks them again before dispatch. Public bindings include the selected versions and a digest. The private request retains the full identities. Schema versions 1 through 11 can appear in `runs list` with `compatible: false`. Resume, recovery writes and cleanup require schema 18.

## Executor instances

An instance definition lives at `~/.csm/instances/<name>/config.json` or under the selected `--instances-dir`. `instance.SchemaVersion = 3` defines a registered executor, its execution policy, auth selection, validated `executor_config`, and resource switches. Schema `1` and `2` definitions remain on disk and appear as invalid in `instances list`. Both inspection and opening the instance reject them.

`instances create` takes `--model`, `--effort`, `--idle-timeout`, `--sandbox-mode`, `--approval-mode`, `--network-access`, `--session-action`, `--require-native-sandbox`, and `--require-network-isolation`. Single-task `run` accepts `--builder-model` and `--builder-effort`. A new binding starts with a new session. For new runs the CLI applies explicit workflow flags, instance values, global `default_model` and `default_effort`, and executor defaults in that precedence order and enforces mandatory executor security settings. The global config loader rejects `builder_model` and `builder_effort`.

`instances create` validates a private staged directory before publishing it, and refuses duplicate names. `instances list` reports corrupt definitions per entry. `instances inspect` reads the definition, effective config, available skills, and MCP summary. `instances check` also invokes the adapter's readiness hook. `instances remove` checks active locks in the selected state root and preserves historical runs. The start path holds a shared instance store lock through publication of the initial run metadata, and removal takes the exclusive lock before consulting active run locks.

An optional `skills/` directory contains individual skills and their supporting files. Each skill provides `SKILL.md` with YAML `name` and `description` frontmatter. Resource validation rejects hidden names, invalid paths, symlinks, and hard links. A run snapshots enabled skills and records the SHA-256 of each relative path's file content. The selected executor must support managed skills for the run to enable them. Fake rejects managed skills.

Optional `mcp.json` uses schema version `1` and safe server names. A `stdio` server has a command and optional arguments. An `http` server has an HTTP(S) URL. Both can declare environment variable names through `env_vars`. The schema rejects unknown fields, embedded URL credentials, and plaintext credential fields. CSM persists the declaration, digest, and server names for inspection and integrity validation. Fake reports `ManagedMCP=false` and rejects requests to enable MCP before subprocess launch.

### Authentication and three-layer assembly

Select `none`, `native_ambient`, `auth_file`, `env_var`, or `isolated_login` with `--auth-mode` and the matching credential reference flags. `isolated_login` defaults to `~/.csm/auth/<executor>`. The Host validates auth homes against the user's home, declared protected paths, and execution paths. An adapter's `SupportsNativeAuthRefresh` describes a capability. A caller authorizes that capability with `--allow-auth-refresh` for one of the eligible modes, and it defaults to false. An explicit run selector combined with a named instance must match the instance's auth selection.

Use `csm instances update` to edit a preset for future selections. The [resource library](../internal/resources/store.go) defaults to `~/.csm/resources`. Select resources using repeatable `--resource-ref` flags for one Builder or `resource_refs` on Plan 2 or 3 execution nodes. [Resource selection](../skills/csm/SKILL.md#task-skills-and-managed-resources) describes how to check the pinned versions.

The Executor's native configuration is the first layer. The optional Instance adds persistent policy, config, `prompt.md`, skills, and MCP declarations. `instances create --system-instruction` or `--system-instruction-file` saves a private UTF-8 prompt. The Run adds temporary instructions, rules, skills, and MCP through `--run-instructions`, `--run-instructions-file`, `--run-rules-dir`, `--run-skills-dir`, and `--run-mcp-file`. Run resources also work with a directly selected Executor.

CSM combines Instance and Run resources deterministically under the private task root in `executors/<scope>/config/`. `instructions.md` contains the Instance prompt followed by the Run instructions. Duplicate Skill or MCP server names fail with `resource_conflict`. `assembly.json` records provenance and digests. CSM verifies the snapshot on resume and before and after execution, forwards the managed inputs through CEPP, and loads MCP variable values only from the verified declaration and allowed keys. The workspace remains available for native project rules and contains no CSM assembly files.

### Executor environment verification

`csm executors verify <name>` runs eight gates for the declared contract, personal configuration isolation, Host integrity, native tools, layered assembly, session and run separation, auth reuse, and fail-closed validation. The Host materializes canaries and side-effect probes supplied by the adapter, bounds integrity checks to declared protected paths, and records Host observations and adapter reports in separate fields with scope and limitations. Auth state exemptions apply only when supported and explicitly authorized. Offline mode is the default and makes zero real model calls. A check without evidence stays `unverified`. Use `--mode live` for isolated live probes, or use `--live-auth` with `executors check` or `instances check`.

The plugin store saves the record under `.verifications/` with private permissions. It binds the plugin manifest and entry digests, target CLI path, digest and version, effective config digest, auth mode, and refresh authorization. Inspection and readiness report `valid`, `stale`, or `missing`. Upgrade and removal invalidate saved records. By default, a non-simulated CEPP Builder requires a current passing record and otherwise fails with `executor_unverified_environment`. `--require-live-verified` additionally requires a successful live auth probe. Single-task shorthand can record an explicit `--allow-unverified-env` override in its immutable Builder snapshot. Write isolation is checked separately. Insufficient enforcement requires explicit per-Run authorization for the named executor via `--allow-weak-isolation NAME`. The [runtime guide](runtime.md#执行环境和协作契约) describes the macOS Host boundary.

A successful live plugin verification without a separate audit file [persists evidence from the gates](../internal/cli/executors.go). [Capability evaluation](../internal/cli/audit.go) distinguishes the covered capabilities from untested ones. For example, evidence for stdio MCP does not establish HTTP MCP support. Use `csm executors audit NAME` for the current assessment. Ordinary dispatch checks the binding without automatically running live acceptance.

The G5 markers cover assembly into an isolated verification workspace. A task requiring managed Skills needs evidence for six [catalog checks](../internal/executor/audit/catalog.go) covering discovery, document reads, companion files, subset selection, conflict detection and cross-task isolation. A passing G5 can coexist with `managed_skills: UNKNOWN`. Check the required MCP transport after merging the task, instance and registered resource inputs. Stale bindings, an incompatible parent capability and ambiguous evidence cannot authorize a subtype.

When additional evidence is available for a valid live binding, evaluate it with `csm executors audit NAME --evidence FILE` and bind it with `csm executors verify NAME --bind-existing-verification --audit-evidence FILE`. The binding operation reuses the matching live verification. It cannot make a stale record current.

## Executor contract

`Executor` exposes `Name`, `Capabilities`, `Preflight`, and `Execute`. `ExecuteRequest` carries the prompt, optional `SystemInstruction`, workspace, execution directories, policy, session reference, managed resource snapshot, and optional `OutputSchema`. `RequireOutputSchema` requests fail-closed behavior before launch. An unsupported requirement yields `policy_unsupported`, and an absent required schema or malformed supplied schema yields `env_error`. The Builder adapter uses this interface for the initial build, verifier rework, reviewer rework, and replanning.

The built-in Fake Executor drives a scripted child process. It reports simulated work and no native sandbox or network isolation. Engineering graphs run host-supplied verification commands and wait for an external review. Test-only stubs exercise failure paths independently of the production registry.

`ExecuteResult.Output` is an optional `*AgentOutput` carrying unverified `Text` or `Structured` JSON. Structured output passes through three layers.

1. `ValidateJSONPayload` enforces the byte limit and checks for a single UTF-8 JSON value with unique object keys, preserving exact integer and exponent tokens.
2. `ValidateOutputSchema` checks the caller's schema before launch. `ValidateStructuredOutput` checks the payload against the supported JSON Schema keywords, including types and nullable unions, properties, required fields, additional properties, enum values, and nested array items.
3. The role adapter interprets the result. `BuilderExecutorAdapter` owns the Builder schema and report fields. It requires a non-blank summary, handles `completed`, `blocked`, and `failed`, and marks the redacted report `unverified: true`. An executor without schema capability can supply a non-blank UTF-8 text summary within the 4 MiB limit.

`OutputSchema` governs output format only. Native sandbox and network isolation require independent enforcement, and the Verifier uses independent evidence for Builder claims.

`ExecuteResult.Observed` carries framework execution facts such as the step ID, exit code, timings, artifacts, security boundary, session, and token usage. A successful execution has `OK=true`, `OutcomeCompleted`, `FailureNone`, and a nil Go error. Each unsuccessful execution has `OK=false`, an outcome and failure kind, and a matching `*ExecutionError`. Timeout errors unwrap to `context.DeadlineExceeded`, and cancellation unwraps to `context.Canceled`. Orchestration leaves the workflow build result empty on failure and records the failed step, artifact paths, redacted stderr tail, exit code, session, and usage on `error.diagnostics` when a step has been allocated. It preserves error codes in state and trace, including `protocol_error`, `policy_unsupported`, `env_error`, `paused_limit`, and `idle_timeout`.

Executor policy declares required native sandbox and network isolation capabilities. Unsupported requirements fail closed before execution. New tasks start fresh. See the [verification repair policy](orchestration.md#返工与恢复) and the explicit import rules for continuation. The plugin protocol also defines interrupted-turn recovery, which is separate from graph repair.

Respond to the current interrupt with `resume`. The original graph and its policy govern retry and repair. Cross-graph continuation requires an explicit import. The old resume override `--builder-session-action` is rejected. Each launch intent records the selected action.

On Windows, the launcher creates the child suspended, assigns it to a kill-on-close Job Object and resumes the primary thread. The SDK uses a nested job for the target CLI. Termination applies to the entire job, including children that outlive the leader. A launch failure triggers cleanup. An abrupt Host death before job assignment can leave a suspended process holding a lock. Recovery refuses to retry while the lock is held. Job Objects manage process lifetime and provide no filesystem or network sandbox.

The Unix subprocess runtime streams bounded stdout lines and retains a bounded stderr tail. Only effective-progress events reset the idle timer. Ordinary logs still contribute to the observed log count. A bounded event queue keeps callbacks independent of pipe draining and cancellation. The runtime uses a dedicated process group and sends `SIGINT`, then `SIGKILL` after a brief grace period. These signals manage process lifetime. Filesystem and network isolation require separate OS enforcement. The Fake Executor worker also detects owner death and terminates its process group.

### Add an executor

1. Implement the CEPP v2 methods using the language and target CLI of your choice. Go adapters can use the standalone SDK and reference plugin. Declare the supported capabilities, security defaults, and verified CLI versions in `plugin.json`.
2. Build an independent executable or supply an executable script, compute its entry SHA-256, and package it under `bin/` with the manifest.
3. Stage the package in a private plugin store. Follow the [onboarding guide](../skills/csm-expand/SKILL.md) for handshake, local readiness, authorized verification and publication of the verified package. The repository exercises this path with a standalone SDK consumer and independent Go and Python fixtures. [CEPP v2 specification](cepp-v2.md)

## Graph and state

[Workflow validation](../internal/workflow/taskplan.go) checks topology, input types and check ownership before selection. [Eino](../internal/orchestration/taskplan.go) compiles typed lambdas and dependency edges. AllPredecessor with eager execution starts each ready branch immediately. Edge values identify publication version, commit and completion state. A failed input blocks descendants. The callback records observation. Conditional skipping of a required predecessor would change the meaning of fan-in, so dependency failures are explicit values.

[The scheduler](../internal/orchestration/plan_scheduler.go) reserves capacity before launch. Execution releases its mutex. Git mutations and evidence publication are serialized. A verification failure starts another traversal of the immutable graph. Unaffected work is shared. A superseded callback cannot publish over a newer result. Static groups are for preview.

Run owns deadlines, dispatch accounting, permissions and delivery requirements. Graph owns immutable contracts, dependencies and selected imports. Node identity is local to the graph. Round is a number and a cause on an Attempt. Transport retries stay within a round. A new repair increments the round. Each successful publication has its own version and optional result body. Only eligible publications can feed new work.

## Interrupts, checkpoints, and resume

The allocator reserves an Attempt number in the Run before creating a private step directory. It records the step, input binding, session environment, worktree and launch base before dispatch. An enabled dispatch guard binds its reservation to that step. An abandoned allocation with no launch evidence never reuses its number. An ambiguous launch consumes its existing reservation.

The scheduler validates the receipt and output contract, prepares required Git objects and body snapshots, then publishes the exact version, binding digest, session, usage and consumption of the request together in `run.json`. A finish time, runtime receipt, Git HEAD or unreferenced snapshot cannot establish publication. After a write error the process stops dispatching, reads the durable state under lock and prevents later callbacks from saving the in-memory copy. Recovery validates the matching version and required artifacts. Corruption fails the node. Eino rebuilds the graph from the committed Run and verified publications.

Only one interrupt is displayed. Independent pauses survive in the Run until each receives a matching response. The scheduler waits for outstanding workers before settling abandoned attempts. A paused sibling can neither authorize replay nor erase a failure.

Fault classification selects a retry budget. A separate host observation must establish that replay is safe. The plugin host tracks whether process launch succeeded. CEPP replies cannot grant replay permission. A missing or malformed business output after execution may hide a completed external operation, even with a clean checkout. The Run persists the replay evidence for an authorized automatic retry. A pending retry without that evidence fails. Restoring local files cannot establish replay safety.

A new graph selects inputs by graph ID, node ID, version and kind. Results live in private digest-addressed snapshots. A Git import must resolve to a protected commit in the same repository. Advancing an active worktree does not invalidate that commit. An explicit continuation additionally requires a compatible binding and exclusive private environment from the immediately preceding graph. See the [host guide](orchestration.md) for syntax.

### Dispatch accounting

[The guard](../internal/dispatchbudget/budget.go) holds a process mutex and a file lock while reading caps and committing a reservation. A shared ledger applies the stricter positive cap to every executor and to the total. The caller binds the new ID to an open attempt before launch. The file lock is released before the binding callback acquires the scheduler mutex. A launch failure can release the prior reservation only if its original identity still matches.

A completed call whose ledger cannot be finalized is reported as an accounting failure. A successful process exit alone cannot justify publication or replay. On recovery the Host checks the bound step, executor, scope, reservation ID and charge state against the ledger. `last_dispatch_budget` records the observed totals for later read-only inspection. Shared totals can include unrelated Runs. They measure dispatches, while token and provider request evidence comes from the adapter.

### Managed worktrees and code checkpoints

CSM prepares an object in a disposable Git index and persists its exact SHA before moving any managed ref. When publication is missing, recovery checks the attempt's worktree lease, identities, protected refs, checkout, index and reflogs. It preserves recoverable edits under an audit ref before restoring the launch base. A clean baseline only needs verification. A second crash can leave the original edits, the pinned object or the restored base. Conflicting evidence blocks changes. Direct and private directories have no automatic Git rollback.

The runtime and `runs recover --to-pause` share this procedure. The command never dispatches. A safe retry consumes the existing protocol or environment budget, keeps the round and starts a new session. A required continuation that cannot be honored fails. Unconfirmed system operations without an Attempt remain blocked. See the [recovery procedure](runtime.md#异常恢复).

A historical input binds the archived repository and source, version, eligibility, immutable SHA, protected checkpoint ref and required evidence. A later checkout may move beyond the imported SHA. The Run validates every live tree before switching graphs. A session continuation binds a new logical owner and rollback base while retaining the creator and every prior pin.

Each Git writer starts in a private worktree unless the host explicitly imports a compatible session on its own pinned tree. CSM validates the expected HEAD and checkpoint refs before reuse. A revision may reset one active chain to a named checkpoint while keeping historical refs. Changes to undeclared paths block publication. Candidate replay requires fresh evidence on the integration commit. External approval applies only to the reviewed result. Final checks bind delivery to the verified SHA. Cleanup requires a terminal Run and preserves the audit record.

### Executor directories and credentials

| Contract directory | Path under `tasks/<binding>/` in the Run | Lifetime |
| --- | --- | --- |
| `InstanceConfigDir` | `executors/<scope>/config` | Immutable resource snapshot for the run |
| `SessionDataDir` | `executors/<scope>/sessions/env-NNN` | Private native runtime state for one Session |
| `StepArtifactDir` | `artifacts/step-NNN-<executor>` | Exclusive directory for a single execution attempt |

Under the run lock, the store creates the step directory and its `0700` `tmp/`, writes the step's `intent.json`, and publishes the numbered Attempt in the parent `run.json` before launch. A `new` action allocates an empty session directory. `continue` and `recover_turn` reuse the Host-bound `env_id`, recorded in the intent as `session_env_id`. Session directories may hold credentials and stay outside resource snapshots and artifact exports. A process crash can leave the intent and partial logs for inspection. Recovery checks open attempts, in-flight operations, process locks and checkpoint evidence. An orphaned step path blocks reuse.

Unix Run and executor directories use `0700`, and framework files use `0600`. Windows private roots use inheritable DACLs for the current account, SYSTEM and Administrators. The store uses byte-range locks on dedicated files and checks identity after lock acquisition. It flushes file contents before publication. Windows lacks the Unix directory sync step, so power-loss durability can differ.

Before invoking the graph, CSM persists the selected executor and instance, workspace, non-sensitive Builder policy, adapter-validated `builder_config`, `builder_auth` references, `builder_resources` manifest, and the binary pins. The `builder_cli_version` pin includes the resolved path, binary SHA-256 when recorded, raw and normalized versions, compatibility status, declared verified versions, and any per-run authorization. Plugin-backed runs also store `builder_plugin` with the plugin and protocol versions and both installed digests. The binding fingerprint covers both pins. The state digest and resource copies are checked before reuse. The source instance and global config may change or disappear between segments. Session references and published versions have independent identities.

`execruntime.Request` verifies the pin again at the start of each Executor step before preflight, step allocation, and subprocess launch. The remaining time-of-check to time-of-use (TOCTOU) window spans the probe through process creation. The binary and other execution inputs can change in that interval, so the version pin does not constitute an immutable execution environment snapshot.

The runtime treats the environment as launch-only data. It redacts non-empty credential values identified by sensitive environment key names from events, captured stderr diagnostics, and error summaries. Adapters redact agent-reported fields before they enter workflow metadata. Raw stdout and stderr logs and agent result files preserve the subprocess bytes, which may contain credentials. Apply the same access restrictions to copies of those artifacts.

### Executor token accounting

The Run aggregates declared receipts by dispatch. Unknown or partial usage remains explicit. A refused budget reservation is marked `not_dispatched`. Provider requests and model turns are different units.

## Transport across processes

The private Run snapshot fixes proxy selection and permission ceilings across graphs. Credential references resolve at launch. A changed local policy cannot silently rebind an existing node.

## Pre-launch decisions

Both checks, preview and launch resolve each policy field using explicit flag, nonempty instance setting, global default and adapter evidence in order. An explicitly empty flag stops inheritance. The launch policy contains only overrides. The effective view also shows inferred fixed values and known defaults. Only a confirmed conflict with a global effort preference permits omission. Model conflicts, instance requirements and explicit conflicts fail closed. Unknown or passthrough values remain subject to adapter and upstream checks.

Static brief discovery reads manifests and historical records only. Local inspection can explicitly refresh an optional [CEPP declaration](cepp-v2.md#optional-local-policy-description). Its binding covers the plugin, target CLI, normalized config and auth selection. Readiness, environment acceptance and evidence from an individual run have different scopes. Verification still uses the controlled fixture resources, timeout, disabled tool networking and request budget. The model and effort alone do not invalidate a binding.

Preview checks source resources, prospective run and session paths, checkout and branch conflicts before reserving a run. It neither allocates a session nor invokes Eino or Verifier. The real run compares assembly digests and repeats runtime checks. On macOS, the launcher denies writes to declared personal paths for control calls and descendants. Explicitly authorized refresh exceptions apply only to the corresponding state in eligible launches. New real plugin tasks generally permit networking unless restricted by policy. When the Host disables tool networking, configured loopback proxy ports can still be reachable by tools.
