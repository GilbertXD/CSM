# 编排重构开发记录

## P0 · 基线

2026-12-18，从干净 main da6c62804c6c 创建 codex/static-graphs。相对 b8e9e54 仅 docs 两个文件变化，后者与 e642227 同行为。macOS arm64，Go 1.27.2，Git 2.54.0，Node 24.21。原生产 Go 46,348 行（git ls-files '*.go' ':!*_test.go' | xargs wc -l）。独立临时根下设 CSM_CONFIG、CSM_PLUGINS_DIR、CSM_RESOURCES_DIR、CSM_STATE_DIR 和实例目录，未使用个人安装。基线用 go build -o "$scratch/old" ./cmd/csm，保存 version、help --json、退出码与 stdout。版本摘录如下。

```json
{"graph_version":"csm-m01.4-v1","storage_schema_version":13,"task_plan_graph_version":"csm-task-plan-v1","skill_protocol_version":"m01.5","plugin_protocol_version":"cepp/v2"}
```

internal/cli/testdata/legacy 是脱敏离线查询夹具。12 和 13 用 Mock 暂停与完成记录构造，14–16 从本地双 Fake 评审状态裁剪合成，16 含 pending_revalidation，broken 截断。只用于读取，不含有效私有绑定。旧 CLI 对五个 status 均退出 0。旧 run --plan internal/cli/testdata/ordinary.json --dry-run 退出 1，返回 task_plan，要求可信检查。旧 revision 替换当前计划，没有按图取回同名节点版本的能力。

| 入口 | 迁移约定 |
|---|---|
| run --task，Instance 与临时资源 | 翻译成单节点，保留配置来源、权限及绑定核验。普通任务预期 0 次预演、1 次执行，返回 results.task.version=1，无 delivery |
| run --plan，--plan external | 旧 Plan 1/2 保持工程语义。Plan 3 允许普通任务。统一新存储 17，图 csm-static-v1。与 CEPP 和 Instance 无关 |
| Planner 单步 JSON、Mock 管线及固定流续接参数 | 停用后提示 --plan / --plan-file 和图级评审操作。工程任务不得改成普通任务交付 |
| direct / worktree、代理、授权、预算 | 宿主明确选择 direct，Git Builder 默认独立树，保留隔离边界与总额 |
| resume、runs recover/cleanup | 仅新记录可写。拒绝旧审批、未知意图及未完成图切换。旧版继续用匹配二进制 |
| status、runs list/inspect/verification/diff/checkpoints | 兼容旧记录的现有证据。按图号、节点、版本取新结果，缺失或错配报错 |
| help、csm、csm-expand、csm-maintain、Monitor | 同步命令、版本及只读边界。保留 executor 安装、验收、诊断流程 |

按计划 §5.1 前四组命令，第二组另含 T05AndT06。第一组退出 1，TestExecutorEnvironmentVerificationCLI 原第 496 行预期拒绝 Skills，实得 0。保留原断言和 G5 准入策略。TestDeriveLiveGateAuditCapabilities 和 TestHandshakeTimeoutTerminatesGroup 通过。Sonic 在此 Go 上提示回退。

以 docs/orchestration.md 双 Fake 示例实跑，评审退出 10。两次派发，api-tests、client-tests、integration-tests 顺序验证，Fake 无修改，HEAD 和产出均 05204f2，树 6a37eed。另用 planProbe 直接计数有写入的 Execute。TestTaskPlanParallelReviewRollback 并行峰值 2，评审只重做 api，累计 3，回滚后父提交为 base，client 不变，再查 api、integration、client，旧审批拒绝，批准不派发。候选对照 TestCandidateRetentionBaselineVsEnabled 为 5 / 4 次。

独立复跑 TestTaskPlanLastSlot、TestTaskPlanVerifyRepairs、TestTaskPlanCrashBoundaries、TestTaskPlanParallelReviewRollback、TestT05AndT06TaskResourceIsolationPauseGlobalUpdateAndTamperBlock 全过。最后名额 1 次，验证修复动作 continue、continue、new，恢复前后均 2 次，未确认回执阻断。长矩阵在 P1、P2 期间完成，结果随相应阶段列出。

## P1 · 单次执行

internal/execruntime.Request 接收已绑定的 Executor、策略、资源、提示、会话、分配与回执回调。统一校验、预检、私有路径、意图、取消、故障分类、脱敏和计量。roleadapter 保留 Builder 语义与报告解码。准入和实例选择继续共用原有解析器，预算沿用已包装的 Executor / pluginhost。运行层不导入 CLI、Eino、角色适配器，也不接收 RunRequest。

go test ./internal/roleadapter ./internal/dispatchbudget ./internal/permission、独立 SDK go test ./...、CLI -run 'Test(TaskPlanLastSlot|TaskPlanPreflight|TaskPermissionsAndContext|DispatchBudget|PlanSingleBuilderBaseline|T05AndT06)' 通过。TestRuntimeWithoutRole 核对无模板的受控调用、意图、回执与取消。保留原有会话、版本漂移和故障分类断言。

P0 长矩阵 CLI 34 项、workflow/storage/workspace/verifier 均通过。

## P2 · 持久化

新图写 csm-static-v1 / 17。SavePlan 仅写新格式，14–16 保留 ReadPlan 和列表，写前和锁内检查。12–13 固定入口切换时关闭写入。按节点追加 versions，当前 results 为可重用索引。独立正文含 Run、图、节点及版本，限制 4 MiB，0600，按 SHA-256 定位。先发布正文，再原子替换 run.json，孤立文件不参与执行。TestVersionedResultIsolation、TestPlanSchemaVersionsAndIsolation、TestTaskPlanParallelReviewRollback、TestTaskPlanCrashBoundaries、TestCandidateRetentionBaselineVsEnabled 通过。旧二进制 resume 新 external 暂停返回 1（incompatible storage schema version 17），当前二进制拒绝 demo14–16 写入。跨图切换随 P5 接入。

P0 第四组 Executor 全包、Permission、Instance、Resources 和 DispatchBudget 均通过。

## P3 · 普通图

Plan 3 无角色节点用隔离目录，明确 direct 限单任务，Builder 用 Worktree。--executor 简写与 --plan 同编译器。Eino v0.9.23 源码 compose/graph.go、graph_compile_options.go、runnable.go、branch.go、checkpoint.go 核对过 AllPredecessor 的 eager DAG、回调注入、条件边和检查点。实际使用 AddLambdaNode / AddEdge / Compile、多个终点、带版本和提交的边值、WithCallbacks。阻断信号沿静态边传播，避免 Branch 跳过必要前驱。重新遍历共享同一份 CSM 记录，未另存不能证明 Git / 进程副作用的 Eino Checkpoint。

TestOrdinaryShorthandAndGraph、TestOrdinaryParallelAndFanIn、TestPlainInvalidGraph、TestCancelOneAttempt 通过。预演 0，简写及显式图各 1，两终点 2，汇总 3。cancel 用图、节点及全局 Attempt 绑定，CLI 发请求，运行者收进程并保存回执。实测独立结果保留，后继未启动，锁验证 Fake 孙进程已回收。TaskPlanLastSlot、PlanReadyHandoff、PlanRepairDoesNotDrainIndependentBranch、TaskPlanVerifyRepairs 和 TaskPlanParallelReviewRollback 通过。

## P4 · 工程图

internal/orchestration.Run 持有调度、发布、验证、复验、评审、回滚、交付和恢复，CLI 提供绑定后的执行适配器及续接审计检查。Attempt 保存 round、round_reason、retry_reason。仅实际返工递增轮次，失败验证报告、裁决、成功结果留版本，纯重用不计派发。Join 和差异重放增加在途意图。沿用检查 DAG 与可信命令证据。

TestRoundRetryThenVerification 直接观察 api 3 次、两轮 [1,1,2]、两个发布，client 1 次。TaskPlanParallelReviewRollback、TaskPlanVerifyRepairs、TaskPlanRetryBudgets、PlanRepairDoesNotDrainIndependentBranch 和 CandidateRetentionBaselineVsEnabled 通过。迁移后的完整工程矩阵另行记录。

P4 长矩阵除 TestT05AndT06TaskResourceIsolationPauseGlobalUpdateAndTamperBlock 对新记录仍断言 15 外均通过。改为精确断言 17，隔离、篡改和配置变更检查完整保留，和 replan_binding_change_rebuilds 一起复跑通过。

## P5 · 图边界与恢复

--hold 等待 graph_complete，resume 以图号和一次性 interrupt_id 接收 next / finish / stop。停止后不可直接交付。归档冻结图与绑定，Git 树、检查和 Attempt 保留 Run 内编号。下一图重新绑定，每图任务额度单独计，Run 上限、代理、全局授权、交付条件、账本和截止时间固定。正常 next 不扣重规划次数。replan 归档前图，仅保留原规则允许的同契约复用与命令缓存，不能传递审批或旧 Session。

TestSerialGraphInputsAndSessions 三图累计 2+2+1 次。重名 api、显式选择单份正文、错版本、强制续接相容/模型不相容、Git 父提交、原仓库 HEAD、旧响应及重复收尾均已检查。TestCrossProcessGraphBudget 启动独立二进制，切账本拒绝，原 1/1 上限保持。TestNoEngineeringDowngrade 两张纯分析图均无法完成工程 Run。TaskPlanChallengeAndCommandRevision、TaskPlanExternalPlanner、ReviewExternalScriptDrift 通过。保守限制为只允许续接紧邻前图的私有工作区，已失效版本只读。共享账本阻断的预留保留 not_dispatched。

## P6 · 宿主切换

所有 run 和 resume 进入 planCommand。单任务绑定、工作树、可信检查、外部计划、版本化查询、中止、取消与串行图操作见 README 和 orchestration.md。csm version 使用 m01.6 / 17 / csm-static-v1，三个 Skill、onboard、estimate、Monitor 和本地打包元数据 0.4.0-dev.0 同步，CEPP 仍为 v2。Monitor 从结构化节点读取复用，按图选择尝试、轮次、检查、版本，排除未派发预留。用量未知保留空值。拒绝命令时保留策略冲突来源。普通完成不返回工程验收。

恢复前核对绑定、资源和凭证，明确回退旧 CLI 的提示。退出 0 表示命令成功，查询时仍要看 Run 状态。1 为拒绝或失败，2 为中止或派发预算耗尽，10 等待，124 超时，130 取消。统一图用 max_steps_exceeded 表示执行上限，区分原因看 error、events 与 used。单任务保留原 4/3 返工额度，显式计划默认 3/1。旧 Mock 脚本和单步 Planner JSON 改为明确报错。

CLI 短矩阵先出现策略来源、预演错误响应、旧断言字段及直接目录多余 Git 探测等问题，逐项修复。TestDispatchBudgetBlocksRetryBeforeSecondExecution 改用不写文件的 protocol_error，原 protocol_error_always 会写入半成品，单列为禁止自动重放。评审和验证额度用真实 Git + 本地命令。TestCrossProcessP2/P3/P4、TestCLIRunsInspectMultiStep、TestCrossProcessP5InstanceSnapshotAndIsolation、TestCEPPProductionWorkflow、TestCEPPTransportResume、TestSDKExternalConsumerLocalReplace、TestResumeRefusalPreservesCheckpoint、TestSkillDriverStagesAndReusesWithoutReplay 通过。P6 综合过滤 20 通过、1 项旧 Planner 参数失败，迁移为 --start-paused 后 TestPlanSingleBuilderBaseline 及另外 8 项通过。TestLegacyReadOnlyMatrix 对 12–16 各查两次、拒绝 5 类写操作，含损坏样本，文件集合及内容不变。TestCrossProcessP7aWorktrees 修正夹具快照时点后通过，P7b 真实失败报告和篡改、P7c 脏工作树与新会话重试均通过。Monitor 临时目录 npm ci、build、test 共 12 项通过。首次从仓库以 --prefix 指向外部副本时 npm 误报缺少 monitor，自副本目录执行成功。未改动用户安装。

P0 至 P4 提交依次为 77b1ea4、9a0efa6、e9488a3、98eb8c7、a586054，P5 为 5e375f4。

## P7 · 退役固定引擎

P6 提交 40c6d3d。完成入口替换及对照后，移除固定 Eino 图、专用路由、旧回调与恢复入口、Mock 角色脚本执行器和 CLI 中的固定流程。保留 Fake、隔离测试插件及只读历史解码。旧快照、旧存储恢复和检查点写入夹具仅编译进 storage 测试，继续验证历史摘要和损坏条件。生产代码中 `csm-m01.4-v1` 用于旧快照读取，`csm-task-plan-v1` 用于历史版本识别和估算输入。更早图号用于列表的不兼容诊断。旧参数只用于迁移报错，CEPP、实例协议和执行器准入未改。

一次执行只有一条主路径。CLI 解析配置和授权、预检并固定资源，workflow 校验两层 DAG，orchestration 持有 Run、图调度和交付策略，roleadapter 负责工程角色约束，execruntime 完成每次调用。Eino 触发实际任务边、并发执行回调并传递有版本的发布引用。CSM 处理名额、互斥、Git、验证和持久化。中断后由同一份记录重编译，没有第二个恢复游标。旧计划输入仍上工程图，在线验收代码只改用单次步骤预留，未改变能力证据判断。

新增故障检查覆盖图间锁和脏目录、外仓提交、缺失会话、过期代次、损坏正文、执行业务前的账本替换和回退、适配器 panic。封存后按图读取当时的工作树描述和本图计量。旧版本可定址，失效标志保持到节点重新确认。临时运行目录逐级核对权限与目录类型。任何未确认的尝试或在途副作用都不能直接切图。生产快照写入对已有记录再次检查版本与摘要。

开发时根模块 go vet 首轮发现 5 处跨包未命名字段，改为按字段赋值。曾对非 Git Instance 提前检查工作区，导致策略冲突来源被遮蔽，恢复先解析实例的顺序后 TestCLIInstanceSecurityAndRemoval 和 TestPolicySelection 原断言通过。TestRecoveredNodePanic、TestPreflightPanicDoesNotAllocateOrExposeLaunch 通过，异常值不进入 Run。首次从临时路径使用 npm 的 --prefix 报缺少 monitor，macOS 下同一副本用物理路径 pwd -P 成功。Monitor 新加重试及返工计数后，原完整对象断言缺少两项，增加精确的 0 和 1 断言后 12 项全过。没有修改依赖锁的数据来规避错误。

### 准入等价复核

在 e5a4772 之后单独复核原第 496 行。将原 Skills 断言放入独立子测试，错误期望、资源、认证和受控插件均保持，父测试仍失败。这样原先被 Fatal 阻断的装配、暂停、恢复和实例检查也能执行。隔离导出 da6c628 并仅作同样的子测试分组，对照发现旧简写单独提供 --run-mcp-file 时校验 managed_mcp，显式图和含资源引用的选择还校验传输子类型。合流后一度对简写多传 stdio，导致原本通过的临时 MCP 装配被拒绝。已恢复这处输入差异。显式 Plan 3 另有缺少 stdio 证据必拒绝的断言。未修改能力目录、准入判定、G5 证据派生、测试插件能力或原 Skills 断言。两种入口的历史差别与 Skills 差异都应留给单独的准入评审。

`TestExecutorEnvironmentVerificationCLI` 在相同条件下依旧只因 Skills 子项失败，其他装配和续接检查跑完。复跑 `TestTaskPlanManagedPreview`、`TestCLIInstanceSecurityAndRemoval`、`TestT05AndT06TaskResourceIsolationPauseGlobalUpdateAndTamperBlock` 和显式图 stdio 子测试通过。

## 验收证据

P7 引擎退役在 e5a4772，简写准入等价修正在 33b81a7。以下按开发计划 §4 编号。自动化主要位于 [CLI](../internal/cli/)、[编排](../internal/orchestration/)、[存储](../internal/storage/)、[验证器](../internal/verifier/) 和 [Monitor](../monitor/monitor.test.mjs)。使用真实 Git、独立子进程、本地可信命令与受控 Executor。表中通过只覆盖离线场景。

| ID | 结果和独立观测 | 实际测试 |
|---|---|---|
| A01 | 通过。预演 0，简写与显式图各 1。正文相同，无 Git、无工程交付 | TestOrdinaryShorthandAndGraph、TestPlanSingleBuilderBaseline |
| A02 | 通过。并行峰值 2。独立终点 2 次，汇总 3 次。只传选定输出，私有任务原文未串入 | TestOrdinaryParallelAndFanIn、TestPlainInvalidGraph、TestEinoPublications |
| A03 | 通过。同一预设独立可写目录，暂停后资源与实例快照仍生效，越权与篡改阻断 | TestT05AndT06TaskResourceIsolationPauseGlobalUpdateAndTamperBlock、TestCrossProcessP5InstanceSnapshotAndIsolation |
| A04 | 通过。下游基线匹配上游 SHA。验证报告编号、摘要和对应提交可查。检查交接内容与私有信息边界 | TestTaskPlanSerialHandoff、TestTaskPlanVerifiedHandoff |
| A05 | 通过。用同步屏障验证独立分支未阻塞。最后额度只执行一次。旧代次不能覆盖新发布。单独取消回收孙进程且保留独立结果 | TestPlanReadyHandoff、TestPlanRepairDoesNotDrainIndependentBranch、TestTaskPlanLastSlot、TestRetiredGenerationCannotPublish、TestCancelOneAttempt |
| A06 | 通过。api 轮次 1、1、2，结果两个版本。传输和协议分别扣费，验证修复动作 continue、continue、new。脏写入和不明意图禁止自动重试 | TestRoundRetryThenVerification、TestTaskPlanRetryBudgets、TestTaskPlanVerifyRepairs、TestTaskPlanDirtyFailureDoesNotReplay、TestCrossProcessP7cBuilderFaults |
| A07 | 通过。api 定向重做，client 保留。回滚后用 Git 核对父提交，旧审批被拒，审批不增加派发 | TestTaskPlanParallelReviewRollback、TestCrossProcessP7aWorktrees |
| A08 | 通过。论坛夹具 5 对 4 次，均有独立检查与审批。覆盖复验失败、零预算、归属不明、无声明范围、引用损坏和重复返工 | TestCandidateRetentionBaselineVsEnabled、TestCandidateRetentionCompatibilityFailureAndRepair、TestCandidateRetentionAmbiguousZeroBudgetAndConsecutiveFailures、TestCandidateRetentionFallbackAndBlockingMatrix、TestCandidateRetentionMultiBranchAndRepeatedRework、TestTaskPlanImplicitScopeAfterRepair |
| A09 | 通过。独立进程输出记录三模块首轮全查，第二轮仅 api，末轮 api、core、billing。脚本源件与固定快照分开检查，快照篡改拒绝 | TestTaskPlanThreeModuleTrace、TestReviewExternalScriptDrift、TestPinnedInputIdentityAndTamper |
| A10 | 通过。命令变更只补 1 项检查，累计 2 次派发、4 项检查。质疑与普通 next 的额度区分。停止前不可切换，重名节点按图独立。三图派发 2+2+1。错版本、异仓、缺 Session 和模型冲突均拒绝 | TestTaskPlanChallengeAndCommandRevision、TestStopAndNext、TestSerialGraphInputsAndSessions、TestGraphBoundaryLockAndSource、TestGraphCorruptionAndMissingSession |
| A11 | 通过。已确认工作恢复前后都是 2 次。替换账本或回退计数被拒，共享额度 1/1。锁冲突、旧响应、残留意图和损坏引用均不能产生交付 | TestCEPPTransportResume、TestDispatchBudgetBlocksRetryBeforeSecondExecution、TestDispatchBudgetEnforcesSharedCrossExecutorQuotaAcrossRuns、TestCrossProcessGraphBudget、TestTaskPlanCrashBoundaries、TestGraphRecoveryIntents、TestCandidateRetentionCrashRecoveryAndDeliveryProtection |
| A12 | 通过。五种旧状态双版本读取一致，损坏数据受控拒绝。新格式老 CLI 拒写。Monitor 与实际 CLI 对照见下文 | TestLegacyReadOnlyMatrix、TestPlanSchemaVersionsAndIsolation、TestVersionedResultIsolation、TestSkillDriverStagesAndReusesWithoutReplay、monitor.test.mjs |
| A13 | 通过。分析图不能降低工程交付条件。可信检查、审批、工作树与提交须同时有效。交付 SHA 与验证 SHA 相同，原 HEAD 不动 | TestNoEngineeringDowngrade、TestEngineeringAfterAnalysis、TestCLIRunsInspectMultiStep、TestCrossProcessP7bCommandVerification、TestCandidateRetentionCrashRecoveryAndDeliveryProtection |

### 复现命令

从根目录按[计划 §5.1](orchestration-refactor-plan.md#51-验证命令)设置临时目录、环境变量和 077 umask。每组单独看退出码。扩展过滤器保留原有场景并加入迁移用例。

```sh
go test -count=1 -v ./internal/cli ./internal/executor/pluginhost -run '^(TestExecutorEnvironmentVerificationCLI|TestDeriveLiveGateAuditCapabilities|TestHandshakeTimeoutTerminatesGroup)$'
go test -count=1 -v ./internal/cli -run 'Test(PlanSingleBuilderBaseline|TaskPlan|CandidateRetention|PlanReadyHandoff|PlanRepairDoesNotDrainIndependentBranch|DispatchBudget|ReviewExternalScriptDrift|T05AndT06|Ordinary|PlainInvalid|CancelOne|RoundRetry|SerialGraph|CrossProcess|StopAndNext|GraphBoundary|GraphRecovery|GraphCorruption|EngineeringAfterAnalysis|NoEngineering|LegacyReadOnly|CLIRunsInspect|CEPPTransport|SkillDriver)'
go test -count=1 ./internal/workflow ./internal/storage ./internal/workspace ./internal/verifier
go test -count=1 ./internal/executor/... ./internal/permission ./internal/instance ./internal/resources ./internal/dispatchbudget
go test -race -count=1 ./...
GORACE=atexit_sleep_ms=0 go test -race -count=1 -json ./...
go vet ./...
(cd sdk/go && GOWORK=off go test -race -count=1 ./... && GOWORK=off go vet ./...)
python3 -B -m unittest discover -s packaging -p 'test_*.py'
GOPROXY=off go mod tidy -diff
(cd sdk/go && GOWORK=off GOPROXY=off go mod tidy -diff)
git diff --check da6c628..HEAD
git status --short
```

首组退出 1，原因是保留的 G5 Skills 差异。第二组 58 个顶层用例全部通过，第三组 4 包及第四组 13 包全部通过。独立 SDK 7 个测试包、67 个顶层用例全部通过，plugintest 仅提供测试工具。根模块与 SDK 的 vet、离线 tidy 差异检查以及 5 个 Python 打包测试通过。Go 1.27.2 下 Sonic 提示回退到 encoding/json。

全量竞态测试最初只复现上述 Skills 差异。一次与其他矩阵并发执行时，TestExternalGoPlugin/faults/unknown_field 收到 execution_error，信息为 could not terminate plugin process group，预期 protocol_error。检查未见遗留测试插件，pluginhost/execute.go 在回收失败时覆盖协议错误，未保留底层 errno，无法确定系统调用失败原因。internal/executor 与基线没有差异。以下两项各连续通过 6 次，其他全量结果见下文。未复现握手辅助进程缺标记。

```sh
GORACE=atexit_sleep_ms=0 go test -race -v -count=6 ./internal/executor/pluginhost -run '^TestExternalGoPlugin$/^faults$/^unknown_field$|^TestHandshakeTimeoutTerminatesGroup$'
```

### 对照与成本

以 da6c628 与 69e9f4b 的所有已追踪生产 Go 文件为准，包含独立 SDK，排除 *_test.go。按 Git 识别移动后的差异新增 3,081 行、删除 5,588 行，净减 2,507 行（5.4%）。测试夹具单独保留，生产包不再链接历史写入与恢复实现。没有增加常驻进程、额外模型轮次或 Go 依赖。

| 范围 | 基线行数 | 新行数 |
|---|---:|---:|
| 总计 | 46,348 | 43,841 |
| internal/cli | 9,957 | 6,561 |
| internal/orchestration | 1,265 | 3,215 |
| internal/execruntime | 0 | 395 |
| internal/roleadapter | 734 | 430 |
| internal/storage | 2,982 | 2,070 |
| internal/workflow | 2,057 | 2,134 |
| internal/mockagent | 322 | 0 |
| internal/dispatchbudget | 709 | 714 |

P0 与最终二进制在同一临时 Git 样本对照。提交 05204f2d353d95e772beb81d4804cd287116bb6f，树 6a37eed315c585c9fb545da92971161d29e60f16。首轮都是 2 个磁盘 intent、2 次派发、3 项检查和 Fake 合成计量 60。两路并行的启动先后可不同。只退回 api 后累计 3 次、Fake 90，内容不变，仍为 3 项检查。批准、重放旧响应和确认收尾没有新用量。api v1、v2 可分别读取。收尾前写入未跟踪文件时拒绝，撤除测试写入后完成。账本和磁盘意图均为 3，清理后 git show-ref 不变，3 份报告可查。另按 orchestration.md 空库示例完整执行到清理。上述数字只用于相同输入的对照，不能推算付费模型 Token 或费用。多图增加归档元数据及本地校验，长历史有额外磁盘和序列化开销。

### 双版本、进程与打包

1. 将 P0 的 demo12–16 复制到新建私有状态根。分别用基线和新二进制运行 `status --run-id demoN`，五份 ID、状态一致，查询前后文件及其 SHA-256 一致。工程 Plan 1 及 2 在新入口仍需检查和批准。新二进制执行 `run --run-id survey --hold --plan internal/cli/testdata/ordinary.json` 后，由基线执行 `resume --run-id survey --interrupt-id "$pause" --abort` 返回 1 和 `incompatible storage schema version 17 (expected 12 or 13)`，文件未改。改回新二进制，next 返回 10，旧响应重放返回 1，图 2 finish 返回 0。
2. 对另一个带 2 次共享硬上限的暂停 Run 用两个进程同时提交同一条 next。一方退出 10，另一方返回 lock_conflict，过期响应未生效。独立检查共 2 张图、2 个 intent、2 条账本记录。强制结束另一个仅用于故障注入的 CLI 前，确认 Fake 的 grandchild.lock 由孙进程持有，运行时恢复请求被拒。对该 CLI 发送 SIGKILL 后锁释放。新进程诊断无残留，恢复到 uncertain_effects，拒绝 --resume-build，中止后仍只有 1 个 intent、1 条原样保留的账本记录。另在图 2 派发后强制结束专用 CLI，锁释放，恢复到 uncertain_effects。按图号和版本取出的图 1 正文逐字相同。旧响应、自动重放和直接交付均被拒绝。两张图累计仍为 2 个 intent 和 2 条账本记录。未对用户进程发信号。
3. 依照 §5.1 在临时副本构建并读取 `version`、`help --json` 和空实例列表。将 monitor 的 mjs、js、css、html 和 json 复制到临时 monitor 目录，在该目录中依次运行 `npm --prefix "$(pwd -P)" ci`、`npm --prefix "$(pwd -P)" run build`、`npm --prefix "$(pwd -P)" test`。12 项通过，无跳过。对同一批文件调用 state.mjs 的 snapshot，比较 CLI 的图号、节点数、派发数和交付 SHA。demo12、13 用量为 null，14–16 各 2 次派发。note、survey、delivery 分别为 1、1+1、1 次，只有 delivery 有验收提交。核对投影无会话 ID、任务提示、正文、MCP 参数和绝对仓库路径。未在用户桌面安装或加载面板。
4. 把 packaging/codex 和 skills 复制到临时副本，以临时 HOME 和只写调用日志的 codex 测试桩运行副本的 install.sh --monitor。三条宿主管理命令只写入日志。对三个 Skill 目录做递归 diff，Monitor 两个 dist 文件逐一 cmp，完全相同。
5. 在同一临时 Git 仓库、另一状态根重复使用已清理 Run 的原 ID 时，预演正确拒绝重名的私有检查点引用。换用新 Run ID 并重新定位对应 intent 目录后核对通过。回退不得删除保留的引用或篡改版本。旧任务只在原状态根使用匹配的二进制、插件和配置继续。新 Run 由支持 17 的 CLI 查询或恢复。部署回退前先分离状态根，保留两个版本和完整记录。

### 最小 CLI 实测

从仓库根目录执行以下离线命令。代码块共享临时环境，预期评审暂停退出 10。Fake 只检验执行链，工程示例先将两个相同的文件提交到样本库。这两段命令已从报告中提取并在同一临时环境运行通过。

```sh
umask 077
scratch="$(mktemp -d)"
export CSM_STATE_DIR="$scratch/runs" CSM_PLUGINS_DIR="$scratch/plugins"
export CSM_RESOURCES_DIR="$scratch/resources" CSM_CONFIG="$scratch/config.json"
printf '{}\n' >"$CSM_CONFIG"
go build -o "$scratch/csm" ./cmd/csm
export PATH="$scratch:$PATH"
csm run --run-id note --executor fake --task 'Read the provided text' --dry-run
csm run --run-id note --executor fake --task 'Read the provided text'
csm status --run-id note --result task --result-version 1
```

实际返回中预演 status 为 ready，0 次派发，未创建 note。执行退出 0，status 为 completed，1 次派发，delivery 字段缺省。结果摘录如下。

```json
{"graph_id":1,"node_id":"task","text":"Fake Executor simulated agent work."}
```

```sh
repo="$scratch/fixture"
git init -qb main "$repo"
printf 'ready\n' >"$repo/expected.txt"
cp "$repo/expected.txt" "$repo/actual.txt"
git -C "$repo" add .
git -C "$repo" -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm baseline
csm run --run-id delivery --executor fake --task 'Check the sample' \
  --workspace "$repo" --verify-cmd 'cmp expected.txt actual.txt' \
  >"$scratch/review.json" || test $? -eq 10
csm runs verification --run-id delivery
pause=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["interrupt"]["interrupt_id"])' "$scratch/review.json")
csm resume --run-id delivery --interrupt-id "$pause" --decision approve --summary 'Compared both files'
git -C "$repo" rev-parse HEAD
```

69e9f4b 的二进制返回 review_required，1 次 Executor、1 份真实 cmp 通过报告。批准后退出 0，派发仍为 1。实际 JSON 摘录如下。提交时间会影响重建样本的 SHA。

```json
{"run_id":"delivery","status":"completed","delivery":{"final_commit":"591a5335787cb77a48c8cd94d2ba66e6f77ee342","verified_commit":"591a5335787cb77a48c8cd94d2ba66e6f77ee342"}}
```

原 HEAD 也为 591a5335787cb77a48c8cd94d2ba66e6f77ee342，树为 411ae51be5812b2f2290641b24643a89c5563135。真实改树结果另见 A07、A08 及 TestGraphBoundaryLockAndSource。

### 限制与合并判断

本轮限 macOS arm64、本地可信 Git、Fake、受控测试插件及独立 SDK 消费者。未使用真实模型、付费额度、个人插件或真实在线授权。未验证 Linux、Windows、桌面实际安装、远端发布或生产负载。缺少 /Users/hiya/csm-test5 的历史 Git 对象，未执行可选的 test5 标签回放，A08 使用自包含夹具。平台相关写入隔离和继承进程锁保留原边界，脱离进程组且主动关闭锁的后代不在锁探测保证内。普通任务的输出不能作为可信工程验收。跨图续接保守限定为紧邻前图、同一私有绑定和独占可确认工作区。跨图交接只接受当前仍有效的发布版本，旧版本可显式读取。每次原子提交会读取并写回整份 Run，未做超长多图容量压测。

原测试还发现旧会话参数拒绝的错误码一度从 invalid_resume 变成 invalid_arguments。69e9f4b 保留迁移提示并恢复原错误码，TestResumeRefusalPreservesCheckpoint 复跑通过，确认拒绝不改变固定输入或启动执行器。

## 最终回归与判定

2026-12-18，在 69e9f4b 上执行根模块完整竞态回归，另有本报告的文档改动。按 go test -json 顶层事件统计，362 项中 361 项通过，1 项失败，退出 1。21 个包通过，internal/cli 失败，cmd/csm 无测试文件。没有测试用例被跳过，未报告数据竞争。根模块 go vet 退出 0。

唯一失败是 TestExecutorEnvironmentVerificationCLI 的 skills_admission_after_environment_verification 子项（当前 internal/cli/cli_test.go 第 486 行，原第 496 行）。原断言要求 capability_admission_denied，实际退出 0，与 P0 同条件复现。显式图的 MCP 传输证据检查、TestDeriveLiveGateAuditCapabilities、TestResumeRefusalPreservesCheckpoint、TestHandshakeTimeoutTerminatesGroup 和 TestExternalGoPlugin/faults/unknown_field 在此次全量回归中均通过。

P0–P7 开发及 A01–A13 离线验收完成，可提交代码评审。根模块仍有上述基线失败，建议合并前明确接受该已知例外，或在独立的准入评审中解决。插件进程组回收的单次异常仍需关注。本次只在 codex/static-graphs 形成了本地提交，main 保留 da6c628。未合并、推送、安装或发布。

## P8 · 异常恢复及跨图产物

从干净的 codex/static-graphs e7316d5 开始。只读对照 Daphnis-Code 的 tool_state.py、agent.py 和架构文档。借鉴执行前屏障、已保存结果复用和未知结果交还宿主三点，保留 CSM 的执行意图与 Run 记录。

### 跨图对照

先在未改生产代码时运行新测试。TestP8ContinuedRepairs 在验证返工报 api: stale task checkpoint，TestP8SharedImport 只有续接节点先完成的顺序报 other: stale task checkpoint，TestP8InheritedBoundary 带未确认文件提交图 3 实得退出 10，预期 1。原 Confirm 要求每个输入都与活动 HEAD 相等，之前的树又保留旧 Base 和 Active。PrepareGraph 仅按创建图检查工作树，遗漏了实际沿用的工作树。

新实现用封存和当前清单中的同一条私有引用验证历史输入，仍核对来源仓库、结果版本、正文、验证证据和全部受保护引用。当前复用、交付和 Session 续接额外核对活动 HEAD、工作树和独占状态。创建信息保留，单独记录逻辑使用者，重新从导入提交建立本图活动链。图边界检查全部未清理工作树。原 CLI 仍在锁内探测所有历史和当前任务的进程。

`go test -count=1 ./internal/cli -run '^Test(P8|GraphBoundaryLockAndSource|TaskPlanParallelReviewRollback|SerialGraphInputsAndSessions|GraphCorruptionAndMissingSession)'` 通过。A21 观察到三次图 2 派发，回滚后父提交为 A，拒绝旧图的 cp-001。A22 两种顺序及并发峰值 2 均有独立提交且父提交为 A，篡改受保护引用后拒绝导入。A23 拒绝后文件字节和原中断未变，清除测试改动后原响应可重提。

### 执行屏障与 A14–A18

原实现先赋 Finished，错误返回后在调度器保存 failed 节点，最后由 CLI 另存 Run 失败。RecoverToPause 只判断 Finished，direct 又没有受管 Git 树可检查，导致失败任务在第二次保存前崩溃时被重新派发。现在在调度锁内写入步骤意图、Attempt、绑定及已用额度。启用硬预算时，在真实启动前把已锁定的账本条目 ID 绑定本次步骤。账本与 Run 分别持久化，崩溃时保守计费。主记录中没有处置结论即视为未知。结束路径先默认禁止重放，只有明确成功发布、干净且允许重试、暂停、质疑、受控淘汰及未派发才记录相应处置。处置与可见结果、待重试请求及计数共用一次原子替换。旧 17 记录缺少结论时保守核对已发布版本。旧版本原有只读边界不变。

`go test -v -count=1 ./internal/cli -run '^TestP8AttemptCrash'` 五个子项通过。测试使用 go build -overlay 仅在临时 CLI 中安插保存屏障和 Fake 写文件后的等待点，正式 CLI 没有故障开关。父进程在屏障处强制结束子进程，再启动未注入的 CLI 执行恢复。A14 注入写入错误，0 条派发和 0 个现场文件。A15 意图后中断，0 条派发且拒绝盲重放。A16 写文件后中断及 A17 节点失败落盘后中断，failed-edit.txt 字节未变，账本均为 1。A18 发布后中断，复用版本 1，账本仍为 1。原 TaskPlanCrashBoundaries、TaskPlanDirtyFailure、TaskPlanRetryBudgets、CrossProcessGraphBudget、TaskPlanPauseAndRetry、DispatchBudget、OrdinaryShorthand、RecoveredNodePanic、TaskPlanLastSlot、CEPPTransportResume 过滤组通过。

### 宿主处置与恢复期间再次崩溃

f2eb403 固定跨图语义，11baf45 固定派发屏障。另做不含故障开关的双二进制对照。父进程在独立 direct 目录运行 dirty_fail_then_pass，给独立账本设置两次上限，轮询 run.json 的 Node failed 和 Run running 条件并对该 CLI 发送 SIGKILL。分别执行 runs recover --to-pause 和 resume --resume-build。两份二进制均在第一次命中。e7316d5 返回 recovered，续跑退出 0，账本 2 条。P8 的 Attempt 处置为 halt，返回 uncertain_effects，续跑退出 1，账本 1 条。两边 failed-edit.txt 均未改变，仅看文件会漏报重复派发。

CSM 在宿主读取 runs recover 时核对执行意图、步骤用量回执、工作树和进程锁，返回最后确认版本、现场变化、下游影响、授权条件和预算。宿主核对任务和外部事实，以中断及现场摘要授权。指令、凭证和原生会话标识不进入现场摘要。两个并行遗留尝试按预留顺序逐一解决。未解决前不启动新遍历。原有 --abort 仍可紧急终止整个 Run，不触发现场操作。

Accept 和 Rollback 通过一次性索引创建 Git 快照。在 Run 里先持久化决定、来源和待保护的提交号，再创建私有引用并核验。只接受单一、完整且可按字节保存的变更。使用 mixed 更新分支与索引，Rollback 再从干净快照执行 keep 回到最后确认提交，不执行 clean。保留快照供人工取回。未确认的原执行回执原样保留。新版本重新走静态图的依赖检查和工程验收。Continue 在授权现场开始新尝试，提示包含原执行、修改及剩余工作，实际启动前再次校验。默认新会话。回滚不会自动派发。Abort 保留现场和记录。没有新增模型判断、调度或恢复服务。

| 新增场景 | 自动化证据和结果 |
|---|---|
| A19 | TestP8Resolution 的四项均通过。Accept 共 2 次派发，Continue、Rollback 后显式续跑各 3 次，三条路径均经 3 个真实检查和单独批准。Abort 保持 1 次和原文件。TestP8AcceptScopeAndBudget 拒绝越界，TestP8ContinueBoundSession 验证显式续接和环境一致性 |
| A20 | TestP8ResolutionCrash 在保存决定后和 Git 操作后分别终止 Accept、Rollback 子进程，四次均可从既有事实恢复。旧中断、重提、现场内容变化及替换同条数账本被拒。保留引用能读回原文件，重建处置时仍为 1 条派发。TestP8ParallelDecisions 验证两个节点同时中断，第二项确认前未验证或派发 |
| A24 | TestP8RecoveryDownstream 保留旧 db.py 版本，接受新修复。前端提交复用，后端两组分别重做或候选复验。累计派发 5/4。旧审批拒绝，新交付 SHA 与验证 SHA 一致 |
| A25 | TestP8DirectRecovery 保留外部动作记录，拒绝直接接受、回滚、盲续跑和旧现场令牌。重新检查并显式 Continue 后才从一次增至两次，执行器收到避免外部重放的提示 |

`go test -count=1 -v ./internal/cli -run '^TestP8'` 的 11 个顶层测试全部通过。A18 对照测试曾因新增预检对已确认结果也要求同一实验二进制被拒。改成纯复用不要求再次启动检查，任何需要派发的路径仍要过版本、策略和环境检查。跨进程复跑通过。

### 预算停止与处置重入复核

中间一次完整竞态回归在 TestCrossProcessP7cBuilderFaults/protocol_error 发现明确耗尽协议预算后，新的并行回执收尾仍把退出 2 覆盖为 uncertain_effects 退出 10。现将 exhausted 和已停止的 Run 同步持久化，保留预算耗尽优先级。原断言未改。`go test -race -count=1 -v ./internal/cli -run 'Test(CrossProcessP7cBuilderFaults|TaskPlanRetryBudgets|DispatchBudgetBlocksRetryBeforeSecondExecution|TaskPlanLastSlot|TaskPlanPauseAndRetry)'` 全部通过。

TestP8ResolutionCrash 再增加两个断点对照。保存 Accept 或 Rollback 意图后终止进程，随后改写原文件。两项均回到 uncertain_effects，新文字、原 HEAD 和单条账本均未变。再次执行 Git 操作前会复核回执、资源和预算预留。A16 改成独立 CLI 轮询残留进程租约，撤掉固定等待。A14–A18、A20 的进程组测试共 11 个子项通过。

### 处置入口与终态查询

使用独立二进制对已终止的 Run 再做只读查询时，发现仍返回四项不可提交的操作。修正后仅在当前 uncertain_effects 中断提供决定。未转暂停的事故可读证据，actions 为空。终止后从 status 读取处置记录，原失败事实不变。TestP8DirectRecovery 和 TestP8Resolution 新增两端断言。最终 Go 代码的 `go test -count=1 -v ./internal/cli -run '^TestP8'` 11 项通过。独立进程重做 A17 仍只有一次派发，Abort 后查询不再有待处置现场。

### 宿主操作、Monitor 和打包

CLI 帮助列出 --attempt、--scene、--continue-session 及四种决定。更新三个 Skills、README、架构说明、编排说明和[运行手册](runtime.md#异常恢复)（链接现指向 P9 流程）。f026725 的临时 CLI 执行手册演练，现场有四项操作，Accept 后只有 1 次失败尝试，保留原错误。候选 83a5d526651641310dc4cc9f16b21fa81634307c 通过独立 cmp，停在 review_required，没有 delivery。

另用六个独立 Git 仓库、单独记账、原生 CLI 和 Fake 复验。每次处置后再提交相同授权均被拒。源分支 HEAD 均未推进。

| 现场 | 独立观察 |
|---|---|
| Accept | 1 条派发，cmp 通过，独立批准后交付 SHA 与验证 SHA 相同。git show 可读原文件 |
| Continue | 2 条派发，2 次尝试，1 次检查，批准后交付 |
| Rollback | 1 条派发，停在新中断，工作树回到原 HEAD，保留引用可读回失败修改 |
| Abort | 1 条派发，0 次检查，现场内容保留 |
| 两个进程同时 Accept | 1 个 lock_conflict，另一个验证后等待批准，共 1 条派发 |
| 现场被暂存 | 只开放 Abort，旧 Accept 和新 Rollback 均拒绝，内容不变 |

Monitor 对以上六组真实记录与 CLI 逐项比对等待状态、尝试数、决定、保留提交和最终交付。投影未出现中断 ID、现场摘要、处置说明、预留 ID、变更文件名或工作树绝对路径。用临时副本执行 CLI version、help --json、空实例查询和 Monitor npm ci、build、test，13/13 通过。另以临时 HOME 和模拟的 codex 管理命令运行打包脚本 --monitor，3 份 Skills 目录与源一致，2 份 dist 文件逐字节相同，3 次模拟管理命令，Monitor 重测 13/13。Python 打包测试 5/5。未调用系统安装或实际插件管理。

### 额外对照 · 派发前被拒与派发后返回同名错误

检查启动边界发现另一个执行记录歧义。SDK 允许 Executor 在执行后报告 request_budget_exhausted，宿主的硬预算拒绝也使用这个错误码。先用 TestP8ExecutorReportsBudgetAfterWrite 在实际写入文件后返回同名错误。有无本地硬上限两组均错误地结束在 max_steps_exceeded 并把实际调用标记为未启动。现仅在本地预算启用且尚未绑定派发，或明确绑定失败时，认定为本地拒绝。已经调用的尝试保留失败和费用，受管树发生变化时交给宿主。未更改 CEPP、Executor 或准入策略。

A14 再注入一次预留 ID 落盘失败。保留关联的 start_failed 条目，failure_kind 为 binding_failed，未消耗，现场没有文件。A15 在预留绑定成功后、实际启动前终止 CLI，现场同样没有文件，但回执未知，1 条已消耗预留不会退回，也不能盲续跑。两项都已纳入永久测试。`go test -count=1 -v ./internal/cli -run '^TestP8(ExecutorReportsBudgetAfterWrite|AttemptCrash)$'` 的 9 个子项通过。

用 e7316d5 二进制另行生成 A17 的旧 Schema 17 事故记录，再由 P8 直接接管。缺步骤身份的旧记录只能 Abort，默认重放退出 1。按现场标识终止后账本 1 条，原文件未变。相同版本号不代表旧 CLI 能理解新处置，禁止用早期版本继续 P8 的活动 Run。保留匹配版本和状态根。

### P8 成本、兼容与回退对照

以 e7316d5 和 75ad972 两个二进制在同样的临时夹具、同一提交时间、各自独立的状态目录和两次硬上限下复跑本报告的普通与工程示例。记录字节数仅代表本轮样本，路径、时间戳和内容会影响字节数。

| 场景 | 基线 → P8 派发 | Fake 合成 Token | 检查次数 | run.json 字节数 |
|---|---|---|---|---|
| 普通任务 | 1 → 1 | 30 → 30 | 0 → 0 | 10,521 → 10,616 |
| 单 Builder 工程任务 | 1 → 1 | 30 → 30 | 1 → 1 | 17,423 → 17,686 |

两版预演均不创建 Run 和账本。实际任务中的磁盘 intent、预算条目和执行次数分别相符。普通任务正文逐字一致，无工程交付。工程任务均经真实 cmp 后单独批准，批准前后账本字节不变。验证、交付及样本仓库 HEAD 相同，提交 68637c5404a10e701e17a465e8700a1cde889fde，树 411ae51be5812b2f2290641b24643a89c5563135。未用合成 Token 推断生产模型费用。Continue 及必要的下游重派会按实际调用另计。

相对 e7316d5，已追踪 Go 源码（含 SDK，排除测试）新增 956 行、删除 51 行。净增 905 行，从 43,841 到 44,746（约 2.06%）。其中 orchestration 增 603，workspace 增 153，cli 增 84，storage 增 36，dispatchbudget 增 29。较原始 P0 仍少 1,602 行。3 个新增 Go 测试文件共 721 行。Monitor 实现净增 11 行，测试增 18 行。未增加依赖、模型调用、动态图、第二套执行引擎或独立恢复状态库。Eino 仍负责静态图编译、依赖触发、并行、边值和观测。执行前绑定硬预算多一次 Run 保存。现场检查增加本地内容散列及 Git 核验，Accept 和 Rollback 需要额外的 Git 对象和受保护引用。大型仓库和长历史的开销未压测。

A12 双版本对照从 git archive 77b1ea4 离线构建 P0，复制 Schema 12–16 夹具。P0 和 P8 查询五份记录的 ID、状态一致，查询前后全部 20 个目录及文件条目、文件内容摘要相同。P0 尝试终止 P8 的两图样本时拒绝 Schema 17，文件未变。P8 用原中断切图，拒绝旧响应，正常收尾，核对到两个真实 intent。Monitor 读取 demo12、13 用量为 null，demo14–16 各两次、合成用量各 60，未出现原始任务、文本结果、本机状态根或会话标识。历史图和事故记录不降级重写。部署回退需要分离状态目录，保留匹配的 CLI 和运行环境。

### P8 本地提交索引

| 提交 | 内容 |
|---|---|
| f2eb403 | P8 计划、历史提交身份、当前执行基线和全部工作树边界，A21–A23 |
| 11baf45 | 执行意图、预留关联、原子发布和处置，A14–A18 |
| 2933ad7 | 宿主四种决定、Git 处置重入、下游重算，A19、A20、A24、A25 |
| e401495 | 耗尽预算的终止优先级与处置重入前复核 |
| f026725 | 只展示当前可用的操作，记录终止决定 |
| c754921 | 宿主手册、Skills 和只读 Monitor |
| 75ad972 | 区分本地拒绝和执行后额度错误，补充启动前两个断点 |

### P8 最终验收 · 2026-12-19

最终生产代码及测试为 75ad972。macOS arm64，Go 1.27.2，Git 2.54.0，Node 24.21.0，npm 11.19.0，Python 3.15.2。状态、配置、插件、Git 仓库和二进制均隔离。Go 1.27 下 sonic/ast 提示回退到 encoding/json。测试环境和构建依赖沿用 P7。

| 检查 | 结果 |
|---|---|
| `GORACE=atexit_sleep_ms=0 go test -race -count=1 -timeout 20m -json ./...` | 00:17:28 至 00:25:34。按顶层事件统计共 374 项，373 通过，1 失败，退出 1。21 个包通过，internal/cli 失败，cmd/csm 无测试文件。未跳过测试用例，无数据竞争报告 |
| A01–A13 | 13/13 离线通过。按上文 P7 表逐名比对最终事件，再核对 A12 的 P0/P8 双版本及 Monitor。A08 为自包含夹具 |
| A14–A25 | 12/12 离线通过。`TestP8` 前缀的 12 个顶层测试、24 个子项通过。与 A01–A13 合并逐项核对共 68 个不同的 Go 测试或子测试名。进程测试见 [attempt_crash_test.go](../internal/cli/attempt_crash_test.go)，续接与边界见 [continuation_test.go](../internal/cli/continuation_test.go)，宿主和下游见 [recovery_actions_test.go](../internal/cli/recovery_actions_test.go) |
| 第 5 节过滤组 | 扩展 CLI 组 58/58，workflow、storage、workspace、verifier 4 包通过，executor、permission、instance、resources、dispatchbudget 等 13 包通过。预算修正后联合过滤 P8、CLI 与 Skills、派发预算、最后额度和协议失败共 29/29，其中 Skills 及命令一致性 8/8 |
| 独立 SDK | 在 sdk/go 执行 `GOWORK=off GORACE=atexit_sleep_ms=0 go test -race -count=1 -json ./...`，7 个包 67/67 通过，plugintest 无测试文件 |
| 静态检查 | 根模块和 SDK 的 go vet ./...、GOPROXY=off go mod tidy -diff 均通过，SDK 设置 GOWORK=off。变更 Go 文件 gofmt -l 无输出，git diff --check 通过 |
| 宿主和打包 | 最终二进制重跑 A17、旧 17 接管、六个独立 Git 样本和 Monitor 对照、手册演练均通过。手册本轮候选 5a0db5f1e032a416d4e6b8875e1415d7d5a52cd8，仍停在评审。临时构建和打包复测 Monitor 各 13/13，Python 5/5 |

唯一未通过的根测试仍是 [cli_test.go 第 486 行](../internal/cli/cli_test.go#L486) 的 TestExecutorEnvironmentVerificationCLI/skills_admission_after_environment_verification。预期 capability_admission_denied，实得退出 0。过滤组与全量一致。显式图 MCP 断言、TestDeriveLiveGateAuditCapabilities 和 TestHandshakeTimeoutTerminatesGroup 均通过。对照 e7316d5，原断言、Executor、执行运行层、独立 SDK 和 Go 依赖均无改动。

### 限制与合并建议

恢复依赖私有记录、受保护的 Git 引用、进程租约和可信本机文件系统。原子落盘仅保护 CSM 决定。启动前后的交界可能保守占用预算，不能由此断言外部动作已经完成或未发生。主动关闭继承锁的脱离进程及数据库、网络服务需要宿主另查。Git 回滚只覆盖可完整保存的受管变更。暂存冲突、特殊文件、内容不可完整保存、资源漂移和身份不完整时会限制或拒绝操作。direct 和私有普通目录均无 Git 接受或回滚能力。

未运行真实模型或在线额度、生产插件验收、系统安装和发布。未验证其他 OS、长历史高负载和桌面实装。缺少可选历史仓库 csm-test5，未做标签回放。未修改其他项目或个人 CSM 状态。建议进入代码评审，合并前须明确接受既有 Skills 例外，或在独立准入评审中解决并复测。当前 codex/static-graphs 仅有本地提交，main 保持 da6c628。

## P8 独立复核后修复

从干净的 codex/static-graphs f204d43 继续。按交接提供的外部 overlay 原样执行两个竞态测试，确认两项都实际运行，退出 1。两个 Builder 并行失败后，先 Rollback 再 Accept 出现 3 次实际调用，先 Rollback 再 Continue 出现 4 次。反序与双 Accept 都是 2 次。缺失业务输出时，独立进程内模拟副作用、Execute 和账本均为 2，错误地完成任务。没有访问真实服务。

### 混合处置的恢复授权

原 Resolve 只看最后一个决定。现从本图仍待处理的请求找到对应的回滚 Attempt，全部事故决定完成后，只要还有这样的请求，返回指向该任务的 recovered 中断并等待显式 --resume-build。处置历史和保留引用不参与后续是否应停的判断。既有中断、运行锁、预算及现场校验仍然生效。

TestP8MixedResolution 永久覆盖 Rollback 和 Accept、Continue 的两种顺序以及双 Rollback。逐项重提旧决定、两次查询和重复转暂停，在新进程中对当前中断授权，之后重提已消费的授权。授权前均为 2 次、2 条计费，0 次验证。授权后含 Accept 的两组均累计 3 次，原提交复用，其他三组累计 4 次。各组按对应次数设置硬上限，执行 3 个检查后待独立审批。与 TestP8Resolution、TestP8ParallelDecisions 一起执行 go test -race -count=1 通过，双 Accept 仍直接进入评审。

### 外部操作与丢失回执

第二个窗口发生在已调用 Execute 之后。运行层把缺失、解析失败等错误归入 protocol_error。调度器见 Git 干净就按协议额度重试。干净的文件树无法回答外部动作是否已生效。

保留 ClassifyBuilderFault 对协议、传输、额度等类别的判定。运行层进入 Execute 前撤销默认重放许可。进入后仅接受宿主 Go 代码掌握的明确依据。内部 ExecutionError.ReplaySafe 不序列化到 CEPP。插件宿主从 cmd.Start 的实际返回值区分启动前后，插件回复和 Retryable 无权设置。内置 Fake 的 protocol_error 场景是限定为内置程序及标准参数的无外部操作对照。自定义 worker 不享受该判断。两个现有重试测试将模拟故障明确标在实际 worker 启动前，原有次数、轮次和额度断言保留，新增处置与重放依据断言。插件、SDK 及权限协议未变。

对受管树仍需核对目录、Git 和剩余额度。发生过执行且缺少重放依据时保存原错误、已知用量以及 halt 处置，进入 uncertain_effects，禁止自动重试。迟到的失败回执也不能凭干净工作树直接丢弃。已确认的安全重试随 Attempt 持久化 replay_safe。旧版仍待执行的 retry 若缺少依据则转现场核对。已被后续尝试消费的重试和已发布历史不会重新打开。

TestP8ExternalReceiptGap 的五项均先复现重复派发，再通过修复版。覆盖缺失输出、JSON 截断、结构不符、适配器报告可重试的协议或传输错误。独立效果计数、调用数、账本都保持 1，原用量 30，重试额度未扣，工作树干净，未伪造结果或交付。只在宿主显式 Continue 后才有新调用。TestP8ReplayEvidenceCrash 在已保存重试请求后结束子进程。模拟旧记录缺少依据时拒绝直接续跑，保留 1 条派发。有依据时允许恢复并受协议额度限制，累计 2 条。真实受控插件进程的启动前预算拒绝和启动后畸形回执组通过，独立进程计数确认被拒的插件没有启动。

原始仓外 overlay 未修改，未把同名测试复制进仓。按交接命令重跑 TestReviewMixedResolution 和 TestReviewExternalReceiptGap，退出 0。四种有回滚的顺序均返回 recovered，双 Accept 返回 review_required，五组均各 2 次调用、2 条计费。缺失输出组退出 10，状态 interrupted，模拟效果、调用、计费均为 1。

### 并发顺序复核

第一次联合竞态回归暴露 TestP8MixedResolution 的双回滚断言把并发启动顺序当作声明顺序。实际两个节点都等待授权，派发仍为 2，中断按图中声明顺序指向 api。修正测试，按声明顺序核对首个待重启任务，并从期望集合逐个扣除授权后的实际 Attempt，额外拒绝重复、缺失及错误节点。生产逻辑未改。双回滚场景单独 -race -count=3 通过。原始 overlay 也额外执行 -race -count=3，三轮均通过，覆盖两种实际启动顺序。

另用临时 overlay 做两个独立对照。一个任务回滚后通过当前中断获准重启并发布，另一个任务随后失败并被 Accept。历史回滚决定仍在，原提交复用，累计 3 条派发、3 项检查，进入 review_required。另在 direct 和普通私有目录各模拟一次外部操作后丢失输出，都只开放 Continue 和 Abort，拒绝盲续跑，效果、调用与计费各 1 次。

### 复核后回归记录

2026-12-19，macOS arm64，Go 1.27.2。两项修复提交为 aba9c2f、5a5d93c，新增双回滚测试的顺序断言修正为 6758e36。相对 f204d43，9 个生产 Go 文件新增 86 行、移除 28 行，净增 58 行。6 个测试文件新增 247 行、移除 4 行。没有新增服务、状态机、模型请求、第三方依赖或 CEPP 字段。外部执行后的协议和可重试环境故障可能更早暂停，宿主需要核对真实外部系统的状态。自动重试所需依据只来自宿主可信代码。没有外部恰好一次保证。

以下竞态命令均在临时状态目录中用 GOPROXY=off 和 GORACE=atexit_sleep_ms=0 执行。使用仓外交接文件原路径设置 review，源文件和映射均未改动。两份仓内回归采用不同的测试名，因而可直接复跑独立复核。

```sh
go test -race -count=1 -timeout=3m -v -overlay="$review/overlay.json" ./internal/cli \
  -run '^TestReview(MixedResolution|ExternalReceiptGap)$'
go test -race -count=1 -timeout=10m ./internal/cli \
  -run '^Test(P8|TaskPlanRetryBudgets|TaskPlanDirtyFailureDoesNotReplay|TaskPlanPauseAndRetry|TaskPlanLastSlot|RoundRetryThenVerification|DispatchBudget|CrossProcessP7cBuilderFaults|CrossProcessGraphBudget|GraphRecoveryIntents|PlanRepairDoesNotDrainIndependentBranch|TaskPlanCrashBoundaries|OrdinaryShorthandAndGraph)'
go test -race -count=1 -timeout=20m -json ./...
```

- 修正断言前，联合过滤为 29/30。同期已编译的第一轮根模块为 375/377，失败是上述双回滚新增测试和已知 Skills 差异。
- 修正后，联合过滤 30/30。P8 共 15 个顶层测试和 36 个子项均通过。额外的真实受控插件故障组 TestExternalGoPlugin、TestPluginExecuteEnforcesSharedDispatchBudgetBeforeStart 通过。
- 独立 SDK 关闭工作区，竞态测试 67/67。两个模块 go vet、go mod tidy -diff 均通过。CLI 与 Skills 8/8，Monitor 临时副本离线构建与测试 13/13，Python 打包测试 5/5。临时 HOME 中模拟插件管理，核对了 3 份 Skills 目录和 2 份 Monitor 构建文件。没有安装或调用真实插件和模型。
- 最终根模块竞态复跑从 00:43:07 至 00:51:40，生产代码和测试对应 6758e36。377 个顶层测试中 376 通过，P8 15/15，子项 36/36，TestHandshakeTimeoutTerminatesGroup 通过。没有用例跳过或数据竞争报告。21 个包通过，cmd/csm 无测试文件，internal/cli 仍有一项基线失败，命令退出 1。唯一失败为 [cli_test.go 第 486 行](../internal/cli/cli_test.go#L486) 的 TestExecutorEnvironmentVerificationCLI/skills_admission_after_environment_verification，预期 capability_admission_denied，实际退出 0。原测试、准入逻辑、SDK 及模块依赖未改动。

这两处修复可以进入评审。保留原合并建议，先明确接受既有差异或另行处理准入策略。未合并 main、推送或发布。

## P9 程序恢复与发布边界

2026-12-19，`codex/static-graphs`。实施依据为[收尾计划](orchestration-closeout-plan.md)。起点与行为基线均为 `59e07f2a2b3df06e186e9eec96169a103d6d8465`。开工时有两份已修改的文档（导航、原计划）和未跟踪的收尾计划。保留原有内容，更新入口、链接与执行状态。上文 P8 的人工处置、命令和成本记录仅描述当时的版本。

### 实现与评审入口

| 本地提交 | 变更与核对位置 |
| --- | --- |
| `d40ef71` | P9.1 在 [Attempt](../internal/orchestration/attempt.go)、[发布](../internal/orchestration/plan_execution.go)与[存储](../internal/storage/taskplan.go)区分静态图可读性和写入版本。步骤分配、派发意图和账本预留先于执行。在独立 Git 索引中准备对象，先保存目标，再改变引用。正文、受保护提交、Session、请求消费和精确版本通过同一份 `run.json` 确认 |
| `91daf30` | P9.2 [调度器](../internal/orchestration/plan_scheduler.go)收齐已派发回执后，和 CLI 重启共用[按尝试恢复](../internal/orchestration/recovery.go)。[Git 恢复](../internal/workspace/recovery.go)核对独占权、基线、引用、现场摘要及已发生的引用变更。暂停分别保留，重试仍使用原运行层证据与预算 |
| `8dfe41b` | P9.2 复核修复。恢复写入不为缓存生成新版本。核验迁移或复验形成的后续版本，撤销下游检查的复用资格。补充并发保存失败、错图、缺失版本、截止时间及论坛返工测试 |
| `5a3fc9d` | P9.3 切换 CLI、三份仓内 Skills、Monitor、手册及打包检查。版本为 Schema 18、`csm-static-v1`、Plan v1–v3、Skill `m01.6`、`cepp/v2` |
| `11b2207` | P9.3 将双版本对照、正常派发成本及旧状态副本回退演练保留为[独立夹具](../internal/cli/testdata/verify_p9_compat.py) |

保存返回错误后，同一运行者停止派发和后续写入，在 Run 锁内重读磁盘。即使重命名已经成功，迟到的兄弟回执也不能再把未经确认的内存状态刷回。接管时由磁盘上的发布记录及其对象决定能否复用。故障注入只存在于临时测试构建。

恢复过程中只把能证明归属的受管树还原到本次 Attempt 的 `base`。保存的现场引用供审计，不进入活动链。核验或还原成功只说明本地基线可信。缺失重放证据时仍失败。若证据、故障类型、预算、Session 约束和截止时间都允许，则沿用 Node 和 Round 追加 Attempt。旧尝试和已消费账本保留，回滚后不沿用旧 Session。

### A26–A31 验收证据

| 编号 | 场景及结果 |
| --- | --- |
| A26 | [TestP9PublicationWindows](../internal/cli/attempt_crash_test.go) 的 14 个窗口覆盖分配前、分配后、意图、Git 准备、引用、HEAD、正文、发布以及破坏与重入。发布后复用版本 1，执行、独立文件记录、账本各 1，后继只做 1 次真实 `cmp`，等待新评审。缺正文或引用时为 `publication_integrity`，零后继。[TestP9WrongGraphPublication](../internal/cli/recovery_actions_test.go) 拒绝旧图同名版本、版本号缺失和无关的新版本，版本总数不增加 |
| A27 | 首轮还原到起始提交，TestP9RetryAndRepair 还原到上一成功版本，TestP9CrossGraphRollback 还原到导入提交 A，原图引用仍读到 A。强制续接失去有效 Session 时失败。保全的文件可用 `git show` 读取。TestP9UnownedHead 构造同父、同说明的其他提交，保留未知 HEAD。再次编辑或替换同计数账本均阻断还原 |
| A28 | [TestP8ExternalReceiptGap](../internal/cli/replay_test.go) 覆盖缺输出、畸形、Schema、适配器及传输错误。每项 Execute、独立模拟操作、消费账本均为 1，已知用量 30，零重试、零版本、零交付。TestP8ReplayEvidenceCrash 在重试决定落盘后杀进程，丢失证明时保持 1 次，有证明时累计 2 次且协议预算只扣 1。TestP9RetryAndRepair 的协议额度 0/1 分别累计 3/4 次，含独立兄弟。重试仍在第 2 轮且使用新 Session。TestP9DeadlineDuringRetry 在退避中到期，退出 124。TestP9UnmanagedAndRemoteBudget 证明 direct 和私有目录保留原文件，远端报额度错误仍算执行过 |
| A29 | TestP9PublicationSyncFailure 和 TestP9PublicationSyncParallel 在原子替换后仅注入一次保存错误。单节点复用，双节点共 2 次执行和 2 条消费，只确认 1 个版本。两个进程争锁时后到者退出 1。在回滚意图落盘后、还原已执行但尚未记账时分别终止进程，重入不重复消费。并发成功与丢失回执组合保留成功提交，两条丢失回执分别记录失败。受影响的旧检查标记为 `revoked`，旧批准被拒，失败节点无交付 |
| A30 | TestP9ParallelRecoveryAndPauses 使用屏障让两个 Builder 都进入 Execute，以第一个回执落盘控制返回顺序。9 组组合各跑两种顺序。每次响应重新加载状态。无决定时每节点 1 次。两条质疑只驳回第一条时仍各 1 次。正常完成搭配限额或质疑的对照组处理后累计 3 次，只有待办节点再执行。安全重试搭配暂停或双质疑处理完后累计 4 次，均经 3 项检查后重新等待评审 |
| A31 | TestP9RetiredDecisions 覆盖 3 个旧参数和 4 个旧决定，逐项退出 1，状态树不变，零追加执行。TestLegacyReadOnlyMatrix、TestPlanSchemaVersionsAndIsolation 和下文两版 CLI 对照验证历史查询与写入边界。CLI 帮助、三份 Skills、只读 Monitor 和打包检查同步 |

### 原有约束的回归

- A01–A13 按[原验收表](#验收证据)逐名比对根模块测试事件，覆盖普通与工程图、依赖交接、并发、定向返工、候选复验、预算、隔离、历史读取与交付。A08 使用仓内自包含论坛样本，未读取个人项目。
- A14–A18 由 TestP8AttemptCrash 的 7 项覆盖。意图保存失败无消费，绑定失败的账本项未消费。只有分配或未绑定意图时不复用步骤号。预留已经绑定且回执未知时保守记 1 次。direct 编辑和失败落盘窗口都保留原字节，发布后不重复执行。
- A19–A20 的人工交互由 A27–A31 取代。保留进程终止、保全、再入、现场变化、独立副作用及旧响应拒绝检查。验证、合并和候选迁移缺少可确认事实时保持 `recovery_blocked`，只允许诊断和终止。
- A21–A23 由 TestP8ContinuedRepairs、TestP8SharedImport、TestP8InheritedBoundary 覆盖。续接后的定向返工、同一历史输入的两种消费顺序及并发、继承树上未确认写入的跨图阻断均保留。
- A24 由 TestP9RecoveryDownstream 将原人工接受改为受控故障、自动还原和安全重试。重建后端与复验候选分别共 6/5 次，包含一次没有发布的故障尝试。保留前端提交，数据库旧版仍有 bug，新版为 fixed，候选绑定新集成提交，旧审批失效，最终 SHA 与验证 SHA 一致。无故障对照仍为 5/4 次。
- A25 由 TestP8ExternalReceiptGap、TestP8ReplayEvidenceCrash、TestP9UnmanagedAndRemoteBudget 与 TestCrossProcessP7cBuilderFaults 覆盖。普通私有目录和 direct 都不虚构还原，真实执行后的错误不能当作派发前拒绝。

### 双版本、派发成本和回退

在同一个临时 Git 仓库运行两版 CLI，各自使用隔离状态根。普通图为 `run --executor fake --task "Check contract"`，工程图另加 `--workspace DIR --workspace-mode worktree --verify-cmd "cmp expected.txt value.txt"`。都绑定独立账本，`--max-live-turns 2`。在仓库根目录可复跑以下命令。

```sh
(
  set -eu
  umask 077
  lab="$(mktemp -d)"
  mkdir "$lab/p8"
  git archive 59e07f2 | tar -xf - -C "$lab/p8"
  (cd "$lab/p8" && go build -o "$lab/csm17" ./cmd/csm)
  go build -o "$lab/csm18" ./cmd/csm
  python3 -B internal/cli/testdata/verify_p9_compat.py "$lab/csm17" "$lab/csm18"
)
```

最后一次对照使用基线归档和 `11b2207` 的 CLI，退出 0。预演均不创建 Run 或账本。两版普通图均退出 0，取回相同文本，无工程交付。两版工程图均先退出 10，批准后退出 0，批准前后账本字节相同。合法空差异的验证提交、交付提交和原仓库 HEAD 均为 `470ccbbee30189332ec0336596e69e0102a11f2a`，原工作区干净。

| 样本 | 步骤意图 / Attempt / 已消费账本（两版各自） | Fake 报告用量 | 真实检查 | run.json 字节 17 → 18 |
| --- | --- | --- | --- | --- |
| 普通图 | 1 / 1 / 1 | 30 tokens | 0 | 10,511 → 10,647 |
| 工程图 | 1 / 1 / 1 | 30 tokens | 1 | 17,566 → 17,701 |

两类正常任务都没有新增派发。字节数受路径和时间戳影响。上述用量是 Fake 固定回执，没有测量真实 API 价格、模型延迟或吞吐量。

另从[最小 CLI 实测](#最小-cli-实测)原样提取两段完整示例，在同一临时环境用 Schema 18 复跑，脚本退出 0。note 预演为 ready，0 次执行。delivery 在新建的另一份样本上通过 1 次 `cmp`，批准后的提交与 `git rev-parse HEAD` 相同。以下为实际输出选取的字段。

```jsonl
{"run_id":"note","storage_schema_version":18,"status":"completed"}
{"graph_id":1,"node_id":"task","text":"Fake Executor simulated agent work."}
{"run_id":"delivery","storage_schema_version":18,"status":"completed","delivery":{"final_commit":"5d8555b17472ad953147a2fefdb0cd30e4dbfc78","verified_commit":"5d8555b17472ad953147a2fefdb0cd30e4dbfc78"}}
```

交叉调用 `resume --abort`、`runs recover --to-pause`、`runs recover --abort`、`runs cleanup` 和 `cancel --attempt`。两个方向各 5 次都退出 1，每次均比对整个状态根的相对路径和文件内容摘要。P9 查 Schema 17 的两图同名任务时，`status`、`runs inspect` 的尝试、版本、结果、图摘要及用量与 P8 一致。两张图的版本 1 正文、列表中 4 个 Run 及旧终止审计均可读。

| 状态根 | 路径条目 | 交叉操作及只读查询前后相同的 SHA-256 |
| --- | --- | --- |
| Schema 17 | 138 | `82f3915c2e3d81297b4c21165b51541798a81bb83079d3e8a39f738981057a25` |
| Schema 18 | 110 | `b637125bac2105ded82f1684026da74eaf565a61260dd85e7f42865d52be762c` |

**迁移与回退。** 新任务用新状态根。Schema 12–17 在新 CLI 中只读，历史查询无需原地改写。继续旧暂停任务时，保留新状态根，用匹配的旧二进制、旧插件、原状态及工作树的可信副本恢复。不要直接改 Schema、摘要或路径绑定。夹具把 Schema 17 的普通暂停任务复制到独立根，用旧 CLI 完成第 2 图，累计仍为 2 次，原目录摘要不变。未对真实工程工作树做跨路径迁移。Schema 18 任务须保留匹配的二进制和状态。

**宿主切换。** 移除 `resume --decision accept|continue|rollback|abort`、`resume --scene`、`resume --attempt`、`resume --continue-session`、异常续做提示和可执行的 `recovery.actions`。保留通用 `resume --abort`、`runs recover --abort`、`cancel --attempt`、评审返工 `--rollback-to`、常规会话续接和业务决定。历史审计仍可解码。新的操作顺序见[运行手册](runtime.md#异常恢复)。

1. 调用方重启 CLI 后先用 `runs recover --run-id ID` 只读检查。活跃锁或进程租约阻止接管。
2. 可接管时用 `runs recover --run-id ID --to-pause` 持锁核验，期间零派发。失败时检查非零退出码、`error.node`、尝试和恢复记录。已还原本地基线与外部影响已确认是两个独立事实。
3. 只有 `recovered` 才按恢复流程提交 `resume --run-id ID --interrupt-id CURRENT --resume-build`。遇到限额、质疑、评审等业务暂停时逐条响应当下的 ID。终态不可通过重提激活。

### 验证环境和实际命令

macOS arm64，Go 1.27.2、Git 2.54.0、Python 3.15.2、Node 24.21.0、npm 11.19.0。Go 使用已有模块缓存，`GOPROXY=off`，`GORACE=atexit_sleep_ms=0`。状态、插件、资源、配置、实例、构建及 Git 样本均在临时目录。并行运行的测试命令使用不同状态根。以 `-json` 收集全量和 SDK 的通过、失败及跳过事件，父测试和子用例分开计数。

```sh
go test -race -count=1 -timeout=10m -v ./internal/cli -run '^Test(P9|P8|TaskPlan|DispatchBudget|GraphRecovery|RoundRetry)'
go test -race -count=1 -timeout=20m -json ./...
go vet ./...
(cd sdk/go && GOWORK=off go test -race -count=1 -json ./... && GOWORK=off go vet ./...)
go test -count=1 -v ./internal/cli -run '^Test(InstalledSkills|Skill|CLIHelp|CLIVersion)'
python3 -B -m unittest discover -s packaging -p 'test_*.py'
git diff --check
git status --short
```

额外使用 `go test -race -count=1 -v ./internal/cli -run '^TestP9RecoveryDownstream$'` 复测论坛，1 个顶层、2 个子用例通过，退出 0。该用例加入时根模块复跑已启动，因此另用包含它的完整 CLI 过滤组复跑。单独运行结果不重复计入全量。

**单列的 Skills 准入差异。** 在独立的 `git archive 59e07f2` 副本运行下列命令，确实选中 1 个父测试和 1 个子用例，退出 1。基线与 P9 均在 [cli_test.go](../internal/cli/cli_test.go) 第 486 行预期 `capability_admission_denied`，实际命令退出 0、状态 `completed`。保留原策略和断言。环境校验后的能力准入需另案处理。

```sh
go test -count=1 -v ./internal/cli -run '^TestExecutorEnvironmentVerificationCLI$/^skills_admission_after_environment_verification$'
```

**构建及配套检查。** 两处 `go vet` 均退出 0。关闭工作区后的 SDK 竞态测试退出 0，67 个顶层、88 个子用例通过，7 个包通过，另 1 个包无测试文件。CLI 和 Skills 过滤组退出 0，10 个顶层测试通过。Python 打包退出 0，6/6。临时副本执行 `npm ci --offline`、`npm run build`、`npm test` 均退出 0，Monitor 14/14。用临时 HOME 和替身 `codex` 运行打包脚本，逐文件比对 3 个 Skills 目录和 2 个 Monitor 构建产物，一致。只检查生成的安装内容，未实际安装。

临时 CLI 的 `version`、`help --json` 和带隔离 `--instances-dir` 的 `instances list` 均退出 0。逐项检查帮助中的保留、删除参数。执行[离线演练](runtime.md#离线演练)的 shell 片段退出 0，其中 Fake 命令如期退出 1，定位到 task 的一次 `env_error`，基线已还原，外部影响未知。

### 调试记录及边界

- macOS 临时路径存在 `/var` 与 `/private/var` 两种表示。最初受管树归属检查会拒绝同一路径。比较前解析实际目录，继续核验注册、分支、基线和引用。未知 HEAD 用例仍保留现场并失败。
- 初版保存失败注入也影响接管进程。调整为重命名后只失败一次，随后允许正常存储，由并发测试核实运行者本身能阻止迟到写入。重试证据丢失注入也限定在重试决定形成之后。
- 复核发现，通用保存逻辑可给缺失版本的缓存补版本。恢复阶段关闭自动发布并校验当前版本来源。发现撤掉下游结果后旧检查仍可能进入复用候选，增加撤销标记和复验断言。一次临时过滤表达式写错导致命令退出 1，修正后重新执行并核对命中，未将该次作为验收。
- 验证范围为 macOS arm64、本地 Fake、受控测试插件和临时 Git，未验证其他平台、真实模型、已安装宿主、硬件断电持久性或外部系统幂等性。测试进程在明确窗口被终止，目录同步错误用替身模拟。无法凭进程租约发现已主动关闭租约的脱离进程，不能用本地回滚撤销外部操作。引用、索引、Git 历史或内容无法核实时保留现场并失败。
- 本机缺少可选的 `/Users/hiya/csm-test5`，未做带标签的历史回放。依赖 sonic 在当前 Go 版本提示回退到 encoding/json。未写入个人配置、真实历史 Run 或已安装软件，未合并、推送或发布。

### 最终回归与交付判断

- 首轮根模块竞态测试于 02:36:18–02:46:51 运行，退出 1，顶层 377/378 通过。随后对恢复发布、已撤销检查和迟到写入做了上述补强，在相同隔离条件下另起根模块复跑。
- 指定的 CLI 竞态过滤组最初为 41 个顶层、54 个子用例。补强后为 42 个顶层、57 个子用例。纳入 A24 的最后一次为 02:46:52–02:54:31，退出 0，43 个顶层、59 个子用例全部通过。实际选中 TestP9 12 项、TestP8 6 项、TestTaskPlan 19 项、TestDispatchBudget 4 项、TestGraphRecovery 1 项、TestRoundRetry 1 项。其中 TestP9 有 42 个子用例，TestP8 有 17 个子用例。
- 最终根模块复跑为 02:44:10–02:57:51，退出 **1**。379 个顶层测试中 378 通过，1,100 个子用例中 1,099 通过。父、子失败均对应同一项已知 Skills 准入差异。21 个包通过，`cmd/csm` 无测试文件，`internal/cli` 失败。无测试跳过，无数据竞争报告。按包和用例名核对，全量中的 CLI 过滤集合与 42 项那轮完全一致。最后 43 项那轮仅多出 A24 和它的两个子用例。原 A01–A13 表中的 50 个不同测试或子用例名均有通过事件。
- 11 份文档及 Skills 共 154 处本地链接，其中 39 处带标题锚点，检查通过。修正了旧处置章节链接。变更的 Go 文件均通过 `gofmt -l` 检查，工作区与相对 `59e07f2` 的 `git diff --check` 均退出 0。提交本报告前 `git status --short` 仅列出本文件。

**交付本地评审。** A26–A31 和保留的回归约束已在上述离线范围验证。未发现新增失败。全量仍有一项已复现的基线差异，不能标为全绿。合并、推送和发布留待单独决定。
