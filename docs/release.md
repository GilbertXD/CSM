# CSM v0.4.0 发行与构建

[GitHub Release v0.4.0](https://github.com/GilbertXD/CSM/releases/tag/v0.4.0) · [对应源码](https://github.com/GilbertXD/CSM/tree/v0.4.0) · [安装、升级和卸载](distribution.md) · [MIT 许可证](../LICENSE)

CSM 通过 GitHub Releases 提供预编译包。三个宿主都使用本地注册，尚未上架公共插件市场。Codex 安装时创建的 `csm-local` 是本机市场。安装包不预置厂商执行器适配器，接入流程见[第一次使用 CSM](onboarding.md)。

## 发行文件

| 文件 | 用途 |
| --- | --- |
| [csm-0.4.0-darwin-arm64.tar.gz](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-darwin-arm64.tar.gz) | Apple 芯片 Mac |
| [csm-0.4.0-darwin-amd64.tar.gz](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-darwin-amd64.tar.gz) | Intel Mac |
| [csm-0.4.0-linux-arm64.tar.gz](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-linux-arm64.tar.gz) | Linux ARM64 |
| [csm-0.4.0-linux-amd64.tar.gz](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-linux-amd64.tar.gz) | Linux x86_64 |
| [SHA256SUMS](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/SHA256SUMS) | 上述四个压缩包的 SHA-256 校验值 |

选择一个平台包时，按[安装指南](distribution.md)逐文件校验。下载全部五个文件后，可在下载目录中运行 `shasum -a 256 -c SHA256SUMS`（macOS）或 `sha256sum -c SHA256SUMS`（Linux）。清单仅用于核对文件完整性。本版没有发布者签名或 macOS 公证。若下载来源或清单的可信性存疑，请暂停安装。

每个平台包都包含 Core、三份 Skill、Go SDK 与示例、接入脚本、操作文档、三个宿主的注册文件和预构建 Monitor。交互面板需要 Node.js 20+ 和宿主支持。可安装平台与执行器可用范围需分别确认，例如当前宿主委托沙箱仅支持 macOS。

CSM 采用 MIT 许可证，Copyright (c) 2026 GilbertXD and CSM contributors。每个压缩包在 `payload/LICENSE` 中保留许可全文，在 `payload/THIRD_PARTY_NOTICES.txt` 中提供对应目标的第三方声明。第三方组件沿用各自的许可证。

## 核对安装与兼容性

在已校验的解压目录运行以下命令。核对版本 `0.4.0`、构建提交、目标平台、协议和存储格式。清单还提供 `core_sha256`，可与 `payload/bin/csm` 的 SHA-256 比对。

```sh
./payload/bin/csm version
cat payload/csm-package.json
```

- Skill 协议为 `m01.6`，执行器协议为 `cepp/v2`，图版本为 `csm-static-v1`，新 Run 写入存储格式 18。
- 格式 12–17 的记录仅供查询。若仍需处理旧任务，请保留匹配的 CLI、原状态目录和执行器环境。升级前先确认没有使用旧安装目录的运行中任务。
- 从解压目录选择 `./install.sh codex`、`./install.sh antigravity` 或 `./install.sh dsh web`，将 `web` 替换为实际 profile。升级和回退只处理所选宿主的注册。维护某个执行器适配器可单独使用 `csm-maintain`。

## 从源码构建并检查

在 `v0.4.0` 对应的干净 Git 检出中操作。打包需要 Git 跟踪的 SDK 文件及构建提交信息，GitHub 自动生成的 Source code 压缩包不含这些 Git 元数据。使用 [go.mod](../go.mod) 指定的 Go 工具链、Python 3.9+、Node.js 20+ 和 npm，确保 `dist` 不存在或为空。

```sh
npm --prefix monitor ci --no-audit --no-fund
python3 -B -m unittest discover -s packaging -p 'test_*.py'
python3 -B packaging/build.py --all --out dist
(cd dist && shasum -a 256 -c SHA256SUMS)
```

Linux 如无 `shasum`，最后一行改用 `(cd dist && sha256sum -c SHA256SUMS)`。省略 `--all` 时默认构建本机平台。可以重复指定 `--target linux/amd64` 等目标。自用精简包可传入 `--no-monitor`，此时无需安装 Monitor 的前端依赖。

[打包脚本](../packaging/build.py)从 `plugin.json` 读取版本，核对 Codex 和 Monitor 清单，生成 DSH 清单并将版本写入 Core。不同工具链和依赖内容可能影响输出，复核构建时应记录源码提交和各工具版本。

本分支的[手动构建工作流](../.github/workflows/release.yml)在 Linux 构建六个目标，新增的 [Windows 预览包](distribution.md#windows)沿用源码中的版本号，未加入已发布的 v0.4.0。工作流会构建压缩包，核对校验和，在 Linux amd64 上运行离线 Fake 任务并生成 Monitor 快照。工作流把构件保留七天。创建标签和发布 GitHub Release 是单独的操作。交叉编译成功不能证明每个平台上的宿主注册、模型接入和任务恢复都已通过实机验证。
