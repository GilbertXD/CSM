# 多执行器任务计划

[中文快速开始](../README.zh-CN.md#快速开始) · [English operations](operations.md) · [调度与恢复](runtime.md)

需要快速判断进度时，给 `run`、`resume`、`status` 或 `runs inspect` 加 `--brief`。先看 `run_id`、`status`、`graph_id`、`interrupt` 或 `error`，再看 `node_states` 和 `next`。外部计划尚未提交时没有活动图。`next` 是提示，执行决定前仍需检查当前中断与证据。去掉 `--brief` 可看完整尝试，或使用 `--dry-run`、`--result`、`--rates`。

`status --run-id survey --graph 1 --brief` 中的 `archived` 表示正在看已归档的图。`executor_usage_scope` 为 `graph` 时只统计选定图，默认 `run` 累计整个 Run 的执行器用量。`status --result 节点名` 返回的 `source: -1` 表示没有对应的 Git 工作树。

## 普通任务和连续多图

`csm run --task "整理要点" --executor fake --run-id note` 等价于运行[单节点计划](../internal/cli/testdata/ordinary.json)并替换任务文字。先加 `--dry-run` 可预检。实际执行后用 `csm status --run-id note --result task` 取正文。普通完成只表示任务成功。需要验收时选择下文工程图。旧版 `--builder-executor` 和 `--builder-instance` 可继续选择执行器。指定 Git 工作区和可信 `--verify-cmd` 会生成 Builder、Verifier 和外部 Reviewer。

以下 Plan 3 保存为 first.json。删除第三个节点即可得到两个独立终点。

```json
{"version":3,"max_parallel":2,"tasks":[
  {"id":"a","executor":"fake","task":"列出方案 A 的风险"},
  {"id":"b","executor":"fake","task":"列出方案 B 的风险"},
  {"id":"compare","executor":"fake","task":"比较结果","depends_on":["a","b"]}
]}
```

使用 `csm run --run-id survey --plan first.json --hold`，退出 10 时查看 `interrupt.kind` 和 `interrupt.interrupt_id`。需要工程收尾的 Run 从第一张图起增加 `--delivery engineering --workspace "$repo"`，工程图提交时带可信检查。第二张图可使用同名节点，只有显式列出的输入能进入提示词。

```json
{"version":3,"tasks":[{"id":"a","task":"复核","executor":"fake","imports":[{"graph_id":1,"node_id":"compare","version":1,"kind":"result"}]}]}
```

将第二份保存为 next.json。每次响应使用新的中断 ID，保存下列输出后再执行下一条。

```sh
csm resume --run-id survey --graph 1 --interrupt-id "$first_pause" --decision next --plan-file next.json
csm status --run-id survey --graph 1 --result compare --result-version 1
csm resume --run-id survey --graph 2 --interrupt-id "$second_pause" --decision finish
```

`kind: "git"` 为 Builder 指定已确认的提交基线。受保护的历史提交可由多个节点同时读取。只有一个节点可以显式续接其执行环境。后图的 `--rollback-to base` 回到导入的提交，前图检查点继续供审计。切图前检查 Run 内所有未清理的工作树，包括前图创建的树。如发现额外修改，使用 `runs recover` 查看 `blocking_details`，核对并另行保存变更，经授权恢复要求的干净状态后可重提原中断。跨图默认新会话。仅在明确要求时在引用中加 `session: "require"` 或允许回退的 `"prefer"`。续接要求紧邻前图、相容的执行器与策略、独占私有环境。会话不能代替输入。失效结果仍可按版本查阅。等待同图响应时可用 `--graph N --decision stop` 明确停止，收到新中断后才能换图。运行中使用 `csm cancel --run-id survey --graph 1 --target a --attempt 1` 请求取消指定尝试。

用 `--plan external --task "需求"` 代替旧 Planner 参数，以 `resume --plan-file` 提交完整图。单节点冻结配置使用 `--start-paused` 和 `resume --resume-build`。Schema 12–17 可经 list、inspect 和 status 查询，写入使用原二进制与原状态根。新版本不迁移旧暂停。

Run 在启动时确定交付要求。需要先分析再验收的任务，从第一图就使用 `--delivery engineering`。下一图必须沿用相同的 Run 预算，另行声明本图的每任务额度。总额、重规划计数、授权和截止时间不会因换图重置。正常 `next` 不占用重规划额度。重规划保留原每任务额度和用量。每次只可导入尚有效的已发布版本。跨图默认不继承评审结论。

`--executor` 简写默认使用私有目录。指定 `--workspace-mode worktree --workspace "$repo"` 可以生成单独的 Git 产物。单任务需要在指定目录直接操作时使用 `--workspace-mode direct --workspace "$dir"`。显式 direct 和普通私有目录缺少 Git 回滚依据，传输或协议失败后不会自动重放。单任务工程简写默认允许验证返工 1 次、评审返工 3 次。明确调整时分别使用 `--max-verify-reworks` 和 `--max-review-reworks`。

## 从空库进行本地演练

下例保留交付分支。需要把已验收的提交写回本地项目时，使用[合入与清理流程](landing.md)。普通任务的文件交付和空间占用见[存储说明](storage.md)。

在 CSM 仓库根目录用同一个临时终端执行两段命令。示例会在评审时返回 10，请使用不会因非零退出码自动结束的交互式 Shell。示例只使用模拟执行器、临时 Git 仓库和本地命令。Fake 不修改文件，因此先在样本库提交期望内容。演练覆盖真实的进程切换、Git 汇合、验证和外部评审。双分支实际写入、冲突和回滚由 Go 测试另行验证。

```sh
demo=$(mktemp -d "${TMPDIR:-/tmp}/csm.XXXXXXXX")
fixture="$PWD/internal/cli/testdata/orchestration"
go build -o "$demo/csm" ./cmd/csm
export CSM_STATE_DIR="$demo/runs" CSM_PLUGINS_DIR="$demo/plugins"
export CSM_CONFIG="$demo/config.json" CSM_RESOURCES_DIR="$demo/resources"
printf '{}\n' > "$CSM_CONFIG"
git init -q "$demo/source"
mkdir "$demo/source/server" "$demo/source/client"
cp "$fixture/contract.md" "$fixture/expected.txt" "$demo/source/"
cp "$fixture/expected.txt" "$demo/source/server/value.txt"
cp "$fixture/expected.txt" "$demo/source/client/value.txt"
git -C "$demo/source" add .
git -C "$demo/source" -c user.name=Demo -c user.email=demo@local commit -qm Contract
for name in pi-dev hermes-dev; do
  "$demo/csm" instances create --instances-dir "$demo/instances" --name "$name" --executor fake
done
"$demo/csm" run --plan "$fixture/plan.json" --workspace "$demo/source" \
  --verify-spec "$fixture/checks.json" --instances-dir "$demo/instances" --dry-run
"$demo/csm" run --run-id demo --plan "$fixture/plan.json" --workspace "$demo/source" \
  --verify-spec "$fixture/checks.json" --instances-dir "$demo/instances" > "$demo/review.json"
```

预期最后一条命令和下方的 `revise` 都以退出码 10 暂停。使用 `status` 读取当前中断。演练故意退回一次 API。真实评审应独立检查改动与报告，确认问题和责任任务后再选择决定。以下命令用 Python 读取 JSON 字段，CSM 本身只依赖 Go 和 Git。

```sh
"$demo/csm" status --run-id demo
"$demo/csm" runs diff --run-id demo
"$demo/csm" runs verification --run-id demo
pause_id=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["interrupt"]["interrupt_id"])' "$demo/review.json")
"$demo/csm" resume --run-id demo --interrupt-id "$pause_id" --decision revise \
  --target api --summary "Check API output" --feedback "Confirm final LF in server/value.txt." > "$demo/revised.json"
"$demo/csm" status --run-id demo
"$demo/csm" runs verification --run-id demo
pause_id=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["interrupt"]["interrupt_id"])' "$demo/revised.json")
"$demo/csm" resume --run-id demo --interrupt-id "$pause_id" --decision approve \
  --summary "Both files match the committed contract and all checks passed."
"$demo/csm" runs cleanup --run-id demo
```

第二次评审应出现新的中断 ID。确认 `attempts` 中 api 两次、client 一次，`events` 中包含复用记录。模拟返工没有改变提交，检查仍是三项。交付时 `delivery.final_commit` 与 `delivery.verified_commit` 必须相同。显式清理移除受管工作树和原生会话，保留分支、检查点引用、报告和运行记录。示例中的环境变量只应在演练终端中使用。

## 提交真实计划

- 以[样本计划](../internal/cli/testdata/orchestration/plan.json)和[命令文件](../internal/cli/testdata/orchestration/checks.json)为起点。先用 `instances list` 和 `executors list --brief` 选择现有配置。真实验收在独立实例库使用已通过环境验证的真实插件。可用 `--require-live-verified` 要求已有的在线验证绑定。预检不会启动模型或创建工作树。
- 样本使用 `"version": 1`。要使用资源引用 `resource_refs` 或候选复验 `revalidate_with`，使用 Plan 2 或 3，并核对[复验条件](runtime.md#文件归属与返工)。运行结果的 `revision` 由 CSM 从 1 开始分配，提交或修订计划时都不要填写此字段。未知字段会导致预检失败。
- 默认并发度 1，可指定 `max_parallel` 和 `executor_limits`，例如 `{"pi":1}`。默认总派发上限 12、重规划上限 1。每个任务默认允许验证返工 1 次、评审返工 1 次。已确认可安全重放的瞬时环境错误和协议错误各最多重试 1 次。按实际授权设置预算。重试额度只规定次数上限。已经派发却缺少可靠回执时，干净的 Git 工作树无法证明外部操作可以重复。没有宿主重放安全依据时节点失败，详见[异常恢复](runtime.md#异常恢复)。默认累计执行时限为 60 分钟。显式传入 `--timeout` 时，截止时间包含暂停时间。详见[执行时限和异常停止](runtime.md#执行时限和异常停止)。
- Builder 仅支持 `workspace: "worktree"`，省略时使用该默认值。每个 Builder 选择 `instance` 或 `executor` 其中之一。使用已有提交的 Git 仓库，状态根放在仓库外。输入输出为相对路径，目录以斜杠结尾。声明输出时，提交中越界的改动会阻断交付。多个来源先经过 `kind: "join"`。Join 按依赖声明顺序汇合。
- 任务可使用 `model`、`effort`、`instructions`、`rules_dir`、`skills_dir`、`mcp_file`。使用 `skills` 数组从任务技能目录或宿主 `--run-skills-dir` 中选择名称。单独传任务 `skills_dir` 会加载该目录内全部技能。资源路径按启动命令的工作目录解析。只接受可信的宿主计划和资源。硬性要求可用 `require_native_sandbox`、`require_network_isolation` 和 `require_resume` 声明。
- Verifier 使用 `checks` 引用宿主 `--verify-spec` 内的命令。检查依赖须在同一 Verifier 中。每个检查的 `targets` 只能指向上游 Builder。评审节点选择 `executor: "external"`，需依赖同版本的验证结果。整个图最终收敛到一位外部 Reviewer。
- 希望从 Planner 中断开始时，运行 `csm run --plan external --task "需求" --workspace "$repo" --verify-spec checks.json`。以 `resume --plan-file plan.json` 提交计划，在这次选择时传入实例库与配置路径。每次恢复都指定同一状态根、插件库、Run ID 和当前中断 ID。

### 让另一个执行器接手已验证的产物

把接手任务的 `depends_on` 指向上游 Verifier，在 `inputs` 中列出实际读取的文件。CSM 从被测提交创建独立工作树，核对报告完整性，把报告编号、上游提交和报告 SHA-256 交给接手方。`attempts[].upstream_reports` 可与 `runs verification` 逐项比对。原生会话、认证和完整日志不作为交接材料传递。接手任务修改后仍需独立验证新提交。

例如两个 Builder 汇合后先验证草稿，再由第三个任务修复格式，最后验证和评审修复后的提交。两个 Hermes 任务可以使用同一个 Instance，分别获得独立的任务目录和会话。检查各自的 `inputs`、`base`、`session_action` 和 `commit`。强制续接或要求托管技能时，缺少相应能力的插件会在预检时被拒绝。

## 返工与恢复

每次响应只消费当前中断。并发节点各自提出的质疑、额度限制等会逐一出现。处理后如再次退出 10，先读新的 `interrupt_id` 和 `kind`。解决当前图的独立暂停后才能切图。节点失败时读取 `error.node`、`attempts` 和 `recoveries`，已恢复基线的记录也可能带有未确认的外部影响。

| 状态或操作 | 宿主处理 |
|---|---|
| `review_required` | 核对当前提交和报告。通过时指定 `--decision approve --summary ...`。返工使用 `--decision revise --target api --summary ... --feedback ...`，需要局部回滚时附加 `--rollback-to base` 或任务有效链上的 `cp-001` |
| `plan_required` | 初次提交使用 `--plan-file plan.json`，不传评审决定。已有图因验收归因不明而请求重规划时，先看失败报告，再以 `--decision replan --summary ... --plan-file ...` 提交新图。 |
| `merge_conflict` | 检查冲突路径和原分支，定向修复或用 `--decision replan --summary ... --plan-file ...` 提交修订。修订不能改变预算。只有宿主可同时提供新的完整 `--verify-spec` |
| 计划质疑 | 在评审暂停时指定 `--target api --challenge-file challenge.json`。文件包含 `task_id`、`plan_revision`、`claim`、`evidence` 字符串数组、`proposal` 和 `impact` 任务数组。接受使用 replan，驳回使用 `--decision reject --summary ...`。缺证或重复质疑先补充证据 |
| `tool_loop` | 同一组工具操作重复失败，已暂停。检查 `recoveries` 中的保护提交和外部影响后，可显式 `replan`、停止当前图或终止 Run。禁止直接 `--resume-build` |
| `quota_exhausted` | 供应商明确报告额度耗尽。Run 失败，保全工作，不自动重试或切换账号 |
| `paused_limit` | 确认额度恢复后使用 `--resume-build`。不会自动切换供应商。跨图导入指定 `session: "require"` 时，首轮因限额暂停后仍须使用原会话、私有目录和工作区。无法继续时在派发前失败。`prefer` 允许新建会话 |
| 进程异常退出 | 先用 `runs recover --run-id ...` 只读检查。可接管时加 `--to-pause`，由程序[核验发布并恢复基线](runtime.md#异常恢复)。出现 `recovered` 后用当前中断 ID 和 `--resume-build` 继续。若返回业务暂停，仅按该项要求处理 |
| 终止 | 暂停期间用独立的 `resume --abort`。运行中断且无法继续时使用 `runs recover --abort`。核对现场后再执行 `runs cleanup` |

任务的 `depends_on` 要求所有上游成功。检查的 `depends_on` 用来传播影响范围，并确定同一阶段内的顺序。检查命令必须能独立运行。以样本的第二轮验证为例，如果只有 `server/` 变化且上一轮全部通过，先跑 `api-tests` 和 `integration-tests`。两者通过后，在同一提交补跑 `client-tests`，原因为 `complete_coverage`。若优先检查失败，暂缓的检查记作 `omitted_by_scope`，此时 `passed` 为 null。全局路径变化、无法归类的改动等情况会触发全量检查，见[验证优先级与交付检查](../internal/orchestration/plan_verify.go)。

查看 `coverage` 的完整性和通过状态。新集成提交需要完整验证。只改变检查命令时重跑对应检查及依赖检查。验证和评审返工默认新建会话。可用 `repair_policy.verify_resume_rounds` 显式设置验证返工的续接次数。遇到 `verification_blocked` 时，先查看失败类型并修复校验环境，再[只复验原提交](runtime.md#验证受阻与复验)。任务级状态与检查报告分别校验摘要。用量只统计执行器，未知用量显示为 null。

工作树共享 Git 数据，私有 HOME 无法保证读取隔离。模型代理可能被工具共享，Shell 可以访问工作区之外的数据。macOS 上绑定 Git 提交的命令验证限制写入，其他平台不提供这项保障。详见[验收输入与边界](runtime.md#run-级验收)。只能对可信仓库、任务和命令使用此入口。Plan 3 的单个普通节点可用 `"workspace":"direct"` 配合明确的 `--workspace`。工程任务使用独立工作树。CSM 不托管通用 MCP 服务，也不会自动提升推理强度。

## 任务级 Skill 与 MCP

向目标 Builder 添加以下字段，其他 Builder 不加这些字段。命名技能取自 `skills_dir` 或本次命令指定的 `--run-skills-dir`。共享目录中每个技能占一个子目录，例如 `api-review/SKILL.md`。只写 `skills_dir` 会选入目录内全部技能。

```json
{
  "skills": ["api-review"],
  "skills_dir": "/absolute/path/to/skills",
  "mcp_file": "/absolute/path/to/api-mcp.json"
}
```

`api-mcp.json` 使用 CSM 的声明格式。示例的命令路径需替换为已批准的本地 MCP 程序。

```json
{
  "schema_version": 1,
  "servers": {
    "api-docs": {
      "transport": "stdio",
      "command": "/absolute/path/to/docs-server",
      "args": ["--stdio"]
    }
  }
}
```

- 查看预检及状态的 `task_resources.<任务 ID>.skills` 和 `mcp_servers`，核对合并后的技能目录名与启用的服务器名。未装配的任务可省略。核对 `bindings` 中的实例、插件版本与 `assembly_digest`。预检不启动 MCP，也不能证明模型调用过工具。
- 以实际绑定的插件、目标 CLI 与验收记录为准。用 `csm executors audit NAME` 核对能力范围。历史候选版本的记录见[任务资源回归](archive/reports/runtime-observations.md#候选适配器的任务资源)。
- Plan v2 的 Builder 可通过 `resource_refs` 选择资源库中的特定资源。先用 `csm resources list` 查找 ID，再按[任务资源说明](../skills/csm/SKILL.md#task-skills-and-managed-resources)检查预检中的快照和权限。

## 用量和费用估算

`executor_usage` 汇总 CSM 调用的执行器。`usage_by_task` 与 `usage_by_executor` 从相同派发记录分组，包含返工和重试，两组不能相加。用 `known_steps`、`unknown_steps` 和 `completeness` 判断覆盖度。旧记录缺少执行器名时归入 `unknown`。没有可靠计数的步骤不能从模型回复、文件大小或运行时长还原。

用 `csm status --run-id "$id" --rates rates.json` 查看 Core 的费用估算与覆盖范围，费率格式见[用量与费用](../skills/csm/SKILL.md#task-skills-and-managed-resources)。下方展示独立估算脚本使用的简化 JSON 费率文件。以下仅为单元测试数据，单位为每百万 tokens。请按实际模型、计费日期和币种替换。脚本假定每个执行器在这次运行中使用同一组单价。跨模型、分段计价、折扣或缓存写入单独收费时应核对账单。

```json
{
  "currency": "TEST",
  "per_million": {
    "pi": {"uncached_input": 2, "cached_input": 0.5, "output": 4},
    "hermes": {"uncached_input": 2, "cached_input": 0.5, "output": 4}
  }
}
```

```sh
csm status --run-id "$id" | python3 skills/csm/scripts/estimate.py prices.json
```

脚本优先读取已有的 `cost_report`。离线重算时，旧价目表和无生效日期的单一匹配规则共用 `usage_summary.attempts` 的逐次派发计数。只有旧数据没有规范化记录时，才按旧约定处理已包含在输入中的缓存命中和已包含在输出中的推理。缺少费率、计数未知或不一致时，旧价目表只列可计价小计 `estimated_subtotal`，总额 `estimated_total` 为 null。遇到生效日期、重叠费率或部分计价时用 `csm status --rates` 核对覆盖范围。估算不含外部 Planner、Reviewer、MCP 服务费用或供应商未报告的请求。
