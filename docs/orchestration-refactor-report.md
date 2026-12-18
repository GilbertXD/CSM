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

独立复跑 TestTaskPlanLastSlot、TestTaskPlanVerifyRepairs、TestTaskPlanCrashBoundaries、TestTaskPlanParallelReviewRollback、TestT05AndT06TaskResourceIsolationPauseGlobalUpdateAndTamperBlock 全过。最后名额 1 次，验证修复动作 continue、continue、new，恢复前后均 2 次，未确认回执阻断。另有长矩阵在基线测试进程继续运行。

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

P4 长矩阵除 TestT05AndT06 对新记录仍断言 15 外均通过。改为精确断言 17，隔离、篡改和配置变更检查完整保留，和 replan_binding_change_rebuilds 一起复跑通过。

## P5 · 图边界与恢复

--hold 等待 graph_complete，resume 以图号和一次性 interrupt_id 接收 next / finish / stop。停止后不可直接交付。归档冻结图与绑定，Git 树、检查和 Attempt 保留 Run 内编号。下一图重新绑定，每图任务额度单独计，Run 上限、代理、全局授权、交付条件、账本和截止时间固定。正常 next 不扣重规划次数。replan 归档前图，仅保留原规则允许的同契约复用与命令缓存，不能传递审批或旧 Session。

TestSerialGraphInputsAndSessions 三图累计 2+2+1 次。重名 api、显式选择单份正文、错版本、强制续接相容/模型不相容、Git 父提交、原仓库 HEAD、旧响应及重复收尾均已检查。TestCrossProcessGraphBudget 启动独立二进制，切账本拒绝，原 1/1 上限保持。TestNoEngineeringDowngrade 两张纯分析图均无法完成工程 Run。TaskPlanChallengeAndCommandRevision、TaskPlanExternalPlanner、ReviewExternalScriptDrift 通过。保守限制为只允许续接紧邻前图的私有工作区，已失效版本只读。共享账本阻断的预留保留 not_dispatched。

## P6 · 宿主切换

所有 run 和 resume 进入 planCommand。单任务绑定、工作树、可信检查、外部计划、版本化查询、中止、取消与串行图操作见 README 和 orchestration.md。csm version 使用 m01.6 / 17 / csm-static-v1，三个 Skill、onboard、estimate、Monitor 和本地打包元数据 0.4.0-dev.0 同步，CEPP 仍为 v2。Monitor 从结构化节点读取复用，按图选择尝试、轮次、检查、版本，排除未派发预留。用量未知保留空值。拒绝命令时保留策略冲突来源。普通完成不返回工程验收。

恢复前核对绑定、资源和凭证，明确回退旧 CLI 的提示。退出 0 表示命令成功，查询时仍要看 Run 状态。1 为拒绝或失败，2 为中止或派发预算耗尽，10 等待，124 超时，130 取消。统一图用 max_steps_exceeded 表示执行上限，区分原因看 error、events 与 used。单任务保留原 4/3 返工额度，显式计划默认 3/1。旧 Mock 脚本和单步 Planner JSON 改为明确报错。

CLI 短矩阵先出现策略来源、预演错误响应、旧断言字段及直接目录多余 Git 探测等问题，逐项修复。TestDispatchBudgetBlocksRetryBeforeSecondExecution 改用不写文件的 protocol_error，原 protocol_error_always 会写入半成品，单列为禁止自动重放。评审和验证额度用真实 Git + 本地命令。TestCrossProcessP2/P3/P4、TestCLIRunsInspectMultiStep、TestCrossProcessP5InstanceSnapshotAndIsolation、TestCEPPProductionWorkflow、TestCEPPTransportResume、TestSDKExternalConsumerLocalReplace、TestResumeRefusalPreservesCheckpoint、TestSkillDriverStagesAndReusesWithoutReplay 通过。P6 综合过滤 20 通过、1 项旧 Planner 参数失败，迁移为 --start-paused 后 TestPlanSingleBuilderBaseline 及另外 8 项通过。TestLegacyReadOnlyMatrix 对 12–16 各查两次、拒绝 5 类写操作，含损坏样本，文件集合及内容不变。TestCrossProcessP7aWorktrees 修正夹具快照时点后通过，P7b 真实失败报告和篡改、P7c 脏工作树与新会话重试均通过。Monitor 临时目录 npm ci、build、test 共 12 项通过。首次从仓库以 --prefix 指向外部副本时 npm 误报缺少 monitor，自副本目录执行成功。未改动用户安装。

对应前五阶段提交依次为 77b1ea4、9a0efa6、e9488a3、98eb8c7、a586054，P5 为 5e375f4。

## P7 · 退役固定引擎

P6 提交 40c6d3d。完成入口替换及对照后，移除固定 Eino 图、专用路由、旧回调与恢复入口、Mock 角色脚本执行器和 CLI 中的固定流程。保留 Fake、隔离测试插件及只读历史解码。旧快照、旧存储恢复和检查点写入夹具仅编译进 storage 测试，继续验证历史摘要和损坏条件。生产代码中 `csm-m01.4-v1` 用于旧快照读取，`csm-task-plan-v1` 用于历史版本识别和估算输入。更早图号用于列表的不兼容诊断。旧参数只用于迁移报错，CEPP、实例协议和执行器准入未改。

一次执行只有一条主路径。CLI 解析配置和授权、预检并固定资源，workflow 校验两层 DAG，orchestration 持有 Run、图调度和交付策略，roleadapter 负责工程角色约束，execruntime 完成每次调用。Eino 触发实际任务边、并发执行回调并传递有版本的发布引用。CSM 处理名额、互斥、Git、验证和持久化。中断后由同一份记录重编译，没有第二个恢复游标。旧计划输入仍上工程图，在线验收代码只改用单次步骤预留，未改变能力证据判断。

新增故障检查覆盖图间锁和脏目录、外仓提交、缺失会话、过期代次、损坏正文、执行业务前的账本替换和回退、适配器 panic。封存后按图读取当时的工作树描述和本图计量。旧版本可定址，失效标志保持到节点重新确认。临时运行目录逐级核对权限与目录类型。任何未确认的尝试或在途副作用都不能直接切图。生产快照写入对已有记录再次检查版本与摘要。

开发时根模块 go vet 首轮发现 5 处跨包未命名字段，改为按字段赋值。曾对非 Git Instance 提前检查工作区，导致策略冲突来源被遮蔽，恢复先解析实例的顺序后 TestCLIInstanceSecurityAndRemoval 和 TestPolicySelection 原断言通过。TestRecoveredNodePanic、TestPreflightPanicDoesNotAllocateOrExposeLaunch 通过，异常值不进入 Run。首次从临时路径使用 npm 的 --prefix 报缺少 monitor，macOS 下同一副本用物理路径 pwd -P 成功。Monitor 新加重试及返工计数后，原完整对象断言缺少两项，增加精确的 0 和 1 断言后 12 项全过。没有修改依赖锁的数据来规避错误。

### 准入等价复核

在 e5a4772 之后单独复核原第 496 行。将原 Skills 断言放入独立子测试，错误期望、资源、认证和受控插件均保持，父测试仍失败。这样原先被 Fatal 阻断的装配、暂停、恢复和实例检查也能执行。隔离导出 da6c628 并仅作同样的子测试分组，对照发现旧简写单独提供 --run-mcp-file 时校验 managed_mcp，显式图和含资源引用的选择还校验传输子类型。合流后一度对简写多传 stdio，导致原本通过的临时 MCP 装配被拒绝。已恢复这处输入差异。显式 Plan 3 另有缺少 stdio 证据必拒绝的断言。未修改能力目录、准入判定、G5 证据派生、测试插件能力或原 Skills 断言。两种入口的历史差别与 Skills 差异都应留给单独的准入评审。

`TestExecutorEnvironmentVerificationCLI` 在相同条件下依旧只因 Skills 子项失败，其他装配和续接检查跑完。复跑 `TestTaskPlanManagedPreview`、`TestCLIInstanceSecurityAndRemoval`、`TestT05AndT06TaskResourceIsolationPauseGlobalUpdateAndTamperBlock` 和显式图 stdio 子测试通过。
