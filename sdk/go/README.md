# Go Executor Plugin SDK

The SDK implements CEPP v2 in a standalone, standard-library-only Go module. It requires Go 1.27.2. The process and filesystem helpers use Unix primitives.

| Package | High-level helpers | Composable primitives |
| --- | --- | --- |
| `cepp` | Build and write a manifest, validate metadata | Wire types, strict JSON objects, bounded NDJSON framing, SemVer |
| `isolation` | Build a minimal environment, create a private step temp directory | Path overlap checks, no-follow file reads, private writes, integrity snapshots and diffs |
| `auth` | Inspect local prerequisites, create a launch redactor, stage initial auth | Bounded file reads, dotenv filtering, literal text and JSON redaction, streaming writes |
| `resources` | Verify a snapshot and stage private session copies | Per-file and per-tree digest verification, MCP decoding, atomic writes |
| `plugin` | Serve a handler over stdio, run a target CLI, probe its version | Strict config decoding, cancellation listening, event emission, inherited lock access |
| `plugintest` | Run developer self-checks via `CheckBasics` | Pipe and subprocess harnesses, deterministic fake CLIs |

Plugins implement [CEPP v2](../../docs/cepp-v2.md). The SDK helpers are optional. A custom dispatch loop can use the wire codec, own its own event and cancellation handling, or run the target itself. An adapter with native credential refresh can use the local auth and redaction primitives while controlling its own staging and refresh policy.

## Reference plugin

The [reference plugin](examples/refplugin) is a simulated offline target that demonstrates all five auth modes, verified resource staging, streaming output, and the three CEPP session actions. Build the entry under the package's `bin/` directory and generate its manifest with that executable.

```sh
cd sdk/go
pkg="$(mktemp -d)"
mkdir -m 700 "$pkg/bin"
GOWORK=off go build -o "$pkg/bin/refplugin" ./examples/refplugin
"$pkg/bin/refplugin" --write-manifest "$pkg/plugin.json"
csm plugins install --from "$pkg"
csm plugins verify refplugin
```

The reference login command creates local sample state. For CLI-only offline verification, build with `-ldflags='-X main.authProfile=none'` to declare only credential-free execution. The full auth profile uses a caller-supplied synthetic credential for controlled acceptance tests.

## Redacting logs and events

Register every credential the target can echo, including values read from staged auth or granted in `launch_env`. `RedactingWriter` matches literal substrings across writes. At each position the longest match wins. Register any base64, URL-encoded or escaped variants separately if the target can emit them. Buffering retains at most the longest secret length minus one unprocessed bytes between writes. Call `Close` (often via `defer`) or `Flush` on successful and error exits to emit trailing bytes. A flush ends the current input segment. Flush only at boundaries where a secret cannot span two segments.

`plugin.RunCLI` redacts stdout and stderr before sending bytes to private log files, callbacks, or returned tails. `EventEmitter` redacts message fields and serializes events with the final result. Use `auth.Redactor.AgentOutput` for handler-generated text and structured output. A process killed with `SIGKILL` cannot flush its tail.

## Process groups and the execution lock

By default `RunCLI` leaves the CLI in the plugin's process group. A Host group kill reaches both the plugin and CLI. During normal cancellation the runner signals the CLI leader while the Host supervises the group. To manage an independent CLI group, set `SeparateProcessGroup`. On cancellation or timeout, the runner sends `SIGINT` to that group and escalates to `SIGKILL` after the grace period if it is still active.

The Host passes its execution lock on the descriptor named by `CSM_EXEC_LOCK_FD`, normally FD 3. `RunCLI` forwards the descriptor as child FD 3. If the Host kills the plugin while a separate-group or detached descendant still holds FD 3, the Host can detect the live lock and block recovery. Descendants must preserve the descriptor for that check to work. Process groups and the lock manage lifetime. Filesystem and network restrictions require OS enforcement.

## Module versions and developer checks

Versioned releases use module tags of the form `sdk/go/v0.x.y`. For a local checkout, add a `replace` in the consumer's `go.mod` and use `GOWORK=off` to verify module isolation.

```go
require github.com/GilbertXD/CSM/sdk/go v0.0.0

replace github.com/GilbertXD/CSM/sdk/go => /absolute/path/to/CSM/sdk/go
```

The external consumer test uses this local replace workflow. Release publication uses the module tag.

`plugintest` is a developer-side convenience. CSM Core owns admission, compatibility decisions, acceptance, and signed verification records. The SDK harness has no admission authority and never writes verification records.
