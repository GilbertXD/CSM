# 运行时调度与权限

## 调度和交接

Plan v1、v2 都按真实依赖边运行。前驱发布检查点和交接结果后，Eino 立即触发满足全部依赖的后继。就绪任务按计划声明顺序竞争名额，达到单个 Executor 上限时可跳过该任务。Join 按依赖声明顺序汇合。验证命令校验整个仓库的引用摘要，期间独占 Git 引用，已派发的 Builder 可继续在各自工作树中运行。局部验证失败时，重新计算目标和后继。无关任务保留执行位置，先前已派发的同一任务必须交回执行结果后才可再次启动。

`groups` 仅保留为兼容预览。使用 `csm status --run-id ID` 中的 `nodes` 查看实时状态、阻塞前驱、等待原因和就绪时间。`schedule_history` 记录恢复或局部复验前被替换的节点状态。`attempts` 记录实际派发，含重试。只有 `review_repair` 和 `verify_repair` 计入 `rework_count`。工作树、验证报告和交付仍由 Core 绑定到提交。

### 文件归属与返工

使用 `--plan external` 时同时传入 `--task`。已知文件归属时，在 Builder 上填写 `outputs`，例如 `["app.py", "README.md", ".gitignore"]`。目录路径以 `/` 结尾。Core 校验提交差异是否在列表内，并要求每个声明产物在交接时存在。省略或留空时由任务正文约定归属，没有额外的路径校验。产物校验不能替代文件系统权限。

`inputs` 可列出实际依赖的上游文件或目录。未列出时，上游提交整体参与失效判断。上游返工导致输入变化时，下游默认在新基线上重新派发；此时尝试模式也可能为 `replan`，计划修订号不一定变化。Monitor 按修订号统计重规划。

在 Plan v2 Builder 上显式声明 `inputs`、`outputs`、`depends_on` 与 `revalidate_with`（引用同一候选来源上经零个或多个系统 Join 可达的可信检查 ID，并把契约与验收脚本列入 `verification.global_paths`）后，若上游变更全部落在显式输入内且原产物来自同 Run、同计划修订、同有效绑定的已验证链，Core 会将原任务差异 `old.Base..old.Head` 重放到新上游基线生成待复验候选（存储 Schema 16 隔离，避免旧 CLI 误交付），随原 DAG 进入 Join 与 Verifier 完整复验后才进入 `review_required`。全局路径变更、未映射改动、绑定或修订变化会回退到重新构建；引用损坏、工作树污染或产物漂移直接阻断；复验失败按唯一目标与预算定向修复，责任不明暂停交回 Planner。`status` 的 `retentions` 与只读 Monitor 区分产物提交与集成验证提交，待复验候选不会显示为已完成或已验证。

多任务 Builder 成功交回后，Core 在建立检查点前将未跟踪且未被 Git 忽略的 `__pycache__/*.pyc` 普通文件移到该工作树旁的私有 `python-cache-*` 目录，并记录数量。已跟踪文件、逐文件声明的产物照常检查。此处理不修改历史检查点。

## 执行环境和协作契约

新计划默认使用独立 Worktree。真实插件的普通任务需要工作区外写入限制。当前已验证的实施路径是 macOS Host Sandbox。它保护原项目、其他任务和 Git 共享元数据，允许当前任务目录、私有会话与步骤目录、私有短路径运行目录和 /dev/null。网络默认开启，审批沿用已验收的非交互预设。允许读取和联网意味着不保证数据保密。仅有配置隔离的执行器需要用户明确授权本 Run 的 `--allow-weak-isolation NAME`，计划不能自行授予或覆盖全局限制。单任务 direct 模式把指定目录作为工作区，请勿把需保护的原仓库作为 direct 的可写目录。

`csm executors list --brief` 的 supported 给出当前选择下的静态能力摘要。Core 对显式要求的续接和托管资源进行逐项准入，按需查询详细验收。旧版 Permission 入口保留为兼容层。无显式 proxy 块时，采用启动环境中通过无凭证格式校验的 HTTP_PROXY、HTTPS_PROXY、ALL_PROXY、NO_PROXY 及小写形式。旧 Run 保留固定的传输配置。不要复制整份个人配置。

Role v1 固定 Planner、Builder、Verifier、Reviewer 的职责。计划固定文本和版本，Builder 首次、修复和续接都收到职责、任务和运行事实。任务只需要描述具体工作，可选字符串 `interfaces`、`self_check`、`completion` 补充交接与结束条件。未提供 workspace 的 Builder 使用 worktree。资源由 Adapter 装配，执行器自主选用。

## Run 级验收

Core 将绝对路径脚本（py、js、mjs、cjs、ts、rb、pl、sh、bash、php、lua、ps1）和 `input_args` 指定的绝对文件参数固定到 Run 下的 acceptance 目录，按 SHA-256 区分内容。每个输入为不超过 32 MiB 的普通文件，不允许符号链接。例子如下。

```json
{"id":"flow","kind":"custom","argv":["python3","-B","/path/check.py","/path/case.json"],"input_args":[3]}
```

原文件变动不会影响已创建的快照。修订时重新传入 --verify-spec 才会采纳新内容。检查依赖的其他模块、相对路径文件、解释器、服务及环境不会递归归档。依赖相邻文件的脚本应置于 Git 内并用仓库相对路径运行。macOS 的 Git 绑定验证只允许写私有 HOME 和 TMPDIR，验证输出应写标准输出。快照缺失或内容不符会阻止确认。历史记录没有的输入无法追溯补齐。

Monitor 区分显式返工、计划修订、重规划派发、Builder 直接复用（不计纯批准遍历）以及候选复验通过和失败。重规划派发可能是新工作，不推测业务意图。

## Permission Profile（兼容入口）

使用现有用户配置中的顶层 `permissions` 作为授权上限。以下片段限定 CSM 可以装配的 MCP 服务，其他项继承原运行环境。修改上限必须得到用户明确授权。配置文件、CLI 参数、宿主验证命令和插件属于可信输入，宿主必须使用用户指定的配置。

```json
{
  "permissions": {
    "managed_mcp": {"allow": true, "scope": ["docs", "issues"]}
  }
}
```

Instance 的 `instances create` 和 `instances update` 支持 `--permissions`，接受 JSON 对象或文件名，更新会替换整个预设。单 Builder 的任务参数是 `--builder-permissions`。多任务计划直接在目标 Builder 中添加 `permissions`。例如以下任务要求工作区只读、禁止监听端口且只允许装配 docs。

```json
{
  "permissions": {
    "workspace_write": {"allow": false},
    "local_listen": {"allow": false},
    "managed_mcp": {"allow": true, "scope": ["docs"]}
  }
}
```

逐层继承，全局、Instance、任务只能逐步收窄。授权允许使用某项能力，实际可用性还取决于执行器和资源绑定。上限本身不会启动工具或开放网络。未指定且无已知运行策略的项显示 `allow: null`。拒绝、作用域限制和 `require_enforced: true` 都要求可信执行保障，无法实施时派发前报错。作用域按精确值检查，禁止空列表、通配符扩张和越权覆盖。授权在选定计划时固定，后续修改 Instance 不会影响已绑定的任务，重规划仍沿用本 Run 的全局上限和代理。

| 分类 | 键 | 首版边界 |
|---|---|---|
| 文件系统 | `workspace_read`、`workspace_write`、`outside_read`、`outside_write` | macOS 的 CEPP Host 沙箱支持整工作区只读或工作区写入，保护元数据。工作区外默认保留会话、步骤目录和 /dev/null 写权限。尚无任意目录白名单或读取隔离 |
| 命令和进程 | `shell`、`background_process`、`system_install` | 不保证细粒度拦截。超时和进程清理仍然有效 |
| 网络 | `internet`、`local_service`、`local_listen`、`lan` | Host 沙箱关闭工具网络时禁止监听和直接联网。配置共享模型代理时仅允许其回环端口，互联网和局域网完全隔离均无法保证 |
| 交互 | `browser`、`desktop` | 不能保证限制，必要验收由获授权的宿主执行 |
| 扩展工具 | `managed_mcp` | Core 校验实际启用的托管服务名，越界拒绝。仅保障 CSM 的授权入口，不拦截其他程序自行发起的调用 |
| 宿主数据 | `personal_config`、`extra_credentials` | 私有 HOME 和凭据选择器不保证工具读取隔离。必要模型认证单独管理 |

`scope` 使用字符串数组。工作区路径为相对路径，外部目录为绝对路径，端口为十进制字符串，域名为小写主机名，MCP 为服务名。首版可以校验受管 MCP 和现有代理端口范围，不能用端口列表新开网络。目录、域名和自定义监听范围可解析，要求实施时会拒绝。

`csm executors audit NAME` 的 `permission_support` 描述默认运行环境。使用 `--dry-run` 核对具体任务选择。`effective_permissions` 在单任务预检顶层、多任务的 `bindings.<id>.resolution` 和单任务状态的 `builder_policy` 下。每项分别记录允许值、来源、范围、能力、保障等级和依据。`Enforced` 只涵盖列出的宿主机制，`Configuration` 表示仅有适配器配置，`Unsupported` 表示缺少可信限制。声明支持和隐藏工具均不能证明隔离。执行提示逐次从策略快照、真实工作树、组装资源、交接和验收分工生成。受限操作应报告所需权限和未完成检查，不得反复尝试绕过。

## 只读 Monitor 和计量

按 [README](../README.md#optional-csm-monitor) 构建并使用匹配的 CLI。任务图从 `depends_on` 连边，时间轴使用派发和系统节点实际记录。点击节点可核对授权范围、资源名、返工和提交证据。旧 Run 没有调度或权限记录时保留未知。面板只调用列表和状态查询，不输出任务正文、指令正文、凭据、会话、MCP 参数、完整日志或本机仓库路径。

`usage_summary` 按尝试、任务、执行器和 Run 汇总。`model_turns`、`provider_requests`、`requests_with_retries` 各自记录已知小计与缺失项。费用使用 `status --rates`，Monitor 服务进程可设置 `CSM_MONITOR_RATES` 指向同一费率文件。没有费率时不估算费用。保留 Run 和 Executor 派发预算及超时，不增加模型请求、Token 或费用硬上限。

## 空谷回归记录

2026-12-14，原 Run `forum-fullstack-20261214` 有 6 个节点、4 次派发、1 次前端评审返工和 5,775,439 个 Token。Pi 两次报告共 62 个模型回合，Hermes 报告 9 次供应商请求，Codex 未提供对应计数。原始后端派发比数据库执行结束晚约 403 秒。

在隔离 Git 副本上对比基线 `7f0efe6` 和本阶段实现。使用原计划的依赖、输入输出和检查目标，Builder 由测试执行器重放提交文件。数据库、前端、后端和前端修复分别取自 `a6db151`、`f625957`、`ce44d10`、`970e747`。等待时间按原耗时约 1/100 设置为 1.02、5.04、3.21、0.15 秒。Git、工作树、检查点、合并和命令验证均实际执行。

| 同一轮对照 | 数据库执行结束至后端派发 | 到首次评审 | 含返工与批准的总时间 |
|---|---:|---:|---:|
| 原批次调度 | 4.89 s | 14.94 s | 21.71 s |
| 依赖就绪调度 | 0.91 s | 13.04 s | 21.25 s |

两版都通过两轮共 6 项命令验证，最终 Git 文件树与原交付 `25b1971` 一致。新版后端与前端有约 3.09 秒重叠。独立重跑论坛 11 项 Python 测试和前端语法检查。原 Hermes、Codex、Pi Instance 通过本机预检。此次未重新调用付费模型，也未重做浏览器端业务验收。缩时重放受本机负载和 Git 开销影响，不能外推线上耗时或费用。

可复跑仓库内的确定性调度和权限检查。

```sh
go test ./internal/cli -run 'Test(PlanReadyHandoff|PlanRepairDoesNotDrainIndependentBranch|TaskPermissionsAndContext)$' -count=1
go test ./internal/permission ./internal/usage ./internal/executor/pluginhost
npm --prefix monitor run build && npm --prefix monitor test
```

## 纸间返工回归

2026-12-14，`forum-csm-test4-20261214` 的数据库首轮执行结束后约 0.98 秒派发后端，前端仍在执行。数据库返工后，后端因未声明的产物范围被渲染为空列表而提出计划异议。原 Run 停在第 5 次派发，首轮集成验证绑定 `02d9719`。宿主独立交付了 `991717c`，不能把旧验证记录移到该提交。

用两种计划分别在隔离仓库重放。第一种沿用正文约定，第二种声明三个 Builder 的产物以及后端输入 `db.py`。模拟执行器从历史提交恢复代码和两份字节码，实际运行调度、Git 检查点、复验与交付。两次都复用前端、隔离两份缓存，通过两轮各三项检查和独立并发读取复现，最终文件树均为 `3a4ed5bb982ce8c24a32a79bc26a16fc7a14f2e5`，与宿主交付一致。真实执行器只做预检，未重新调用模型。

```sh
go test ./internal/cli ./internal/workspace -run 'Test(TaskPlanImplicitScopeAfterRepair|IsolatePythonCachePreservesOutputsAndTrackedChanges)$' -count=1
```
