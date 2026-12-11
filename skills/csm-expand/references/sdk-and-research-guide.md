# SDK and research guide

## Adapter Fact Sheet

Record the resolved binary path, SHA-256, raw version output, normalized SemVer, and probe environment. For each observation include mechanism and evidence.

| Area | Record |
| --- | --- |
| Binary/version | Path, digest, raw output, SemVer |
| Auth modes (5) | Each mode's observed behavior; keep refresh capability separate from authorization |
| Isolation (5) | Mechanism, enforcement evidence, `protected_host_paths`, side-effect probes |
| Capabilities (11) | Value and evidence for each declared capability |
| Resources | Layer 1/2/3 staging; confirm Git worktree untouched |
| Errors/limits | Mapping to CEPP outcomes, including timeout and usage limit |

Use `false` for unsupported or unverified behavior. A help flag alone is not enforcement evidence. Never include credential plaintext or secret environment values.

## SDK package map

- `cepp`: CEPP v2 types, manifest construction, validation, and serialization (`BuildManifest`, `WriteManifest`).
- `isolation`: composable isolation primitives and protected path handling.
- `auth`: prerequisite inspection and redacted output (`InspectPrerequisites`, `RedactingWriter`).
- `resources`: snapshot loading and session staging (`LoadSnapshot`, `StageToSession`).
- `plugin`: serving, CLI process management, binary version probing, handlers, fixture providers (`Serve`, `RunCLI`, `ProbeBinaryVersion`).
- `plugintest`: local harness, fake CLI, and basic checks; it does not admit plugins or replace Host acceptance.

Prefer high-level helpers; compose low-level primitives or implement CEPP v2 directly when CLI behavior requires it. Inspect installed module docs with `go doc github.com/GilbertXD/CSM/sdk/go/<package>` and locate the module or examples with `go list -m -f '{{.Dir}}' github.com/GilbertXD/CSM/sdk/go`. A local CSM checkout also contains `sdk/go/examples/refplugin`.
