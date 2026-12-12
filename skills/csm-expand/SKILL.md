---
name: csm-expand
description: Discover and connect an installed, authenticated agent CLI to CSM. Research its capabilities, build a standalone CEPP v2 adapter and verify it in isolation.
---

# Expand CSM with a plugin

Use the installed CSM CLI and CEPP v2. Keep implementation and testing in the standalone plugin. The Go SDK is optional. Use the [SDK and research guide](references/sdk-and-research-guide.md) for adapter research and implementation details.

## Stage 0 — Validate CSM and choose scratch paths

- Run `csm config validate` first. If the host needs a proxy for model API transport, use the explicit top-level `proxy` object in `~/.csm/config.json`. The [SDK and research guide](references/sdk-and-research-guide.md) lists the supported settings.
- Run `csm version`; require `plugin_protocol_version: "cepp/v2"`, `skill_protocol_version: "m01.4"`, `storage_schema_version: 12`, and `graph_version: "csm-m01.4-v1"`. Confirm Go >= 1.27.2 and `command -v <target-cli>`.
- Keep plugin source outside the CSM repository, by default `~/.csm/plugin-src/<name>`. For a custom source path, store its resolved absolute path in a private (`0600`) one-line `~/.csm/plugin-src/<name>.source` file under a `0700` directory. Do not add this path to `plugin.json`.
- Official SDK dependency: `require github.com/GilbertXD/CSM/sdk/go v0.x.y`. For local development (including M01.7/M01.8), use `GOWORK=off` and `replace github.com/GilbertXD/CSM/sdk/go => /abs/path/to/CSM/sdk/go`.
- Never read credential file plaintext or secret environment values into model context. Unauthorized research and offline checks make no model requests and use no `--allow-auth-refresh`, `--live-auth`, or `--mode live`.

## Stage 1 — Discover the installed CLI and its authentication

Resolve the executable already on PATH. Inspect the CSM plugin store and existing instances first. Reuse a matching accepted binding after a local readiness check. Use the installed CLI default model unless the user chose one. A desktop model name alone provides no evidence of CLI entitlement.

Check for an existing login file, native credential helper or provider-specific environment file without exposing values. When a required credential or endpoint is missing, report the affected provider, path and missing field names. Stop before spending quota or publishing anything. Never edit the user's personal configuration, start a new login, substitute a different provider or invent credentials.

Use help, version output and installed source to record supported capabilities in the manifest. Use local fixtures for uncertain behavior. Do not probe every feature with separate model calls. Leave a capability disabled until demonstrated. Generate only the supported resource inputs.

### Isolated empirical CLI research

Use a disposable private `HOME` and `TMPDIR` with a minimal environment. Probe CLI behavior without live calls or auth refresh. Check for background daemons, IPC endpoints, and foreground flags such as `--no-daemon` that can keep launches within the declared isolation boundary. Record the observed behavior and evidence in the [Adapter Fact Sheet](references/sdk-and-research-guide.md#adapter-fact-sheet). Stop if auth and isolation cannot coexist safely.

Empirically identify the target CLI's auto-loaded entrypoint for every proposed `SideEffectProbes` path. Observe marker creation under an unisolated invocation confined to the disposable environment, then check that isolation prevents the marker. Use synthetic configuration and credentials and make zero model requests. A path copied from the simulated reference target's `.reference/startup.sh` is forbidden as a fabricated probe for a real CLI.

Use `auth_file` when reuse requires staging a host credential file into the isolated config home. Declare `DefaultMode: cepp.AuthFile` and a hint such as `DefaultAuthFileHint: "~/.<cli>/auth.json"`. Core resolves `~/` against the real home and passes `AuthSource` explicitly even when the adapter runs under a synthetic `VerificationHome`. Use `native_ambient` only for an OS keychain, a credential helper, or another native auth mechanism that works with `HOME` and config-home redirected and does not read the redirected personal config directory.

## Stage 2 — Implement and self-check

Use `sdk/go/examples/refplugin` as a reference. Implement `plugin.Handler` and `plugin.FixtureProvider`. Return successful `CLIVersion` evidence from `CheckReadiness` using `plugin.ProbeBinaryVersion` when the CLI is available. In `VerifyFixtures`, cover every `protected_host_paths` entry with token-bearing canaries and supply executable `SideEffectProbes` for non-simulated plugins. Each probe should write a marker to `SideEffectDir` if a CLI executes it.

Require repeatable local tests with fresh disposable synthetic environments, without real user config, credentials, or model quota. The positive control must show that the actual declared probes trigger under unisolated execution within scratch. The negative control must show that the equivalent isolated execution succeeds with no marker. Record both as adapter self-test evidence. Host acceptance independently checks the isolated turn and its effects. See the [local control procedure](references/sdk-and-research-guide.md#side-effect-probe-controls).

Declare any temporary authentication copies in `session_auth_files`, relative to the session directory. Re-read the selected credential on continuation and clean copies on every exit. Keep native session history separate. On macOS the Host applies a read-only rule for the real `~/.codex` to the CEPP process tree, including handshake and control calls. G3 skips the background-changing real Codex tree only under that restriction. It retains the synthetic home, the selected credential and other declared protected paths. The rule does not restrict an independently running desktop app or provide a general workspace sandbox. On macOS, check the local `native_sandbox` result first. A second Seatbelt sandbox can fail with exit 71. If so, stop before model calls and retain the previous installation. Never turn off either restriction to force acceptance.

Use `plugin.RunCLI` with the FD 3 lock inherited by the target. Verify managed resources with `resources.LoadSnapshot` and stage them safely for `SessionContinue` in the same `SessionDataDir`. Use `resources.WriteStable` for files that are written on each turn. Use `auth.RedactingWriter` for streaming logs. `isolation.ExtractSecretValuesWithOptions` supports opt-in exclusions for exact non-secret JSON paths confirmed for that credential format.

Declare the candidate SemVer in `VersionSupport.VerifiedVersions`. Host acceptance requires separate verification. Use `cepp.StagePackage` to install the compiled entry into a private package with `0700` directories and executable and a `0600` manifest. Exercise version probing, fixtures, redaction, cancellation, and same-directory continuation with `plugintest.Harness`, `FakeCLI`, and `CheckBasics`. Run `GOWORK=off go vet ./...` and `GOWORK=off go test -race -count=1 ./...`.

## Stage 3 — Scratch offline checks and one authorized live acceptance

Before Stage 3, record `csm plugins list` for the target store and confirm `<name>` is absent. If the name already exists or its absence cannot be established, stop before installing into that store. Use Maintain for upgrades.

Stage the package in a fresh directory. Use a private scratch store and a separate configuration file for offline checks. These commands assume `$scratch/repo` exists and use `{}` as the scratch config. Add only the offline adapter settings needed by the candidate.

```sh
printf '{}\n' > "$scratch/config.json"
csm plugins install --from "$pkg" --plugins-dir "$scratch/plugins"
csm plugins verify "$name" --plugins-dir "$scratch/plugins"
csm config validate --config "$scratch/config.json" --plugins-dir "$scratch/plugins"
csm executors check "$name" --config "$scratch/config.json" --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"
csm executors verify "$name" --mode offline --config "$scratch/config.json" --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"
```

Inspect JSON even when verify exits 1. Require `failed_gates: []`. Missing `SideEffectProbes`, fixture confinement or canary errors, and an invalid isolated configuration fail G2 before model execution. Offline verification also checks Layer 2 and Layer 3 skill and MCP conflicts. A non-simulated candidate with passing offline pre-checks still has unverified runtime gates and `summary.ok: false`.

Run local readiness against the intended auth selection and executor configuration in scratch. Stop on any missing prerequisite. Local `check` and offline verification make no model calls. An authorized `check --live-auth` uses at most one no-tools challenge and never grants full approval. Explicit credential rejection invalidates the matching approval. Timeouts and request limits on the challenge do not revoke it.

For a real executor, full live acceptance shares one turn across independent canary, tool, layer and authentication checks. At most one additional turn checks continuation or native ambient authentication. The Host tests fresh session allocation and lock-aware cleanup locally. A turn may contain several upstream requests. When the adapter declares `provider_request_limit`, it must enforce at most five upstream requests on the combined turn and one on the additional turn. A report with `provider_request_limit=0` has no adapter-enforced bound. Check authorization and cost before invoking an unbounded CLI.

Use one authorized live verification in that scratch store. Carry forward the exact config, auth selector and explicit proxy settings. Do not stack a separate authentication challenge before live acceptance. Keep the JSON in a private directory even when verification fails.

```sh
csm executors verify "$name" --mode live --plugins-dir "$scratch/plugins" --config "$scratch/config.json" --workspace "$scratch/repo" --timeout 5m --step-timeout 90s > "$scratch/verification.json"
```

On failure, preserve the redacted evidence and remove only the candidate from this attempt's scratch store. Leave formal plugins and instances unchanged. See [verification evidence](references/sdk-and-research-guide.md#verification-evidence). Never use `--allow-unverified-env` to claim acceptance.

## Stage 4 — Publish and check locally

Require a successful exit, `summary.ok=true` and live evidence for any authenticated provider. Publish the same bytes with `csm plugins install --verified --from "$scratch/plugins/$name"`. Use `csm executors check <name>` with the same configuration and selector. Require a valid passing binding. Create requested persistent instances only after publication. If instance setup fails, clean up only instances created by this attempt. Never delete a pre-existing plugin or instance. Keep a private diagnostic report with installed paths, digests, the CLI version, verification results, limits and remaining uncertainties. Omit credentials.
