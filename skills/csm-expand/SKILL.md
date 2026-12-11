---
name: csm-expand
description: Build and validate standalone CEPP v2 plugins for CSM using the installed CLI and optional Go SDK.
---

# Expand CSM with a plugin

Use the installed CSM CLI and CEPP v2. Never edit CSM Core or its protocol schemas. SDK use is optional, but prefer `plugin.Serve`, `plugin.RunCLI`, `resources.LoadSnapshot`/`StageToSession`, `auth.InspectPrerequisites`/`RedactingWriter`, and `cepp.BuildManifest`. Low-level SDK primitives or a custom CEPP v2 implementation are allowed for unusual CLIs.

## Prerequisites and hard boundaries

- Run `csm version`; require `plugin_protocol_version: "cepp/v2"`, `skill_protocol_version: "m01.4"`, `storage_schema_version: 12`, and `graph_version: "csm-m01.4-v1"`. Confirm Go >= 1.27.2 and `command -v <target-cli>`.
- Keep plugin source outside the CSM repository, by default `~/.csm/plugin-src/<name>`. For a custom source path, store its resolved absolute path in a private (`0600`) one-line `~/.csm/plugin-src/<name>.source` file under a `0700` directory. Do not add this path to `plugin.json`.
- Official SDK dependency: `require github.com/GilbertXD/CSM/sdk/go v0.x.y`. For local development (including M01.7/M01.8), use `GOWORK=off` and `replace github.com/GilbertXD/CSM/sdk/go => /abs/path/to/CSM/sdk/go`.
- Never read credential file plaintext or secret environment values into model context. Unauthorized research and offline checks make no model requests and use no `--allow-auth-refresh`, `--live-auth`, or `--mode live`.

## Stage 1 — Isolated empirical CLI research

Use a disposable private `HOME` and `TMPDIR` with a minimal environment. Probe CLI behavior without live calls or auth refresh. Record a structured Adapter Fact Sheet (template in [the SDK and research guide](references/sdk-and-research-guide.md)): binary path, digest, SemVer; isolation mechanism, `protected_host_paths`, side-effect probes; five auth modes and `supports_native_auth_refresh` separately from user authorization; all 11 capabilities; three-layer resource staging without touching the Git worktree; and error/limit mapping. Stop if auth and isolation cannot coexist safely.

## Stage 2 — Implement and self-check

Use `sdk/go/examples/refplugin` as a reference. Implement `plugin.Handler` and `plugin.FixtureProvider`, including `verify/fixtures` for every `protected_host_paths` entry and side-effect probes for non-simulated plugins. Use `plugin.RunCLI` (same-PGID default or `SeparateProcessGroup`), forward the FD 3 lock, and use `auth.RedactingWriter` on actual log files. Use `plugin.ProbeBinaryVersion`, `resources.LoadSnapshot`/`StageToSession`, and `--write-manifest` via `cepp.BuildManifest`/`WriteManifest`.

Declare the candidate SemVer in `VersionSupport.VerifiedVersions`. This is only the plugin's compatibility declaration; it is never Host acceptance evidence. Test with `plugintest.Harness`, `FakeCLI`, and `CheckBasics`; `plugintest` has no admission authority. Run `GOWORK=off go vet ./...` and `GOWORK=off go test -race -count=1 ./...`.

## Stage 3 — Scratch offline checks and one authorized live acceptance

Build `<pkg>/bin/<name>` and generate `<pkg>/plugin.json` with `--write-manifest`. First run all offline checks in a scratch store:

```sh
csm plugins install --from "$pkg" --plugins-dir "$scratch/plugins"
csm plugins verify "$name" --plugins-dir "$scratch/plugins"
csm executors check "$name" --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"
csm executors verify "$name" --mode offline --plugins-dir "$scratch/plugins" --workspace "$scratch/repo"
```

Inspect the JSON even when verify exits 1. Require `failed_gates: []`. For non-simulated plugins, runtime gates G2–G6 and live auth in G7 remain `unverified`, `summary.ok` is false, and exit is 1. `csm plugins install` requires non-simulated plugins to declare at least one `VerifiedVersions` entry, but that declaration never bypasses Host acceptance. Offline verification does not establish acceptance; runtime gates remain closed and `csm run` fails with `executor_unverified_environment`.

Only after offline checks pass, request one explicit user authorization to install into the target store and make one `csm executors verify <name> --mode live` call there. If live acceptance fails, fail closed and remove the candidate with `csm plugins remove <name>`.

## Stage 4 — Optional instance and report

If requested, use `csm instances create`, `csm instances inspect`, and `csm instances check` for Layer 2 resources and auth selection. Report observed source and install paths, `plugin_version`, `manifest_sha256`, binary path/digest/SemVer, G1–G8 status, limitations, and no credential values.
