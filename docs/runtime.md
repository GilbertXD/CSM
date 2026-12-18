# 运行时调度与权限

本文适用于[统一静态图](orchestration.md)。普通节点默认在私有目录执行，工程节点使用受控工作树。旧 Run 只读。

## 调度和交接

Plan 1、2 和 3 都按真实依赖边运行。前驱发布结果后，Eino 立即触发满足全部依赖的后继。就绪任务按计划声明顺序竞争名额，达到单个 Executor 上限时可跳过该任务。Join 按依赖声明顺序汇合。验证命令校验整个仓库的引用摘要，期间独占 Git 引用，已派发的 Builder 可继续在各自工作树中运行。局部验证失败时，重新计算目标和后继。无关任务保留执行位置，先前已派发的同一任务必须交回执行结果后才可再次启动。

`groups` 仅保留为兼容预览。使用 `csm status --run-id ID` 中的 `nodes` 查看实时状态、阻塞前驱、等待原因和就绪时间。`schedule_history` 记录恢复或局部复验前被替换的节点状态。`attempts` 保留预留与重试。统计派发时排除 `not_dispatched: true`。只有 `review_repair` 和 `verify_repair` 计入 `rework_count`。工作树、验证报告和交付仍由 Core 绑定到提交。

默认 `status` 返回活动图以及整个 Run 的尝试与检查。指定 `--graph N` 后，尝试、检查和用量只覆盖选定图。不同图同名节点的身份由图号区分。历史图保留封存时的提交与活动链，实际工作树可能已被后图显式续用或在收尾后清理。使用 `status --graph N --result ID --result-version V` 查询该版本的输出。已撤销的版本保留审计用途，不能作为下一图的有效输入。

### 文件归属与返工

使用 `--plan external` 时同时传入 `--task`。已知文件归属时，在 Builder 上填写 `outputs`，例如 `["app.py", "README.md", ".gitignore"]`。目录路径以 `/` 结尾。Core 校验提交差异是否在列表内，并要求每个声明产物在交接时存在。省略或留空时由任务正文约定归属，没有额外的路径校验。产物校验不能替代文件系统权限。

`inputs` 可列出实际依赖的上游文件或目录。未列出时，上游提交整体参与失效判断。上游返工导致输入变化时，下游默认在新基线上重新派发；此时尝试模式也可能为 `replan`，计划修订号不一定变化。Monitor 从 `replans` 读取接受的重规划次数，另按尝试模式统计由重规划或依赖失效触发的派发。

在 Plan 2 或 3 的 Builder 上显式声明 `inputs`、`outputs`、`depends_on` 与 `revalidate_with`（引用同一候选来源上经零个或多个系统 Join 可达的可信检查 ID，并把契约与验收脚本列入 `verification.global_paths`）后，若上游变更全部落在显式输入内且原产物来自同 Run、同计划修订、同有效绑定的已验证链，Core 会将原任务差异 `old.Base..old.Head` 重放到新上游基线生成待复验候选（新 Run 统一使用 Schema 17，历史 Schema 16 只读），随原 DAG 进入 Join 与 Verifier 完整复验后才进入 `review_required`。全局路径变更、未映射改动、绑定或修订变化会回退到重新构建；引用损坏、工作树污染或产物漂移直接阻断；复验失败按唯一目标与预算定向修复，责任不明暂停交回 Planner。`status` 的 `retentions` 与只读 Monitor 区分产物提交与集成验证提交，待复验候选不会显示为已完成或已验证。

多任务 Builder 成功交回后，Core 在建立检查点前将未跟踪且未被 Git 忽略的 `__pycache__/*.pyc` 普通文件移到该工作树旁的私有 `python-cache-*` 目录，并记录数量。已跟踪文件、逐文件声明的产物照常检查。此处理不修改历史检查点。

## 异常现场处置

宿主先运行 `csm runs recover --run-id "$id"` 只读检查。核对残留进程、工作树、受保护引用和中断。对已失去运行者的 Run 或带未决执行的失败 Run，确认 `can_recover_to_pause` 后执行 `csm runs recover --run-id "$id" --to-pause`，再读取一次。已有 `uncertain_effects` 中断时直接检查，不重复请求暂停。查询成功退出 0 只表示完成了检查。进入现场中断前不会提供可提交的决定。终止后通过 `status` 的 `recoveries` 读取审计记录。

- `recovered` 支持 `resume --interrupt-id "$pause" --run-id "$id" --resume-build`。先确认剩余额度和待执行工作。已确认结果可复用。
- `uncertain_effects` 禁止直接续跑。读取 `recovery` 中的图号、节点、尝试、最后提交和版本、变更路径、下游、`runtime_receipt`、`task_used`、`dispatch_budget`、`actions` 和 `limitations`。再检查文件、外部服务及真实账单。没有受管 Git 基线的目录只提供当前内容摘要，不能据此推断历史差异。状态中的 `attempts` 还记录步骤 ID、执行错误、用量及处置。步骤回执成功不能单独证明交付完成。
- 如果执行后没有业务输出、输出不可解析或适配器报告协议故障，即使 Git 干净也要核对外部操作。错误类型和 `retryable` 只说明故障类别。只有宿主运行层可确认操作未启动或无外部影响，且受管树及预算检查通过时，才会安排自动重试。该尝试的 `replay_safe` 随 `disposition` 记录。旧版待重试请求缺少依据时由宿主重新判断。
- 只有宿主可以结合目标、现场和外部证据选择操作。没有足够授权时向用户确认。外部 API、数据库写入、已发送消息和计费可能已生效。不能通过再次调用探测是否执行过。CSM 不调用模型判断事故。
- 一次只处理返回的当前尝试。每个决定都要带同一条现场证据中的图、节点、尝试、中断和 `scene_sha256`，以及宿主自己的 `--summary`。如现场或账本发生变化，重新检查并重新判断。处理多个并发遗留尝试时，每次接受新的中断。只要有任务回滚后仍待启动，处理完最后一项就会停在 `recovered`。无论决定顺序如何，其他任务的 Accept 或 Continue 都不能授权回滚任务重启。核对全部待执行工作后，使用当前中断显式 `--resume-build`。
- 如果只剩无法核实的系统操作、引用损坏或完整性校验失败，可能没有可处置的 Attempt。先保全现场。使用原有 `resume --abort` 可以紧急终止暂停中的 Run。仍处于 running 且无活动进程的 Run 使用 `runs recover --abort`。两者都不还原或删除文件。

| 决定 | 效果和限制 |
|---|---|
| `accept` | 对具备可信 Git 基线的修改创建有来源的候选。检查实际差异、产物范围、执行权限及绑定。失败回执原样保留。继续按图执行，工程交付仍须验证和新批准。后继可能消耗预算 |
| `continue` | 额外传 `--feedback` 说明剩余工作。现场保留，启动计费的新尝试。执行器先检查修改和外部结果，避免重复。默认新 Session。仅当宿主明确授权且 `session_available` 为真才可加 `--continue-session`，实际启动还需满足当前兼容性检查 |
| `rollback` | 将受管现场保存到 `recoveries[].preserved.Ref`，再恢复该尝试的安全基线。清除续接选择。不会自动重新派发。核对 Git 和外部事实后使用新中断决定是否继续。可用 `git show "$ref"` 只读检查保留提交 |
| `abort` | 保留尝试、现场和决定，终止 Run，退出 2。清理工作树需单独授权 |

只使用 `actions` 当前列出的决定。授权时仍会重新检查。direct 和普通私有目录不能 Accept 或 Rollback。暂存冲突、被忽略的额外文件、嵌套仓库或无法完整保存的内容可能需要人工处理。Git 操作期间再次中断时，先运行只读检查，确认锁释放后再请求 `--to-pause`。已保存的决定只能核对或完成原操作。现场再次变化时禁止覆盖，保留证据后处理。

### 离线演练

在仓库根目录执行，示例仅使用临时状态和 Fake。工作树里写出的半成品是已知测试内容。真实运行必须逐项检查后再选择决定。下面只执行一次 Accept 并停在独立评审。

```sh
umask 077
lab=$(mktemp -d)
export CSM_CONFIG="$lab/config.json" CSM_STATE_DIR="$lab/runs"
export CSM_PLUGINS_DIR="$lab/plugins" CSM_RESOURCES_DIR="$lab/resources"
printf '{}\n' >"$CSM_CONFIG"
go build -o "$lab/csm" ./cmd/csm
export PATH="$lab:$PATH"
git init -qb main "$lab/repo"
printf 'half-finished simulated edit\n' >"$lab/repo/expected.txt"
git -C "$lab/repo" add expected.txt
git -C "$lab/repo" -c user.name=Fixture -c user.email=test@example.invalid commit -qm seed
id=incident
csm run --run-id "$id" --executor fake --task "Write failed-edit.txt" \
  --workspace-mode worktree --workspace "$lab/repo" --max-live-turns 2 \
  --executor-config '{"scenario":"dirty_fail_then_pass"}' \
  --verify-cmd 'cmp expected.txt failed-edit.txt' >"$lab/start.json" || test $? -eq 10
csm runs recover --run-id "$id" >"$lab/site.json"
cat "$lab/site.json"
site_field() {
  python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["recovery"][sys.argv[2]])' "$lab/site.json" "$1"
}
csm resume --run-id "$id" --graph "$(site_field graph_id)" \
  --target "$(site_field task_id)" --attempt "$(site_field attempt_id)" \
  --interrupt-id "$(site_field interrupt_id)" --scene "$(site_field scene_sha256)" \
  --decision accept --summary "Reviewed the offline edit and checked external effects" \
  >"$lab/review.json" || test $? -eq 10
csm runs verification --run-id "$id"
csm status --run-id "$id"
```

检查 `review_required`、一次实际派发、一次通过的 cmp 和被恢复的提交。换用 Continue 时，把上面的决定改为 `--decision continue`，并增加 `--feedback "Inspect existing writes and finish the missing checks"`。其他决定分别使用 `--decision rollback` 或 `--decision abort`，不要复用已消费的现场响应。

## 执行环境和协作契约

任务图的 Builder 使用独立 Worktree。真实插件的普通任务需要工作区外写入限制。当前已验证的实施路径是 macOS Host Sandbox。它保护原项目、其他任务和 Git 共享元数据，允许当前任务目录、私有会话与步骤目录、私有短路径运行目录和 /dev/null。网络默认开启，审批沿用已验收的非交互预设。允许读取和联网意味着不保证数据保密。未满足[宿主写入限制检查](../internal/cli/plugins.go)的真实执行器需要用户明确授权本 Run 的 `--allow-weak-isolation NAME`，计划不能自行授予或覆盖全局限制。单任务 direct 模式把指定目录作为工作区，请勿把需保护的原仓库作为 direct 的可写目录。

`csm executors list --brief` 的 supported 给出当前选择下的静态能力摘要。Core 对显式要求的续接和托管资源进行逐项准入，按需查询详细验收。旧版 Permission 入口保留为兼容层。无显式 proxy 块时，采用启动环境中通过无凭证格式校验的 HTTP_PROXY、HTTPS_PROXY、ALL_PROXY、NO_PROXY 及小写形式。旧 Run 保留固定的传输配置。不要复制整份个人配置。

普通节点只接收任务和声明的输入。工程模式中 Role v1 固定 Planner、Builder、Verifier、Reviewer 的职责。计划固定文本和版本，Builder 首次、修复和续接都收到职责、任务和运行事实。任务只需要描述具体工作，可选字符串 `interfaces`、`self_check`、`completion` 补充交接与结束条件。未提供 workspace 的 Builder 使用 worktree。资源由 Adapter 装配，执行器自主选用。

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

出现待核对现场时，Monitor 提示宿主运行 `csm runs recover`。节点详情展示未确认尝试、处置决定、执行进度和保留提交。它不接收处置命令，也不展示现场令牌、决定说明或变更路径。请用支持该处置格式的 CLI 完成已有 P8 记录，勿降级续跑。

按 [README](../README.md#optional-csm-monitor) 构建并使用匹配的 CLI。任务图从 `depends_on` 连边，时间轴使用派发和系统节点实际记录。点击节点可核对授权范围、资源名、返工和提交证据。旧 Run 没有调度或权限记录时保留未知。面板只调用列表和状态查询，不输出任务正文、指令正文、凭据、会话、MCP 参数、完整日志或本机仓库路径。

`usage_summary` 按尝试、任务、执行器和 Run 汇总。`model_turns`、`provider_requests`、`requests_with_retries` 各自记录已知小计与缺失项。费用使用 `status --rates`，Monitor 服务进程可设置 `CSM_MONITOR_RATES` 指向同一费率文件。没有费率时不估算费用。用 `--max-live-turns`、`--executor-max-turns` 和 `--budget-ledger` 约束派发次数。一次派发可以包含多次模型请求，派发预算无法保证 Token 或费用上限。

当期样本与缩时对照见[历史回归记录](archive/reports/runtime-observations.md)。
