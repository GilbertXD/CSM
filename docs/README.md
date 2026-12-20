# CSM 文档导航

[中文首页](../README.zh-CN.md) · [English quick start](../README.md) · [English operations](operations.md) · [CI](../.github/workflows/ci.yml)

| 目标 · Goal | 中文 | English |
| --- | --- | --- |
| 安装 · Install | [安装、升级和卸载](distribution.md)与[发行与构建](release.md) | [Host plugin](../README.md#use-csm-in-a-host) |
| DSH 插件 · Discover | [市场预览、联调与上架](dsh.md) | [DSH bundle](../packaging/dsh/README.md) |
| 首次接入 · Connect | [接入自己的 CLI](onboarding.md) | [Connect a CLI](../skills/csm-expand/SKILL.md) |
| 交付与清理 · Handoff | [合入原项目](landing.md)与[文件导出和清理](storage.md) | [Local delivery](landing.md) and [cleanup](storage.md) |
| 首次运行 · First run | [离线示例](../README.zh-CN.md#快速开始) | [Fake subprocess](../README.md#quick-start) |
| 升级与旧任务 · Upgrades | [版本与兼容性](../README.zh-CN.md#版本与兼容性) | [Run compatibility](../README.md#documentation-and-compatibility) |
| 图编排 · Graphs | [普通任务和连续多图](orchestration.md#普通任务和连续多图) | [Versioned imports](operations.md#pass-results-between-graphs) |
| 工程交付 · Delivery | [空库演练](orchestration.md#从空库进行本地演练) | [Git rehearsal](operations.md#review-a-git-delivery) |
| 中断与用量 · Recovery and usage | [异常恢复](runtime.md#异常恢复)与[计量](runtime.md#只读-monitor-和计量) | [Recovery](operations.md#recover-without-replaying-work) and [dispatch limits](operations.md#read-the-budget) |
| 执行器 · Executors | [权限与能力证据](runtime.md#执行环境和协作契约) | [Verification](architecture.md#executor-environment-verification) and [SDK](../sdk/go/README.md) |
| 可视化 · Monitor | [只读面板](../README.zh-CN.md#可选的只读-monitor) | [Install and inspect](../README.md#optional-csm-monitor) |

首次使用可以直接[在宿主里接入 CLI](../README.zh-CN.md#在宿主里使用)，也可以先从源码运行离线示例。使用已安装的 CLI 时，先用 `csm version` 和 `csm help --json` 核对版本、命令和参数。

## 当前实现

| 阅读顺序 | 文档 | 解决的问题 |
| --- | --- | --- |
| 1 | [架构与存储](architecture.md) | 静态图如何运行，Run、检查点、执行器绑定与验证报告保存在哪里 |
| 2 | [多执行器任务计划](orchestration.md) | 如何用 Fake 完成一次 Git 演练，编写 Plan v1–v3，处理返工、暂停与评审 |
| 3 | [运行时调度与权限](runtime.md) | 依赖何时就绪，哪些产物能复用，如何核对写入边界、验收输入和用量 |
| 4 | [CEPP v2](cepp-v2.md) 与 [Go SDK](../sdk/go/README.md) | 外部执行器如何与 Host 通信，如何声明隔离、认证与资源能力 |

`main` 使用 Skill 协议 `m01.6`，新 Run 统一写入 Schema 18。Plan 1 和 2 保持工程验收语义。Plan 3 支持普通节点及工程图。Schema 12–17 仅供查询。Schema 17 和 18 的图版本都是 `csm-static-v1`，恢复前请核对 Run 的 `storage_schema_version`。

宿主操作可直接查阅 [csm](../skills/csm/SKILL.md)、[csm-expand](../skills/csm-expand/SKILL.md) 与 [csm-maintain](../skills/csm-maintain/SKILL.md)，分别用于运行任务、接入执行器和诊断兼容性。查看任务图和历史记录见[只读 Monitor](../README.md#optional-csm-monitor)。

## 编排重构

P0–P8 的设计见[原开发计划](orchestration-refactor-plan.md)。[P9 收尾计划](orchestration-closeout-plan.md)已实施，验收数据、已知限制和回退方法见[实施与验收记录](orchestration-refactor-report.md#p9-程序恢复与发布边界)。进程异常退出时请按[异常恢复](runtime.md#异常恢复)操作。

## Executor 接入与运行

[Executor 接入与运行系统现状](executor-overview.md)记录了 `1a294e3` 的调用链。当前准入规则以[能力证据](runtime.md#执行环境和协作契约)为准。沿参考插件的成功和超时案例，查看调用链、Session、回执、任务准入与历史记录。

接入时可对照[执行契约](architecture.md#executor-contract)、[环境验收](architecture.md#executor-environment-verification)和 [CEPP v2](cepp-v2.md)。离线示例见 [Go SDK 手册](../sdk/go/README.md#reference-plugin)与[参考插件](../sdk/go/examples/refplugin)。[Host 测试夹具](../internal/executor/pluginhost/testdata)用于协议与兼容性测试。

[第二模块前置清理与现状梳理计划](executor-preparation-plan.md)说明可清理的范围、现状文档需要回答的问题和新会话交接提示。后续重构范围仍待讨论。

## 历史归档

归档保留原文的日期、分支、环境、命令及当期结论。旧计划中的“待实施”和报告中的“当前”都以各自的记录时间为准。历史路径、版本与验收结果不能代替当前预检。

| 主题 | 当期计划 | 验收或回归记录 |
| --- | --- | --- |
| Executor 使用与配置 | [可用性计划](archive/plans/executor-usability-plan.md) | [可用性报告](archive/reports/executor-usability-report.md) |
| 多执行器编排 | [首版任务图计划](archive/plans/orchestration-plan.md) | [编排验收](archive/reports/orchestration-report.md) |
| Executor 能力与资源 | [能力和资源计划](archive/plans/executor-capabilities-resource-plan.md) | [A0–A10 验收](archive/reports/executor-capabilities-resource-report.md) |
| 返工与候选复验 | [返工调度计划](archive/plans/rework-scheduling-plan.md) | 现行规则见[文件归属与返工](runtime.md#文件归属与返工) |

[候选适配器与运行时回归](archive/reports/runtime-observations.md) 保留了当期资源测试和两个论坛样本的回放记录。[CEPP v1](archive/protocols/cepp-v1.md) 仅供追溯旧插件，当前 Host 使用 CEPP v2。
