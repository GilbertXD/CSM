# Executor 接入与运行系统现状

2026-12-19 · `codex/static-graphs` · `1a294e3` · 新 Run 使用 `csm-static-v1` / Schema 18

> **阅读范围**　这是 `1a294e3` 的离线快照。带行号的源码链接已固定到当时的提交。后续修复统一了简写和计划的资源准入，G5 的标记不能单独证明完整 Skill 能力。进程组清理会核实退出时的竞争，派发结算失败会显式报错。当前操作见[运行手册](runtime.md#如何判断一个插件能否承担任务)和[架构说明](architecture.md#executor-environment-verification)。

[离线案例](#从一次-ping-看三个进程) · [模块图](#模块关系) · [接口与安装](#从-go-接口到外部插件) · [CEPP 与 SDK](#cepp-v2-与-go-sdk) · [调用时序](#一条完整调用链) · [Session](#session-与目录) · [回执与恢复](#回执和恢复) · [用量](#派发额度与用量) · [权限与资源](#权限认证与资源) · [验收与审计](#环境验收与能力审计) · [跨模块关系](#跨模块关系) · [测试](#实测范围和测试入口) · [讨论](#历史记录与待讨论问题)

## 从一次 ping 看三个进程

把普通任务 `ping` 交给仓库自带的 [refplugin](../sdk/go/examples/refplugin)。CSM 最终能用 `status --result task` 取回 `Turn 1: ping`。只看执行阶段，这行字经过了三个进程。

1. **目标 CLI** 在自己的 HOME 里写 `turn.json`，把回合号和提示写到 stdout。它知道当前回合，不掌握整张任务图。
2. **插件** 启动目标，读取并脱敏输出，把 stdout 行作为进度、stderr 行作为日志，最后提交文本、Session 引用、目标退出码和日志相对路径。这个案例中，入口和目标恰好是同一个可执行文件，无参数走 `plugin.Serve`，带 `--target` 走 `runTarget`。两者仍有各自的进程和标准流。
3. **CSM Host** 知道图、节点、执行策略和预留的步骤。它观察插件进程，核对协议结果，记录本次调用是否成功。编排层再保存正文、分配结果版本、发布节点。下游按版本读取，不需要解析目标 CLI 日志。

入口依次可看 [main.go 的参数分流](../sdk/go/examples/refplugin/main.go)、[reference.Execute](../sdk/go/examples/refplugin/execute.go)、[startTurn 与 respond](../sdk/go/examples/refplugin/target.go) 和 [Run.buildTask](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/orchestration/plan_execution.go#L326)。

这里的 **Run** 包含一张或多张按顺序出现的任务图。节点是图中的一项工作。**Attempt** 记录节点的一次尝试，**Step** 是这次尝试分配给执行器的调用及其目录。下游读的是已发布的结果版本。同一节点可能多次尝试，尝试号和版本号可以不同。

### 两次离线实测

在 macOS arm64、Go 1.27.2 下从当前工作区构建临时 CLI 和仅支持 `none` 认证的参考插件。使用空配置、独立 HOME、插件库、实例库、资源库、状态目录和工作目录，关闭 Go 依赖下载。下表只描述这两个普通节点，未调用模型。

| 观察点 | `ping` | `reference: wait`，空闲上限 1 秒 |
| --- | --- | --- |
| 目标进程 | 写出 `Turn 1: ping`，`turn.json` 的 `completed=true` | 先写 `waiting` 再等待，`completed=false` |
| 步骤 | `step-001-refplugin`，`env-001`，`usage.json` 中 `ok=true` | 独立 Run 的第一个步骤，`ok=false`，仍有 `intent.json`、`process.json` 和日志 |
| 编排 | 一次 Attempt，`published`，图 1 的 `task` 结果 v1 可回读 | 一次 Attempt，`idle_timeout` 归为 `env_transient`，`runtime_receipt=failure`，`external_effects=unknown`，无结果版本 |
| CLI | `completed`，退出 0 | `failed`，退出 1。私有普通工作区没有受管 Git 基线，记录 `resolution=unavailable` |
| 可续接状态 | 图保存了 `task` 的 Session 引用 | 目标有原生状态，图中的会话表为空 |

两步结束后都能重新取得各自的 `exec.lock`。两次用量均为 `known=false`，CLI 各记一个未知步骤。计数缺失不能解释成消耗了零个 token。

等待样例显式关闭环境重试。即使增加额度，普通工作区也缺少自动重放所需的受管基线，详见[回执和恢复](#回执和恢复)。Host 和 SDK 都有空闲计时器，单凭这次的最终错误码无法判定哪个先到期。

<details>
<summary>复现实测的最小命令（仓库根目录，需已缓存 Go 依赖）</summary>

```sh
(
  set -eu
  umask 077
  d="$(mktemp -d)"
  cache="$(GOPROXY=off go env GOMODCACHE)"
  env -i PATH="$PATH" HOME="$d/home" TMPDIR="$d/tmp" D="$d" \
    GOWORK=off GOENV=off GOPROXY=off GOTOOLCHAIN=local GOMODCACHE="$cache" \
    GOCACHE="$d/build" CSM_CONFIG="$d/config.json" CSM_PLUGINS_DIR="$d/plugins" \
    CSM_STATE_DIR="$d/runs" \
    CSM_RESOURCES_DIR="$d/resources" sh -eu <<'OFFLINE'
  mkdir "$HOME" "$TMPDIR" "$D/work" "$D/plugins" "$D/resources" "$D/runs"
  printf '{}\n' > "$CSM_CONFIG"
  go build -mod=readonly -buildvcs=false -o "$D/csm" ./cmd/csm
  (cd sdk/go && go build -mod=readonly -buildvcs=false -ldflags='-X main.authProfile=none' \
    -o "$D/refplugin" ./examples/refplugin)
  cd "$D/work"
  "$D/refplugin" --stage-package "$D/package"
  "$D/csm" plugins install --from "$D/package"
  "$D/csm" plugins verify refplugin
  "$D/csm" executors check refplugin
  "$D/csm" run --executor refplugin --run-id sample --task ping
  "$D/csm" status --run-id sample --result task
  rc=0
  "$D/csm" run --executor refplugin --run-id idle --task 'reference: wait' \
    --builder-idle-timeout 1s --max-env-retries 0 --timeout 12s || rc=$?
  test "$rc" -eq 1
  "$D/csm" executors verify refplugin --mode offline --workspace "$D/work"
OFFLINE
  printf '临时样例目录 %s\n' "$d"
)
```

`plugins verify` 握手通过。第一次 `executors check` 返回 `ok=true`，当时 `verification_status.status=missing`。最后的离线验收 G1–G8 均通过，其中 G7 的 `live_auth_probe` 仍为 `unverified`，汇总 `live_auth_verified=false`。这里的模拟插件能在没有环境记录时运行，真实插件的默认准入条件不同。

</details>

下文除标注“实测”和“历史”的内容，均为本版本源码阅读。未执行真实验收、跨平台回归或历史故障专项复现。文中的测试名用于定位已有行为。

## 模块关系

```mermaid
flowchart TB
    CLI["④ CLI · 选择、装配、固定绑定"] --> Reg["builtins / registry"]
    CLI --> Policy["③ permission / instance / resources"]
    CLI --> Checks["acceptance / audit"]
    Checks --> Reg
    CLI --> Graph["① orchestration · 静态图与 Attempt"]
    Graph --> Role["roleadapter · 普通 Step 或 Builder"]
    Role --> RT["② execruntime · 一次调用和回执"]
    RT --> Contract["executor.Executor"]
    Reg -->|Build| Contract
    Contract --> Fake["fake / RunProcess"]
    Contract --> Host["pluginhost · CEPP 客户端"]
    Host <-->|"stdio · JSON-RPC 2.0"| Plugin["外部插件 · 可选 Go SDK"]
    Plugin <-->|"目标原生协议"| Target["目标 CLI"]
    RT -->|用量回调| Store["storage · 步骤、Run、结果"]
    Graph -->|分配与发布| Store
    Host --> Budget["dispatchbudget · 派发预留"]
```

图中的箭头表示调用或装配关系。`registry` 管理怎样获得一个执行器，`executor` 描述它能做的一步，`execruntime` 把这一步放到有目录、意图和回执的 Run 中。`pluginhost` 把外部进程适配成同一个 Go 接口。调度、工程验收和最终交付留在图这一侧。

| 类型 | 从哪里来 | 实际职责 |
| --- | --- | --- |
| 内置 `fake` | [builtins.NewRegistry](../internal/executor/builtins/builtins.go) 只注册 [fake.Registration](../internal/executor/fake/registry.go) | 通过 [RunProcess](../internal/executor/proc.go) 启动本机 CSM 的 [worker](../internal/executor/fake/fake.go)，按场景模拟成功、用量暂停、协议错误、空闲等。支持 Session 和结构化结果，不走 CEPP |
| 外部 Executor | 由所选插件库动态决定，[Store.Registration](../internal/executor/pluginhost/adapter.go) 把每个有效包变成注册项 | 适配目标程序的版本、配置、凭据、工具和输出。`refplugin` 是仓库提供的可安装模拟样例。[归档记录](archive/reports/runtime-observations.md)中的 Codex、Hermes、Pi 是当时接入的外部实例。本轮没有扫描个人插件库 |
| 测试替身 | [teststub](../internal/executor/teststub/registry.go) 以 `Simulated=false` 覆盖非模拟分支。[Go 和 Python 夹具](../internal/executor/pluginhost/testdata) 模拟协议对端 | 测试可注入注册表和受控子进程。[contracttest](../internal/executor/contracttest) 分别检查注册钩子、执行契约和环境验收。`policy-c9ad429.jsonl` 是[旧回复兼容性样本](../internal/executor/pluginhost/policy_test.go) |

## 从 Go 接口到外部插件

### 两层接口分别回答什么

[executor.Executor](../internal/executor/types.go) 规定一次调用需要什么。它与角色无关。普通文本节点和工程 Builder 都可以调用它。

```go
type Executor interface {
    Name() string
    Capabilities() Capabilities
    Preflight(context.Context, PreflightRequest) error
    Execute(context.Context, ExecuteRequest) (ExecuteResult, error)
}
```

- `Name` 和 `Capabilities` 描述身份与能力，例如能否续接、交付结构化数据、接受 Skills 或限制上游请求数。[ValidatePolicy](../internal/executor/policy.go) 让调用者在启动前发现声明与要求的冲突。
- `Preflight` 只收到工作区和策略。插件的配置、实例名和认证选择已在构建时绑定。`Execute` 还收到 Step ID、Prompt、三个目录、Session、受管资源、系统指令、可选输出约束与事件回调。
- 成功需要 `OK=true`、`completed`、`failure_kind=none` 和空 Go 错误。失败结果应与 `*ExecutionError` 一致。`AgentOutput` 是执行器交来的内容，`ObservedExecution` 带有执行事实，部分字段来自外部报告。两者的证据来源见[回执和恢复](#回执和恢复)。

[registry.Registration](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/registry/registry.go#L535) 描述一个类型如何被选用。静态部分包含来源、插件身份、认证和环境契约、配置描述、安全默认值、版本支持。`Register` 校验名称、重复项、契约与必需钩子，保存和查询时复制可变元数据。动态部分包括 `DefaultConfig / ValidateConfig / InspectLocal / ProbeVersion / Check / Build`，还可提供 `PrepareRun`、验收、策略描述和内置 worker 等钩子。`PrepareRun` 为新选择解析运行参数，`Build` 从固定参数创建执行器对象，恢复已有绑定时可重新构建。

例如，两个任务都选择同一种插件，只有一个任务通过实例附加了 Skills。两者可以共用同一份注册声明，各自构建的对象带着不同选择，任务层分别检查资源和证据。这里的 Instance 是保存的配置和资源预设，一个实例可以对应多次执行、多个原生 Session。

### 发现、安装和版本

[cli.RunWithRegistry](../internal/cli/cli.go) 先允许注册项处理内部 worker 命令，再按命令需要[发现插件](../internal/cli/plugins.go)。目录优先级为 `--plugins-dir`、`CSM_PLUGINS_DIR`、`~/.csm/plugins`。[Store.Discover](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/store.go#L85) 在共享锁下跳过点开头的项，逐个静态检查。无效项单列诊断，其他包仍可注册。内置名受保留。

| 操作 | 做到哪一步 |
| --- | --- |
| `plugins list / inspect`、`executors list` | 对外部插件核对清单、路径、入口文件和摘要。`executors list --brief` 可读历史摘要，不启动插件验证当前可用性 |
| `plugins install --from` | 检查源包，独占 `.plugins.lock`，在 `.staging-*` 只复制清单和入口，握手后重新检查，目录同步、重命名发布。安装会执行入口代码 |
| `plugins verify` | 静态检查后运行 `plugin/handshake`，要求元数据与清单相符。默认配置按 JSON 对象比较，保留数字字面值 |
| `plugins install --upgrade`、`plugins remove` | 查询选定状态目录中的活动 Run 锁。升级会在发布前复查，使用 `.backup-*` 和锁内恢复。普通升级或移除使原验收和审计失效 |
| `plugins install --verified` | `Promote` 从另一私有库转入已有合格 live 记录的非模拟候选，复核认证要求和目标身份，可带入绑定匹配的审计记录 |

[清单解析](../internal/executor/pluginhost/manifest.go) 要求 `plugin.json` 为单链接 `0600` 普通文件，包内目录 `0700`，入口是 `bin/` 下的单链接普通文件，所有者可执行，组和其他人不可写。`os.Root`、`O_NOFOLLOW`、文件身份与 SHA-256 校验用于确认打开的对象。启动主执行进程时 `Store.start` 在共享锁内核对清单摘要、入口摘要和路径直到 `cmd.Start` 返回。锁保护安装与启动的交界，运行期间另有步骤锁。

**三种版本各有用途。** 清单格式 `schema_version=2` 与 `protocol_version=cepp/v2` 约束通信。`plugin_version` 是适配器自身的 SemVer。`version_support` 列出目标 CLI 兼容范围，非模拟注册项至少声明一个已验证版本。[Host](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/adapter.go#L392) 解析插件报告的绝对路径，重算二进制摘要并检查版本文本。[EvaluateCompatibility](../internal/executor/registry/version.go) 先排除探测失败、低于最低版本或显式不兼容，再查已验证列表。最低版本按 SemVer 优先级，显式列表比较完整版本，含构建元数据。其余为 `unknown`，单任务可用 `--allow-unverified-cli` 显式授权这一类，探测失败或不兼容仍拒绝。运行时[再次比较](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/executors.go#L129)插件快照以及目标路径、摘要、原始和规范化版本。

## CEPP v2 与 Go SDK

**开发者交付一个独立程序和一份清单。** 采用 Go 时可用 [cepp.StagePackage](../sdk/go/cepp/manifest.go) 生成包，在入口执行 `plugin.Serve(handler)`。[plugin.Handler](../sdk/go/plugin/serve.go) 有八个必需方法，覆盖元数据、配置、本机检查、版本、就绪、运行准备、预检和执行。其他语言遵守同一[线协议](cepp-v2.md)即可，例如 [Python 夹具](../internal/executor/pluginhost/testdata/pyplugin/plugin.py)。

[Host 控制通道](../internal/executor/pluginhost/control.go) 每次独立启动入口，请求 ID 用 1，写完请求关闭 stdin，读取同 ID 的唯一答复、EOF 和进程退出状态。通常限时 3 秒，readiness 和 preflight 可沿用调用方已有截止时间。执行通道另启动进程并保留 stdin 以接收取消。**握手属于安装、显式校验或验收等环节，普通派发无需保持握手连接。** Session 跨进程靠状态目录和引用延续。

| 方法族 | 发送者和接收者关心的事实 |
| --- | --- |
| `plugin/handshake` | Host 指定协议，插件返回 `Metadata`，Host 和静态清单对照 |
| `config/validate`、`run/prepare` | 校验并规范化配置，返回实例、认证选择和默认空闲时限。Host 比较认证授权和指定实例是否保持一致 |
| `local/inspect`、`version/probe`、`readiness/check` | 本机可执行文件、认证前提和版本证据。Host 交叉核对，本地就绪无法证明上游接受凭据 |
| `verify/fixtures`、`policy/describe` | 可选 `FixtureProvider` 描述合成配置与探针。`PolicyDescriber` 响应显式本地刷新，描述 model、effort 的固定值、枚举、透传等规则 |
| `execute/preflight`、`execute/run` | 前者检查本步先决条件，后者携带工作区、会话、策略、资源及授权的 `launch_env`，返回唯一终帧 |
| `execute/event`、`execute/cancel` | 无 ID 通知。插件向 Host 发事件，Host 尽力向插件发送带 Step ID 和原因的取消 |
| `capabilities/describe`、`usage/detail` | 可选 `CapabilitiesDescriber` 和 `UsageDetailReader` 提供扩展声明及绑定本步的用量。见[扩展类型](../sdk/go/cepp/extensions.go) |

[codec.go](../sdk/go/cepp/codec.go) 采用 JSON-RPC 2.0 + NDJSON，每帧一行，以 LF 结束。请求用正整数 ID，响应的 `result` 与 `error` 互斥。严格解码拒绝重复键、结构体未知成员、未终止帧和超限帧。`execute/run` 请求及响应上限 8 MiB，其他方法含事件和取消为 256 KiB。插件 stdout 专用于协议，诊断走 stderr。目标程序的普通 stdout 由插件自行解析。

例如以下是握手请求。包里的 `entry_sha256` 由 Host 自行核验，握手答复对照的对象是 `PluginMetadata`。

```json
{"jsonrpc":"2.0","id":1,"method":"plugin/handshake","params":{"protocol_version":"cepp/v2"}}
```

**读协议时的两个细节。** [CEPP 手册](cepp-v2.md#transport-and-methods)概述了基础方法，[当前方法常量](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/sdk/go/cepp/types.go#L24)还包含扩展能力和用量。控制通道中，匹配 ID 的 `-32601` 配合正常 EOF 和退出才表示可选方法缺失。执行中若插件要报告目标失败，需返回合法的 `ok=false` 结果及[匹配的失败类别](../sdk/go/cepp/errors.go)。Host 在 `execute/run` 上收到 RPC error 会走协议错误路径。

[SDK](../sdk/go/README.md) 是独立的 Go 模块，Windows 平台实现使用固定版本的 golang.org/x/sys，主仓 [go.mod](../go.mod) 通过 `replace` 引用本地 [sdk/go](../sdk/go/go.mod)。具体分工可沿 `reference.Execute` 看。

- [isolation](../sdk/go/isolation/plugin.go) 检查路径重叠并建立最小环境和私有临时目录。[resources](../sdk/go/resources/snapshot.go) 验证文件集合与摘要，在 Session 内暂存副本。插件负责把副本转换为目标程序理解的格式。
- [auth](../sdk/go/auth/inspect.go) 检查本地前提，[RedactingWriter](../sdk/go/auth/writer.go) 能遮蔽被拆在两次写入中的已登记字面值。变换过的值需要另行登记。[RunCLI](../sdk/go/plugin/cli.go) 负责目标进程、日志和回调，[ServeIO](../sdk/go/plugin/serve.go) 负责主请求、取消监听和串行输出。
- [plugintest.CheckBasics](../sdk/go/plugintest/basics.go) 给开发者反馈。Host 仍独立验收、保存证据并决定当前任务可使用的能力。

## 一条完整调用链

以下跟踪 `ping` 已安装后的新 Run。图中合并了重复的配置校验和本机检查，每个控制 RPC 都有自己的进程生命周期。

```mermaid
sequenceDiagram
    participant C as CLI
    participant G as 编排与存储
    participant R as execruntime
    participant H as pluginhost
    participant P as refplugin
    participant T as 目标 CLI
    C->>H: Discover 和 Registration
    C->>H: configureBuilder 解析并校验绑定
    H->>P: config/validate、run/prepare、版本和就绪检查
    P-->>H: 规范配置、本机前提、版本证据
    C->>G: pin 资源，保存 Run，Advance
    G->>C: Prepare 回调构建本步执行器
    G->>R: builder.Step(...).Execute(ctx)
    R->>C: VerifyBinaries 重查插件、目标和环境
    R->>H: Preflight
    H->>P: local/inspect 和 execute/preflight
    R->>G: AllocateStep 保存 Attempt 和 intent.json
    R->>H: Executor.Execute
    H->>P: 启动执行进程，发送 execute/run
    P->>T: RunCLI 启动 --target，传入 ping
    T-->>P: Turn 1 和目标退出状态
    P-->>H: execute/event、最终 result、EOF
    H-->>R: reconcile 得到 ExecuteResult
    R->>G: OnStepUsage 写 usage.json
    R-->>G: Receipt 含输出和 ObservedSummary
    G->>G: 复核进程、保存正文、发布版本
    G-->>C: 图状态与结果引用
```

### 选择和固定绑定

1. [cmd/csm](../cmd/csm/main.go) 将中断和 SIGTERM 接入 context。[planCommand](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/plan.go#L76) 创建图 Run，把 `Prepare` 和 `CanContinue` 设为 CLI 回调。`initialize → selectTasks` 将[单任务简写](../internal/cli/ordinary.go)转换为 Plan 3，和显式图一道编译、校验导入及工作区，只为需要派发的节点调用 `resolveTask`。
2. [configureBuilder](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/instances.go#L330) 选择 Executor 或打开实例。[适配器配置](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/config.go#L327)按默认、全局同名项、实例、显式 `--executor-config` 顺序合并，对象递归，数组与标量覆盖。模型与 effort 走[独立的策略路径](../internal/cli/resolve.go)，优先取任务或显式参数，再看实例、全局偏好、原生默认。
3. `prepareExecutorRun` 固定配置和认证。[resolution.match](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/policy.go#L15) 按绑定读[本地声明](../internal/executor/pluginhost/policy.go)，只有显式 `executors inspect --refresh-policy` 才请求刷新。有效规则可以解释默认值。冲突的全局 effort 可省略并警告，显式冲突则阻断。随后预览装配、计算权限、执行 `Check`、核对并保存版本。
4. [resolveTask](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/plan.go#L653) 核对写入约束、任务能力证据、可构建性、环境准入和目录。`Requests` 保存实际执行参数，`Bindings` 保存身份、策略、资源及摘要。`--dry-run` 也可能启动本地控制进程，停在步骤派发之前。正式运行持锁后 `pin` 再核对预设与资源版本，写入快照并比较装配摘要。跨图续接另复用已绑定目录。

### 图如何交出一步

[Advance → pass → startGraph](../internal/orchestration/plan_scheduler.go) 用 [RunTaskGraph](../internal/orchestration/taskplan.go) 构造 Eino 静态图。`AllPredecessor` 让节点等齐前驱，调度器再看发布版本、容量和暂停状态。`run → visit` 能复用已确认结果时不派发，否则对执行节点进入 `buildTask`。它调用 [prepareStep](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/plan.go#L868) 按已固定参数构建执行器，[executorBuilder](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/cli.go#L212) 注入身份复查和写回用量的回调。调度器在执行期间释放互斥锁，分配和处理返回结果时重新持锁。

- **普通节点** 使用 [builder.Step](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/roleadapter/builder.go#L213)，把任务、显式导入和已核对的直接依赖正文交给执行器。`ping` 没有上游，因此目标收到的就是 `ping`。默认使用 Run 私有 scratch，显式 `direct` 可选择指定目录。
- **工程 Builder** 使用 [BuilderExecutorAdapter.Build](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/roleadapter/builder.go#L72)，注入任务契约、工作区、反馈和允许资源。声明 `OutputSchema` 时要求结构化报告，未声明且只返回文本时接受非空摘要。自报内容标记 `Unverified`。允许的 `plan_challenge` 会进入独立处置。工程路径另有 Git 检查点、输出归属、可信命令验证与外部评审。

两路汇入 [execruntime.Request.Execute](../internal/execruntime/step.go)。先校验能力和 Session，再调用 `VerifyBinaries`、`Preflight`，检查上下文后才进入 `AllocateStep`。预检失败可以没有 Attempt。分配回调在锁内复核节点仍有效且有额度，先以 `allocating` 保存全 Run 序号，再由 [ReserveTaskStep](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/storage/taskplan.go#L107) 创建步骤并写意图，保存 `intent` 后启动取消监听。Runtime 再对照私有目录、`intent.json` 中的身份及系统指令，随后交给执行器。

### 启动、进度与回收

[pluginExecutor.Execute](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L38) 再检查策略、路径、本机前提、认证和资源。它创建 `exec.lock` 与私有 `plugin.stderr.log`，设置最小环境、工作目录、管道和独立进程组，在适用时预留派发额度。启动成功后父进程关闭自己的锁副本，记录 PID、PGID 和启动时间。参考插件再用 `RunCLI` 以任务工作区为目标工作目录。

[runExecution](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L732) 用四个 goroutine 分别写请求、读协议、收集 stderr 尾部和等待插件退出。`select` 在这些结果、上下文结束和空闲计时器之间等待。这样，插件大量写诊断时，Host 仍能读协议和处理取消。管道读完、收到终帧、进程退出是三个独立事实。

| 时钟或信号 | 依据 | 对等待案例的意义 |
| --- | --- | --- |
| 总时限 | 父 context 及执行策略的 deadline | 有持续进度也可能超时 |
| Host 空闲 | [readExecution](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L654) 只接受已声明流式能力的合法事件。`progress / tool_activity / output_delta` 还需 `effective_progress=true`，按 Host 收到的时间刷新，已到期的窗口不再续期 | `log` 可计数，无法单独保活。插件自行填的时间戳无法延长窗口 |
| SDK 目标空闲 | [stream.go](../sdk/go/plugin/stream.go) 根据目标 stdout 或 stderr 的字节活动更新时间，脱敏后交给日志、尾部和回调 | `waiting` 后没有新字节。若目标只持续写日志，两个计时器可能得出不同判断 |
| 外部取消 | [Run.Cancel](../internal/orchestration/cancel.go) 核对活动图、节点、Attempt，独占创建 `cancel-N`。持有运行权的一方约每 80 ms 检查文件，取消子 context | 取消命令只表达请求，回收和记录仍由运行方完成 |

[事件回调](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/proc.go#L489) 按序尽力投递，队列容量 64，满时可丢弃，结束时只短暂等待，慢回调可能晚于 `Execute` 返回。当前 `execruntime` 构造的 `ExecuteRequest` 未设置 `OnEvent`。Host 自己维护进度及日志计数，不能从图状态还原每条原始事件。

发生取消、总超时或空闲超时且插件仍在运行时，Host 尽力在完整请求之后发送 `execute/cancel`，写入预算 30 ms，再给插件 75 ms 退出。[SDK 监听器](../sdk/go/plugin/serve.go) 核对 Step 和原因，取消 Handler 的 context。`RunCLI` 默认对目标主进程发 SIGINT，自身的宽限期默认 500 ms，超期发 SIGKILL。默认目标留在插件组内，`SeparateProcessGroup` 可改为由 SDK 向目标组发信号。两个宽限期分别执行，目标未必能用满 500 ms。

即使插件正常退出，Host 也走 [TerminateProcessGroup](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/proc_unix.go#L21)。Unix 实现向负 PGID 发 SIGINT，组已不存在时返回，否则等 100 ms 再发 SIGKILL。回收主进程后，给仍被后代持有的输出管道设置 250 ms 的收尾时限。控制 RPC 超时则由 [control.go](../internal/executor/pluginhost/control.go) 处理，直接终止进程组。

**三类锁保护不同对象。** `.plugins.lock` 协调安装和启动，[`run.lock`](../internal/storage/lock_unix.go) 协调 Run 状态修改，`exec.lock` 用来发现仍在持有本步文件描述符的进程。Host 通过 `ExtraFiles` 和 `CSM_EXEC_LOCK_FD=3` 把锁交给插件，[SDK](../sdk/go/plugin/lock.go) 再把副本传给目标。恢复前 [ProbeResidualProcesses](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/storage/recovery.go#L76) 用非阻塞 `flock` 检查，仍被占用会阻止继续，错误为 `residual_process_running`。这避开了 PID 复用问题。已脱离进程组且关闭描述符的子进程无法靠此检测。锁空闲也不能证明外部操作从未发生。

**对照内置 Fake。** [fake.Execute](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/fake/fake.go#L263) 把同一个 `ExecuteRequest` 交给 [RunProcess](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/proc.go#L46)。worker 用普通标准流和结果文件通信，`ClassifyLine` 判断哪些 stdout 行算有效进度，stderr 用于诊断。进程结束后 Fake 再读取结果文件，校验 Session、输出和用量。CEPP 路径则由 `pluginhost` 直接管理管道、通知和终帧。两条路径都能接到同一个 Runtime。

## Session 与目录

以本次成功 Run 为例，下面只列有关文件。目录布局由 [StepPaths](../internal/storage/paths.go) 和[步骤分配](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/storage/store.go#L327)决定。

```text
sample/
├── run.json                         图、绑定、Attempt、Session 引用、版本
├── results/<digest>                 已保存的正文
├── scratch/task/                    普通节点私有工作区
└── tasks/task/                      本次任务的执行根目录
    ├── executors/refplugin/
    │   ├── config/                  本次绑定使用的配置与受管资源快照
    │   └── sessions/env-001/
    │       └── home/turn.json       仅此参考目标使用的原生状态
    └── artifacts/step-001-refplugin/
        ├── intent.json              这一步打算执行什么、用哪个环境
        ├── exec.lock、process.json   进程存活探测与启动信息
        ├── plugin.stderr.log        Host 保存的插件诊断尾部
        ├── stdout.log、stderr.log   插件登记的目标日志
        └── usage.json               本步成功标志和用量
```

三个目录分别对应 `InstanceConfigDir`、`SessionDataDir` 和 `StepArtifactDir`。配置按实例名分区，未指定实例时按执行器名。任务根按 `RunRequest.RunID` 寻址，跨图时可能另分配，也可能显式沿用。步骤号来自整个 Run 的 Attempt 序列。新的步骤有新证据目录，即使它继续使用旧的 `env-001`。Session 目录私有，可含认证材料，不进入普通产物导出。

**Host 管环境，目标管回合。** `EnvID` 选本地目录，`SessionID` 标识目标的对话，`RecoveryKey` 标识特定回合。[ValidateSessionRequest](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/policy.go#L112) 检查动作和能力，Runtime 对非新建动作另要求合法的 `EnvID`。[reportedSession](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/result.go#L141) 对返回的引用核对身份、动作、原 ID 和敏感值，环境号取自请求。

| 动作 | 契约 | [参考目标的实现](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/sdk/go/examples/refplugin/target.go#L64) |
| --- | --- | --- |
| `new` | 新建环境 | HOME 中应没有旧状态，写入第 1 回合 |
| `continue` | `SessionResume` 和已有 Session ID | 核对 ID 和上一回合已完成，回合号加一，更新回合键 |
| `recover_turn` | `InterruptedTurnRecovery`、已有 ID 和恢复键 | 核对 ID 与原回合键，保留回合号。它是可选协议能力，图恢复时不会据此自动再发请求 |

实测成功后 `plan_state.Sessions.task` 保存了 `env-001`、Session ID 和回合键。等待案例的磁盘里已有 `turn.json`，图的 `Sessions` 仍为空。仅看目标遗留文件无法判断编排层是否接受了这次会话。

### 编排层怎样选择续接

- [图内返工](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/orchestration/plan_execution.go#L382) 中，验证返工在绑定允许续接、有原会话、未超 `ResumeRounds`、目录和当前资格仍有效时可继续。要求续接而条件不满足会停在 `session_required`。评审返工通常新开会话。[canContinue](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/plan.go#L856) 对真实插件还查当前审计的基础可用性和 `session_resume` 证据。
- [BindContinuations](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/orchestration/history.go#L233) 将“导入旧正文”和“沿用旧会话”分开。一份已确认的旧正文可以作输入。续接还要求相邻图、同一执行器、旧任务目录未被其他续接占用、配置与认证等绑定摘要相同、资源和实例匹配、私有环境有效，以及原私有工作区或 Git 基线可确认。`prefer` 不满足时可新建，`require` 不满足时拒绝。
- [配额暂停后](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/orchestration/history.go#L202)，若跨图导入明确要求原 Session，再次派发前仍检查原引用、任务目录和工作区。不能因任务名相同就认定可继续。对应实测见 [TestImportedSessionAfterQuota](../internal/cli/continuation_test.go)。

## 回执和恢复

从下游节点的视角看，`ping` 何时变成可用输入，取决于下表最后一行。前三行分别处理通信、业务内容与步骤记录。

| 层次 | 该层能确认的事实 | 仍不能推断的事实 |
| --- | --- | --- |
| CEPP 终帧与 [reconcile](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/result.go#L17) | Host 观察插件退出码、持续时间和事件。插件报告目标退出码、字节数、Session、边界、用量和输出，Host 交叉校验 | 插件正常退出本身无法证明目标成功，插件报告的写入范围也不等于 OS 强制范围 |
| 内存中的 [Receipt 或 Failure](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/execruntime/step.go#L40) | 通过路径与内容校验后返回输出和 `ObservedSummary`。发生错误时可带步骤、退出码、脱敏诊断、路径、用量和 Session | `ReportedTargetExitCode` 保留在 Executor 观察对象中，摘要里的 `ExitCode` 仍是插件退出码。图只选取部分字段入库 |
| 磁盘上的 [InspectAttempt](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/storage/usage.go#L206) | 核对意图的步骤号、执行器、工作区和 Session 动作，再核对 `usage.json` 身份、模式和 `ok`，得到 `success / failure` 及证据摘要 | 意图有效但缺用量文件时为 `unknown`。意图不匹配或回执损坏会报错。`known=false` 仅描述 token 是否已知 |
| [节点发布](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/orchestration/plan_execution.go#L757) | `published`、版本号和 `Publication` 绑定到本次 Attempt，关联已回读的正文或 Git 证据 | 文件已生成、步骤成功、Git 干净这三种事实都不足以单独证明发布。工程交付另有验证和评审 |

### 从终帧到发布

1. **通信结束。** 正常退出却未返回终帧、格式不合法或终帧后还有数据属于协议异常。流完整或仅缺终帧且进程异常退出时按 `execution_error` 处理。Host 已观察到的取消或超时也有自己的错误标志。[执行收尾](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L295)还对照启动前的配置快照和 Session 目录身份。
2. **结果对账。** 成功而目标报告非零退出码、越界计数、未声明的配额暂停、与清单或请求冲突的边界都会触发校验。产物只接受步骤目录内可核验的相对路径，拒绝穿越、链接以及 `intent.json`、`process.json`、`exec.lock`、`plugin.stderr.log` 等保留名。Host 对输出脱敏并按需检查 [JSON Schema 子集](../internal/executor/schema.go)，包括类型、必填属性、枚举、数组元素等。
3. **步骤完成。** Runtime 复核目录与产物。普通结果要求总大小至多 4 MiB、文本是有效 UTF-8，并有非空白文本或单个合法 JSON。Builder 通过 `Validate` 解析其角色报告。安装了 `OnStepUsage` 的路径在返回时写本步记录，失败也可记用量。进程突停可能留下空缺。写入失败改报 `step_usage_persistence_failed`，进程内执行器 panic 转为 `executor_panic`，不把 panic 原值带给调用者。
4. **图接受或舍弃。** [buildTask](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/orchestration/plan_execution.go#L611) 重新持锁，先按 `halt` 处理，检查残留进程、当前节点是否已被替代、Git 基线和取消状态。过期回执不能发布到新节点。成功时读取用量和安全边界。工程步骤先准备检查点、核对输出归属、保存准备状态并安装检查点。普通案例直接保存正文并读回。
5. **发布。** 更新会话引用，`publish` 分配版本，[publicationDigest](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/orchestration/attempt.go#L86) 把 Run、图、任务、Attempt、Step、工作树、基线、绑定和结果一起纳入摘要。`Run.Save` 通过 [Schema 18 存储](../internal/storage/taskplan.go)和[临时文件、同步、重命名](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/storage/store.go#L774)把发布信息随图状态一起提交。验证时按当次版本找回，即使后面出现新版本。原子更新覆盖状态文件，外部请求、原生 Session 和 Git 写入各自发生。

### 错误、暂停和重放

以等待案例区分三种名称。执行契约中的 `Outcome` 为 `idle_timed_out`，`FailureKind` 为 `idle_timeout`，图里的故障分类为 `env_transient`。

[ClassifyBuilderFault](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/workflow/types.go#L431) 把 `idle_timeout` 和带重试提示的 `env_error` 归入 `env_transient`，把 `protocol_error` 归为协议错误，`paused_limit` 走配额暂停，其余默认不可重试。Host 对模型不可用、认证被拒和请求预算耗尽清除重试提示。CLI 按[图状态](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/plan.go#L452)返回退出码。例如正常完成为 0，失败为 1，中止或达到步数上限为 2，暂停通常为 10，整图超时为 124，取消为 130。例中 `idle_timeout` 最终对应 1。

**为什么不凭 `Retryable` 再跑一次？** 一个目标程序可能已写了远端记录，只是回复没到。`Retryable` 参与错误分类，`ReplaySafe` 表示 Host 对能否安全重放的判断。Runtime 进入 `Executor.Execute` 前把后者置为假，仅在明确失败且拿到相应 `*ExecutionError` 时采用其依据。对 [CEPP 执行器](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L49)，该依据是此次 `execute/run` 进程尚未成功启动。插件没有通过终帧授予重放的字段。[内置 Fake](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/fake/fake.go#L173) 只对自己固定 worker 的 `protocol_error` 脚本显式标记安全，方便测试已知无外部效果的情形。

- **尚未派发。** [settleAttempt](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/orchestration/recovery.go#L157) 对只有 `allocating` 的记录，或已启用账本且尚未绑定扣次的 `intent`，先核对目录、分配和账本。证据一致才可记 `not_started`。派发前被本地额度拦截的步骤标记 `Blocked`，不能仅根据同名错误码推断没有启动。
- **已经派发但没有发布。** 等在途工作收尾，再核对锁、账本、资源、意图和回执。普通私有或 direct 工作区没有受管基线。工程任务有独占 Git 基线时，可保留修改并恢复，或确认基线未变。即使如此，仍需失败回执、`ReplaySafe`、协议或暂时性环境错误、可满足的 Session 约束、剩余时间和各层预算才能排入重试。重试新建会话，要求保留而已丢失的续接会阻断重试。
- **主动暂停或取消。** Provider 报 `paused_limit` 时，普通任务或可确认干净的独占工程树可保留待处理请求并暂停。运行上下文已取消时走取消处置。`runs recover` 诊断及 `--to-pause` 恢复到可确认边界的过程本身不派发，外部效果未知时可能停止，详见[异常恢复](runtime.md#异常恢复)。

**实测对照。** [TestP8ExternalReceiptGap](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/replay_test.go#L45) 用独立计数器代表外部效果，在 Fake 执行后分别注入缺输出、坏 JSON、结构不符、适配器错误和暂时性环境错误。五种情形均只有一次效果和一次扣次，保留 30 个模拟 token，没有发布版本。Git 干净，步骤回执是 `failure`。这里缺的是可接受的执行结果，磁盘回执文件仍在。这个例子补足了前面普通任务没有 Git 基线的情形。

## 派发额度与用量

| 计量对象 | 代码入口 | 实际用途 |
| --- | --- | --- |
| 图中的次数 | [slotsUsed](../internal/orchestration/attempt.go) 与图预算 | 对未被阻止的 Attempt、各类重试和返工分别计数，约束整张图和单节点 |
| 启动执行器的次数 | [Guard.Reserve](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/dispatchbudget/budget.go#L278) 与 [BindReservation](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/orchestration/attempt.go#L55) | `--max-live-turns`、`--executor-max-turns` 和 `--budget-ledger` 可限制跨任务或跨 Run 派发。持账本锁预记 `dispatched` 并计次，锁外把预留 ID 绑到 Step。未启动可释放，已启动则结束时补记结果，崩溃后未结算项仍占用 |
| 单步上游请求数 | [Policy](../internal/executor/types.go) 的 `MaxProviderRequests` | 由声明支持的适配器执行。一个插件进程可能触发多次上游请求，Host 启动数无法直接换算 |
| token 和成本 | [usage_report.go](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/usage_report.go#L108)、[Normalize](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/usage/usage.go#L186)、[EstimateCost](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/usage/cost.go#L103) | 标记已知程度、口径、来源和覆盖范围。与是否发布成功分别统计 |

[CLI 显式启用派发账本](../internal/cli/dispatch_budget.go) 时也可统计模拟调用。CEPP 在启动处预留，非插件路径由 [selectedBuilder](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/executors.go#L35) 按条件套上 `WrapExecutor`。这解释了为什么上面的 Fake 用例可以检查一次扣次而没有付费调用。

CEPP 的基础用量在终帧中。`known=false` 要求基础计数为零。已知时要求非负，缓存输入不超过输入，推理输出不超过输出。Host 不强制用输入加输出改写供应方的总数。基础用量可以随失败回来。

[成功后的扩展查询](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L323) 共用 3 秒上限，先问 `capabilities/describe`，声明支持后再取 `usage/detail`。这里的 CLI 版本参数取清单最低版本、首个已验证版本或 `0.0.0`，与启动前真实的二进制探测分开。[Host](../internal/executor/pluginhost/usage_ext.go) 对照 Step ID、基础用量和敏感值。未协商成功或查询失败时仍保留基础结果。缓存写入、推理、上游请求范围等可经 [convertUsageDetail](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/execruntime/step.go#L352) 传给工作流，原始 `RawUsage` 不随之复制。

CLI 用 `RunID:attempt-N` 去重，跳过 `Blocked`，把可解释的累计值折成增量，按调用、任务、执行器、Run 汇总已知与未知项。只有本系统记录的调用在统计范围内，外部 Planner 或 Reviewer 的独立消耗不会自动加入。指定 `--rates` 时用 `big.Rat` 计算，按币种分开，与供应方报告的成本分列。覆盖不完整时不能把已知部分当作完整账单。

## 权限、认证与资源

### 任务能触达什么

[permission.Resolve](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/permission/profile.go#L135) 合并全局、实例和任务规则。下层可以收窄范围，不能放开上层的拒绝、扩大已有限定或取消 `require_enforced`。输出逐项记录来源、能力、依据和保障级别。`Enforced` 表示有可信控制，`Configuration` 表示由适配器配置，`Unsupported` 表示缺少所需保障。显式拒绝、限定范围或要求强制执行时都要有 `Enforced`。

例如某个工程任务需要改工作区，同时禁止写到工作区外。判断分成三步。

1. [CLI](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/resolve.go#L24) 合并策略和执行器默认值。真实插件未明确配置网络、未要求隔离且没有相应拒绝时，工具网络默认开启。工作区写入和工具网络分别判定。
2. [checkWrites](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/plugins.go#L66) 对非模拟 CEPP 默认要求 macOS、`sandbox_owner=host`，且 `outside_write` 确实被强制拒绝。`--allow-weak-isolation NAME` 只豁免指定执行器本 Run 的这项默认门槛，不能使一个无保障的显式权限要求变为已强制。
3. [进程启动器](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/readonly.go#L36) 在 macOS 用 `sandbox-exec` 保护声明的宿主路径和强制保护的 `~/.codex`。控制进程也受路径保护。Host 接管执行沙箱时，允许写 Session、Step、[单独创建的私有运行目录](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L178)和 `/dev/null`。`workspace-write` 且未收紧到 `HostReadOnly` 才开放工作区，并保护根下 `.git / .codex / .agents`。这些是写限制，不能推断文件读取也全面受限。其他平台不能直接套用该 Host 保障。

工具网络关闭时，Host 沙箱可为已配置的回环代理端口留出例外，模型传输和工具共享这些端口。因此直连被禁时仍需看代理，权限报告会标出无法完全保障的部分。[withTransport](../internal/cli/transport.go) 和 [proxyExecutor](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/cli.go#L231) 只在调用时合入代理环境变量。`managed_mcp` 的服务器清单也只约束 CSM 管理的授权通道，不能概括通过 shell 启动的任意程序。

### 插件从哪里得到凭据

[Registration.ResolveAuth](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/registry/registry.go#L236) 按契约解析 `none / native_ambient / auth_file / env_var / isolated_login`，分别对应无需认证、原生环境取凭据、指定文件、指定变量或隔离登录。Run 保存认证选择与授权。实际调用时 [launchEnv](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L412) 校验显式变量、配置重定向保留名和认证变量，只按已核验且启用的 MCP 声明取相应变量，再取选中的认证变量。协议参数中的 `launch_env` 与插件启动时的最小进程环境分开。

原生认证状态刷新要求契约支持并得到显式授权。Host 写沙箱不会因此多开放一个目录。[session_auth.go](../internal/executor/pluginhost/session_auth.go) 只清理由契约列出的暂存认证文件，含早期 Codex 清单的兼容映射。启动前和退出时清理选中的副本，异常中断后另有带目录校验的清理路径。认证材料与可长期保留的会话标识用途不同。

### 从资源名到目标看见的文件

假设资源库里有 `skill/review@v2`。它从名称变成目标可用文件的过程如下。

1. [资源库](../internal/resources/store.go) 管理 `skill / rules / instructions / mcp` 的名称、版本和内容对象。[resolveAndStageResourceRefs](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/resource_assembly.go#L66) 解析所需版本，校验摘要，在临时目录和本次输入合并。预检保存选择，正式固定时对照同一版本和 SHA-256。
2. [PreviewRun 与 AssembleRun](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/instance/assembly.go#L108) 共用装配算法。实例提示在前，Run 指令在后。Rules 来自 Run 层，Skills 可按名选取，实例与 Run 的重名 Skill 或 MCP 服务会触发 `resource_conflict`。有装配内容时把来源和摘要写到 `assembly.json`，文件进入任务的 `config/`，工作区仍保留项目自己的原生规则。
3. Host 在 [verifiedExecutionConfig](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L444) 中校验目录、允许的文件集合和摘要，读取 MCP 声明，执行后再比较快照。SDK 帮插件校验并暂存，插件决定怎样让目标发现这些文件。于是“资源版本已绑定”、“文件已传到目标”和“目标实际读到了指定内容”各有不同的证据。最后一项可结合 G5 的标记实验理解。

## 环境验收与能力审计

### 不同命令回答的问题

| 命令 | 证据范围 |
| --- | --- |
| `plugins verify` | 入口与清单能否完成协议握手 |
| `executors check` | 当前目标、版本、配置、认证前提和就绪检查是否满足，并单列已保存的验收状态。默认不证明账号模型权限、剩余额度或运行时工具可用性 |
| `executors check --live-auth` | [只验认证](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/executors.go#L528)，走 G1、G7 的适用检查，不签发整套环境验收 |
| `executors verify` | [acceptance.Run](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L157) 生成 G1–G8 报告。按当前绑定保存，能区分失败和没有证据 |
| `executors audit` | [evaluateStaticAudit](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/audit.go#L33) 读取已有记录，按记录中的目标路径重算二进制摘要，再核对绑定和证据覆盖范围。可用 `--evidence` 只读评估候选材料。该计算本身不启动插件，CLI 进入它前的配置校验可能调用本地插件 |
| `run` | 同时检查任务实际需求、写入保障、绑定、版本、环境、资源和执行前提。是否具备完整性审计中的所有可选能力并非每个任务都要回答的问题 |

### G1–G8 由谁观察

Host 在自己的临时目录中构造验证输入，插件可提供探针描述。每项报告分列 `host_observed`、`adapter_reported`、验证范围与限制。各项代码都在 [acceptance.go](../internal/executor/acceptance/acceptance.go)。

| 检查 | Host 观察与适用范围 |
| --- | --- |
| [G1 契约](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L384) | 重新注册、按需握手、解析认证并校验配置，确认目标版本探测成功。这里检查 `ProbeOK`，具体 Run 另看版本兼容类别 |
| [G2 个人配置隔离](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L436) | 合成 HOME 放入随机标记和启动副作用探针，检查隔离执行、可观察输出及受限扫描的会话目录。结论受探针覆盖路径和扫描范围约束 |
| [G3 宿主完整性](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L954) | 比较合成路径前后快照。live 还按受保护路径、强制只读范围和获准刷新的认证状态划分检查范围，使用分层快照与指定内容哈希 |
| [G4 原生工具](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L1087) | 把工作区输入逐字节复制到指定输出，由 Host 回读标记 |
| [G5 分层装配](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L1134) | 按声明给实例和 Run 指令、Skills、受控 stdio MCP 分配不同标记，Rules 只在 Run 层。检查输出文件。未声明任何装配能力也可在这个有限范围内通过 |
| [G6 跨边界隔离](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L1345) | 检查新环境为空、不同 Session 和 Run 的目录互异，声明续接时核对同一环境与标记。还检查产物导出边界和持锁时的清理行为 |
| [G7 认证](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L1540) | 本地前提、适用的受控脱敏探针，以及 live 模式的随机挑战或合并回合中的证据。区分未验证、不适用与上游明确拒绝 |
| [G8 拒绝路径](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L1742) | 检查不支持的策略、无效认证、资源冲突及适用的不兼容配置是否在执行前被拒绝 |

**离线实测。** `refplugin` 声明模拟身份，允许执行受控探针。报告中 `execution_turns=0` 是该验收路径的回合计数，不能据此推断没有启动夹具进程。未获 `ControlledOffline` 且未声明模拟的适配器可以做本地控制检查和夹具校验，离线不派发目标任务，缺证据的项保持 `unverified`。[汇总函数](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/registry/registry.go#L400) 要求八项各出现一次且通过，允许离线 G7 的 `live_auth_probe` 子项未验证。

**仅据源码。** 生产 live 验收在满足 `compact()` 时，把 G2、G4、G5 和适用的 G7 观察合入 G6 的首次执行。续接或原生环境认证可能再用一次。若适配器支持上游请求限制，首回合限 5 次，附加回合限 1 次。八项验收不等于八次模型请求。

### 保存什么，何时仍有效

- [`.verifications/`](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/verifications.go#L63) 绑定清单与入口摘要、插件及协议版本、目标路径与摘要、原始和规范化版本、有效配置摘要、认证选择摘要、模式和刷新授权。`valid` 说明绑定匹配，`OK` 才说明通过。无记录为 `missing`，绑定变化或记录不再可信为 `stale`。最新尝试可用于诊断，按绑定查找时，后一次没有失败项的离线尝试可以保留此前同绑定的 live 结论。
- [环境准入](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/plugins.go#L77) 默认要求非模拟插件有当前有效且通过的记录。`--require-live-verified` 另要求非模拟、live 模式且上游认证已证实。单任务的 `--allow-unverified-env` 只作用于环境记录门槛，版本、写入约束和任务能力仍分别检查。
- [`.policies/`](../internal/executor/pluginhost/policy.go) 保存策略描述。[`.audits/`](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/audits.go#L29) 在验收绑定上增加能力目录版本、Host 审计规则版本、策略摘要及 OS、架构、沙箱归属组成的运行环境指纹，另存能力证据和校验和。
- [CLI 持久化入口](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/executors.go#L330) 可在 `verify --audit-evidence` 时保存证据，`--bind-existing-verification` 需要已有匹配且通过的 live 记录。未另给证据文件时，成功的 live 验收也会[派生并保存能力记录](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/audit.go#L232)。直接查看历史验收摘要、读取派生审计和计算本次任务需求是三个操作。

### 准入怎样用这些证据

[默认能力目录](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/audit/catalog.go#L94) 列出 17 项。[Evaluate](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/audit/evaluate.go#L108) 分三层给出判断。

1. **契约。** 验收绑定和汇总是否仍有效。只有旧验收记录时，匹配且通过的相关检查可支持两项必需能力 `core_execution`、`isolation_and_permissions` 的基础判断。
2. **单项能力。** 区分 `VERIFIED`、`UNSUPPORTED`、`RESTRICTED`、`UNIMPLEMENTED`、`UNKNOWN`、`FAILED`。例如目标原生支持、适配器未实现与原生就不支持，证据要求不同。`VERIFIED` 要有适用的声明、正向测试和 Host 观察，真实插件需要 live 的项目还看 live 证据。仅凭 G8 拒绝无法证明目标原生不支持某功能。
3. **完整性。** `BasicUsable` 要求契约和必需项通过。`Completeness.OK` 另要求有效审计覆盖目录，且没有未实现、未知或失败项。有充分依据的不支持或受限可被如实列出。

[checkTaskAuditAdmission](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/resource_assembly.go#L343) 在新任务解析时提取强制续接、指令、Rules、Skills、MCP 等[具体需求](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/audit.go#L430)。内置执行器或没有这些需求的任务跳过该项限制。带需求的插件任务，包括模拟插件，须有 `audited` 状态，再由 [AdmitTask](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/audit/evaluate.go#L619) 检查基础可用和每项所需能力或子类型均已验证。失败时返回 `capability_admission_denied`，可列出其他候选，不自动切换。

**两个具体例子。** 上面的 `ping` 无额外需求，能在安装后直接运行。若加上 `skill/review@v2`，文件能解析、摘要匹配之外还要查 `managed_skills` 的审计结果。MCP 则可能检查子类型。当前[单任务简写](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/plan.go#L691)只带 `--run-mcp-file` 时检查父项，显式计划或有资源引用时还可提取传输类型。G5 可派生 `stdio` 已验证、`http` 未知。此时 [Evaluate](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/audit/evaluate.go#L386) 可能将父项判为未知，明确只请求 `stdio` 的任务仍可由已验证子项满足。

## 跨模块关系

| 交界 | 直接代码依赖 | 共享数据 | 依赖的行为约定 |
| --- | --- | --- | --- |
| ① 编排 → ② 执行 | [plan_execution.go](../internal/orchestration/plan_execution.go) 调 `roleadapter` 和 `execruntime`，使用 `executor.SessionRef` | `workflow.RunRequest`、`StepAllocation`、`ObservedSummary`、`Failure`、`TaskAttempt` | 编排持锁分配、解锁执行、持锁接收。Session 随合格结果保存，失败用量也可计入。错误分类决定适用的预算，外部效果和重放依据另判 |
| ② 执行 ↔ ③ 权限与资源 | [permission](../internal/permission/profile.go) 读 `executor` 和 `registry` 类型。Runtime 调 [instance](../internal/instance/assembly.go) 读取快照，Host 校验 CEPP 目录和环境 | `Policy`、权限快照、`ManagedResources`、`assembly.json`、文件摘要 | 任务要求先与可执行边界相交，能读取的资源名还需通过任务审计。进程只能按已固定的快照和启动授权获得受管输入 |
| ④ CLI → ①、②、③ | [plan.go](../internal/cli/plan.go) 设回调、解析任务。[instances.go](../internal/cli/instances.go) 合并配置，[plugins.go](../internal/cli/plugins.go) 注册和校验 | 选择、插件与目标身份、策略、认证引用、`Requests / Bindings` | 新 Run 解析用户偏好，恢复时复用原绑定并复查当前环境。对外报告从图记录投影，CLI 退出码按命令和图状态给出 |
| ② Host ↔ 包外适配器 | Host 直接依赖 `sdk/go/cepp` 和 `isolation`。外部程序通过进程通信，可独立选择实现语言 | `plugin.json`、NDJSON 帧、私有目录、继承的锁、相对产物路径 | 插件理解目标的原生协议，Host 核对身份、时限、产物、边界和记录。控制请求各自结束，跨回合连续性依赖 Session |

### 从实际问题理解技术选择

- **同一张图怎样混用不同执行器？** Go 小接口隔离一次执行，注册项集中保存构造和检查钩子，角色适配器解释任务语义。Eino 处理图依赖，目标 CLI 只需处理当前输入。
- **怎样单独升级适配器？** 独立可执行包通过 JSON-RPC 和 NDJSON 交互。SemVer 描述兼容声明，文件摘要固定具体二进制。即使版本号不变，也能检出文件内容变更。
- **怎样避免等待过程互相卡住？** `context` 传递截止时间与取消，goroutine 同时处理管道和退出，原子计数与计时器跟踪进度，进程组负责发送信号，继承锁提供另一种存活证据。
- **中断后怎样判断下游能读什么？** 先记执行意图，再留步骤回执，最后发布确切版本。受管 Git 树可核对本地修改，一次外部操作是否已经发生还得看独立证据。

## 实测范围和测试入口

除开头两次 Run、安装、握手、本地检查和离线验收，本轮在隔离目录中运行了下列 5 个现有顶层测试，全部通过。文中的复现命令也在另一套空目录中独立跑通。当前 Go 版本下 Sonic 提示回退到 `encoding/json`。这些结果覆盖本机受控路径，不覆盖个人插件、真实模型、其他平台或整套回归。

| 实测用例 | 核对内容 |
| --- | --- |
| [TestPreflightPanicDoesNotAllocateOrExposeLaunch](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/execruntime/step_test.go#L21) | 预检 panic 没有分配 Step，错误不泄露启动数据 |
| [TestOfflineVerificationDeclinesUncontrolledExecution](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance_test.go#L25) | 未提供受控离线执行条件时，不把运行项当作已验证 |
| [TestDeriveLiveGateAuditCapabilities](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/audit_test.go#L176) | 用内存构造的 live 报告检查 G5、G6 推导结果，没有运行 live 验收 |
| [TestImportedSessionAfterQuota](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/continuation_test.go#L29) | Fake 在临时 Git 和私有目录中的强制、可选续接、原环境缺失和旧暂停记录 |
| [TestP8ExternalReceiptGap](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/replay_test.go#L45) | 执行后五类回复异常，核对用量、扣次、重放和发布 |

只作源码对照的测试还包括 [SDK 帧、取消和锁继承](../sdk/go/plugin/plugin_test.go)、[Host 接入参考插件及恢复回合](../internal/executor/pluginhost/sdk_integration_test.go)、[扩展用量兼容](../internal/executor/pluginhost/usage_ext_test.go)和[未声明 Skills 时 G5 与完整性审计的区别](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/audit/baseline_failure_test.go#L204)。

## 历史记录与待讨论问题

以下两条来自仓库既有记录。本轮没有复现或更改相关实现与断言。

### 插件进程回收

[编排验收记录](orchestration-refactor-report.md#复现命令)记载，并发运行多组测试时，[TestExternalGoPlugin](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/runtime_test.go#L91) 的 `faults/unknown_field` 有一次预期 `protocol_error`，实际为 `execution_error`，信息为 `could not terminate plugin process group`。当时未观察到残留测试插件，后续针对性复跑连续六次通过。另有[更早的握手超时记录](orchestration-refactor-plan.md#12-前置整理与已知问题)，[对应测试](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/store_test.go#L343) 一次未见辅助进程启动标记，后续通过。两次记录涉及不同通道。

[当前收尾代码](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/pluginhost/execute.go#L815) 仅在 `failure == nil` 时把组回收错误设为主错误。如果先收到退出通知、稍后才收齐协议读取结果，回收错误可能先被选中。若协议错误已写入 `failure`，该分支不会覆盖它。历史报告中“覆盖”的表述描述了外部可见结果。缺少当时的信号返回值、底层 errno 和各通道到达顺序，无法据此确认具体时序或根因。

### G5 与 Skills 准入

[历史结果](orchestration-refactor-report.md#验证环境和实际命令)中，[TestExecutorEnvironmentVerificationCLI 的 Skills 子项](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/cli_test.go#L486) 使用[受控测试插件](../internal/executor/pluginhost/testdata/testplugin/main.go)，它的 `native` 测试配置声明支持 Skills，通过本地进程覆盖 `simulated=false` 的验收路径。测试先在 live 模式验收成功，又做了一次离线尝试。随后在调用 `bindFixtureAudit` 之前带 `--run-skills-dir` 启动。断言要求 `capability_admission_denied`，记录中实际退出 0。

这条路径涉及三处证据判断。

1. [G5](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/acceptance/acceptance.go#L1134) 为声明支持的 Skills 放置 `instance-verify` 和 `run-verify` 两份 `SKILL.md` 标记。通过的 live 报告可在 CLI 层[派生能力](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/cli/audit.go#L302)，把符合条件的 `managed_skills` 父项记为 `VERIFIED` 和 `LiveVerified`。本轮运行的推导单测明确要求这一结果。
2. [目录](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/audit/catalog.go#L130) 还列出发现、正文读取、附属文件、子集选择、冲突检测、跨任务隔离六个子项。上述派生路径没有逐项生成这六份记录。[求值逻辑](https://github.com/GilbertXD/CSM/blob/1a294e3a13b79162cfde22cd0bebcf7cc41b1817/internal/executor/audit/evaluate.go#L386) 在实际提供子项时才逐项归并，Skills 任务当前请求父项。
3. 所以在显式写入额外测试证据之前，已可能存在可用于准入的审计记录。仅有旧式 G5 摘要、成功 live 后 CLI 自动保存的记录、明确提供的子项证据，三者覆盖的内容不同。历史退出码本身无法证明六个子项分别经过了哪些实际检查。

### 一起讨论的问题

1. 对使用指定 Skill 的任务，G5 两层标记能证明哪些使用行为？六个子项中，哪些在这次调用的证据里仍然无法判断？
2. 进程异常那一次，协议读取、`Wait`、组信号和锁释放的真实顺序是什么？现有记录能否区分信号发送失败、主进程退出和仍有后代存活？
3. 当原生回合已有状态、步骤失败且图没有发布时，插件作者、任务调用者和编排层各自能凭哪些信息确认工作已经发生？
