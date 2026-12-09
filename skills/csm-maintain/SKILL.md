---
name: csm-maintain
description: Diagnose compatibility of an existing CSM executor with an installed CLI version and repair its adapter when explicitly authorized.
---

# Maintain a CSM executor

Start with read-only diagnosis. Work from the user's selected CSM checkout, executor, and installed binary. Use the [compatibility checklist](references/compatibility-checklist.md) for probes and the report format.

## Diagnose

Read the static `version_support` with `csm executors inspect <executor>` or `csm instances inspect <name>`. Run the corresponding `check` with `--preflight=false` to get the structured `cli_version` report. Compare the resolved path and SHA-256 with any prior evidence or saved `builder_cli_version`. Inspect the target's version output, help, and protocol evidence to identify which adapter assumptions changed. Use a disposable workspace and isolated config and session directories for probes. Keep code, Git state, existing instances, saved runs, and personal configuration untouched during diagnosis.

Return the compatibility report and the scope of any proposed repair. Treat live model calls or probes that consume quota as separate actions that require authorization.

## Repair after explicit authorization

Create a dedicated `maintain/<executor>-v<version>` branch for the target SemVer. Fix the adapter and its fixtures within the agreed scope. If a shared contract blocks a safe repair, report the failing interface and evidence. Preserve both `contracttest` suites and the shared contracts. Preserve the isolation and security policy. Record a removed or unverified security capability as `false` and keep requests that require it failing closed.

Run offline tests and build an experimental CSM binary at a separate path. Use a disposable instance, run state directory, and workspace for authorized real smoke tests. Add the exact version to `VerifiedVersions` only after an isolated real smoke test succeeds against that resolved binary and SHA-256. Recheck readiness and the offline suite after updating the list.

Leave target CLI installation and upgrades to the user. Keep repair commits on the maintenance branch, leave merging to the user, and preserve the stable installed `csm`. Report the branch, evidence, and any remaining gaps.
