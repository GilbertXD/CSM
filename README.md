# CSM

[简体中文](README.zh-CN.md) · [Operator guide](docs/operations.md) · [Architecture](docs/architecture.md) · [Documentation index](docs/README.md) · [MIT license](LICENSE)

CSM (Cursed Spirit Manipulation) is a local orchestration plugin for Codex, Antigravity and DeepSeek Harness. Ask your host to delegate work to one or more CLI tools. The host plans the tasks, sets limits, reviews results and handles decisions. CSM runs the graph and keeps the evidence on disk.

## Use CSM in a host

**DeepSeek Harness** · [Install CSM through Discover](docs/dsh.md) with the [CSM index](https://raw.githubusercontent.com/GilbertXD/CSM/dsh-index/index.json) or download the [standalone DSH bundle](https://github.com/GilbertXD/CSM/releases/tag/dsh-v0.4.0).

**Windows x64 and ARM64** · [Build or try the native preview](docs/distribution.md#windows) in PowerShell. The Windows ZIPs are separate from the published v0.4.0 archives. No WSL is needed.

Download [CSM v0.4.0](https://github.com/GilbertXD/CSM/releases/tag/v0.4.0) for your platform. The archive includes the CLI. You can install it without compiling Go.

| Platform | Apple silicon or ARM64 | Intel or AMD x86-64 |
| --- | --- | --- |
| macOS | [arm64](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-darwin-arm64.tar.gz) | [amd64](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-darwin-amd64.tar.gz) |
| Linux | [arm64](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-linux-arm64.tar.gz) | [amd64](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-linux-amd64.tar.gz) |

Check the archive against [SHA256SUMS](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/SHA256SUMS), extract it and run **one** command from the extracted directory. Use a terminal with the host's CLI available. If CSM is already installed, [check the upgrade instructions first](docs/distribution.md).

| Host | Install |
| --- | --- |
| Codex desktop or CLI | `./install.sh codex` |
| Antigravity | `./install.sh antigravity` |
| DeepSeek Harness | `./install.sh dsh web` (replace `web` with your profile) |

The package includes Core, three skills and the adapter SDK. Registration uses the chosen host's CLI and leaves your global `csm` alone. For Codex or Antigravity add `--monitor` for the optional read-only panel. See [installation, upgrades and removal](docs/distribution.md).

In a fresh chat, try these requests in order.

> Connect Pi to CSM. Tell me if its CLI or login is missing. Ask before a live test.
>
> Use CSM to have Pi review how this project handles stock reservations. Give me the findings without editing files.
>
> Use CSM to fix the race and run the project's tests. Show the diff before landing on main.

CSM waits for an explicit request or `/csm` where supported. Installation does not inventory executors. A desktop host can delegate to its CLI counterpart. Each real CLI needs its own environment and compatible executor plugin. **No real executor ships in the package.** The host uses `csm-expand` to connect a CLI and `csm-maintain` to diagnose or repair that adapter independently. A named instance saves preferences only when you ask. [First-use guide](docs/onboarding.md)

One engagement owns a Run, which can execute a series of static graphs. In a new chat, start from current project files unless you identify a Run to resume. CSM uses foreground CLI processes. A pause saves state and returns control to the host. If execution stops unexpectedly, [inspect recovery](docs/operations.md#recover-without-replaying-work) before retrying.

Ordinary tasks can return text or [export selected files](docs/storage.md). Engineering tasks use managed Git worktrees. An approved commit stays on its delivery branch until you request [local integration](docs/landing.md). You can [inspect and reclaim disk space](docs/storage.md) without removing results.

**Upgrading with paused work?** This CLI uses skill protocol `m01.6` and writes schema 18. Runs saved with schemas 12–17 are read-only. [Check compatibility](#documentation-and-compatibility) before replacing your CLI or plugins.

## Quick start

For an offline demonstration from source, use the steps below. For a host install, follow [Use CSM in a host](#use-csm-in-a-host).

From the checkout, use Go 1.27.2 and the dependencies in [go.mod](go.mod). The following example builds a temporary CLI, runs one ordinary task and reads the saved result. It needs no executor plugin or model account.

```sh
(
  set -e
  scratch="$(mktemp -d "${TMPDIR:-/tmp}/csm.XXXXXXXX")"
  export CSM_CONFIG="$scratch/config.json" CSM_PLUGINS_DIR="$scratch/plugins"
  export CSM_STATE_DIR="$scratch/runs" CSM_RESOURCES_DIR="$scratch/resources"
  printf '%s\n' '{}' > "$CSM_CONFIG"
  go build -o "$scratch/csm" ./cmd/csm
  "$scratch/csm" version
  "$scratch/csm" run --run-id quickstart --task "Simulate a health check" --executor fake --brief
  "$scratch/csm" status --run-id quickstart --result task
)
```

Look for `status` equal to `completed`, `node_states.completed` equal to 1 and `simulated_executors` containing `fake`. When a single task publishes its result, `next` gives the command to read it. Use the same CSM binary and state directory. The saved body appears under `text` or `structured` in the last response. Fake runs a local subprocess without calling a model. For a complete offline delivery, follow the [Git walkthrough](docs/operations.md#review-a-git-delivery).

| I want to… | Where to start |
| --- | --- |
| Get one answer | `csm run --executor fake --task "Summarize the supplied facts" --brief` |
| Run parallel tasks or pass results between graphs | [Plan 3 example](docs/operations.md#pass-results-between-graphs) |
| See what needs attention | `csm runs list` then `csm status --run-id "$id" --brief` |
| Check a proposed change | `csm runs diff --run-id "$id"` and `csm runs verification --run-id "$id"` |
| Recover after an interruption | [Recovery procedure](docs/operations.md#recover-without-replaying-work) |

For a compact response, add `--brief` to `run`, `resume`, `status` or `runs inspect`. Omit it to request `--dry-run`, `--result` or `--rates`. An exit code of 10 means CSM saved a pause and expects a host response. Read the current `interrupt` before sending a decision.

## Run with an installed executor

In a trusted Git checkout with a committed HEAD, set `name` to a listed executor, `task` to the requirement and `check` to a trusted command such as `go test ./...`. Use literal arguments. CSM invokes the command directly.

```sh
csm executors list --brief
csm run --dry-run --builder-executor "$name" --workspace "$PWD" --task "$task" \
  --verifier-mode command --verify-cmd "$check" --reviewer-mode external
```

Review the selected model, permissions, warnings and budgets before removing `--dry-run`. Real plugins can incur charges. Worktree mode starts from committed HEAD and leaves uncommitted source edits behind. Worktrees share Git data. Check the [write and network boundaries](docs/operations.md#check-the-execution-boundary) before using an executor. Only use `--allow-weak-isolation NAME` with explicit authorization for that executor and Run.

- Use `--builder-instance` in place of `--builder-executor` to select a saved preset. Configure defaults with `csm config init` and inspect their sources with `csm config show`.
- For a task graph, preview with `csm run --plan plan.json --verify-spec checks.json --workspace "$PWD" --dry-run`. See the [Plan v2 example](skills/csm/references/engineering.md#engineering-graphs) for task bindings, trusted checks and budgets.
- On exit 10, inspect `csm status --run-id "$id" --brief`. Respond with the current interrupt ID. See [review decisions](docs/operations.md#respond-to-a-pause).
- After a crash, inspect `csm runs recover --run-id "$id"`. For abandoned work, add `--to-pause` to verify publications and restore eligible managed worktrees without dispatch. Resume a `recovered` interrupt with `--resume-build`. Stop on failure even if Git was restored. See [recovery and external effects](docs/operations.md#recover-without-replaying-work).
- Keep the same state root across commands (`--state-dir`, `CSM_STATE_DIR` or the default `~/.csm/runs`). Use `csm runs list` to find runs, `csm runs verification --run-id "$id"` for reports and `csm status --run-id "$id" --rates rates.json` for cost estimates. Check usage coverage before quoting totals.
- Limit dispatches with `--max-live-turns`, `--executor-max-turns` and a shared `--budget-ledger`. A dispatch may include multiple provider requests. See [budget and cost accounting](docs/operations.md#read-the-budget).

## Documentation and compatibility

Start with the [documentation index](docs/README.md) for English and Chinese guides, the [refactor report](docs/orchestration-refactor-report.md) and historical evidence. Use `csm help --json` or `csm help --json run` for the command tree, flags, defaults and exit codes.

| Guide | What it covers |
| --- | --- |
| [CSM skill](skills/csm/SKILL.md) | Running, resuming, reviewing and cleaning up workflows |
| [Runtime](docs/runtime.md) and [architecture](docs/architecture.md) | Scheduling, isolation, resource snapshots, recovery and delivery evidence |
| [Connect an executor](skills/csm-expand/SKILL.md) and [diagnose an installation](skills/csm-maintain/SKILL.md) | Stage an adapter, check readiness and review verification evidence. Live verification requires authorization. |
| [CEPP v2](docs/cepp-v2.md) and [Go SDK](sdk/go/README.md) | Implementing a standalone executor plugin |

Run `csm version` in the host environment. Expect `skill_protocol_version` to be `m01.6`, `plugin_protocol_version` to be `cepp/v2` and `storage_schema_version` to be `18`. The Instance schema is `3`. To check a saved Run, read `storage_schema_version` in the full output of `csm status --run-id "$id"`.

| Storage schema | Graph | Access from this CLI |
| --- | --- | --- |
| 18 | `csm-static-v1` | Read and write. All new Runs use this format, including those submitted with Plan 1 or 2 |
| 17 | `csm-static-v1` | Read only |
| 14–16 | `csm-task-plan-v1` | Read only |
| 12–13 | `csm-m01.4-v1` | Read only |

**Existing Runs.** Keep the original CLI, plugins and state directory to resume or clean up older Runs. There is no in-place migration. The [`m01.5` guide at `c55fe27`](https://github.com/GilbertXD/CSM/blob/c55fe270904d3beb735f4d39916d419e2607676e/README.md) documents the former default CLI. Use the version that created your Run.

**New Runs.** For host planning, start with `--plan external --task "requirement"` and supply a complete graph using `resume --plan-file` at the `plan_required` pause. Use `--start-paused` to freeze a single selection. Use Fake Executor scenarios for offline simulation and `--verify-cmd` or `--verify-spec` for engineering delivery. The single Builder flags still select a configured executor.

## Install or update

The instructions below cover developer builds. For a prebuilt host package see [installation and updates](docs/distribution.md).

Use Go 1.27.2 or later. For an offline build, populate the local Go module cache with the dependencies in `go.mod` before building.

From the intended checkout, build the CLI into a directory on the host’s `PATH`.

```sh
mkdir -p "$HOME/.local/bin"
go build -buildvcs=true -o "$HOME/.local/bin/csm" ./cmd/csm
export PATH="$HOME/.local/bin:$PATH"
```

### Antigravity

Sync the Antigravity plugin manifest and all three skills from the same checkout. Use `csm` to operate workflows, `csm-expand` to build CEPP v2 plugins, and `csm-maintain` to diagnose compatibility and make authorized repairs. The example uses `~/.gemini/config/plugins/csm` as the plugin directory. Use your configured Antigravity plugin directory if it differs.

```sh
csm_plugin_dir="$HOME/.gemini/config/plugins/csm"
mkdir -p "$csm_plugin_dir/skills/csm/references" "$csm_plugin_dir/skills/csm/scripts" "$csm_plugin_dir/skills/csm-expand/references" \
  "$csm_plugin_dir/skills/csm-expand/scripts" \
  "$csm_plugin_dir/skills/csm-maintain/references"
install -m 0644 plugin.json "$csm_plugin_dir/plugin.json"
install -m 0644 skills/csm/SKILL.md "$csm_plugin_dir/skills/csm/SKILL.md"
install -m 0644 skills/csm/references/engineering.md "$csm_plugin_dir/skills/csm/references/engineering.md"
install -m 0644 skills/csm/scripts/estimate.py "$csm_plugin_dir/skills/csm/scripts/estimate.py"
install -m 0644 skills/csm-expand/SKILL.md "$csm_plugin_dir/skills/csm-expand/SKILL.md"
install -m 0644 skills/csm-expand/scripts/onboard.py "$csm_plugin_dir/skills/csm-expand/scripts/onboard.py"
install -m 0644 skills/csm-expand/references/sdk-and-research-guide.md \
  "$csm_plugin_dir/skills/csm-expand/references/sdk-and-research-guide.md"
install -m 0644 skills/csm-maintain/SKILL.md "$csm_plugin_dir/skills/csm-maintain/SKILL.md"
install -m 0644 skills/csm-maintain/references/diagnosis-playbook.md \
  "$csm_plugin_dir/skills/csm-maintain/references/diagnosis-playbook.md"
rm -f "$csm_plugin_dir/skills/csm-expand/references/executor-contract.md" \
  "$csm_plugin_dir/skills/csm-maintain/references/compatibility-checklist.md"
```

Use the same `PATH` in the shell or environment that launches Antigravity, then start a fresh `agy` session to load the skills. Run these checks in that environment after installation and after each update.

```sh
command -v csm
csm version
csm help --json
csm executors inspect fake
```

Confirm that `command -v` resolves the installed binary. Match `skill_protocol_version: "m01.6"` to the installed `csm` skill, and verify that help exposes `plugins`, `executors`, `instances`, `resources`, `config`, `runs` and `storage`. Check the executor's capabilities before requesting sandbox or session features. For a local Git build, compare `commit` with `git rev-parse HEAD` in the checkout used for installation. Sync the CLI, skills, and references from the intended revision if they differ.

### Codex desktop and CLI

The developer installer uses Python 3 and Go to build a host package from this checkout. Choose a new directory under an existing parent. The host uses the bundled Core.
Keep the directory available while the marketplace is registered.

```sh
./packaging/codex/install.sh "$HOME/csm-marketplace"
codex plugin list --marketplace csm-local --json
```

Start a new desktop chat and ask CSM to list executors. The host handles any
external planning or review. Use separate `CSM_CONFIG`, `CSM_PLUGINS_DIR`,
`CSM_STATE_DIR`, `CSM_RESOURCES_DIR` and `--instances-dir` paths for isolated tests. The default registration enables the three skills. You can include the [Monitor](#optional-csm-monitor) during installation. Configure executor instances and credentials separately.

To uninstall or before staging an updated copy, run `codex plugin remove csm@csm-local`
and `codex plugin marketplace remove csm-local`. These commands leave CSM run
history and the original marketplace directory in place.

## Optional CSM Monitor

The read-only MCP App filters the 30 most recently updated runs for readable, compatible entries. For task plans, select a DAG node or timeline bar to inspect waits, attempts, resource bindings, permissions, usage and delivery evidence. Set `CSM_MONITOR_RATES` on the server to a trusted rate card path to include Core cost estimates. Historical workflows retain trace replay. The graph selector separates repeated node IDs across graphs. On narrow panels, use the node picker and the direct upstream and downstream links. Each graph keeps its own node count and delivery evidence. It polls every five seconds
while visible and stops polling during replay. A running workflow can have only
a previous committed trace. The panel never infers uncommitted steps.

Use Node 20+ and npm with a matching CLI on PATH. From a fresh checkout run the commands below. The test command builds the panel first. Replace `RUN_ID` with a saved run ID for an optional snapshot.

```sh
npm --prefix monitor ci
npm --prefix monitor test
node monitor/dist/server.mjs --snapshot RUN_ID > monitor-snapshot.html
```

The optional snapshot contains the selected run's display data only. Treat identifiers, permission scopes, resource names and delivery metadata as private. Open it locally
for offline replay. The MCP App uses the same CSM environment as its server.
Set CSM_STATE_DIR for the host process when working with another state root.

- **Codex**. Follow the uninstall steps above for an older csm-local package,
  then run `./packaging/codex/install.sh "$HOME/csm-monitor-market" --monitor`
  with a fresh directory. Keep the marketplace and Node installation available.
  In a new chat request `open_csm_monitor`. Display depends on host support for
  local MCP Apps. The tool also returns a text summary.
- **Antigravity**. Add the following to the plugin directory created by the
  Antigravity install steps, then reload the plugin. The host expands PLUGIN_ROOT
  and can open CSM Monitor via its side panel menu.

```sh
mkdir -p "$csm_plugin_dir/monitor/dist"
cp monitor/dist/server.mjs monitor/dist/monitor.html "$csm_plugin_dir/monitor/dist/"
cp monitor/mcp_config.json "$csm_plugin_dir/mcp_config.json"
```

Uninstalling the optional Antigravity surface only requires removing these
three copied files. Preserve any existing server entries when integrating with
a custom mcp_config.json.

## Output and exit codes

Structured commands write a single JSON response to stdout. Read the JSON even when the command exits nonzero. A successful status query can describe a failed Run.

| Exit | Meaning |
| --- | --- |
| 0 | Workflow completed or the command succeeded |
| 1 | Invalid input, failed readiness check, or workflow or command error |
| 2 | Run aborted or exhausted a workflow, retry, or step budget |
| 10 | Waiting for an external response or Builder usage-limit resume |
| 124 | Run deadline reached |
| 130 | Canceled |

## Test

[GitHub Actions](.github/workflows/ci.yml) checks pushes and pull requests on Linux. It checks Go formatting and modules, builds the CLI, runs vet and race tests in both Go modules, and tests packaging and Monitor. Native Windows x64 and ARM64 jobs test the SDK, selected Core suites, Git delivery, file export and PowerShell installation. CI uses controlled local fixtures. No account credentials are required.

The default suites use simulated agents, controlled subprocesses and local Git repositories. The SDK is a separate Go module. For race detection add `-race` to the Go test commands. Run Monitor tests as described [above](#optional-csm-monitor).

```sh
go test -count=1 ./...
go vet ./...
(cd sdk/go && GOWORK=off go test -count=1 ./... && GOWORK=off go vet ./...)
python3 -B -m unittest discover -s packaging -p 'test_*.py'
```
