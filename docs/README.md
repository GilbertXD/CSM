# CSM 文档导航

当前为 `m01.5` 兼容分支。可以从[中文快速开始](../README.zh-CN.md)或[英文 README](../README.md#quick-start)开始。先跑通离线示例，再根据任务选择固定工作流或实验性任务图。使用已安装的 CLI 时，先用 `csm version` 和 `csm help --json` 核对版本、命令和参数。

## 当前实现

| 阅读顺序 | 文档 | 解决的问题 |
| --- | --- | --- |
| 1 | [架构与存储](architecture.md) | 两条执行路径如何分工，Run、检查点、执行器绑定与验证报告保存在哪里 |
| 2 | [多执行器任务计划](orchestration.md) | 如何用 Fake 完成一次 Git 演练，编写 Plan v1/v2，处理返工、暂停与评审 |
| 3 | [运行时调度与权限](runtime.md) | 依赖何时就绪，哪些产物能复用，如何核对写入边界、验收输入和用量 |
| 4 | [CEPP v2](cepp-v2.md) 与 [Go SDK](../sdk/go/README.md) | 外部执行器如何与 Host 通信，如何声明隔离、认证与资源能力 |

固定工作流使用 `run --task`，新 Run 写入 Schema 13，仍支持读取 Schema 12。任务图使用 `run --plan`，Plan v1 对应 14，Plan v2 通常对应 15。启用或保留候选复验记录时使用 16。计划文件版本、Run 存储版本和插件协议版本各自独立。

宿主操作可直接查阅 [csm](../skills/csm/SKILL.md)、[csm-expand](../skills/csm-expand/SKILL.md) 与 [csm-maintain](../skills/csm-maintain/SKILL.md)，分别用于运行任务、接入执行器和诊断兼容性。查看任务图和历史记录见[只读 Monitor](../README.md#optional-csm-monitor)。

## 待实施

[编排核心重构开发计划](orchestration-refactor-plan.md) 已完成前置整理，以 `b8e9e54` 为行为对照，下一步从 P0 开始。当前仍保留两条执行路径。统一静态图、普通文本任务、Run 内串行多图和旧 Run 只读化均为重构目标。开发前请查看[已知问题](orchestration-refactor-plan.md#12-前置整理与已知问题)和[新会话开发提示词](orchestration-refactor-plan.md#6-新会话开发提示词)。

## 历史归档

归档保留原文的日期、分支、环境、命令及当期结论。旧计划中的“待实施”和报告中的“当前”都以各自的记录时间为准。历史路径、版本与验收结果不能代替当前预检。

| 主题 | 当期计划 | 验收或回归记录 |
| --- | --- | --- |
| Executor 使用与配置 | [可用性计划](archive/plans/executor-usability-plan.md) | [可用性报告](archive/reports/executor-usability-report.md) |
| 多执行器编排 | [首版任务图计划](archive/plans/orchestration-plan.md) | [编排验收](archive/reports/orchestration-report.md) |
| Executor 能力与资源 | [能力和资源计划](archive/plans/executor-capabilities-resource-plan.md) | [A0–A10 验收](archive/reports/executor-capabilities-resource-report.md) |
| 返工与候选复验 | [返工调度计划](archive/plans/rework-scheduling-plan.md) | 现行规则见[文件归属与返工](runtime.md#文件归属与返工) |

[候选适配器与运行时回归](archive/reports/runtime-observations.md) 保留了当期资源测试和两个论坛样本的回放记录。[CEPP v1](archive/protocols/cepp-v1.md) 仅供追溯旧插件，当前 Host 使用 CEPP v2。
