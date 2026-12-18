# CSM Executor 稳定使用阶段开发报告

> **已归档**　历史验收记录。分支、配置和测试结论均以记录日期为准，现行行为见[架构说明](../../architecture.md)。

2026-12-13，上海时间。分支 `codex/executor-usability` 从 `main` 的 `c9ad429` 建立。交付范围以[原计划](../plans/executor-usability-plan.md)为准。未合并、未推送，未覆盖日常使用的 CSM、插件或个人 CLI 配置和认证。两份真实适配器仍在仓库外。

## 结果及适用范围

两份真实插件在独立插件库通过 G1–G8。两个无对话历史的宿主最终都用标准 CSM 入口拿到了通过命令验证、绑定 Git 提交的交付。首轮盲测有失败，下面保留每次失败的原因与成本。跨进程 Planner 恢复用真实 Codex 验证。两次连续限额、崩溃窗口和旧格式升级用可控进程测试覆盖，未人为消耗真实额度。

本机证据根目录为 `~/csm-test/usability`。下文的 `final/`、`production/`、`release/` 等路径相对该目录。原始日志、认证选择、代理值、运行状态、测试仓库与二进制均留在本机。报告只列可核对的结果和摘要。

| 项目 | 本次使用的版本 |
| --- | --- |
| CSM | Go 1.27.2，接入与首轮使用 `e46f51b`，修正后使用 `64706ea`，最后补充公开说明 `12555b5` |
| 接口 | CEPP v2，Skill `m01.5`，实例 3，运行存储新写 13，兼容 12 |
| Eino | 沿用 `csm-m01.4-v1`，图状态类型、拓扑、检查点及角色语义保持原样 |
| CLI 与适配器 | Hermes CLI 1.0.2 + 适配器 0.2.0，Codex CLI 0.171.0 + 适配器 0.3.0 |

## 阶段与设计审查

| 阶段 | 提交 | 实际变化 |
| --- | --- | --- |
| P0 | `f52e299` | 纳入原计划并固定三个回归场景。旧检查漏掉全局偏好，direct 目录冲突发现过晚，外部规划恢复丢失代理。 |
| P1 | `46996a8` | 共享检查与运行的字段解析、认证选择和本地准入。保留显式空值。未检查的账号权限、额度和工具能力单列。 |
| P2 | `38b34b8`、`b772ae3` | 预演与启动共用路径及资源摘要计算。先检查最终 checkout、会话、制品、认证与受保护目录，再预留 run。macOS 保护扩展到声明的宿主目录及子进程。 |
| P3 | `e317302` | 传输选择纳入私有快照和摘要。恢复前校验身份、认证、资源、会话和路径。纯批准与终止跳过 Builder 探测。旧状态确认和迁移随持锁状态切换一并提交。 |
| P4 | `39211bd` | CEPP 增加可选 `policy/describe`、Go SDK 接口及参考插件。原握手和执行帧不变。缓存按有效配置、认证选择、CLI、入口和 manifest 身份绑定，历史结果只供展示。 |
| P5 | `e46f51b` | 提供静态简表与按需刷新，更新文档、安装清单、三份 Skill 和接入程序。分开记录离线预演、受控验收、发布后预演。 |
| P6 | `2eed558`、`64706ea`、`12555b5` | 修复宽松插件允许从配置绕过策略的问题，补充验证命令格式、参数展开时机、基线与单次派发说明，重做独立验收。 |

**策略边界。** 每个字段依次使用本次显式值、实例偏好、全局默认、适配器证据或原生默认。已知不支持的全局 effort 可以省略并输出来源和原因。显式冲突和不兼容的全局模型会阻断。透传只说明参数能传入工具。插件未实现可选方法时保留未知状态和原调用路径，已有声明损坏或绑定失效时要求重新获取。描述不能授予真实执行权限。用户提供的执行器 JSON 顶层 `model`、`effort` 需迁到策略参数，原有运行快照不重写。

**执行边界。** 预演不创建 run、worktree、会话或检查点，不执行 Builder、Verifier 或图。最终目录权限、资源落盘复核和真实 preflight 仍在执行时检查。只有 Execute 接收允许的代理变量。恢复时不重新合并当前全局偏好。宿主只对外报告传输是否启用、来源和一致性。核心没有按厂商或模型名分派策略。原有强制保护的 `~/.codex` 被保留，其他保护来自通用声明。

## T01–T10 证据

下列自动化测试位于主模块或 SDK。标为夹具的结果限于对应输入条件。

| 编号 | 通过的检查与观察 |
| --- | --- |
| T01 | `TestCEPPProductionWorkflow` 用进程标记检查列表、简表、帮助和版本。损坏项有诊断，正常项可见，静态发现未启动插件或目标 CLI。 |
| T02 | `TestPolicySelection` 的 11 个组合覆盖固定、枚举、按模型限制、实例、显式覆盖与清空、未知插件。`TestUsabilityInputs` 对照检查、预检与实际执行。`TestExecutorConfigCannotOverridePolicy` 的四种绕过在修复前均复现，修复后拒绝。 |
| T03 | 认证、绑定及 `TestResumeRefusalPreservesCheckpoint` 等夹具覆盖前提缺失、认证选择、轮换、拒绝、过期和限额。失败不消费中断，错误绑定不能授权执行。未对真实账号做破坏性轮换。 |
| T04 | `TestCrossProcessP5InstanceSnapshotAndIsolation`、instance 装配、SDK 资源与验证器套件覆盖指令、规则、技能、MCP、会话、输出和摘要复核。未声明支持的能力仍然拒绝。 |
| T05 | `TestPreviewAndLaunchBoundaries`、workspace 与 isolation 测试覆盖 direct、worktree、无提交、祖先、符号链接及相邻路径。真实负例返回 `env_error/path_overlap`，提示更换状态目录。 |
| T06 | `TestHostSandboxProtectsCredentialsAcrossProcesses`、`TestDeclaredHomeBlocksAdapterAndTarget`、`TestHostNetworkScope` 在 macOS 合成 HOME 下验证写入拒绝、受控例外和网络范围。见 `T06.log`。 |
| T07 | `TestCEPPTransportResume` 跨进程改变配置，旧策略及代理仍生效。revise、replan、重复中断、批准与终止分别核对标记及游标。真实 Planner 路径见下。 |
| T08 | 同一 CEPP 夹具连续两次返回限额，旧中断被拒绝且状态不变，第三次用 `env-003` 成功。`TestCrossProcessP7cUsageLimit` 与 `TestCrossProcessP7cCrashRecovery` 核对分配边界，有副作用风险时禁止自动重放。 |
| T09 | 旧宿主运行新参考插件成功，见 `cepp/old-run.json`。旧 SDK 固定帧、新宿主、方法不存在、超时、畸形回应、缓存篡改及仓库外 SDK 消费者均有测试。用基线生成的 schema 12 样本另跑正常、终止、迁移前后崩溃和分配后崩溃五例，见 `final/recheck/migration.log`。 |
| T10 | `TestSkillDriverStagesAndReusesWithoutReplay` 计数显示普通发现、刷新、检查与预演无模型执行。接入夹具仅出现 new 和 continue 两个执行回合，独占占位、重复 accept 和发布后复用均未增加执行。真实任务各次派发单列。 |

真实负例在预演和正式入口均先于 Builder 被拦截。Hermes 显式 high 返回 `policy_unsupported`，定位到 `effort / flag / unsupported`。direct 工作区与状态目录重叠时拒绝创建 run。证据为 `final/{effort,layout}-{preview,run}.json`。修正后还用实际命令集复核两个成功任务的完整预演，策略均等于运行记录，未增加运行目录，见 `final/*-exact-preview.json`。

## 真实接入与 T11 独立宿主

按 `discover → stage → accept → publish` 分别接入。两者都复用已安装 CLI 和现有认证，使用独立状态根与插件库。保留全局 `default_effort=high`。Codex 环境验收在独立配置中指定 `gpt-6-luna`。使用阶段的共同配置没有全局模型。没有使用 Qwen4。

| 本机证据 | Hermes | Codex |
| --- | --- | --- |
| 能力 | 固定 deepseek-flash，不支持 effort，只新建会话 | 模型与 effort 透传，支持会话继续和额度暂停 |
| 真实环境 | G1–G8 全过，认证通过，1 个执行回合 | G1–G8 全过，认证通过，2 个执行回合 |
| CLI SHA-256 前 16 位 | `33c3e9108488b41c` | `fc8d77cf7585aded` |
| manifest SHA-256 前 16 位 | `865251699eb34b6a` | `78e8a12714060205` |
| 入口 SHA-256 前 16 位 | `b731409ca6989f64` | `647b0fa98e9c1f35` |
| 描述 SHA-256 前 16 位 | `d25515628b640763` | `48db07aa6f828397` |

源码位于 `adapters/{hermes,codex}`，独立包位于 `release/{hermes,codex}`，发布目标为 `production/plugins`。两者都做了独立构建、vet 和 race。Go 模块用本地 replace 指向本分支的 SDK，转移机器前需调整。每个目标的 `production/<name>/live.json` 和 `published-preview.json` 分别保存受控验收与发布后预演。没有重复 live 验收。

### 盲测方法与失败记录

用独立的 `codex exec --ephemeral` 子进程担任宿主，分别使用全新临时 CODEX_HOME 和仓库中的公开使用 Skill。宿主模型是 gpt-6-luna，Hermes 复验宿主为 low，最终 Codex 宿主为 medium。只传入自然语言任务、工作目录、执行器及验收和预算要求。宿主可自行使用标准 CLI，不提供实现文件、额外操作提示或 CSM 包装命令。宿主本身以当前用户权限运行，未限制其整个文件系统。Builder 另受 CSM 的工作区写入限制。所有宿主均已退出，临时认证副本随临时目录清除。

- 起初 zsh 启动文件把个人旧版 CSM 排在了 PATH 前面。停止两个宿主，确认没有派发，改用临时 ZDOTDIR，关闭宿主 shell 快照。未改用户启动文件。
- 首次 Hermes 运行 `ea645408ee485c7ed5ceea51ba380253` 执行一次。提交 `94bdfeaf` 正确追加了 `Offline routes are available.`。宿主验证脚本在变更后的 HEAD 上再次追加期望行，复现 exit 1。用原基线 `efded8b3` 比对通过。CSM 原结果保留为 `verify_rework_budget_exhausted`，没有重放。修正公开说明后，另建全新仓库和不同文本的独立验收任务，额外使用一次 Hermes Builder。
- 初次 Codex 宿主在本地参数被拒后自行写了摘要。该提交只存在于被隔离的 `workspaces/prelaunch-codex`，不计入交付。后续一次宿主把 shell 表达式在启动之前展开，导致验证参数变成常量。在外部 Planner 暂停时停止该宿主并终止 `067339161581765c8350bfe887fadd8d`。两次均无 Codex Builder。公开说明增加直接 argv 示例后，由新宿主独立执行。
- 复验中的本地参数错误由宿主自行修正，未清空模型、修改目标配置或切换执行器。通过不代表每个宿主都能一次写对 CLI 参数。上述失败说明应保留启动前检查和独立交付审计。

### 最终交付

| 证据 | Hermes 复验 | Codex 外部 Planner |
| --- | --- | --- |
| run / 分支 | `20d107f4943293c37d6031e456f0a540`，同名分支前缀 `csm/` | `notes-summary`，分支 `csm/notes-summary` |
| 生效选择 | `deepseek-flash` 源于 adapter_fixed，全局 high 因 unsupported 省略并告警 | `gpt-6-luna` 与 `medium` 均源于 flag |
| 中断与步骤 | 无外部中断，`step-001-hermes` | `081cba87-0cee-4465-8b9d-d8878ab058ca`，恢复后才分配 `step-001-codex` |
| 基线 → 交付 | `4b90798e` → `d11fd1fd1ab71c0a0965f1c4174375db0bafd021` | `39159807` → `0be852cee94377fb0547489a5a27e28e1e5a42fb` |
| 检查点与命令 | `cp-001 / verify-001`，grep 整行匹配 | `cp-001 / verify-001`，awk 行数及 3 项 grep |
| 验证报告 SHA-256 前 16 位 | `0f2026676fc13075` | `60e554863bbc077e` |
| Builder 用量 | 未提供，记录中的零值不能当作用量 | 输入 21,339，其中缓存 14,336，输出 130，共 21,469 tokens |

两个成功 run 都使用独立 worktree。环境重试、协议重试、验证返工、评审返工与重新规划预算全为零。两者的 `code_verified`、`git_commit_bound` 和 `worktree_clean` 均为 true，验证提交等于最终提交。工作流汇总的 `simulated=true` 包含了默认 mock Reviewer，Hermes 的 Planner 也为 mock。两个 Builder 均选择真实插件，两次验证都执行真实命令。Codex 外部计划只恢复一次，前后插件、CLI、策略和传输报告一致，私有代理快照与测试配置相等。这些证据不能证明每个网络包的实际路由。

下列两行分别是两个独立仓库的完整新增内容，均无删除。第一行追加到 README.md，第二行是新建的 SUMMARY.md。

```diff
+Pack a spare compass.
+All 12 walks finished offline using 18 MB of saved maps, and the team will next check battery drain on longer walks.
```

`final/audit.py` 通过 status、runs verification、runs diff、runs checkpoints 及独立 Git 查询复核报告哈希、CLI 与入口哈希、唯一文件、逐字节内容、分支提交、源 checkout 和 worktree。结果见 `final/audit.log`。两份最终宿主答复在 `final/host-hermes-confirm/answer.txt` 和 `final/host-codex/answer.txt`。

### 成本及限制

真实任务累计 **3 次 Builder**，包括失败的 Hermes 验证、另一次独立 Hermes 复验、一次 Codex 摘要。真实环境验收另计共 3 个执行回合。两份插件报告 `provider_request_limit=0`，没有可保证的供应商请求硬上限，不能将回合数换算成请求数或金额。七个独立宿主进程本身也使用模型，其中三个提前停止，无法给出完整总成本。最终两位宿主分别报告输入/输出 301,183/1,874 和 351,188/2,427 tokens，其中输入包含 252,416 和 289,024 缓存 tokens。宿主用量与 Builder 统计分开。

macOS 权限证据来自合成 HOME 上的实际写入测试。不能通过个人目录时间戳判断写入者。受限工具仍与执行器共享获准的回环代理端口。命令验证器使用独立 HOME、临时目录和过滤后的环境，验证命令本身没有 OS 或网络沙箱。其他平台没有实机验收。未实测真实账号额度耗尽、真实跨版本供应商会话或所有模型组合。

## 交付检查与后续

主模块与 `sdk/go` 分别执行 `go test -count=1 ./...`、`go test -race -count=1 ./...`、`go vet ./...`、`go build ./...`。全部通过，主模块有测试的 17 个包和 SDK 有测试的 7 个包均通过普通及 race 两轮。最终日志见 `final/recheck/`。另查 CLI 参数、安装 Skill 与帮助一致性、旧状态迁移和真实交付。当前 Go 环境会在 stderr 提示 sonic 回退到 encoding/json，未影响 JSON 输出及测试。

正式部署前需盘点所有自定义状态根和未完成任务，保留暂停任务绑定的 CLI、插件和宿主。旧真实运行必须用原始配置显式确认传输，不能证明时保持暂停。回退时让支持 schema 13 的宿主继续处理新状态，避免手改摘要或替换已绑定入口。独立测试版本没有部署到日常环境。建议优先缩短宿主首读内容，改善复杂验证参数的预演，另做第三方 CLI 盲接入和跨平台权限测试。此次未启动可选的 Pi 接入、长时压力测试、可视化或下一阶段编排工作。
