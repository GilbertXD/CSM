# CSM

[English](README.md) · [文档导航](docs/README.md) · [任务图演练](docs/orchestration.md) · [自动检查](.github/workflows/ci.yml)

CSM 是用 Go 和 Eino 编写的本地编码任务编排工具。宿主可以把任务交给执行器，检查 Git 变更和命令验证结果，再通过中断 ID 继续下一步。运行记录保存在本地，跨终端操作时要使用同一个状态目录。

## 先选版本

本分支使用 `m01.5`。已有任务请保留创建时的 CLI、插件和状态目录。用 `csm version` 核对协议，再用 `csm help --json` 检查命令。需要多张连续静态图、版本化导入或普通无 Git 任务时，请从 [`m01.6` 的中文指南](https://github.com/GilbertXD/CSM/blob/codex/csm-closeout/README.zh-CN.md) 开始，新建 Run。

| 使用场景 | 本分支入口 | 行为 |
| --- | --- | --- |
| 体验一次构建、验证和返工 | `csm run --task …` | 固定角色流程，默认使用模拟角色。新记录采用 Schema 13 |
| 拆分多个 Git 工作树、汇合后验证 | `csm run --plan …` | 实验性任务图，按计划和复验配置采用 Schema 14 至 16 |

## 快速开始

在仓库根目录使用 Go 1.27.2。首次构建需要下载依赖。下列示例只跑模拟流程，无需外部执行器或模型凭证。

```sh
(
  set -e
  scratch="$(mktemp -d "${TMPDIR:-/tmp}/csm.XXXXXXXX")"
  export CSM_CONFIG="$scratch/config.json" CSM_PLUGINS_DIR="$scratch/plugins"
  export CSM_STATE_DIR="$scratch/runs" CSM_RESOURCES_DIR="$scratch/resources"
  printf '%s\n' '{}' > "$CSM_CONFIG"
  go build -o "$scratch/csm" ./cmd/csm
  "$scratch/csm" version
  "$scratch/csm" run --run-id quickstart --task "模拟验证失败后的修复" --mock-scenario verify_rework
  "$scratch/csm" status --run-id quickstart
)
```

运行和查询都应返回 `completed`。这个例子验证本地状态和模拟返工。要体验真实的 Git 汇合、评审和清理，请用[隔离工作树演练](docs/orchestration.md)。

## 接入与排查

- [安装 CLI、Skill 和 Monitor](README.md#install-or-update)。用 `csm executors list` 核对当前可用执行器。
- [执行器能力与权限](docs/runtime.md)。环境验收中的 G5 只验证标记。使用托管 Skill 还要有发现、正文读取、附属文件、子集选择、冲突检测和跨任务隔离的宿主观测记录。
- [状态、退出码与恢复](README.md#output-and-exit-codes)。运行遇到退出码 10 时，用 `status` 读取最新的中断类型和标识，再按该版本的帮助继续。
- [本地测试](README.md#test)和 [GitHub Actions](.github/workflows/ci.yml) 覆盖主程序、Go 插件 SDK、Python 辅助脚本和 Monitor。默认检查使用本地夹具，无需真实凭证。
