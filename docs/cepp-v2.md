# CSM Executor Plugin Protocol v2

CEPP connects CSM to a standalone Executor adapter. A package contains a `plugin.json` manifest and its executable entry under `bin/`. The manifest declares `schema_version: 2`, `protocol_version: "cepp/v2"`, the entry SHA-256, and the metadata returned by `plugin/handshake`. CSM verifies the entry and checks the handshake against the installed manifest. Older protocol and manifest versions are rejected.

Go plugins can use the standalone SDK for the wire types, transport, environment and auth helpers, managed resources, and target process handling. Core uses the same wire and isolation packages. The SDK is optional for any CEPP v2 implementation. [Go Executor Plugin SDK](../sdk/go/README.md)

## Transport and methods

CEPP uses JSON-RPC 2.0 over newline-delimited JSON on the adapter's stdin and stdout. Write diagnostics to stderr. Use the request ID on the corresponding result or error. Control frames are bounded to 256 KiB and execution frames to 8 MiB. The Host launches the entry directly and owns process observation and cancellation.

| Method | Purpose |
| --- | --- |
| `plugin/handshake` | Return the declared metadata for the requested protocol version |
| `config/validate` | Validate and normalize the effective executor configuration |
| `local/inspect` | Report local binary availability and auth prerequisites |
| `version/probe` | Report target CLI path, digest, and raw and normalized version |
| `readiness/check` | Report local checks and auth prerequisites |
| `run/prepare` | Resolve run configuration and auth references subject to Host validation |
| `verify/fixtures` | Describe synthetic personal configuration, side-effect probes, and a native-tool prompt |
| `execute/preflight` | Check explicit execution prerequisites |
| `execute/run` | Run one step, including the requested session action |
| `execute/event` | Stream observations as JSON-RPC notifications |
| `execute/cancel` | Receive a best-effort stop request during execution |

## Environment and auth declarations

### Sandbox ownership

`environment_contract.sandbox_owner` accepts `native`, `host` or `configuration`. Older packages omit it and retain their behavior. Native enforcement in security defaults implies native ownership for those packages. Otherwise the legacy default is configuration isolation. Host delegation always requires an explicit manifest declaration and a matching handshake.

Native owners must enforce a native sandbox and test compatibility under host restrictions. Configuration isolation alone offers no workspace confinement. Host owners specify `workspace-write` or `read-only` in security defaults and must reject an execution without the Host's `host_sandbox: true` request field. The Host supplies that field only for a delegated launch. The current host backend cannot advertise native or independent network isolation. Unsupported platforms and conflicting policies fail before execution. The owner is part of the manifest digest and therefore of the verification binding.

`environment_contract.standard_profile` is `csm-isolated-v1`. The `mechanism` is one of `config_home_redirect`, `home_override`, `cli_flags`, `hybrid`, or `builtin_simulated`. Non-simulated adapters declare `preserves_native_tools: true` and enumerate the native personal config paths in `protected_host_paths`. Use clean `~/`-relative paths. Declare `auth_state_paths` within those paths for narrowly scoped, authorized refreshes. List environment names that control redirects in `config_redirect_env_vars`. Use `notes` to describe limitations.

`auth_contract` declares the supported modes, optional default, and `supports_native_auth_refresh`. If `isolated_login` is supported, provide an `isolated_login_command` template containing `{{auth_home}}`. The Host displays the login guidance and validates the selected auth home. Users perform any required login themselves.

| `auth.mode` | Credential source |
| --- | --- |
| `none` | No credential |
| `native_ambient` | Native credential state, subject to the declared isolation mechanism |
| `auth_file` | A private regular file selected by `auth_source` |
| `env_var` | The selected `env_var` |
| `isolated_login` | Credentials under `auth_home`, defaulting to `~/.csm/auth/<executor>` |

`auth.allow_native_auth_refresh` defaults to false. It is valid only when the contract supports refresh and the selected mode is `native_ambient`, `auth_file`, or `isolated_login`. Match the requested authorization in `run/prepare`. Return local observations in `auth_prerequisites`, including the resolved mode, isolation compatibility, and login or credential requirements. Live auth verification is owned by CSM and is based on an explicit isolated execution probe.

## Resources and execution directories

`execute/run` receives the prompt, workspace, policy, session action, execution directories, and optional `system_instruction`, managed resources, and output schema. Advertise each supported input in `capabilities`. Managed resources can include `instructions_file` and its digest, `rules_dir` and per-file digests, `skills_dir` and per-file digests, and `mcp_file` with its digest and server names.

- `instance_config_dir` is the immutable assembly snapshot. Read it in place and keep it byte-for-byte unchanged. Use the workspace for native project rules and work products.
- `session_data_dir` is a private `0700` directory under `executors/<scope>/sessions/env-NNN`. A new session starts empty. Continue and interrupted-turn recovery reuse the Host's exact bound directory. Place native runtime state and any adapter-owned credential copies here. The Host supplies the session environment ID and excludes this directory from artifact exports.
- `step_artifact_dir` is a private directory for one step. Return artifact paths relative to it. Its `tmp/` is reserved for step-local temporary files.

`launch_env` contains selected credential and MCP variable values when authorized. The Host denies dangerous keys and overlap with authentication and config redirect variables for MCP, and redacts selected secret values. Avoid emitting credentials in any stream, file, or diagnostic. Directory isolation is separate from OS filesystem sandboxing. Declare sandbox and network controls according to the enforcement actually supplied by the target. Keep the Host-supplied execution lock descriptor open for the duration of the execution tree. The Go SDK runner forwards it to the target CLI as FD 3. It keeps the target in the plugin process group by default so a Host group kill reaches both processes. A separate-group descendant that survives a Host group kill can still hold the lock and block recovery.

## Verification fixtures and records

`verify/fixtures` receives `synthetic_home`, `canary_token`, `side_effect_dir`, and `mode`. Return `canary_files` and `side_effect_probes` as file specifications confined to the synthetic home. Cover each declared protected path with a canary containing the supplied token. Use executable probes for real startup hooks. A CLI with only configuration discovery can instead return an empty probe list and `startup_config_path`, a synthetic-home-relative path matching one protected token-bearing canary exactly. Exercise that file through local positive and isolated controls. The Host records this as adapter evidence with no executable hook coverage. Supplying both indicators or omitting both for a real CLI fails G2. The Host materializes the files and checks independently that poisoned personal config did not affect execution, the canary stayed absent from output and session state, and the side-effect directory stayed empty. `native_tool_prompt` can describe how to exercise the native workspace tool path.

`csm executors verify` runs the eight framework gates. Offline mode is the default and makes zero real model calls. Gates without suitable controlled probes report `unverified`. Explicit `--mode live` authorizes isolated live execution. Each result includes Host observations, adapter reports, scope, and limitations. The SDK self-check harness gives developers protocol feedback. CSM Core owns plugin admission and verification records. The Host binds plugin verification records to the manifest, entry, target CLI, effective config, and auth mode and refresh authorization. See the [architecture and usage gate](architecture.md#executor-environment-verification).

## Optional local policy description

An adapter may answer `policy/describe` on the same bounded control transport. It must use local evidence only. This does not change the manifest, handshake, preparation or execution frames. The request has exactly three members. `config` is the normalized adapter configuration, `cli_version` is the observed normalized SemVer and `auth_mode` is the resolved authentication mode. Never supply a task, credential, proxy or raw user configuration.

```json
{
  "model": {"mode":"fixed","values":["reference"]},
  "effort": {"mode":"unsupported","values":[]},
  "effort_by_model": {},
  "source": "adapter"
}
```

All four result members are mandatory. Each rule requires a mode and a non-null array of unique IDs. A fixed rule requires exactly one ID. An enum is a nonempty closed set. Passthrough values are examples. Unknown and unsupported require empty arrays. Unknown allows local validation of a requested value, and unsupported rejects any nonempty override. Optional `default` must name one of the listed IDs. Model-specific effort rules are keyed by exact listed IDs and override the general rule, including when the fixed or declared default model applies. Each array and map has at most 128 entries. IDs use 1–128 ASCII characters matching `[a-zA-Z0-9_][a-zA-Z0-9_.:/+@#-]*`. Sources are `adapter`, `help` and `local_enum`. The description cannot assert account access, expand sandbox permissions or grant environment acceptance.

Explicit refresh accepts method absence only for a well-formed JSON-RPC `-32601` error with matching ID, frame termination, EOF and a successful process exit. A previously supported binding that loses its declaration fails closed. Ordinary use never sends this method. The Host stores checksummed descriptions under the private plugin store, keyed by the verification binding. It keeps environment approval separate. A changed binding requires fresh local evidence before applying any derived omission. Adapters must still enforce the same rules during readiness, preflight and execution.

### Live usage observations

A streaming plugin may call `EventEmitter.Usage` with a `cepp.UsageProgress` after a model reply. The SDK emits an ordinary diagnostic with raw type `csm.usage.v1`. Its message contains only JSON counters. This optional convention uses the existing streaming capability and does not change the handshake. Earlier hosts treat it as a diagnostic. It never refreshes the effective-progress timeout.

For every new dispatch start a fresh sequence at one. Report cumulative input, cached input, output and completed model turns for this dispatch only. Input includes cache reads and writes. Output includes reasoning. Omit unobserved optional cache-write and reasoning fields. Never report a provider request count as a model turn count. The host discards malformed, stale and regressing updates. Always return the final execution report. A matching receipt can be enriched by a snapshot. A conflicting receipt wins, with `observation=receipt_mismatch`.

A host can reconstruct completed Pi assistant messages, Codex turn totals or the Claude result from step-local native JSONL when the plugin lacks live events. This does not infer hidden requests. A missing final receipt produces a partial subtotal. No cost or dispatch authorization follows from this telemetry.

### Quota and execution limits

Adapters can report an explicit provider quota rejection with `outcome=failed`, `failure_kind=quota_exhausted`, and `retryable=false`. Use this only for confirmed depletion. Keep authentication failures and temporary throttling separate. A generic HTTP 429 does not establish depletion. Hosts can also recognize explicit quota errors from supported native error events. A host detecting a repeated failing tool sequence can cancel execution and pause with `tool_loop`. The adapter must terminate its child processes on cancellation. Diagnostic traffic and usage updates do not reset the effective-progress timeout.
