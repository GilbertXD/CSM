# CSM

[English](README.md) · [任务编排](docs/orchestration.md) · [运行时与恢复](docs/runtime.md) · [文档导航](docs/README.md)

CSM（Cursed Spirit Manipulation）是用 Go 编写的本地多执行器编排工具。你可以把需求拆成有依赖关系的任务，限制并发和调用次数，查看每次执行的证据，再从另一个终端继续。Codex、Antigravity 等宿主可以提交计划、处理暂停和评审结果。

一个 Run 同一时间只执行一张静态图。普通任务可直接返回文本或结构化结果。工程交付还需要 Git 提交、可信检查和外部评审，最终交付的提交必须与通过验证的提交一致。

**升级前请检查暂停中的任务。** `main` 使用 Skill 协议 `m01.6`，新 Run 写入 Schema 18。Schema 12–17 只能查询。替换 CLI 或插件前，请先[核对版本与兼容性](#版本与兼容性)。

## 快速开始

在仓库根目录使用 Go 1.27.2，首次构建需要获取 [go.mod](go.mod) 中的依赖。这个示例在临时目录里运行内置 Fake 子进程，无需插件、Git 仓库或模型账户。

```sh
(
  set -e
  scratch="$(mktemp -d "${TMPDIR:-/tmp}/csm.XXXXXXXX")"
  export CSM_CONFIG="$scratch/config.json" CSM_PLUGINS_DIR="$scratch/plugins"
  export CSM_STATE_DIR="$scratch/runs" CSM_RESOURCES_DIR="$scratch/resources"
  printf '%s\n' '{}' > "$CSM_CONFIG"
  go build -o "$scratch/csm" ./cmd/csm
  "$scratch/csm" version
  "$scratch/csm" run --run-id quickstart --task "模拟一次健康检查" --executor fake --brief
  "$scratch/csm" status --run-id quickstart --result task
)
```

先看 `status` 是否为 `completed`、`node_states.completed` 是否为 1，以及 `simulated_executors` 是否包含 `fake`。单任务发布结果后，`next` 会给出读回命令，请使用同一版本的 CSM 和相同的状态目录。最后一条命令从磁盘读回结果，正文在 `text` 或 `structured`。Fake 的响应是模拟数据，没有调用真实模型。下一步可做一次[离线 Git 交付演练](docs/orchestration.md#从空库进行本地演练)。

| 想做什么 | 入口 |
| --- | --- |
| 并行执行并交接结果 | [Plan 3 与连续多图](docs/orchestration.md#普通任务和连续多图) |
| 找到正在等待的任务 | `csm runs list`，再用 `csm status --run-id "$id" --brief` |
| 查看差异和验证报告 | `csm runs diff --run-id "$id"` 和 `csm runs verification --run-id "$id"` |
| 重新规划或退回修改 | [返工与恢复](docs/orchestration.md#返工与恢复) |
| 上次运行意外退出 | 先用 `csm runs recover --run-id "$id"` [只读核查现场](docs/runtime.md#异常恢复) |
| 核对用量和预算 | [派发、请求和费用](docs/runtime.md#只读-monitor-和计量) |

`run`、`resume`、`status` 和 `runs inspect` 支持 `--brief`。查看完整计划、尝试和版本时去掉该参数。`--dry-run`、`--result` 和 `--rates` 也使用完整输出。退出码 10 表示已保存暂停，需要宿主响应。先读取当前的 `interrupt.kind` 和 `interrupt.interrupt_id`，避免把旧决定发到新一轮。

## 使用真实执行器

从可信且已有提交的 Git 仓库开始。把 `name` 设成已安装的执行器名称，`task` 设成需求，`check` 设成经过审核的检查命令，例如 `go test ./...`。下列命令只做预检。

```sh
csm executors list --brief
csm run --dry-run --builder-executor "$name" --workspace "$PWD" --task "$task" \
  --verifier-mode command --verify-cmd "$check" --reviewer-mode external
```

1. 核对生效模型、权限、兼容性、资源和警告。使用已保存的实例时可改用 `--builder-instance`。用 `csm config show` 查看配置来源。
2. 决定调用预算后再去掉 `--dry-run`。通过 `--max-live-turns` 限制总派发次数，通过 `--executor-max-turns` 为各执行器设置上限。复用同一个 `--budget-ledger` 的多个 Run 累计计数。一次派发可能包含多次模型请求。
3. 工作树从已提交的 HEAD 开始，原目录里未提交的改动不会自动带入。工作树共享 Git 数据。请先读[执行环境和协作契约](docs/runtime.md#执行环境和协作契约)。仅在明确接受指定执行器本次运行的弱隔离风险时使用 `--allow-weak-isolation NAME`。
4. 多节点场景可用 `csm run --plan plan.json --verify-spec checks.json --workspace "$PWD" --dry-run`。工程图的验收命令由宿主控制。评审前核对差异、报告及提交号。
5. 多次调用沿用同一状态根，优先级为 `--state-dir`、`CSM_STATE_DIR`、`~/.csm/runs`。异常退出后先读恢复评估。确认原进程和遗留进程已停止，再用 `--to-pause` 核对证据。无法确定外部副作用时停止重放。

## 版本与兼容性

在宿主环境执行 `csm version`，核对 `skill_protocol_version` 为 `m01.6`、`plugin_protocol_version` 为 `cepp/v2`、`storage_schema_version` 为 `18`。实例使用 Schema 3。要确认已有 Run 的存储版本，请查看 `csm status --run-id "$id"` 完整输出中的 `storage_schema_version`。

| 存储版本 | 图版本 | 当前 CLI 可执行的操作 |
| --- | --- | --- |
| 18 | `csm-static-v1` | 可读写。所有新 Run 都采用此格式，包括用 Plan 1 或 2 提交的工程图 |
| 17 | `csm-static-v1` | 只读 |
| 14–16 | `csm-task-plan-v1` | 只读 |
| 12–13 | `csm-m01.4-v1` | 只读 |

**继续旧任务。** 恢复或清理旧 Run 时，沿用创建它的 CLI、插件和原状态目录。新版不做原地迁移，请勿修改版本号或摘要。原默认版本的操作说明可查阅 [`m01.5` 中文指南（`c55fe27`）](https://github.com/GilbertXD/CSM/blob/c55fe270904d3beb735f4d39916d419e2607676e/README.zh-CN.md)。

**新建任务。** Plan 1 和 2 保留工程验收语义，Plan 3 支持普通节点和工程图。需要宿主规划时，用 `--plan external --task "需求"` 启动，收到 `plan_required` 后用 `resume --plan-file` 提交完整图。冻结单任务配置可用 `--start-paused`。详见[架构说明](docs/architecture.md)和[执行器协议](docs/cepp-v2.md)。

## 安装和升级

在要安装的提交上构建，确保启动宿主的环境也能找到该二进制。

```sh
mkdir -p "$HOME/.local/bin"
go build -buildvcs=true -o "$HOME/.local/bin/csm" ./cmd/csm
export PATH="$HOME/.local/bin:$PATH"
command -v csm
csm version
csm help --json
csm executors inspect fake
```

| 宿主 | 安装方式 |
| --- | --- |
| Antigravity | 按[共用安装命令](README.md#antigravity)同步 `plugin.json`、三份 Skill、脚本和参考资料。默认示例使用 `~/.gemini/config/plugins/csm`，实际路径以你的配置为准。新建会话后验证 |
| Codex 桌面端和 CLI | 在仓库根目录执行 `./packaging/codex/install.sh "$HOME/csm-marketplace"`，选择尚不存在的目录。再用 `codex plugin list --marketplace csm-local --json` 确认。保留安装目录，[升级与卸载](README.md#codex-desktop-and-cli)前先核对已注册的市场 |

`csm` 用于运行任务，`csm-expand` 用于接入外部执行器，`csm-maintain` 用于诊断。宿主插件与执行器插件有不同用途，执行器凭据需要另行配置。应从同一版本安装 CLI 和 Skill，再用 `csm version` 对照提交和协议。

## 可选的只读 Monitor

使用 Node.js 20 或更高版本、npm 和匹配的 CLI。在仓库根目录执行下列命令。`npm test` 会先构建面板。最后一行是可选的离线快照，需把 `RUN_ID` 换成真实运行标识。

```sh
npm --prefix monitor ci
npm --prefix monitor test
node monitor/dist/server.mjs --snapshot RUN_ID > monitor-snapshot.html
```

Monitor 从最近更新的 30 个 Run 中筛选可读、兼容的记录。切换图后可查看节点依赖、等待原因、尝试、资源、权限和交付依据。窄面板可通过节点选择器和上下游链接导航。面板可见时每 5 秒刷新，回放时暂停刷新。设置 `CSM_MONITOR_RATES` 可加载可信费率表。快照含任务标识和权限等元数据，请在本地保管。

[接入宿主面板](README.md#optional-csm-monitor)时，Codex 安装器支持 `--monitor`，Antigravity 需要复制构建产物并配置 MCP。服务与终端要使用相同的状态根。

## 输出和退出码

结构化命令向标准输出写一份 JSON。查询成功时仍可能读到失败的 Run，请同时看命令退出码与 `status`。

| 退出码 | 含义 |
| --- | --- |
| 0 | 命令成功或运行完成 |
| 1 | 参数、预检、执行或读取失败 |
| 2 | 主动终止，或步骤、返工、派发等预算耗尽 |
| 10 | 等待外部决定或服务额度恢复 |
| 124 | 超时 |
| 130 | 已取消 |

## 测试与 CI

[GitHub Actions](.github/workflows/ci.yml) 对推送与拉取请求运行 Linux 验证，检查 Go 格式、依赖、两套模块的 vet 与竞态测试、Python 打包和 Monitor。默认套件使用本地 Git、受控子进程和模拟数据，无需真实账户。下列命令在仓库根目录运行，面板按上节执行。

```sh
go vet ./...
go test -race -count=1 -timeout=20m ./...
(cd sdk/go && GOWORK=off go vet ./... && GOWORK=off go test -race -count=1 ./...)
python3 -B -m unittest discover -s packaging -p 'test_*.py'
```
