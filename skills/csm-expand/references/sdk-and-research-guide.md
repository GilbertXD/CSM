# Adapter decisions and implementation

## Minimum contract

Audit the full default capability catalog (`csm-cap-catalog-v1`) on every onboarding, reuse, or upgrade request. Save a private fact sheet with one row per capability. Reuse previous evidence only when target CLI version, plugin digest, config, auth, and runtime fingerprint match. Revisit affected rows on drift.

| Capability / Decision | Minimum evidence or adaptation requirement | Action if missing |
| --- | --- | --- |
| Core execution (`core_execution`, mandatory) | Normal completion, idle timeout, cancel, abnormal exit, subprocess release, credential redaction. | Block basic usability; cannot be exempted. |
| Isolation and permissions (`isolation_and_permissions`, mandatory) | Personal config, credentials, filesystem, network, proxy, subprocess boundaries; never mark unguaranteed bounds enforced. | Block basic usability; cannot be exempted. |
| Model discovery & selection (`model_discovery`, `model_selection`, `reasoning_effort`) | Defaults, selectable ranges, fixed models, invalid-value rejection; separate locally selectable from account-available. | Implement `policy/describe` (`plugin.PolicyDescriber`) or record exact gap. |
| System instruction & Rules (`system_instruction`, `managed_rules`) | Native channel, priority, conflict handling, non-loading when unselected. Never blend into user prompt. | Implement native channel or record version-matched `UNSUPPORTED` / `RESTRICTED`. |
| Skills (`managed_skills`) | Directory discovery, body read, companion files, subset selection, name conflict, cross-task isolation. | Implement native staging or record `UNIMPLEMENTED` (blocks completeness). |
| MCP (`managed_mcp`) | Verify `stdio`, `http`, credential forwarding, subprocess permissions; positive tool call + negative unauthorized/residual checks. | Record per-transport status (`VERIFIED` / `UNSUPPORTED` / `RESTRICTED`). |
| Session continuity (`session_resume`, `interrupted_turn_recovery`) | Compatibility, continuation effect, invalid session rejection, cross-task isolation; separate workflow vs native vs unconfirmed turn recovery. | Record exact scope or `UNSUPPORTED` with native proof. |
| Usage & cost (`usage_accounting`, `cost_estimation`) | Per-field source (`native_event`/`structured_receipt`/`session_log`), scope (`per_call`/`session_cumulative`), cache/reasoning/provider-request semantics. CSM owns cost calculation. | Implement optional `capabilities/describe` (`plugin.CapabilitiesDescriber`) and step-bound `usage/detail` (`plugin.UsageDetailReader`). |
| Optional protocol flags (`output_schema`, `streaming_events`, `paused_limit`, `provider_request_limit`) | Verify declared behaviors with positive and negative controls. | Keep false and record native status; never claim without proof. |

Legacy G5 passing with empty assembly declarations produces zero verified resource capabilities, and legacy G8 rejections cannot prove native `UNSUPPORTED`. Keep vendor-specific flags and usage extraction inside the standalone adapter.

**Example.** An installed tool accepts stdin, emits final text and can edit files, but its resume flag selects the last global session. Use isolated fresh sessions, record `session_resume=false` and proceed for independent tasks. If the task requires continuation, investigate explicit session IDs and private session storage before proceeding. Never resume a personal session to find out.

### Select one existing authentication source

Follow the explicit selection, then the installed CLI's configured default. Resolve only the selected account and endpoint. If multiple choices remain ambiguous, report the precise missing selector. Keep discovery, readiness, preflight and execution consistent.

- Use `auth_file` for a login file or provider settings file. Set `DefaultAuthFileHint` to the normal home-relative path. Core resolves `~/` before redirecting HOME and passes `AuthSource`. Read through adapter code, never into chat. For dotenv, use `auth.ReadAuthFile` and `auth.FilterDotEnv` with the selected fields. Reject malformed, duplicate or empty required values. Never source the file in a shell.
- Use `env_var` with a single named credential already available to the host. Pass only the intended selection. Never print values or pass keys in argv.
- Use `native_ambient` only for a helper or keychain that works with redirected configuration and keeps personal settings isolated. Use `isolated_login` for an existing dedicated login home. Use `none` only for a genuinely credential-free CLI.
- Keep refresh off during discovery. Record relative `session_auth_files` for transient copies, stage only necessary fields and clean on every exit. Re-read on continuation. Retain only native session history.
- If API transport requires a proxy, check `proxy.http_proxy`, `proxy.https_proxy`, `proxy.all_proxy` and `proxy.no_proxy` with `csm config validate`. URLs must be credential-free. Core supplies the configured variables through `LaunchEnv`. This does not establish tool network isolation.

## Sandbox ownership

Select by evidence and task requirements, independently of CLI brand. All three routes keep redirected personal state, minimum credential selection and host read-only protections.

| Owner | When to choose it | Proof required before acceptance |
| --- | --- | --- |
| `native` | CLI enforces the requested workspace policy and runs with the host guard enabled | Declare native capabilities and enforcement. Exercise its actual command backend in the guarded readiness path. Check for conflicting nested restrictions. |
| `host` | CLI has a documented external sandbox mode, or a plain CLI can run within the host policy | Require `host_sandbox=true` in execution before delegating. Declare fixed `workspace-write` or `read-only`. Never request a second native sandbox. Verify a real child can do its job within the policy. |
| `configuration` | Trusted CLI and task permit broad tool access | Disclose that a private HOME and worktree do not confine workspace writes. Leave native enforcement off. Never treat this as satisfying a required filesystem sandbox. |

Use disposable directories and fake credentials. Test a permitted action and an attempted write outside the permitted roots, including a symlink and a child process. Check the result on disk. A workspace-write policy must permit ordinary workspace edits. A read-only policy must reject them. Check that the selected credential and personal settings remain unchanged. For configuration-only access record the actual permissions rather than promising a denial.

The current host sandbox uses one macOS Seatbelt policy. Control calls get private scratch and no networking. Execution permits session and step writes plus the workspace when selected. Workspace metadata directories remain protected. New real plugin tasks normally allow networking. When tool networking is disabled, the host permits only configured loopback proxy ports, shared by descendants. Model access may need such a proxy. A proxy exception does not prove tool network isolation. Use local listeners to test allowed and denied connections. If the task requires an independent tool network boundary or a native sandbox, reject this route. Do not enable general networking to fix a probe.

Keep the owner and policy fixed across continuations. A different owner requires a new candidate and evidence. Never reuse a verified native declaration for a delegated run.

## Assembly and controls

Keep standalone source outside the CSM checkout, normally `~/.csm/plugin-src/<name>`. Record a custom absolute source path in a private one-line `~/.csm/plugin-src/<name>.source` file (0600 under 0700). Keep paths and credentials out of the package manifest. Work with the installed CEPP v2 contract. The Go SDK is optional.

1. Map local identity, config validation, auth prerequisites and version evidence. Declare only demonstrated capabilities. For real plugins, include tested SemVer in `VersionSupport.VerifiedVersions`. Return `CLIVersion` from readiness.
2. Launch by argv under a minimal environment with isolated HOME, config, session and temp paths. Preserve the workspace, target tools, process cancellation and execution lock (Unix FD 3 or the inherited Windows handle identified by `CSM_EXEC_LOCK_FD`). Do not inherit personal rules, extensions or daemon connections. Private directories limit accidental configuration sharing. They do not prevent arbitrary tool writes. Respect host-enforced read-only paths. If a required sandbox conflicts, report the failed boundary without weakening it.
3. Translate completion, output, usage and typed errors. If `streaming_events` is false, send only the final CEPP result. Printing progress or logs to the protocol stream will invalidate it. Test cancellation, redaction and failures with synthetic inputs. Support only requested and verified resources. Stage them from the supplied snapshot. Verify same-directory continuation only when enabled.
4. Test discovery of actual personal configuration in a disposable environment. Build `VerifyFixtures` with token-bearing canaries for every `protected_host_paths` entry. Choose the applicable control below. Save the commands and observed results. A fabricated path proves nothing.
5. Build a private package with 0700 directories and entry, 0600 manifest. Run local tests before handing it to the driver. Never relabel a simulated executor as a real one.

On Windows, build the adapter as a native `.exe`. Use a private NTFS DACL for the package and work directory. Use `plugin.RunCLI` to preserve the inherited handle and contain child processes in a Windows Job Object. This provides process cleanup only. Check workspace isolation separately, and keep macOS host sandbox selection disabled. Direct Windows host CLI execution requires a runnable binary. Do not use a shell shim to bypass a failed target probe.

### Startup controls

Use fresh temporary HOME, TMPDIR and workspace, synthetic data and no provider requests for each local control. Run the same installed version and exercise the same startup path.

| Target behavior | Positive control inside scratch | Isolated control |
| --- | --- | --- |
| Executable hooks or extensions | Use a real discovered entrypoint as a `SideEffectProbes` fixture that writes only a marker under `SideEffectDir`. Observe the marker. | Successful launch with no marker or leaked canary. |
| Configuration-only startup | Identify a real token-bearing config canary under a declared protected path. Set `startup_config_path` to that exact synthetic-home-relative file and omit executable probes. Demonstrate that the target reads it through an observable setting or controlled parse failure. | Successful launch ignoring the poisoned setting. Report that no executable hook was exercised. |

Use the second route only when research supports configuration-only startup. An unknown hook mechanism or failed positive control still needs investigation. Host G2 independently checks containment, canary coverage, output, session data and side effects. Host G3 checks protected state. Do not narrow the declared paths to get a pass.

### Go SDK shortcuts

Use Go 1.27.2 or newer for this SDK. Set `sdk` to the absolute `toolchain.sdk` returned by `discover --toolchain go`, or locate `sdk/go` under the release root. For a skill-only install, obtain the matching SDK before building in Go. Make sure the pinned `golang.org/x/sys` dependency is available in the local Go module cache. Keep a private copy of that version with the adapter source if the host replaces its plugin cache on update. In the adapter's own module, use the local SDK and disable automatic downloads.

```sh
export GOWORK=off GOTOOLCHAIN=local GOPROXY=off
go mod edit -require=github.com/GilbertXD/CSM/sdk/go@v0.0.0 "-replace=github.com/GilbertXD/CSM/sdk/go=$sdk"
go list -m -f '{{.Dir}}' github.com/GilbertXD/CSM/sdk/go
```

In PowerShell set `$env:GOWORK = 'off'`, `$env:GOTOOLCHAIN = 'local'` and `$env:GOPROXY = 'off'` in the build process, then use the same two Go commands. Confirm the printed path and inspect `examples/refplugin` for protocol mechanics only. After adding the SDK imports, run `go mod tidy` in the adapter module. If a cached dependency is missing, report the prerequisite before fetching it.

- Implement `plugin.Handler` and `plugin.FixtureProvider` with `plugin.Serve`, `plugin.ProbeBinaryVersion` and `plugin.RunCLI`. Optionally implement `plugin.PolicyDescriber`, `plugin.CapabilitiesDescriber`, and `plugin.UsageDetailReader` for local policy, MCP transport, and step-bound extended usage metadata without altering `cepp/v2` execution frames. Use `auth.InspectPrerequisites` and `auth.RedactingWriter` for credential handling.
- For declared resources, use `resources.LoadSnapshot`, `resources.StageToSession` and `resources.WriteStable`. Test repeated staging into the same `SessionDataDir`.
- Use `plugintest.Harness`, `plugintest.FakeCLI` and `plugintest.CheckBasics` for contract tests. Run `go vet ./...` and `go test -count=1 ./...`. Include `-race` when supported by the target and compiler. Package with `cepp.StagePackage`.

## Cost and recovery

Discovery and staging use no model calls. Each real `accept` runs one combined verification in the private store. It exercises one turn plus at most one further turn for continuation or native ambient auth. A turn can contain several provider requests. Claim `provider_request_limit` only after demonstrating that `Policy.MaxProviderRequests` covers retries before dispatch. When supported, the limits are five and one. Otherwise report an unknown request ceiling. Do not build a proxy solely to advertise this optional feature. A strict request budget requires demonstrable enforcement. Use `--require provider_request_limit` and compare the declared limits with the requested budget.

- Read `failed_gates`, `unverified_gates`, `adapter_reported`, `host_observed` and `limitations`. An offline exit 1 with runtime gates unverified can be normal. Only passing live evidence permits publication.
- Map a confirmed quota response to `paused_limit` when supported, local exhaustion to `request_budget_exhausted`, rejected credentials to `auth_rejected` and unsupported models to `model_unavailable`. Never infer these from agent prose. Do not change model or provider on failure.
- Keep the private work path. A completed `accept` can be reused. An empty `live.json` signals an interrupted attempt. Inspect the scratch binding with `csm executors check <name> --plugins-dir "$work/plugins" --config "$work/config.json" --workspace "$work/repo"` and the same selectors. A run paused during execution has its own interrupt ID. Resume that run after reset. An onboarding probe has no workflow interrupt. Diagnose the cause and remaining budget before starting a fresh attempt.
- If Python is unavailable, apply the same sequence directly. Check versions, config, existing plugins and instances. Install the candidate with `csm plugins install --from "$pkg" --plugins-dir "$work/plugins"`, verify the package and readiness, then run `csm executors verify <name> --mode offline` in that store and scratch workspace. Only when authorized run the same verification once with `--mode live`. Preserve JSON privately. Require the same target, settings, passing summary and live authentication when applicable. Publish with `csm plugins install --verified --from "$work/plugins/$name"` and check the destination binding. Leave pre-existing installations intact.
