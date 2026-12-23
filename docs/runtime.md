# 运行时调度与权限

[English operations](operations.md) · [中文首页](../README.zh-CN.md)

本文适用于[统一静态图](orchestration.md)。普通节点默认在私有目录执行，工程节点使用受控工作树。旧 Run 只读。

## 调度和交接

Plan 1、2 和 3 都按真实依赖边运行。前驱发布结果后，Eino 立即触发满足全部依赖的后继。就绪任务按计划声明顺序竞争名额，达到单个 Executor 上限时可跳过该任务。Join 按依赖声明顺序汇合。验证命令校验整个仓库的引用摘要，期间独占 Git 引用，已派发的 Builder 可继续在各自工作树中运行。局部验证失败时，重新计算目标和后继。无关任务保留执行位置，先前已派发的同一任务必须交回执行结果后才可再次启动。

`groups` 仅保留为兼容预览。使用 `csm status --run-id ID` 中的 `nodes` 查看实时状态、阻塞前驱、等待原因和就绪时间。`schedule_history` 记录恢复或局部复验前被替换的节点状态。`attempts` 保留预留与重试。统计派发时排除 `not_dispatched: true`。只有 `review_repair` 和 `verify_repair` 计入 `rework_count`。工作树、验证报告和交付仍由 Core 绑定到提交。

`--brief` 中的 `next` 用于提示后续操作。暂停时先核对可选决策和占位符。单任务图完成并发布结果后，提示会带上图号、节点名和显式指定的状态目录，方便复制命令读回结果。多任务图可从计划中选择需要查看的节点。

默认 `status` 返回活动图以及整个 Run 的尝试与检查。指定 `--graph N` 后，尝试、检查和用量只覆盖选定图。不同图同名节点的身份由图号区分。历史图保留封存时的提交与活动链，实际工作树可能已被后图显式续用或在收尾后清理。使用 `status --graph N --result ID --result-version V` 查询该版本的输出。已撤销的版本保留审计用途，不能作为下一图的有效输入。

可用 `jq -r .next pause.json` 查看 JSON 解码后的提示，避免把原始 JSON 中的转义符一同复制到终端。核对命令并按实际安装位置替换 `csm`。整个 Run 或图的暂停允许 `interrupt.task_id` 为空。`--task-id` 对应结果中的 `node_id`。`result.body` 是存储引用，正文在顶层 `text` 或 `structured`。没有 Git 工作树时，`source` 可以是 -1，`commit` 为空。

### 文件归属与返工

使用 `--plan external` 时同时传入 `--task`。已知文件归属时，在 Builder 上填写 `outputs`，例如 `["app.py", "README.md", ".gitignore"]`。目录路径以 `/` 结尾。Core 校验提交差异是否在列表内，并要求每个声明产物在交接时存在。省略或留空时由任务正文约定归属，没有额外的路径校验。产物校验不能替代文件系统权限。

`inputs` 可列出实际依赖的上游文件或目录。未列出时，上游提交整体参与失效判断。上游返工导致输入变化时，下游默认在新基线上重新派发；此时尝试模式也可能为 `replan`，计划修订号不一定变化。Monitor 从 `replans` 读取接受的重规划次数，另按尝试模式统计由重规划或依赖失效触发的派发。

在 Plan 2 或 3 的 Builder 上显式声明 `inputs`、`outputs`、`depends_on` 与 `revalidate_with`（引用同一候选来源上经零个或多个系统 Join 可达的可信检查 ID，并把契约与验收脚本列入 `verification.global_paths`）后，若上游变更全部落在显式输入内且原产物来自同 Run、同计划修订、同有效绑定的已验证链，Core 会将原任务差异 `old.Base..old.Head` 重放到新上游基线生成待复验候选（新 Run 统一使用 Schema 18，历史 Schema 12–17 只读），随原 DAG 进入 Join 与 Verifier 完整复验后才进入 `review_required`。全局路径变更、未映射改动、绑定或修订变化会回退到重新构建；引用损坏、工作树污染或产物漂移直接阻断；复验失败按唯一目标与预算定向修复，责任不明暂停交回 Planner。`status` 的 `retentions` 与只读 Monitor 区分产物提交与集成验证提交，待复验候选不会显示为已完成或已验证。

多任务 Builder 成功交回后，Core 在建立检查点前将未跟踪且未被 Git 忽略的 `__pycache__/*.pyc` 普通文件移到该工作树旁的私有 `python-cache-*` 目录，并记录数量。已跟踪文件、逐文件声明的产物照常检查。此处理不修改历史检查点。

## 异常恢复

进程退出后，调用方重新启动 CLI。使用原状态根和原插件库。先只读检查，退出 0 表示查询成功。

```sh
csm runs recover --run-id "$id"
```

先看 `active_lock`、`residual_process_active` 和 `blocking_reasons`。活动宿主或继承租约的进程未退出时，先等待。`checked_worktrees` 表明实际检查了几个工作树，零个工作树不能证明有可恢复的 Git 基线。

`can_recover_to_pause` 为真表示可以发起核验。普通任务已经派发却没有发布结果且缺少受管基线时，核验会结束为 `failed`，保留已消耗的派发额度。程序获取 Run 锁并复查进程租约，核验本图发布记录，必要时保全受管工作树并恢复本次尝试的启动基线。此命令不会派发 Executor。恢复期间再次退出时，可从只读检查重新开始。

```sh
csm runs recover --run-id "$id" --to-pause
```

| 结果 | 下一步 |
| --- | --- |
| `recovered` | 读取当前中断 ID，在原授权范围内运行 `csm resume --run-id "$id" --interrupt-id "$pause" --resume-build`。已完整发布的版本直接复用 |
| 额度暂停、质疑或评审 | 按[返工与恢复](orchestration.md#返工与恢复)处理当前一项。每次读取新中断。不要用前一项的授权推断下一项 |
| `failed` 或预算、截止时间等终态 | 停止派发。查看 `error.node`、尝试错误和恢复记录。重复恢复无法重启失败节点 |
| `recovery_blocked` | 在途验证、合并或迁移缺少可信完成证据，或工作树完整性无法核实。保留证据。可对当前中断使用通用 `resume --abort` 终止 |
| 活动锁、残留进程、存储校验失败 | 不接管。等待运行者结束。存储损坏时保留原件，使用可信备份排查 |

### 如何读恢复记录

- 每个 `attempts[]` 按图号、节点、Attempt 和输入绑定关联到具体结果版本。只有 `disposition=published` 且正文、提交和受保护引用完整的结果才能用作该次发布。孤立快照、结束时间和用量都不能证明成功。正文或引用损坏会导致完整性失败。
- `recoveries[].stage` 为 `verified` 表示现场已在基线，为 `restored` 表示程序已复核还原后的基线。基线取该次 Attempt 的 `base`，包括返工前最近确认的提交和跨图导入的提交。`preserved` 只供审计，不参与验证或交付。若 `applied` 为假，结合阶段和失败原因定位尚未完成的操作。
- 只恢复归属明确、可独占且能完整保存的受管工作树。发现未知 HEAD、暂存冲突、现场再次变化或不支持的文件时，程序停止并保留证据。direct 和普通私有目录不自动还原。工作树外的 API、消息、数据库、计费与私有 Session 均不受 Git 回滚保护。主动关闭继承锁的脱离进程可能无法被探测。
- `external_effects=unknown` 表示外部影响未确认。即使本地已恢复，也不能凭干净目录、故障类别、插件重试提示或剩余额度重放。只有宿主运行层确认可安全重试、故障类别可重试、现场可核验且额度与截止时间允许时，才在同一轮追加尝试。回滚后使用新 Session。强制续接无法满足时失败。账本保留历史消耗，未知用量保持未知。
- 用 `csm status --run-id "$id" --brief` 读取当前 `graph_id` 和 `active_attempts`。后者把节点名映射到派发序号。用 `csm cancel --run-id "$id" --graph N --target NODE --attempt A` 请求取消这次派发。宿主收回进程后才会写入终态。过期目标返回 `invalid_cancel`，重复请求可能返回 `cancel_already_requested`。已完成的独立结果仍可读取。`canceled`、`aborted` 和 `timed_out` 是终态，不能继续 `resume`。先在完整 `status` 中核对 `results` 和 `nodes`，用 `--graph N --result NODE` 读回已发布的结果，确认外部影响后再决定是否新建 Run。
- Schema 18 删除人工接受半成品、带半成品续做、手工异常回滚和现场专用终止入口。通用 `--abort`、运行中的 `cancel --attempt` 和评审返工的 `--rollback-to` 继续有效。Schema 12–17 仅供查询。旧任务请使用匹配的旧 CLI、插件和原状态副本，不修改版本号或摘要。

### 离线演练

在已构建的 CLI 所在环境运行。Fake 在受管树写入文件后丢失有效回执。预期退出 1，执行一次，基线还原，外部影响未确认。

```sh
(
  set -eu
  umask 077
  lab="$(mktemp -d "${TMPDIR:-/tmp}/csm.XXXXXXXX")"
  export CSM_STATE_DIR="$lab/runs" CSM_CONFIG="$lab/config.json"
  export CSM_PLUGINS_DIR="$lab/plugins" CSM_RESOURCES_DIR="$lab/resources"
  printf '{}\n' > "$CSM_CONFIG"
  git init -q -b main "$lab/repo"
  git -C "$lab/repo" -c user.name=Offline -c user.email=test@local commit -qm base --allow-empty
  code=0
  csm run --run-id example --workspace "$lab/repo" --workspace-mode worktree \
    --executor fake --executor-config '{"scenario":"dirty_fail_then_pass"}' \
    --max-live-turns 2 --task "Exercise recovery" > "$lab/result.json" || code=$?
  test "$code" = 1
  csm runs recover --run-id example
  csm status --run-id example
)
```

## 执行环境和协作契约

任务图的 Builder 使用独立 Worktree。真实插件的普通任务需要工作区外写入限制。当前已验证的实施路径是 macOS Host Sandbox。它保护原项目、其他任务和 Git 共享元数据，允许当前任务目录、私有会话与步骤目录、私有短路径运行目录和 /dev/null。网络默认开启，审批沿用已验收的非交互预设。允许读取和联网意味着不保证数据保密。未满足[宿主写入限制检查](../internal/cli/plugins.go)的真实执行器需要用户明确授权本 Run 的 `--allow-weak-isolation NAME`，计划不能自行授予或覆盖全局限制。单任务 direct 模式把指定目录作为工作区，请勿把需保护的原仓库作为 direct 的可写目录。

`csm executors list --brief` 的 supported 给出当前选择下的静态能力摘要。Core 对显式要求的续接和托管资源进行逐项准入，按需查询详细验收。旧版 Permission 入口保留为兼容层。无显式 proxy 块时，采用启动环境中通过无凭证格式校验的 HTTP_PROXY、HTTPS_PROXY、ALL_PROXY、NO_PROXY 及小写形式。旧 Run 保留固定的传输配置。不要复制整份个人配置。

普通节点只接收任务和声明的输入。工程模式中 Role v1 固定 Planner、Builder、Verifier、Reviewer 的职责。计划固定文本和版本，Builder 首次、修复和续接都收到职责、任务和运行事实。任务只需要描述具体工作，可选字符串 `interfaces`、`self_check`、`completion` 补充交接与结束条件。未提供 workspace 的 Builder 使用 worktree。资源由 Adapter 装配，执行器自主选用。

### 如何判断一个插件能否承担任务

先用 `csm executors inspect NAME` 看声明，`csm executors check NAME` 检查本地就绪，再用 `csm executors audit NAME` 看当前配置的能力证据。真实认证与环境验证会调用上游服务，需要取得授权并限定用量。

- 收到 `policy_unavailable` 时，用相同配置和认证选择执行 `csm executors inspect NAME --refresh-policy`。刷新本地声明不调用模型。
- `csm executors verify NAME --mode offline` 退出 1 时，分开查看 `summary.failed_gates` 和 `summary.unverified_gates`。缺少受控离线测试环境的插件可能只通过 G1，G2 到 G8 均未验证。这种情况无法证明真实认证可用。
- 环境验证的 G5 通过说明分层装配标记到达。受管 Skill 的准入还会核对发现、正文读取、伴随文件、子集选择、冲突检测和跨任务隔离这六项证据。缺少证据时 `managed_skills` 仍可能是 `UNKNOWN`。
- MCP 按传输方式检查。stdio 的实测结果不覆盖 HTTP。简写、图文件、实例和注册资源使用合并后实际需要的传输类型。
- 有匹配的有效 live 记录且已有补充证据时，可用 `csm executors verify NAME --bind-existing-verification --audit-evidence FILE` 绑定证据，无需重跑付费回合。证据中出现重复项、未知字段或不适用的子类型会被拒绝。

### 资源版本与回收

用 `resources inspect ID --version N --brief` 对照所选版本与当前版本、摘要、完整性和扫描范围内的引用数。去掉 `--brief` 可查看来源、文件预览和引用详情。`resources update ID --from PATH --if-version N` 检查更新前的版本。资源导入和任务装配共用 Skill 头信息与规则文件的校验。规则应为 UTF-8 的 `.md` 或 `.txt`，单个文件至多 256 KiB，一组至多 4 MiB、256 个文件。

`resources remove ID` 预览移除全局可见性的影响，`resources prune` 预览回收内容对象。执行前要核对 `--instances-dir`、`--state-dir` 和 `scope`，其他自定义目录不会自动被发现。无论引用位于哪个历史版本，都应先解除或重绑仍依赖该 ID 的实例。引用扫描遇到损坏或超过 64 MiB 的记录时停止删除，保留不明目录。审核后可用 `--apply --if-version N` 移除，或用 `--apply --preview-digest DIGEST` 按预览回收。

回收会保留已移除 ID 的末次版本号，重新注册该 ID 时继续递增，避免旧的 `--if-version` 条件再次生效。已回收的版本不再可查，仍被引用的历史对象继续保留。

## Run 级验收

工程验证使用 [Run 级输入快照](../internal/verifier/inputs.go)。Core 将绝对路径脚本（py、js、mjs、cjs、ts、rb、pl、sh、bash、php、lua、ps1）和 `input_args` 指定的绝对文件参数（按 `argv` 从 0 开始计数）固定到 Run 下的 acceptance 目录，按 SHA-256 区分内容。每个输入为不超过 32 MiB 的普通文件，不允许符号链接。例子如下。

```json
{"id":"flow","kind":"custom","argv":["python3","-B","/path/check.py","/path/case.json"],"input_args":[3]}
```

原文件变动不会影响已创建的快照。任务图重规划时重新传入 `--verify-spec` 才会采纳新内容。检查依赖的其他模块、相对路径文件、解释器、服务及环境不会递归归档。依赖相邻文件的脚本应置于 Git 内并用仓库相对路径运行。macOS 的 Git 绑定验证只允许写私有 HOME、TMPDIR 和 `/dev/null`，验证输出应写标准输出。direct 模式与其他平台没有这项写入限制。验证命令仍可读取宿主文件和访问网络。快照缺失或内容不符会阻止确认。历史记录没有的输入无法追溯补齐。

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

Monitor 分开展示失败节点、基线核验或恢复结果、未确认的外部影响和当前业务暂停。保全提交只显示摘要。旧决定只作历史审计，不显示现场令牌、说明或变更路径。已有 P8 暂停任务仍需对应版本的 CLI。

按 [README](../README.md#optional-csm-monitor) 构建并使用匹配的 CLI。任务图从 `depends_on` 连边，时间轴使用派发和系统节点实际记录。点击节点可核对授权范围、资源名、返工和提交证据。旧 Run 没有调度或权限记录时保留未知。面板只调用列表和状态查询，不输出任务正文、指令正文、凭据、会话、MCP 参数、完整日志或本机仓库路径。

`usage_summary` 按尝试、任务、执行器和 Run 汇总。`model_turns`、`provider_requests`、`requests_with_retries` 各自记录已知小计与缺失项。费用使用 `status --rates`，Monitor 服务进程可设置 `CSM_MONITOR_RATES` 指向同一费率文件。没有费率时不估算费用。用 `--max-live-turns`、`--executor-max-turns` 和 `--budget-ledger` 约束派发次数。一次派发可以包含多次模型请求，派发预算无法保证 Token 或费用上限。

当期样本与缩时对照见[历史回归记录](archive/reports/runtime-observations.md)。

### 共享派发预算

`max_parallel` 和 `executor_limits` 限制同时执行的任务。`--max-live-turns` 与 `--executor-max-turns` 限制累计派发。多个进程或 Run 指向同一 `--budget-ledger` 时共享上限，已生效的正数上限只能收紧。显式为 Run 配置预算时也会计入 Fake。

`last_dispatch_budget.scope` 为 `ledger` 时显示保存当时整份账本的观察值。另一个 Run 可能也用了这份账本。查询不会重新读取账本。`executor_usage.total_steps` 只看对应 Run 或图内的实际步骤。一次启动前拒绝可能同时显示本 Run 为 0 步、共享账本已用 1 次。

`max_steps_exceeded` 且 `error.code` 为 `request_budget_exhausted` 表示派发上限已经耗尽，此 Run 不能直接续跑。先查已完成的步骤和外部影响。`runs list` 的 `error_code` 记录业务错误，`error` 留给记录读取故障。新 Run 的 `finished_at` 在首次进入终态时固定，清理工作树不改变该时间。

进程在启动前先预留额度，再绑定预留 ID。只有确认未启动才释放额度。启动后的异常保守计入已用额度。若结算失败或预留被替换，程序报告失败，避免把不确定结果当作成功或自动重放。请保留账本和对应锁文件。

### 验证受阻与复验

新任务默认允许一次针对代码的验证返工，使用新会话。显式配置的次数与会话策略仍生效。检查目标唯一且诊断明确指向编译、断言或内容差异时，才会进入返工判断。环境、权限、未知错误、重复失败或返工没有提交变化时，`verification_blocked` 保留已提交成果。用 `runs verification` 查看检查的 `failure_category`、`failure_fingerprint` 和 `repair_action`。完整性异常仍阻止执行。

修复环境后，可以只复验原提交。复验不会派发执行器。若后续仍需要构建，调度器会停在 `task_ready`。要更换可信校验脚本，显式提供 `--verify-spec`，消耗一次重规划额度并保存旧报告。需要改代码时，使用带明确目标和反馈的 `revise`。复验通过后仍需外部评审。

```sh
csm runs verification --run-id "$id"
csm resume --run-id "$id" --interrupt-id "$pause" --decision reverify --summary "已修复校验缓存目录"
```

### 实时计量和跟随最新运行

Monitor 默认跟随有执行锁且最近启动的运行。没有活动运行时选择最近启动的可读记录。手动选择记录会固定视图，点击“跟随最新”或“查看最新”恢复自动切换。面板可见时，运行中每轮查询完成约 900 毫秒后再次刷新，其他状态约 1.8 秒。隐藏后暂停，回到前台立即刷新。导出的 HTML 快照保持静态。

`status --brief` 的 `metered_usage` 与完整输出的 `usage_summary.run_total` 采用同一口径。旧的 `executor_usage` 仍只汇总回执。执行中的快照保存在步骤目录下的 `usage.live.json`。已完成消息可用于补足中断记录，`partial_attempts` 和面板中的加号表示只有已知小计。输入包含已上报的缓存读取与写入，推理是输出的子集。旧版 Pi 可以统计已完成的 assistant 消息，Codex 只统计已报告的 turn 用量，Claude 依赖最终 result。未报告的请求、正在生成的回复和宿主模型成本仍然未知。

### 执行时限和异常停止

新建 Run 时生效。既有记录沿用创建时保存的时间策略。执行前可用 `run --dry-run` 查看 `time_limits`，每个节点的空闲时限以 `bindings.<ID>.resolution.policy.idle_timeout_ms` 为准。数值单位为毫秒。

| 范围 | 默认值 | 创建任务时的覆盖参数 |
|---|---|---|
| 无有效进展 | 5 分钟，预设中指定的值优先 | `--builder-idle-timeout` |
| 每次 Builder 派发 | 20 分钟，持续输出也受限 | `--builder-timeout` |
| 整个 Run | 60 分钟，等待人工决定时暂停计时 | 显式 `--timeout` 采用原有的绝对截止时间，包含暂停 |

参数支持单任务、任务计划和外部规划。显式传入 0 可关闭对应的 CSM 时限。重试、恢复或换图不会重置 Run 时限。Token 采集和 Monitor 不参与停止判断，关闭面板不影响执行保护。

- 当 Pi、Codex 或 Claude 的原生事件能明确关联工具调用和结果时，CSM 检查连续三次相同的操作序列。每组至多八个操作，以相同的命令失败结果结尾。只有跨批次观察到工作区元数据没有变化，才以 `tool_loop` 暂停。单纯阅读、长时间生成或编译不构成循环。没有可用事件或无法在安全限度内核对目录时，仍执行超时策略。
- 供应商明确拒绝额度时返回 `quota_exhausted`，认证失败为 `auth_rejected`。两者都不自动重试。普通 HTTP 429 不足以判断额度用尽。旧插件仅报告可恢复限制时保留 `paused_limit`。本地派发上限单独使用 `request_budget_exhausted`。
- 无进展或单次超时分别以 `idle_timeout` 或 `timed_out` 结束该次执行。整个 Run 超时为 `timed_out`，退出码 124。已确认可安全重放的瞬时环境故障、协议故障每个任务各最多自动重试一次，配置 0 禁用。执行器的重试提示不能证明安全。
- 超时或取消后先收回执行器，停止派发。总超时和取消时给保全与清理单独留出最多 30 秒。可信的受管工作树先保全未提交修改，再恢复启动基线。用 `csm status --run-id ID` 检查 `attempts`、`recoveries` 和保护提交。未托管目录没有自动回滚保证。完整性检查不通过时保留现场并阻断重放，保全结果不能作为已验证交付。
