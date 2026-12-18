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
