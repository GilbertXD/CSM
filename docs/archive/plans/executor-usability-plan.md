# 让宿主稳定使用已接入的 Executor

> **已归档**　历史方案，实施范围及限制见[当期报告](../reports/executor-usability-report.md)。 文中的阶段任务与待办仅供追溯。

2026-12-12 · 开发计划 · 调查基线 `c9ad429` · 待实施

**交付目标**　一个只读过公开 CSM 使用说明的宿主，能从简短列表选择执行器，给出任务和工作区，用默认设置完成一次可验证的 Builder 工作。需要控制模型、思考强度或会话时，它能查看依据、显式指定，提前得到可操作的拒绝原因。外部 Planner 交回计划、复审返工或额度恢复后，执行条件仍然一致。

**开发顺序**　先修 CSM 自身的检查、路径和恢复，再用 CEPP v2 的一个可选方法描述模型与思考参数，最后让接入流程产出可直接使用的说明并做无提示验收。现有 Eino 图继续负责工作流和中断恢复。暂缓角色间动态分派、多个 Builder 并行、模型路由、自动换供应商、可视化侧边栏和新编排语义。

| 交付节点 | 宿主能得到什么 | 仍需注意 |
| --- | --- | --- |
| P0–P2，启动前检查 | 用实际生效的参数检查选中的执行器，直接定位工作区和状态目录冲突 | 旧适配器可能只能报告“策略不兼容”。此时应拒绝，不能猜测并删掉 effort |
| P3，恢复可靠 | 外部 Planner 交接和限额恢复使用原运行的策略与代理，失败保留暂停状态 | 复用 Eino 中断机制。无人值守唤醒依赖宿主获得可信信号 |
| P4–P5，默认设置可直接使用 | 已登记的适配器能解释模型和思考参数，CSM 可据此省略明确不支持的全局 effort | 现有 Hermes 插件需要交付新版适配器并重新绑定。只更新 CSM 不能让旧插件自动获得声明 |
| P6，发布验收 | 新宿主仅凭公开说明完成任务、核对产物、解释失败并恢复 | 真实验收和受控测试分别记录，避免用环境通过代替业务结果 |

> 本文第 1 节记录已观察的事实。其余各节是拟议设计，命令中的新增选项尚未发布。真实执行样本来自已有运行记录，本次调查只运行了本地检查、离线复现和自动化测试。

## 1. 调查结论与证据

### 1.1 同一台机器上的四次运行

本机 `csm version` 与仓库 HEAD 一致，CEPP v2、manifest 2、storage 12、skill protocol m01.4、graph `csm-m01.4-v1`。安装了真实插件 Hermes 0.1.0、Codex 0.2.0 和内置模拟执行器 fake。调查时两个真实插件的环境验证记录均为 `valid/live`。

| 入口和已存策略 | 结果 | 能下的结论 |
| --- | --- | --- |
| 标准 CSM，Hermes，继承 `effort=high`，`workspace-write`，新会话 | Builder 报 `policy_unsupported`，未调用模型 | 该版本插件拒绝所有非空 effort。报错笼统提到了隔离、会话和模型，掩盖了实际冲突字段 |
| 项目包装入口，Hermes，effort 为空，direct 工作区包含状态目录 | Builder 报 `env_error`，隔离目录重叠，未调用模型 | 换入口绕开了默认值冲突，又引入独立的目录布局冲突 |
| 标准 CSM，Hermes，显式清空 effort，状态目录与工作区分开 | 已完成，命令验证通过 | 现有适配器在该组合下可以完成真实 Builder 任务 |
| 标准 CSM，Codex，`gpt-6-luna`、`medium` | 已完成，命令验证通过 | 有一个实际可用的模型组合，不能由此推断账号的完整模型清单 |

后两次是分开的 direct 运行，采用模拟 Planner、模拟 Reviewer、真实 Builder 和命令 Verifier。首个任务写入 README，后一个任务生成并核对摘要。尚未由这些证据覆盖的路径包括外部 Planner 的跨进程恢复、默认 worktree 和真实额度耗尽。两次失败无法归因于某个宿主模型的操作水平。

插件实现位于仓库外的 `$HOME/.csm/plugin-src/`。Hermes 的 `main.go` 中 `model`、`policy`、`CheckReadiness` 和 `Preflight` 显示，适配器固定使用 `deepseek-flash`，读取选定凭据文件中的 DeepSeek 配置，仅允许新会话。空的 `unsupported_policies` 不能代表任意参数都可用。Codex 的 `handler.go`、`appserver.go` 和 `execute.go` 显示，模型和 effort 分别送给线程和回合，支持继续会话和额度暂停，未声明中断回合恢复。这些是特定版本的适配器事实，禁止写成 CSM 内部的厂商分支。

两者的默认认证方式均为 `auth_file`，本机检查显示本地前提满足。两次成功运行都直接选择了执行器。已有 [ResolveAuth](../../../internal/executor/registry/registry.go) 能使用插件声明的默认认证文件提示，无需为每次使用创建临时实例。个人配置目录维持只读，标准流程不启用原生凭据回写。

### 1.2 源码定位

| 环节 | 当前实现与缺口 | 改动入口 |
| --- | --- | --- |
| 发现 | 插件列表静态验入口并带完整 manifest。inspect 会做本地检查，`supported_flags` 混合了策略选项与 check 的语法，Hermes 的结果含 effort，实际 check 不接受该选项 | [commands.go](../../../internal/cli/commands.go) 的 `executorPolicyFlags`、[executors.go](../../../internal/cli/executors.go) 的 `inspectExecutor`、`runExecutors` |
| 默认值 | `readinessRequest` 不合并全局 model 和 effort。实例检查使用实例自身的策略。run 经 `configureBuilder` 补全全局策略和默认安全要求，再应用显式覆盖等规则。插件 JSON 另有独立合并路径 | [instances.go](../../../internal/cli/instances.go) 的 `checkInstance`、`configureBuilder`、`applyExecutorPolicyFlags` 和 [config.go](../../../internal/cli/config.go) |
| 验证范围 | 离线、真实验收和实际任务使用不同输入。环境凭证绑定 manifest、入口、CLI 身份、有效插件配置和认证选择，未绑定具体 model、effort、工作区或本次资源 | [verifications.go](../../../internal/executor/pluginhost/verifications.go) 的 `NewVerificationBinding`、[plugins.go](../../../internal/cli/plugins.go) 的 `verifyBuilderEnvironment`、[acceptance.go](../../../internal/executor/acceptance/acceptance.go) |
| 启动 | `run/prepare` 确认配置和认证，未接收完整策略。`readiness/check` 可以传策略与资源，真实插件的 readiness 禁用 fixture preflight。实际 `execute/preflight` 在 Builder 内完成，此时已创建 run | [adapter.go](../../../internal/executor/pluginhost/adapter.go)、[builder.go](../../../internal/roleadapter/builder.go) 和 [cli.go](../../../internal/cli/cli.go) |
| 隔离 | 资源装配和 worktree 创建依赖 run。分配步骤时才检查会话、配置、制品目录与工作区的关系，部分目录已创建。发起执行时再按插件保护路径校验 | [assembly.go](../../../internal/instance/assembly.go)、[worktree.go](../../../internal/cli/worktree.go)、[store.go](../../../internal/storage/store.go) 的 `AllocateStepForSession`、[policy.go](../../../internal/executor/policy.go)、[execute.go](../../../internal/executor/pluginhost/execute.go) |
| 恢复 | 初次 run 用 `proxyExecutor` 包装 Execute。resume 从快照重建执行器，缺少同等代理注入。Builder 摘要已覆盖策略、认证选择、插件、CLI 和资源，未覆盖这个传输条件 | [cli.go](../../../internal/cli/cli.go) 的 `resumeWorkflow`、`proxyExecutor.Execute` 和 [store.go](../../../internal/storage/store.go) 的 `builderSnapshotDigest` |
| 编排 | Eino 已编译 Planner、Builder、Verifier、Reviewer、Finalize 和既有分支。角色适配层负责 Builder 启动，检查点负责恢复 | [engine.go](https://github.com/GilbertXD/CSM/blob/e6422275ea64c70146ff70d72ffe99f6d005ee0a/internal/orchestration/engine.go)、[checkpoint.go](https://github.com/GilbertXD/CSM/blob/e6422275ea64c70146ff70d72ffe99f6d005ee0a/internal/orchestration/checkpoint.go)、[架构说明](../../architecture.md) |

### 1.3 本轮新做的离线复现

通过 Go overlay 在仓库外临时加入测试，使用 `RunWithRegistry`、现有 dummy 注册项和记录策略的 Executor。临时 HOME、配置、插件、实例、工作区和状态目录彼此隔离。设置全局 `default_model=test-model`、`default_effort=high` 和回环 HTTPS 代理。实际观测如下。

| 动作 | 观测值 |
| --- | --- |
| `executors check` 和不带实例策略的 `instances check` | 两者退出 0，注册项收到的 model、effort 均为空 |
| 给 `executors check` 加 `--effort=high` | 退出 1，`invalid_arguments` |
| 常规直接执行 | Execute 收到 `test-model / high` 和代理 |
| 显式 `--builder-model= --builder-effort=` | Execute 收到两个空值，代理仍在 |
| `--planner-mode external` 后 `resume --plan-json` | 先退出 10，恢复后退出 0。Execute 收到原 model 和 effort，代理缺失 |
| 将 direct 工作区改为状态目录的祖先 | 退出 1，在 Builder 阶段报告目录重叠 |
| 通过原 Go SDK 的 `ServeIO` 发送未实现的 `policy/describe` | 匹配请求 ID 的 JSON-RPC 错误 `-32601` |

代理缺失复现在 CSM 到执行器的调用边界，尚无证据表明它导致了上面的两次真实失败。基线命令 `go test -count=1 ./...` 在主模块与 `sdk/go` 分别通过，覆盖 17 和 7 个有测试的包。以上复现需要转成永久回归测试。

## 2. 宿主应看到的使用方式

### 2.1 谁负责什么

| 参与方 | 负责 | 边界 |
| --- | --- | --- |
| 接入程序和接入时的宿主 | 程序提取已有证据，宿主只研究缺失项，把适用任务、参数约束和依据随适配器保存 | 研究结果须能定位到版本、帮助、源码或受控测试。主观建议不授予权限 |
| 使用时的宿主或 Planner | 选择执行器或实例、任务、工作区、验收要求。按需查看详情或指定覆盖 | 默认无需阅读 manifest、猜测 CLI 参数、创建临时实例或切换专用入口 |
| CSM | 解析有效策略，验证本地条件与隔离要求，固定实际输入，生成诊断，恢复同一运行 | 不猜供应商支持列表，不根据价格或失败自动换模型 |
| 适配器 | 描述本版本能表达的参数及约束，映射到目标 CLI，执行前复核，区分参数拒绝和上游拒绝 | 目标 CLI 有某项功能，只有适配器实际接通并验证后才能声明支持 |
| 目标 CLI 和服务端 | 处理真实请求，决定账号权限、模型可用性与额度 | 本地验证无法保证下一次请求成功 |

当前 `--builder-executor` 或 `--builder-instance` 在启动前选定。外部 Planner 回传既有计划格式，不能借此替换已固定的 Builder。任务分配由调用 CSM 的宿主完成。

### 2.2 推荐接口与使用成本

下列选项为设计示例。真实执行器示例假定工作区是有已提交 HEAD 的 Git 仓库，运行时使用默认 worktree。

```sh
# 平时只读简表，选好后可以直接运行
csm executors list --brief
csm run --builder-executor hermes --workspace "$PWD" --task "给 README 补一段本地启动说明"

# 需要时才查看约束或预演，同一组参数去掉 --dry-run 即可执行
csm executors inspect codex --refresh-policy
csm run --dry-run --builder-executor codex --workspace "$PWD" \
  --builder-model gpt-6-luna --builder-effort medium --task "检查启动说明并补验证步骤"

# 已保存的偏好使用现有实例
csm run --dry-run --builder-instance dev --workspace "$PWD" --task "修复失败的单测"
```

| 层次 | 输入输出约定 | 成本与副作用 |
| --- | --- | --- |
| `executors list --brief` | 名称、模拟标记、适用任务短句、主要限制、最近证据状态。可显示已记录的相对成本提示及来源，缺证据时省略。保持原 list 格式 | 静态读取，零插件进程、零目标 CLI 进程、零模型请求。历史记录只显示“上次验证”，不承诺当前 ready |
| `executors inspect` | 保留现有本地检查，按字段显示参数约束、默认值、来源、证据范围、未知项。用 `--refresh-policy` 请求一次本地刷新 | 仅选中项，允许受限的本地控制调用，不发送模型请求，不遍历账号模型 |
| `executors check`、`instances check` | 同一解析器输出本地前置条件、策略结论、认证前提和独立的环境验证状态。新增与 run 对应的无前缀策略选项 | 默认本地检查。既有显式 `--live-auth` 仍单列，禁止普通工作流自动触发 |
| `run --dry-run` | 复用 run 的全部相关参数，给出合并结果、字段来源、被忽略的偏好、确定阻塞项、待实际启动验证项 | 不调用执行方法、模型、Verifier 或 Eino，不建 run、实例快照、分支、worktree、会话或审批记录，允许受控的短命插件临时目录 |
| `run` 和 `resume` | run 内置同一检查，宿主无需先发一次预演。resume 使用原运行快照，再检查当前可用性 | 只在既有 Builder 执行边界发生真实任务请求。无额外探测回合 |

`check` 在没有任务、资源或工作区输入时明确返回未检查范围。环境尚未验收时仍允许接入流程做本地检查，正常 run 和完整预演按现有准入条件阻断。保留现有 `verify` 的独立受控环境与 G1–G8 语义，复用配置、认证解析和共用校验，标出 fixture 覆盖项。环境验证通过、策略可表达、某组合真实使用成功分别展示。

### 2.3 策略合并和报错规则

优先复用已有实例保存每个 Executor 的常用偏好。第一版不增加新的全局供应商配置表。以下按每个字段独立判断，保留未指定、显式清空和显式值三种输入。

1. 先锁定执行器、实例身份与认证选择。插件配置保持现有 JSON 合并顺序，从低到高为插件默认、全局配置中该执行器的对象、实例的 `executor_config`、`--executor-config`。model 和 effort 属于执行策略，禁止塞入厂商配置来绕过校验。
2. model 和 effort 从高到低采用本次显式参数、实例的非空设定、全局默认、适配器原生默认。显式空值终止继承，表示不向 CLI 发送覆盖。现有实例格式中的空字符串继续表示未设，避免改变旧实例语义。
3. 本次或实例明确要求的值超出已知范围，直接拒绝。固定模型与显式同名模型兼容。全局 effort 在已确认完全不支持或目标模型明确不支持该值时可省略，必须返回来源和原因。全局模型与已知范围冲突时阻断并给出显式选择或清空方式，避免无意切换付费模型。缺省且无法获知实际原生模型时显示 `native_default`，不伪造模型 ID。
4. 清单不完整时，未列出的值为 `unknown`。保留传参并经过适配器本地校验，接受时标为未实测，拒绝时给出已知原因。不得用字符串相似度把“gpt-6 luna”改写成模型 ID。提示可用已知 ID，由调用方选择。
5. 安全要求、认证、网络、会话和资源走现有强制校验。默认安全边界仍是下限。不能自动降低隔离、启用网络、改审批模式、忽略必需资源或把要求 continue 的请求改为 new。首次调用无可继续会话应在启动前指出。额度和崩溃恢复遵循原有强制新会话规则。
6. 暂停后不重新合并全局或实例偏好。保持原插件、CLI、认证选择、资源、策略和传输条件。仅采纳当前恢复协议明确允许的输入。

拟议预演结果的核心字段如下。预演成功只代表本地已知条件通过。预演失败沿用退出码 1 和既有外层错误码，成功为 0，恢复沿用现有退出码。

```json
{
  "mode": "dry_run",
  "ok": true,
  "executor": "hermes",
  "effective": {
    "model": {"value": "deepseek-flash", "source": "adapter_fixed"},
    "effort": {"value": null, "source": "omitted"}
  },
  "warnings": [
    {"field": "effort", "source": "global.default_effort", "reason": "unsupported", "requested": "high"}
  ],
  "unchecked": ["account_model_access", "quota", "runtime_tool_access"]
}
```

同一输入改为显式 `--builder-effort high` 时，返回 `policy_unsupported`，字段 `effort`，来源 `flag`，原因 `unsupported`，修复建议为移除该覆盖或选择支持此选项的执行器。目录冲突沿用 `env_error`，补充 `reason=path_overlap`、路径角色、冲突关系和 `--state-dir` 建议。缺失凭据仅报告所缺的配置项及修复入口。输出采取字段白名单，不回显凭据、代理内容、原始环境或插件的自由格式敏感消息。

## 3. 按可独立验收的改动拆分

### P0　先建立会失败的回归用例

**交付**　在 [CLI 测试](../../../internal/cli/cli_test.go) 附近增加表驱动测试，通过注入注册项捕获 Check、Prepare、Preflight、Execute 的入参及调用次数。用独立进程的 CEPP 测试插件再覆盖一次真实编解码，避免只验证 Go 对象。

- 构造三个与厂商无关的适配器。A 固定模型、拒绝 effort、仅新会话。B 允许多个模型、每个模型有不同 effort、可额度暂停。C 不实现新协议，透传未知模型。
- 固定第 1.3 节的输入，分别断言现有差异。每项修复提交将预期切换为目标行为。阻断用例同时检查调用次数、退出码、工作区内容、run 列表、分支、会话和验证记录。
- 增加同一配置下 `executors check`、`instances check`、未命名 run、命名实例 run、外部 Planner 恢复的输入对照。执行前后都检查 stdout、stderr、快照和诊断中没有测试凭据。

**完成条件**　两个历史失败均能在临时目录中触发，代理差异能在完全离线环境下稳定复现。新增测试无需安装任何真实 CLI。

### P1　统一配置解析和本地检查

**依赖**　P0。先完成现有 v2 能力范围的闭环。

1. 在 `internal/cli` 提取共同解析入口，建议文件 `resolve.go`。输入包含注册项、配置来源、可选实例、保留是否显式传值的策略覆盖、认证、资源声明、工作区和用途。输出包含归一化配置、有效策略、各字段来源、所需检查和结构化诊断。实际凭据与代理值只在受控启动边界使用。
2. 将解析分成纯合并和有界本地检查。沿用 `executorConfig`、`ResolveAuth`、`prepareExecutorRun`、`ValidatePolicy`、`ValidateSecurityDefaults`、`pinBuilderVersion` 和现有环境凭证校验。保持身份检查，包括命名实例不能被其他认证选择覆盖。把注册项策略校验覆盖到未命名 run。
3. `executors check`、`instances check` 复用 `executorPolicyFlags("")`，run 保持现有 `builder-` 前缀和无前缀公共安全开关。由 CommandSpec 构造每个命令的合法参数，原 `supported_flags` 保留兼容并标注为通用语法。新增按命令分组的参数信息，与适配器支持范围分开展示。
4. 把最终策略和已知资源交给 `readiness/check`。保留 readiness 本地语义，不把 `--preflight` 包装成真实执行承诺。verify 和 live-auth 在合并后明确覆盖各自的 fixture、安全预算和时限，记录这些差异，普通 check 不能触发两者。
5. 对同一次调用中的相同配置、版本与身份检查复用已有证据。保留入口摘要、目标 CLI 身份和执行前复核。旧插件只返回通用 policy 失败时标注“适配器未细分原因”，不依据英文报错猜字段。此时已能在启动前拦下不兼容策略，自动处理明确不支持的全局偏好在 P4 完成。

**完成条件**　同一上下文的模型、effort、认证选择和资源在检查、预演与实际调用可比且一致。全局值、显式空值、实例优先和安全下限均有用例。原有 CLI 帮助与参数审计通过。

### P2　统一预演与运行入口，提前识别目录冲突

**依赖**　P1。

1. 在 [run 调度](../../../internal/cli/cli.go) 中，先解析绝对工作区、Git 状态、执行模式、状态根目录、候选 run ID、资源输入及策略。把预演判断放在会创建 run 或修改状态的步骤前，包括清理遗留认证、创建工作树、装配写入、启动引擎。预演不占用 run ID，真实运行在 ID 冲突重选后重算路径。
2. 从 storage 和 workspace 抽出纯路径计算，让预演与实际分配共用。计算最终工作区、实例配置、会话和制品目录，包含命名实例、已有会话和新会话分支。不存在的后缀从最近的真实祖先解析，检查符号链接、路径分量、双向包含、相等、受保护路径和隔离认证目录，禁止只做字符串前缀比较。
3. direct 模式的 `workspace/project` 与 `workspace/project/runs/…` 冲突。worktree 模式下 run 内的 checkout 和会话目录可能互为兄弟，不能简单封禁整个状态根。默认保留已提交 HEAD 的 Git worktree 规则。无 Git 时给出显式 direct 的选项和影响，不改写模式或自行迁移目录。
4. 将 `AssembleRun` 的冲突、资源类型和能力检查提取为可复用的只读步骤。无法在真实文件存在前判定的检查列入 `deferred_checks`。完成装配后校验真实摘要、权限和路径，继续使用原有 Builder 的 `VerifyBinaries`、`Preflight`、分配步骤以及 pluginhost 启动检查，防止预演后文件被替换。
5. 不强行对未创建的 worktree 调用需要真实工作区的插件方法。区分当前仓库上的本地证据和最终 checkout 上的复核。路径、配置等确定性错误在 `CreateRun` 前失败。落盘后的新错误按原有审计和清理路径处理。

**完成条件**　`run --dry-run` 与 run 的确定性阻断原因相同。预演不产生运行状态或 Git 引用。direct 重叠、近似前缀、符号链接、相邻 worktree 和预演后改变路径均有测试。预演成功不得绕过正式执行时的校验。

### P3　把中断恢复列入首次发布条件

**依赖**　P0 即可并行设计，合入时复用 P1 的执行器构造和 P2 的路径复核。此项优先于新增协议。

1. 统一首次启动、外部计划返回、复审返工、重新规划和额度恢复时的执行器构造。用同一入口在最终 Execute 边界注入受控代理。使用已校验的 `ProxyConfig` 白名单，区分“明确无代理”和“旧记录缺失”。不继承外层进程的整套环境，不允许插件自行扩大网络权限。
2. 建议新运行使用 storage 13。在私有 run 元数据中保存经校验的非凭据传输快照，包含代理选择和无代理项，纳入 `builderSnapshotDigest`。禁止用户信息、查询串、密钥和任意环境变量进入快照。对外查询和日志只展示是否启用、来源与一致性。保留认证选择引用，恢复时重新读取授权来源，禁止保存凭据副本到公开元数据。
3. 先实现 12/13 双版本读取与原版摘要校验，再切换新写入。12 的查询、清理、无 Builder 的结束操作继续可用，旧模拟用例不受影响。旧真实运行无法证明当初的代理，恢复执行前给出 `transport_unknown`，提供一次显式从指定旧配置确认传输设置的入口，仅提取 proxy，空对象表示明确无代理。确认与版本迁移在持锁且所有复核通过后原子提交，不能单独重写暂停记录或 Eino 检查点。
4. 在 `MarkRunning` 之前检查运行锁、残留进程、Git 所有权、插件与 CLI、环境验证、资源、认证前提、传输、会话和恢复输入。失败保留原 interrupt、checkpoint、预算、步骤序号、用量和恢复计数。锁竞争或重复提交同一 interrupt 最多允许一次执行。
5. 保留 `paused_limit`、退出 10 和 `--resume-build`。worktree 模式先留证并回滚，direct 模式明确无 Git 回滚。恢复强制新会话，保留原模型和策略。再次限额则发布新中断，禁止循环试探、重跑付费验收或切换模型。无暂停能力的适配器保持原失败语义。
6. 让已有宿主在无人值守时保存 run ID、状态目录和 interrupt ID。仅在已有明确恢复时间或宿主得到可信额度恢复信号且已获重试授权时，由宿主重新读取状态并对仍匹配的中断尝试一次恢复。没有可靠信号时保持暂停，不能把“约 12 点”当成服务端确认。当前 CEPP 错误和工作流中断缺少统一的重置时间字段，本阶段不增加后台调度器，也不承诺 CSM 自行唤醒。
7. 单独覆盖 approve 和 abort。现有文档称跳过版本探测，但带插件快照时 `!nonBuilder || !req.BuilderPlugin.IsZero()` 仍会进入版本验证。先用真实协议测试插件锁定行为，目标是终止或纯批准无需启动目标 CLI、检查额度或恢复代理，同时保留运行完整性与 Git 校验。若某路径可能再次进入 Builder，则必须走完整复核。

**完成条件**　同一传输配置在初次执行和所有触发 Builder 的恢复路径等价。暂停后修改全局模型或代理不会污染已固定的新运行。用旧版生成的真实格式样本覆盖查询、拒绝、迁移、恢复、崩溃恢复与回退。只有通过这些用例才允许切换写入版本。

### P4　扩展 CEPP v2，让参数约束可查询

**依赖**　P1 的统一输入和 P0 的兼容性夹具。可以与 P2、P3 分开开发。对外启用前先通过兼容矩阵。

现有 [Policy 和 Capabilities](../../../sdk/go/cepp/types.go) 已能传 model、effort、隔离要求和会话等信息，缺失的是适配器可接受的取值、组合及证据范围。`ConfigSchema` 描述插件自身配置，`unsupported_policies` 是字符串列表，均不适合作为可执行的模型选择规则。[编解码器](../../../sdk/go/cepp/codec.go) 严格拒绝未知成员，[握手](../../../internal/executor/pluginhost/control.go) 还比较 manifest 和返回元数据。直接往旧结构加字段会影响旧宿主。

**建议只新增一个可选的只读方法 `policy/describe`**。保留原 CEPP v2 版本、manifest、握手、`run/prepare` 和 `execute/run` 的线格式。第一版不引入通用约束表达式、额外协商服务或完整模型目录 API。

| 部分 | 最小契约 |
| --- | --- |
| 请求 | 归一化的插件配置、已核验的目标 CLI 版本、认证模式。宿主自己绑定二进制与认证选择摘要。无任务正文、原始凭据、代理值或用户配置全文 |
| 模型 | `mode` 可取 `fixed`、`enum`、`passthrough`、`unsupported`、`unknown`。固定值必须唯一，枚举是封闭集合，透传时列举的 ID 只作样例 |
| 思考强度 | 默认一条相同结构的规则，允许按精确模型 ID 覆盖。区分不支持、可透传、有限集合、未知和不提供覆盖时的默认行为 |
| 证据 | 适配器仅报告自身声明、帮助或本地枚举来源。真实成功、失败时间和验证范围由宿主根据观察记录，插件不能自授 live 验证 |
| 其他能力 | 继续使用已有 Capabilities、SecurityDefaults、AuthContract、EnvironmentContract。新方法无权放宽旧声明或更改安全策略 |

一个固定模型适配器的示例结果如下。

```json
{
  "model": {"mode": "fixed", "values": ["deepseek-flash"]},
  "effort": {"mode": "unsupported", "values": []},
  "effort_by_model": {},
  "source": "adapter"
}
```

实施要点如下。

1. 在 [SDK 服务端](../../../sdk/go/plugin/serve.go) 参照 `FixtureProvider` 新增可选 `PolicyDescriber` 接口，保持旧 Handler 可编译。更新 [CEPP 规范](../../cepp-v2.md)、SDK 示例、registry 可选钩子、pluginhost 控制响应校验和一致性测试。
2. 保持控制帧 256 KiB 上限和现有超时。校验必需字段、未知字段、枚举重复、空值、模型关联、固定值与默认值矛盾、长度与数量。不得把插件返回文本拼入命令或当宿主指令执行。
3. 将 `exchangeControl` 的 RPC 错误改为可判别类型。仅当响应 ID、错误结构、帧结束和进程退出均正常，且方法返回标准 `-32601` 时认定未实现。超时、乱码、错误 ID、额外输出、非零退出不得转成“不支持”。旧 SDK 已实测返回正确的 `-32601`，第三方实现仍须测试。
4. 接入阶段和显式刷新时读取描述。对尚未登记的新旧插件，普通运行保持现有 v2 本地校验路径，能力标为未知，不强迫全部第三方插件理解新 RPC。若已登记支持却无法重新取得可信描述，阻止依赖该描述的自动调整，给出修复原因。新插件仍必须在 readiness、preflight、execute 内独立校验同一要求。
5. 将有效声明与插件安装身份、目标 CLI 路径和摘要、版本、归一化插件配置摘要、认证选择摘要绑定。优先复用现有 binding 构造，另存受保护的本地描述记录，与正式环境验证分开。对同一绑定只在 stage、发布或显式刷新时更新，原子写入并检查完整性。普通列表只读。选中后发现版本、选择或摘要漂移时标为过期，停止使用旧规则，要求本地刷新，不能自动发起付费验收。
6. 账号权限、余额和服务端模型目录会变化。历史实测记录带时间和具体参数，不能覆盖适配器硬约束，不能当作永久授权。仅切换未改变绑定的 model 或 effort 不触发新一轮 G1–G8。插件入口真正升级会改变绑定，按既有流程重新验证。

**兼容矩阵**　旧宿主配新插件仍走原方法。新宿主配旧插件运行走原路径，显式探测收到 `-32601` 时返回未知。新宿主配新插件按声明校验。非标准第三方旧插件应保留原调用路径并报告探测失败。恶意或损坏响应必须明确拒绝，缓存不能扩大权限。任何要求修改旧握手或执行帧的变化另立协议升级议题。

**完成条件**　对 A 自动省略不支持的全局 effort 并给出解释，显式要求仍拒绝。B 可按模型限制 effort。C 的能力保持未知且原路径可用。测试覆盖旧 SDK 二进制或锁定版本夹具，不能只用新 SDK 模拟旧实现。

### P5　把接入成果转成宿主可直接使用的说明

**依赖**　P1、P2、P4。发布前合入 P3 的兼容处理。

- **通用接入程序**　沿用 [onboard.py](../../../skills/csm-expand/scripts/onboard.py) 的 `discover → stage → accept → publish`。发现时只读已装 CLI、版本、现有实例、已有验证和本地配置存在性。按需读本地 help、schema 或适配器源码，存在歧义才由接入宿主研究。配置缺失时指出缺失的选择、变量或登录状态，停止对应接入，禁止自动填密钥、切模型或修改个人配置。
- **stage**　先记录已支持的模型选择方式、effort、会话和工具边界，复用现有 manifest 的简短 summary 写明适用工作，以结构化约束生成主要限制。把描述摘要、策略来源、目标配置和隔离选择纳入离线凭证。scratch store 只复制目标所需配置，不泄露其他插件配置。增加一次默认策略预演，允许明确显示“尚未获得 live 环境验证”，其余阻断必须在付费前处理。
- **accept / publish**　保留运行前独占占位、崩溃后禁止自动重发的机制。受控验收与任务验收分列。发布前比对选择与描述摘要，发布后针对正式配置再做一次无模型预演。已安装且验证有效的插件走维护或本地刷新路径，接入流程不擅自升级。插件变更影响绑定时单独预算真实验收。
- **日常使用**　更新 [使用说明](../../../skills/csm/SKILL.md)、[接入说明](../../../skills/csm-expand/SKILL.md) 和 [维护说明](../../../skills/csm-maintain/SKILL.md)。主流程只要求简表选型和标准 run。无法满足显式要求或需要审计时再用 inspect 和预演。提示信息限定为短描述与已知限制，缺少成本或质量证据时不生成排名。
- **仓库外插件**　Hermes 如实声明固定 DeepSeek 模型和不接受 effort，细分认证、策略、会话与资源错误。Codex 如实声明已实现的模型和 effort 透传，有本地证据时才列举组合。两者都从同一规则生成描述与本地校验，分别打包、测试、版本化。仓库内用参考插件和匿名夹具复现，禁止依赖开发机的私有插件目录。

**完成条件**　新的第三方测试插件只需实现标准接口和接入流程，CSM 核心、宿主日常说明与 Planner 提示都无需增加厂商专用分支。首次接入与后续使用的请求次数能从测试日志中独立核对。

### P6　验收宿主能否独立用起来

**依赖**　P1 至 P5。先通过离线矩阵，再开展限制成本的真实验收。

| 编号 | 验收方式 | 必须观察到的结果 |
| --- | --- | --- |
| T01 发现 | 为列表、帮助和版本命令安装计数入口，含损坏插件 | 正常项仍可发现，损坏项有单独诊断，插件和目标 CLI 启动计数都为 0 |
| T02 策略 | 对 A、B、C 遍历默认、实例、显式、清空、未知、禁用和模型组合 | 同一输入的生效值与来源一致，显式冲突在模型调用前阻断，透传不虚报已验证 |
| T03 认证 | 文件缺失、变量为空、选择错误、凭据轮换、绑定过期 | 区分本地缺失、过期、账号拒绝和额度耗尽。无秘密进入输出或缓存，不自动重新验收 |
| T04 装配 | 覆盖指令、规则、技能、MCP、会话、输出格式和资源冲突 | 必需能力缺失可提前定位。已支持的资源按摘要固定，替换后拒绝执行 |
| T05 隔离 | direct、默认 worktree、嵌套和符号链接、非 Git 工作区、缺少宿主隔离能力的平台 | 合法相邻目录放行，冲突有路径角色与修复建议，无静默降级或提前创建 run |
| T06 权限 | 使用合成 HOME 和凭据，分别从适配器与目标工具尝试写个人配置 | 要求只读的个人配置目录包括 `~/.codex`，受控写入必须被拒绝。证据来自权限执行和合成测试，不以用户目录前后差异归因。回环代理端口共享的限制要明确披露 |
| T07 恢复 | 外部 Planner、review revise/replan、额度暂停，跨进程修改当前配置，重复提交中断 | 固定策略、代理、插件和 CLI 一致。恢复前校验失败不消耗中断，成功路径每个中断只交付一次 |
| T08 额度与崩溃 | 模拟两次限额、一次恢复成功、客户端在分配前后分别崩溃 | 两次限额间无自动付费重放。恢复后使用新会话，计数与证据保留。有副作用可能时不得回退到可自动重放的暂停状态 |
| T09 兼容 | 新旧 SDK 与宿主组合、第三方异常帧、描述篡改、旧状态样本 | 新旧组合结果可解释。旧暂停可读可恢复，错误响应不提升能力或验证状态 |
| T10 成本 | 记录发现、检查、预演、启动、接入失败重入的调用计数 | 普通发现、刷新、检查和预演均为 0 模型请求。已验收实例执行前不追加模型探测，重复 accept 不重发 |
| T11 独立使用 | 全新宿主只拿任务、公开使用说明和标准 CSM 入口 | 无私有环境提示、专用包装命令、源码搜索、试错清空参数或临时改配置，能完成并展示验证证据 |

**真实验收脚本的边界**

1. 在专用临时 Git 仓库创建基础提交，状态目录位于仓库外。保留会触发旧问题的全局 `default_effort=high`。先执行两次不收费的负例，分别要求 A 不支持的显式 effort、给 direct 工作区指定重叠目录。要求精确指出原因，无任何 Builder 调用。
2. 第一位独立宿主只收到“使用已配置的 Hermes 给 README 加一行可核验的文本”。要求默认策略、标准入口和工作树交付，命令验证器核对文件。运行报告须能解释全局 effort 的处理和固定模型来源。
3. 第二位独立宿主只收到“用 Codex 的 gpt-6-luna、medium 为指定文件生成摘要并核对”。用外部 Planner 中断再返回计划，让首次真实 Builder 调用发生在恢复后。用独立命令核对结果，记录代理是否一致。两次运行分别验收，之间不依赖自动任务传递。
4. 前述任务各预算一次正常 Builder 尝试，关闭额外环境、协议和返工重试。一个 Builder 尝试可能包含多次供应商请求，若适配器无法保证请求硬上限，报告中必须说明。真实插件升级所需的环境验收另计。遇到限额或不确定提交状态时保存证据，不自动重放。无须人为耗尽真实额度，额度路径以受控夹具为主要验收手段。
5. 记录 CSM 版本、插件和 CLI 身份摘要、策略来源、工作区模式、预演结论、步骤与中断 ID、Verifier 证据、最终 diff、请求和用量的已知范围。保存脱敏结果，原始私有日志不进仓库。分别报告环境通过、真实任务通过、跨进程恢复通过与尚未实测的组合。

## 4. 合入、版本和回退

| 合入顺序 | 交付物 | 放行条件 |
| --- | --- | --- |
| 1 · P0 + P1 | 回归用例、统一策略解析、命令帮助和诊断 | T02、T03 的现有协议用例通过，已有实例与命令行为有兼容性说明 |
| 2 · P2 | 路径计算、资源预检查、预演与正式启动共用检查 | T04–T06 通过，已知输入冲突不创建失败 run |
| 3 · P3 | 统一启动和恢复、旧状态读取、传输快照、迁移测试 | T07–T09 的状态部分通过。此时可独立发布核心修复，不宣称旧插件已有完整能力描述 |
| 4 · P4 | CEPP 可选方法、SDK、参考插件、兼容和缓存测试 | T02、T09 的跨版本与字段约束通过，不改变现有图或 G1–G8 |
| 5 · P5 + P6 | 简表、接入和维护文档、两份外部插件交付记录、无提示验收报告 | T01–T11 全部通过或明确列出未满足项。真实验收未做时只能标记离线通过 |

**版本联动**　[onboard.py](../../../skills/csm-expand/scripts/onboard.py) 和 [一致性测试](../../../internal/cli/skills_consistency_test.go) 当前直接匹配四个版本常量。更改 storage 或公开使用约定时，同批更新 `csm version`、[README](../../../README.md)、架构文档、接入脚本、安装包和三份使用说明。建议将首个采用新命令集合的使用协议标为 `m01.5`，在发布清单中列明支持的组合。现有图拓扑与检查点类型不变时保留 `csm-m01.4-v1`，实例格式保持 3。若改变图状态类型，必须先补旧检查点恢复测试并重新评估图版本。

**回退顺序**　先停止发布新适配器，保留已有暂停任务绑定的原插件、CLI 和宿主。描述缓存可废弃并重新就地获取，不能将旧描述套到新二进制上。新格式运行继续交给能读写该版本的宿主，旧版只处理兼容的运行。禁止通过手改摘要、降级状态文件或替换暂停任务插件来回退。升级前盘点各个已使用的状态目录，包含自定义 `--state-dir`，不能只检查当前持锁任务。

**开发验证命令**　以下是实现阶段的发布检查。本次基线调查只执行了两套非 race 测试及第 1.3 节复现。

```sh
go test -race -count=1 ./...
go vet ./...
(cd sdk/go && go test -race -count=1 ./... && go vet ./...)
out="$(mktemp -d)"
go build -o "$out/csm" ./cmd/csm
"$out/csm" version
"$out/csm" help --json executors check
```

优先扩展已有的 `TestRuntimeConfigPrecedenceAndRejection`、`TestConfiguredProxyReachesExecutorLaunchPolicy`、`TestCLIBuilderResumeRejectsChangedVersionBeforeMarkRunning`、`TestCrossProcessP7cUsageLimit`、`TestSkillDriverStagesAndReusesWithoutReplay`，并为真实协议插件补批准、终止和跨版本测试。每次合入都运行参数审计与使用说明一致性检查。

**最终判据**　换一个宿主或增加一个符合接口的新执行器，日常操作仍可沿用同一条标准命令。宿主有依据选择任务对象，能在必要时控制模型、思考强度和约束。CSM 能解释最终选择，提前拦截可确定的错误，跨中断保持执行条件，且不为发现能力重复消耗模型额度。
