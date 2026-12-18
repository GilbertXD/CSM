# CSM Executor Plugin Protocol v1

> **Archived**　Historical protocol. The current Host requires [CEPP v2](../../cepp-v2.md). Keep this specification for interpreting older implementations only.

CEPP v1 lets a CSM Host run an independently built Executor Plugin over stdin and stdout on Unix. A Plugin can be a native binary or an executable script with a shebang. The Plugin translates CEPP methods into operations on its target CLI or agent. The Host owns workflow state and launches the Plugin without arguments.

## Installation and discovery

The Host takes the plugins directory from `--plugins-dir`, `CSM_PLUGINS_DIR`, or `~/.csm/plugins`, in that order. Each installed directory has the same name as its manifest. An installation source has the same layout.

```text
plugins/
  .plugins.lock
  example/
    plugin.json
    bin/
      example-agent
```

| Manifest field | Type and rules |
| --- | --- |
| `schema_version` | Integer `1`. |
| `protocol_version` | String `"cepp/v1"`. |
| `name` | One to 128 ASCII characters matching `[A-Za-z0-9][A-Za-z0-9_-]{0,127}`. Built-in executor names such as `fake` are reserved. |
| `plugin_version` | Semantic Versioning 2.0.0 string for the Plugin. |
| `simulated` | Boolean identifying a Plugin that simulates execution. |
| `summary` | Nonblank string for discovery and help. |
| `entry` | Slash-separated relative path beginning with `bin/`. Components must be nonempty and may contain neither `.` nor `..` as a component. |
| `entry_sha256` | SHA-256 of the exact entry bytes as 64 lowercase hexadecimal digits. |
| `capabilities` | `Capabilities` object. |
| `security_defaults` | `SecurityBoundary` object. Omit `workspace_path` when declaring defaults. |
| `version_support` | `VersionSupport` object for the target CLI. |
| `config_schema` | Object mapping configuration keys or dotted member paths to short type descriptions. The Plugin implements configuration validation. |
| `default_config` | JSON object containing usable defaults and no secrets. |
| `unsupported_policies` | Array of strings describing unsupported policy features. Use `[]` when empty. |

`plugin.json` must be a `0600` regular file with one hard link and a maximum size of 262144 bytes including whitespace. Plugin directories and directories under `bin/` are private `0700` directories. The entry must be a regular file with the owner execute bit set, no group or other write permission, and one hard link. The Host uses a rooted directory handle and no-follow opens to reject symlinks in manifest and entry paths. It hashes the entry through an open file descriptor. An install source only needs the manifest, its entry, and directories leading to the entry. Put runtime resources elsewhere or package them into the entry.

The plugins root prohibits group and other writes. The Host acquires an exclusive flock on its private `0600` `.plugins.lock` file for install, upgrade, and remove. It validates and handshakes a private staging copy, syncs it, then publishes it by rename. Upgrade preserves a backup until publication succeeds. The next store mutation after a crash restores an upgrade backup if its public directory is missing and cleans up abandoned staging entries. Upgrades and removals check for locked runs that use the Plugin. Static discovery and launch verification hold a shared lock. Discovery reports invalid entries independently, and an absent root yields an empty listing. Static discovery reads and verifies the manifest and entry without starting the Plugin.

The Host checks the manifest and entry when pinning a new run and again on resume and before launching Builder steps. It pins the target CLI path, version and binary hash independently. These checks establish the observed file identities at verification time. A same-user process can change files or path components outside the Host's store lock, and executable dependencies can change after `execve`. CEPP provides process and protocol boundaries. Native filesystem and network isolation require enforcement by the Plugin or its target CLI.

## Transport

Use JSON-RPC 2.0 over stdin and stdout with one UTF-8 JSON object per line. Terminate every frame with a single LF byte, including the final frame before closing stdout. Escape carriage returns and newlines inside string values. Literal CR or LF bytes inside a frame are invalid, including CRLF framing. Flush each message as soon as it is complete. Send human diagnostics to stderr. Blank lines, BOMs, batch arrays, duplicate object names at any depth, invalid UTF-8, and invalid Unicode escapes are protocol violations. Object member names are case-sensitive. Fixed objects reject unknown names. Free-form objects in configuration, output schemas, and agent output accept application-defined names and still reject duplicates.

The maximum control frame size is 262144 bytes. `execute/run` requests and responses may use up to 8388608 bytes. Both execution notifications use the control limit. Counts include JSON whitespace and exclude the final LF. A receiver can terminate the connection on malformed, oversized, or truncated frames. A clean EOF is valid after the complete response and any preceding notifications.

For an invocation, the Host sends `jsonrpc`, `id`, `method`, and `params`. `jsonrpc` is always `"2.0"`. IDs are positive signed 64-bit JSON integers without fractional or exponent syntax. A response echoes the request ID and carries exactly one object member of `result` or `error` in addition to `jsonrpc` and `id`. Notifications carry `jsonrpc`, `method`, and `params` and omit `id`. All `params` and `result` values are objects. Receivers reject extra envelope members, mismatched IDs, unsolicited replies, duplicate replies, and notifications outside their execution window. A notification has no reply.

```json
{"jsonrpc":"2.0","id":1,"method":"config/validate","params":{"config":{"mode":"local"}}}
{"jsonrpc":"2.0","id":1,"result":{"config":{"mode":"local"},"error":null}}
{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Expected a config object"}}
```

The third line illustrates an alternative response to the request on the first line. RPC errors have an integer `code` and nonempty string `message`. The Host can close the stream on protocol faults. Domain outcomes use the method's response schema under `result`.

| RPC error code | Meaning |
| --- | --- |
| `-32700` | Parse error in incoming JSON. |
| `-32600` | Invalid JSON-RPC message or unsupported handshake protocol. |
| `-32601` | Unknown request method. |
| `-32602` | Invalid parameters for a known method. |
| `-32603` | Internal RPC handler error. |

If the receiver cannot establish a valid request ID for `-32700` or `-32600`, it can send `id` as `null`. The Host treats an uncorrelated error as a protocol failure. Error messages must omit credentials and raw RPC payloads.

## Object types

The schemas use `field?` for an optional member and `T | null` for explicit nullability. Send the listed members without `?`, even when their values are empty, false, zero, or null. Omit unused optional members. An `int` is a signed 64-bit JSON integer with no fractional or exponent component. Millisecond durations and byte and token counts are nonnegative integers. A Host timeout of zero disables that timer. A `timestamp` is an RFC 3339 UTC string with a trailing `Z` and an optional fraction of one to nine digits. Raw JSON values retain number precision and exponent range, including `9007199254740993`, `1.25e2`, and `1e999999`.

| Type | JSON object members |
| --- | --- |
| `Capabilities` | Booleans `native_sandbox`, `network_isolation`, `output_schema`, `session_resume`, `interrupted_turn_recovery`, `streaming_events`, `paused_limit`, `managed_skills`, `managed_mcp`. |
| `SecurityBoundary` | `native_sandbox_enforced` boolean, `sandbox_mode` string, `network_isolated` boolean, `approval_mode` string, `workspace_path?` string, `notes?` string array. |
| `VersionSupport` | `verified_versions` string array, `min_version?` string, `incompatible_versions?` string array. Entries are SemVer 2.0.0. Non-simulated Plugins declare at least one explicitly verified version. |
| `AuthSelector` | `env_var?` string naming a single environment variable, `auth_source?` local file path string. The object may be empty. |
| `Policy` | Booleans `require_native_sandbox`, `require_network_isolation`, `network_access`. Optional strings `sandbox_mode?`, `approval_mode?`, `model?`, `effort?`. Integers `timeout_ms`, `idle_timeout_ms`, `max_stderr_bytes?`, `max_stdout_line_bytes?`. The latter two limits govern target CLI stream handling. |
| `Resources` | `skills_dir?` absolute path string, `skill_digests?` object mapping slash-separated relative paths to lowercase SHA-256 digests, `mcp_enabled` boolean, `mcp_server_names?` string array. |
| `ExecutionDirs` | `instance_config_dir?`, `session_data_dir?`, and `step_artifact_dir` absolute path strings. The instance config directory is shared between executions and the session directory stores retained session data. The step directory is private to the invocation. |
| `SessionRef` | `executor?`, `session_id?`, `recovery_kind?`, and `recovery_key?` strings. `action` is `"new"`, `"continue"`, or `"recover_turn"`. Continue requires `session_id` and `session_resume`. Recover requires `session_id`, `recovery_key`, and `interrupted_turn_recovery`. |
| `ProbeVersionResult` | `probe_ok` boolean. Optional strings `binary_path?`, `binary_sha256?`, `raw?`, `normalized?`, `probe_error?`. Success requires an absolute resolved path, its binary digest, nonempty sanitized output, and normalized SemVer. Failure requires a diagnostic in `probe_error`. |
| `ErrorDetail` | `outcome`, `failure_kind`, and `message` strings, `retryable` boolean. See the outcome table. |
| `AgentOutput` | `text?` string, `structured?` any JSON value. An explicit `structured: null` is a JSON value. Omission means the agent provided no structured output. |
| `Artifacts` | `stdout_log?`, `stderr_log?`, `output_file?` strings with slash-separated relative file paths under `step_artifact_dir`. Omit paths where the corresponding file is unavailable. |
| `Usage` | `known` boolean and integers `input_tokens`, `cached_input_tokens`, `output_tokens`, `total_tokens`, `reasoning_output_tokens`. Report zero counts when unknown. Cached input cannot exceed input tokens. |
| `ExecutionReport` | `target_exit_code` int or null if unavailable, `duration_ms?` int, `stdout_bytes` and `stderr_bytes` ints for the target CLI, `stderr_truncated` boolean, `stderr_tail?` string, `artifacts` (`Artifacts`), `security_boundary` (`SecurityBoundary`), `session?` (`SessionRef`), and `usage` (`Usage`). Use `{}` for empty `artifacts`. |

`VersionSupport` rules use SemVer precedence for `min_version`. The explicit lists compare complete versions including build metadata. The Host treats a version below the minimum or on the incompatible list as incompatible. It classifies a matching verified version as verified and other successful probes as unknown. The `raw` field of a successful probe is a single sanitized line of at most 256 bytes. `binary_sha256` is 64 lowercase hexadecimal digits.

## Requests and replies

Each process accepts one request. The Host records the pending ID and consumes a single matching response. Each control call uses a fresh short-lived process in a dedicated process group. The Host applies a control deadline, closes pipes and terminates the group on cancellation, timeout, or protocol failure, and reaps the Plugin. The Plugin should exit after flushing its response. The Host verifies the installed entry under a shared lock before launch. Installation uses the verified staging entry for its handshake.

| Method | `params` object | `result` object |
| --- | --- | --- |
| `plugin/handshake` | `protocol_version` string `"cepp/v1"` | Manifest fields `protocol_version`, `name`, `plugin_version`, `simulated`, `summary`, `capabilities`, `security_defaults`, `version_support`, `config_schema`, `default_config`, `unsupported_policies` with identical values. The Host compares the declarations, including object contents regardless of member order. Installation-specific `schema_version`, `entry`, and `entry_sha256` belong to the manifest. |
| `config/validate` | `config` JSON object | `config` JSON object or null, `error` `ErrorDetail` or null. Success returns a validated normalized object and a null error. Failure returns null config and a domain error. |
| `local/inspect` | `config` JSON object, `auth` (`AuthSelector`) | `binary` with `available` boolean, `resolved_path?` absolute path and `source?` string. `auth_prerequisites` with `env_api_key_set`, `auth_file_present`, and `local_prerequisites_met` booleans and optional `auth_file_path?` and `note?` strings. Also `effective_config` object or null, and `error` `ErrorDetail` or null. Report local prerequisites and binary availability without attempting live authentication. |
| `version/probe` | `config` JSON object | `ProbeVersionResult` for the target CLI. A Plugin may fail the probe with `probe_ok: false` and an explanation in `probe_error`. |
| `readiness/check` | `config` JSON object, `auth` (`AuthSelector`), `workspace?` absolute path, `timeout_ms` int, `policy` (`Policy`), `resources` (`Resources`), `preflight?` boolean | `ok` and `live_auth_verified` booleans, `checks` array, and `cli_version?` (`ProbeVersionResult`). A check contains `name` string, `ok` and `skipped` booleans, `message` string, and `hint?` string. A skipped check sets `ok: true` and gives a reason. |
| `run/prepare` | `config` JSON object, `instance_name?` string, `auth` (`AuthSelector`) | `config` JSON object or null, `instance_name?` string, `auth` (`AuthSelector`), `default_idle_timeout_ms` int, and `error` `ErrorDetail` or null. Resolve local paths into references the Host can pin. A zero idle default makes no recommendation. |
| `execute/preflight` | `config` JSON object, `instance_name?` string, `auth` (`AuthSelector`), `workspace` absolute path, `policy` (`Policy`) | `error` `ErrorDetail` or null. This method can check upstream availability subject to the supplied configuration and policy. |
| `execute/run` | `config` JSON object, `instance_name?` string, `auth` (`AuthSelector`), `step_id` string, `workspace` absolute path, `prompt` string, `dirs` (`ExecutionDirs`), `policy` (`Policy`), `session` (`SessionRef`), `resources` (`Resources`), `system_instruction?` string, `output_schema?` JSON object, `require_output_schema` boolean, `launch_env` object mapping environment names to strings | `ok` boolean, `outcome` string, `failure_kind` string, `message` string, `retryable` boolean, `output` `AgentOutput` or null, and `reported` (`ExecutionReport`). Send the full result for every domain outcome. |

The Host supplies control processes with the available entries from `PATH`, `HOME`, `TMPDIR`, `LANG`, `LC_ALL`, `LC_CTYPE`, `TERM`, and `TZ`. For `local/inspect`, `readiness/check`, and `execute/preflight` it can also pass the single selected `auth.env_var`. The remaining control methods receive zero credentials. Auth selectors carry names and paths, and credential-free control methods must treat them as opaque references. An omitted `preflight` in a readiness request uses the executor configuration. A present `false` disables the upstream readiness check. The readiness report should provide CLI probe evidence after the relevant prerequisites pass. The Host independently evaluates compatibility and readiness.

The Host obtains defaults statically from `default_config`. It overlays defaults, global config, named instance config, and explicit `--executor-config` in that order and validates the effective config. Object fields merge recursively, and arrays and scalars replace the inherited value. Configuration keys and persisted auth references must exclude credentials. The method table and the two execution notifications define the complete v1 method set.

### Domain outcomes

| `outcome` | `failure_kind` | Use |
| --- | --- | --- |
| `completed` | `none` | Success. `ok: true`, `message: ""`, `retryable: false`. |
| `failed`, `blocked` | `binary_not_found`, `env_error`, `protocol_error`, `lock_conflict`, or `execution_error` | Operation failed or could not proceed. Select the specific failure kind. |
| `timed_out` | `timed_out` | Deadline expired. |
| `idle_timed_out` | `idle_timeout` | No effective progress before the idle deadline. |
| `canceled` | `canceled` | Caller canceled the operation. |
| `paused_limit` | `paused_limit` | Target reached a usage limit that allows a later retry. Requires the `paused_limit` capability. |
| `invalid_result` | `protocol_error` | Target output or state failed validation. |
| `policy_unsupported` | `policy_unsupported` | Required security, resource, session or output policy could not be enforced. |

An unsuccessful run sets `ok: false` and supplies a nonempty diagnostic `message`. `retryable` indicates whether retrying this exact operation may help. A control result whose `error` is an `ErrorDetail` uses the same failure pairs and nonempty diagnostic.

## Execution lifecycle and notifications

`execute/run` uses a fresh Plugin process in its own process group. The entry receives the minimal environment and `CSM_EXEC_LOCK_FD=3`. `launch_env` is the only request field for explicitly provided launch environment values. It may contain credentials. Use these values for the selected target operation and keep them out of diagnostics, events, reports, artifacts, and persisted configuration. Selected auth material may also be used through the requested selector. The Host never logs the raw RPC payload or persists the launch environment.

Before starting the Plugin the Host opens `exec.lock` in the private step artifact directory with mode `0600`, acquires an exclusive nonblocking flock, and passes the locked open file description to the Plugin as FD 3. The Host closes its copy after launch and records the Plugin PID, process group ID and start time in `process.json`. The Plugin must hold the inherited descriptor while running. When starting an agent or helpers that can outlive the Plugin, pass the same open file description through `exec` to every process that can continue the step. Preserve it across nested launches and avoid a close-on-exec flag on the forwarded descriptor. Closing the last descriptor releases the lock. A replacement open does not preserve lock ownership, and explicitly unlocking the descriptor releases the flock for its other holders. A recovering Host checks the lock before acting on the abandoned step. A detached process that closes the inherited descriptor can escape this detection.

| Notification | Direction | `params` object |
| --- | --- | --- |
| `execute/event` | Plugin to Host while execution is in flight | `timestamp` UTC timestamp, `kind` string, `effective_progress` boolean, `message` string, `raw_type?` string. Event kinds are `started`, `progress`, `tool_activity`, `output_delta`, `log`, `diagnostic`, `warning`, and `completed`. |
| `execute/cancel` | Host to Plugin while execution is in flight | `step_id` from `execute/run`, `reason` equal to `"timeout"`, `"idle_timeout"`, or `"canceled"`. |

```json
{"jsonrpc":"2.0","method":"execute/event","params":{"timestamp":"2026-01-02T03:04:05.123456789Z","kind":"progress","effective_progress":true,"message":"Applying changes"}}
{"jsonrpc":"2.0","method":"execute/cancel","params":{"step_id":"step-001","reason":"timeout"}}
```

Only a valid event with `effective_progress: true` and kind `progress`, `tool_activity`, or `output_delta` resets the Host idle timer. The Host measures the elapsed time since receipt using its own clock. Heartbeats, logs and other event kinds leave the deadline in place. Log events contribute to the Host's log count. An event callback can receive a subset of events because the Host uses a bounded queue to drain stdout independently of slow consumers.

The Plugin should read stdin during execution so it can act on a cancellation notice promptly. On cancellation, the Plugin should stop the target operation, flush a domain result if available, and exit. The Host independently monitors the overall deadline, idle deadline and caller context. Its writes to the Plugin are bounded and cancelable. When the Host initiates cancellation it attempts the notification, allows a brief grace period, closes stdin and signals the process group with `SIGINT` followed by `SIGKILL` if needed, then reaps the Plugin. A Host timeout or cancellation determines the outcome even if the Plugin replies with success during grace. The Host collects a bounded redacted tail of Plugin stderr in `plugin.stderr.log`.

## Result provenance

| Origin | Interpretation |
| --- | --- |
| Host-observed | The Host measures wall-clock duration, Plugin exit status, Host deadline and cancellation outcomes, effective progress and log event counts, and artifact confinement. It governs process cleanup, event forwarding, and redaction. It takes run identity and simulation state from Host records. |
| Plugin-reported | The target CLI exit code, stream byte counts, stderr tail, target duration, security boundary, session reference, usage, and artifact names come from the Plugin. The Host validates and attributes them to the Plugin. It checks security claims against manifest defaults and requested policy and verifies artifact files under the step directory. |
| Agent self-report | `output` comes from the agent and is unverified. The Host enforces UTF-8 and JSON validity, including unique object names. If `output_schema` is requested, it validates supplied structured output against that schema. `require_output_schema` requires a capable Plugin and structured output on success. The workflow verifies any claims separately. |

Artifact names must resolve to regular files strictly inside `step_artifact_dir`, with no path traversal or symlinks. Use relative paths without empty, `.` or `..` components. The Host treats an invalid path or inconsistent result as a protocol fault. The Plugin must leave Host files such as `intent.json`, `process.json`, `exec.lock` and `plugin.stderr.log` intact. The Host redacts diagnostic and event strings and the keys and values of structured agent output. When key redaction makes the output ambiguous it discards that structured output.

Supported output schema assertions are `type`, `properties`, `required`, `additionalProperties`, `enum`, and `items`. Types include `object`, `array`, `string`, `number`, `integer`, `boolean`, and `null`, and `type` can be an array of unique types. The root is an object schema, and nested schemas may also be booleans. `$schema`, `$id`, `$comment`, `title`, `description`, `default`, and `examples` are metadata. Enums compare numeric values exactly and `integer` includes numerically integral exponent notation. Other assertions are unsupported. A valid schema governs only the agent's output format.
