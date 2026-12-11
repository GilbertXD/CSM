---
name: csm-expand
description: Build and validate standalone CEPP v2 plugins for CSM using the installed CLI and optional Go SDK.
---

# Expand CSM with a plugin

Use the installed CSM CLI and CEPP v2. Keep implementation and testing in the standalone plugin. The Go SDK is optional. Use the [SDK and research guide](references/sdk-and-research-guide.md) for adapter research and implementation details.

## Stage 0 — Validate CSM and choose scratch paths

- Run `csm config validate` first. If the host needs a proxy for model API transport, use the explicit top-level `proxy` object in `~/.csm/config.json`. The [SDK and research guide](references/sdk-and-research-guide.md) lists the supported settings.
- Run `csm version`; require `plugin_protocol_version: "cepp/v2"`, `skill_protocol_version: "m01.4"`, `storage_schema_version: 12`, and `graph_version: "csm-m01.4-v1"`. Confirm Go >= 1.27.2 and `command -v <target-cli>`.
- Keep plugin source outside the CSM repository, by default `~/.csm/plugin-src/<name>`. For a custom source path, store its resolved absolute path in a private (`0600`) one-line `~/.csm/plugin-src/<name>.source` file under a `0700` directory. Do not add this path to `plugin.json`.
- Official SDK dependency: `require github.com/GilbertXD/CSM/sdk/go v0.x.y`. For local development (including M01.7/M01.8), use `GOWORK=off` and `replace github.com/GilbertXD/CSM/sdk/go => /abs/path/to/CSM/sdk/go`.
- Never read credential file plaintext or secret environment values into model context. Unauthorized research and offline checks make no model requests and use no `--allow-auth-refresh`, `--live-auth`, or `--mode live`.

## Stage 1 — Isolated empirical CLI research

Use a disposable private `HOME` and `TMPDIR` with a minimal environment. Probe CLI behavior without live calls or auth refresh. Check for background daemons, IPC endpoints, and foreground flags such as `--no-daemon` that can keep launches within the declared isolation boundary. Record the observed behavior and evidence in the [Adapter Fact Sheet](references/sdk-and-research-guide.md#adapter-fact-sheet). Stop if auth and isolation cannot coexist safely.

Use `auth_file` when reuse requires staging a host credential file into the isolated config home. Declare `DefaultMode: cepp.AuthFile` and a hint such as `DefaultAuthFileHint: "~/.<cli>/auth.json"`. Core resolves `~/` against the real home and passes `AuthSource` explicitly even when the adapter runs under a synthetic `VerificationHome`. Use `native_ambient` only for an OS keychain, a credential helper, or another native auth mechanism that works with `HOME` and config-home redirected and does not read the redirected personal config directory.

## Stage 2 — Implement and self-check

Use `sdk/go/examples/refplugin` as a reference. Implement `plugin.Handler` and `plugin.FixtureProvider`. Return successful `CLIVersion` evidence from `CheckReadiness` using `plugin.ProbeBinaryVersion` when the CLI is available. In `VerifyFixtures`, cover every `protected_host_paths` entry with token-bearing canaries and supply executable `SideEffectProbes` for non-simulated plugins. Each probe should write a marker to `SideEffectDir` if a CLI executes it.

Use `plugin.RunCLI` with the FD 3 lock inherited by the target. Verify managed resources with `resources.LoadSnapshot` and stage them safely for `SessionContinue` in the same `SessionDataDir`. Use `resources.WriteStable` for files that are written on each turn. Use `auth.RedactingWriter` for streaming logs. `isolation.ExtractSecretValuesWithOptions` supports opt-in exclusions for exact non-secret JSON paths confirmed for that credential format.

Declare the candidate SemVer in `VersionSupport.VerifiedVersions`. Host acceptance requires separate verification. Use `cepp.StagePackage` to install the compiled entry into a private package with `0700` directories and executable and a `0600` manifest. Exercise version probing, fixtures, redaction, cancellation, and same-directory continuation with `plugintest.Harness`, `FakeCLI`, and `CheckBasics`. Run `GOWORK=off go vet ./...` and `GOWORK=off go test -race -count=1 ./...`.

## Stage 3 — Scratch offline checks and one authorized live acceptance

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

Only after offline checks pass, request explicit authorization to install into the target store and invoke `csm executors verify <name> --mode live` once. One live verification can execute multiple real model turns across G2, G4, G5, G6, and G7. `--timeout` sets the overall deadline, and `--step-timeout` sets the per-turn budget (default `90s` live or `15s` offline). The adapter's idle timeout is independent. If live acceptance fails, save the JSON diagnostics and remove the candidate with `csm plugins remove <name>`.

## Stage 4 — Optional instance and report

If requested, use `csm instances create`, `csm instances inspect`, and `csm instances check` for Layer 2 resources and auth selection. Report observed source and install paths, `plugin_version`, `manifest_sha256`, binary path/digest/SemVer, G1–G8 status, limitations, and no credential values.
