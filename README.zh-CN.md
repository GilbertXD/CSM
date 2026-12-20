# CSM

[English](README.md) · [任务编排](docs/orchestration.md) · [运行时与恢复](docs/runtime.md) · [文档导航](docs/README.md) · [MIT 许可证](LICENSE)

CSM（Cursed Spirit Manipulation）是运行在 Codex、Antigravity 和 DeepSeek Harness 里的本地编排插件。你告诉宿主要完成什么、让谁做、能花多少。宿主理解项目、安排任务、处理评审，CSM 负责按依赖执行、限制调用、保存结果和验证记录。

## 在宿主里使用

**DeepSeek Harness** 可[添加 CSM 索引并在“发现”页安装](docs/dsh.md)，也可下载 [DSH 离线包](https://github.com/GilbertXD/CSM/releases/tag/dsh-v0.4.0)。

**Windows x64 和 ARM64** 可直接在 PowerShell 里运行[原生预览版](docs/distribution.md#windows)，无需 WSL。现有 v0.4.0 Release 只包含下表的 macOS 和 Linux 包。

按系统和处理器选择 [CSM v0.4.0](https://github.com/GilbertXD/CSM/releases/tag/v0.4.0) 安装包。包内已包含 CLI，无需安装 Go 或自行编译。

| 系统 | Apple 芯片或 ARM64 | Intel 或 AMD 64 位 |
| --- | --- | --- |
| macOS | [arm64](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-darwin-arm64.tar.gz) | [amd64](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-darwin-amd64.tar.gz) |
| Linux | [arm64](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-linux-arm64.tar.gz) | [amd64](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-linux-amd64.tar.gz) |

对照 [SHA256SUMS](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/SHA256SUMS) 校验后解压，确认终端能调用宿主的 CLI，再到解压目录里按宿主选一条命令。如果已经安装 CSM，请先看[升级说明](docs/distribution.md)。

| 宿主 | 安装命令 |
| --- | --- |
| Codex 桌面端或 CLI | `./install.sh codex` |
| Antigravity | `./install.sh antigravity` |
| DeepSeek Harness | `./install.sh dsh web`，将 `web` 换成使用中的配置名 |

安装器通过指定宿主的 CLI 注册插件。包内有独立的 Core、三项技能和适配器 SDK，保留已有全局 `csm`。Codex 和 Antigravity 可追加 `--monitor` 启用只读面板。详见[安装、升级和卸载](docs/distribution.md)。

在新会话里，可以这样逐步使用。

> 给 CSM 接入 Pi。如果缺少 CLI 或登录，告诉我缺什么。真实调用前先问我。
>
> 用 CSM 让 Pi 分析这个仓库的库存预占逻辑，只给结论，不修改文件。
>
> 用 CSM 修复扣库存时的并发问题，运行项目测试。先看差异，等我确认后再合入 main。

明确要求使用 CSM 或在支持的宿主中输入 `/csm` 才启用。安装时不会扫描执行器。桌面端可以当宿主，执行器只接 CLI，例如 Codex 桌面端可以委派给 Codex CLI。**CSM 不预装真实执行器适配器。** 每个 CLI 都需要自己的运行环境。宿主按需使用 `csm-expand` 接入，使用 `csm-maintain` 单独诊断和更新适配器。明确要求保存配置时才新建实例。[查看首次接入示例](docs/onboarding.md)

一次开发对应一个 Run，可以分多张静态图完成。换宿主或会话后，默认从当前项目重新开始。需要继续特定任务时再指定 Run。宿主前台调用 CSM，遇到暂停会保存状态并交回控制。意外退出、休眠或重启后先[检查恢复状态](docs/runtime.md#异常恢复)。

普通任务直接读结果，也可以[导出指定文件](docs/storage.md)。工程任务在独立 Git 工作树里开发，验收通过后保留交付分支。明确要求后才能[快进合入原项目](docs/landing.md)。需要释放空间时，先[预览占用和可清理项](docs/storage.md)。

**升级前请检查暂停中的任务。** 本版本使用 Skill 协议 `m01.6`，新 Run 写入 Schema 18。Schema 12–17 只能查询。替换 CLI 或插件前，请先[核对版本与兼容性](#版本与兼容性)。

## 快速开始

以下是从源码运行离线演示的步骤。直接安装插件请看[在宿主里使用](#在宿主里使用)。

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

[预编译包使用说明](docs/distribution.md)覆盖三种宿主。以下是从源码构建 CLI 和安装开发副本的流程。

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
| Antigravity | 按[共用安装命令](README.md#antigravity)同步 `plugin.json`、三份 Skill、脚本和参考资料，包括[工程示例](skills/csm/references/engineering.md)。默认示例使用 `~/.gemini/config/plugins/csm`，实际路径以你的配置为准。新建会话后验证 |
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

[接入宿主面板](README.md#optional-csm-monitor)时，Codex 安装器支持 `--monitor`，从源码手工安装 Antigravity 插件时需要复制构建产物并配置 MCP。服务与终端要使用相同的状态根。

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

[GitHub Actions](.github/workflows/ci.yml) 对推送与拉取请求运行 Linux 验证，检查 Go 格式、依赖、两套模块的 vet 与竞态测试、Python 打包和 Monitor。Windows x64 和 ARM64 作业在对应架构上运行 SDK、部分 Core 测试、Git 交付、文件导出和 PowerShell 安装测试。默认套件使用本地 Git、受控子进程和模拟数据，无需真实账户。下列命令在仓库根目录运行，面板按上节执行。

```sh
go vet ./...
go test -race -count=1 -timeout=20m ./...
(cd sdk/go && GOWORK=off go vet ./... && GOWORK=off go test -race -count=1 ./...)
python3 -B -m unittest discover -s packaging -p 'test_*.py'
```
