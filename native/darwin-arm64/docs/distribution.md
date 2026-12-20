# CSM 0.4.0 · 安装与升级 / Install and upgrade

[GitHub Release v0.4.0](https://github.com/GilbertXD/CSM/releases/tag/v0.4.0) · MIT · Copyright (c) 2026 GilbertXD and CSM contributors

本版通过 GitHub Releases 分发，尚未上架公共插件市场。下载与你的电脑匹配的平台包和同一版本的 [SHA256SUMS](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/SHA256SUMS)。页面上的 Source code 压缩包只含源码。平台包已包含可执行程序，无需检出仓库、安装 Go 或编译 CSM。

## Windows

**Windows x64 / ARM64 原生预览版**。Core、执行器和 Git 在同一 Windows 环境运行，无需 WSL。这里的 ZIP 沿用源码版本号 `0.4.0`，单独构建，请使用与 ZIP 同批生成的校验清单。现有 GitHub Release 只提供 macOS 和 Linux 下载。

The Windows preview runs directly in PowerShell. Use the ZIP for your CPU and the checksum file from the same build. The published v0.4.0 release predates Windows support. Start with the offline demo below. Local host registration is optional.

### 校验并运行 / Verify and run

将 ZIP 和同一构建的 `SHA256SUMS` 放在空目录中。在该目录打开 PowerShell，使用 x64 电脑时保留 `amd64`，ARM64 电脑改用 `arm64`。包未签名，请核实来源并遵守系统的脚本执行策略。校验和可检测文件损坏。

```powershell
$arch = 'amd64'
$folder = "csm-0.4.0-windows-$arch"
$zip = "$folder.zip"
$hash = (Get-FileHash -LiteralPath $zip -Algorithm SHA256 -ErrorAction Stop).Hash
if ((Get-Content -LiteralPath .\SHA256SUMS -ErrorAction Stop) -notcontains "$hash  $zip") {
    throw 'Missing or mismatched SHA-256'
}
Expand-Archive -LiteralPath $zip -DestinationPath . -ErrorAction Stop
Set-Location -LiteralPath $folder -ErrorAction Stop
.\payload\bin\csm.exe version
$id = "demo-$([guid]::NewGuid().ToString('N'))"
.\payload\bin\csm.exe run --run-id $id --task "Offline check" --executor fake --brief
.\payload\bin\csm.exe status --run-id $id --result task
```

看到 `completed` 和任务结果即可。Fake 无需账号或模型。默认状态目录位于 `%USERPROFILE%\.csm`，请使用本机 NTFS 用户目录。需要 Git 工作树时，请在 PATH 中提供 Git for Windows。遇到第三方工具路径长度限制时，缩短工作目录路径。

### 可选的本地注册 / Optional local installation

确认宿主 CLI 可用后，在解压目录中选择一条命令。DSH 的 `web` 换成已有 profile。

| Host | PowerShell |
| --- | --- |
| DeepSeek Harness | `.\install.ps1 dsh web` |
| Codex | `.\install.ps1 codex` |
| Antigravity | `.\install.ps1 antigravity` |

安装器把插件复制到 `%LOCALAPPDATA%\CSM\packages` 下的独立目录，保留已有 PATH。Codex 和 Antigravity 可追加 `-Monitor`，需要 Node.js 20+。DSH 只注册三份 Skill。安装后保留脚本输出的目录，卸载时使用下文对应宿主的命令。CI 使用模拟宿主命令检查注册参数。具体宿主版本和真实执行器仍需在使用环境中验收。

执行器插件和验证命令需要原生 `.exe`。验证命令可以省略扩展名，不能直接使用 `.cmd`、`.bat` 或 `.ps1`。含空格的路径请加引号，复杂参数建议用 `--verify-spec` 的 JSON 参数数组。Windows 使用 Job Object 管理子进程，文件系统和网络隔离能力取决于执行器及其运行环境。

### 从分支构建 / Build from a Git checkout

已有 ZIP 可跳过。构建环境使用 Go 1.27.2、Python 3.13、Git 和 Node.js 20+。在本分支仓库根目录运行，确保 `dist` 不存在或为空。省略 Monitor 时可跳过第一行并给第二行追加 `--no-monitor`。

```powershell
npm.cmd --prefix monitor ci --no-audit --no-fund
python -B packaging/build.py --target windows/amd64 --target windows/arm64 --out dist
```

## Quick install in English

1. Download **one archive** from the table and **SHA256SUMS** from the [v0.4.0 release](https://github.com/GilbertXD/CSM/releases/tag/v0.4.0). Put both in an empty directory. CSM is distributed through GitHub Releases. There is no public plugin marketplace listing.
2. In that directory, set `file` to the exact archive name and run the verification block below. Stop on any error. Check for version `0.4.0`. The checksum detects corruption. It cannot authenticate the publisher if both downloads are compromised. The archives have no publisher signature or macOS notarization.
3. Run **one** command from the host table. The host's plugin CLI must be available in your terminal. Replace `web` with your DeepSeek Harness profile. To enable the optional Monitor on Codex or Antigravity, append `--monitor` at install time. It needs Node.js 20+ and a compatible host. Keep the printed `CSM package directory`.
4. Reload the host and ask “Use CSM for an offline demo with Fake.” To add an executor, ask “Connect Pi to CSM. Check local prerequisites first and make no model calls.” Each real executor needs a CLI. CSM ships without vendor adapters and checks the selected executor only on request.
5. To upgrade, finish active work and retain the old package, adapter environment and Run data. Use the removal table below for the chosen host, then install the new archive. Remove the Codex marketplace only if it belongs exclusively to CSM. To roll back, reinstall the retained version. Uninstalling the host plugin preserves `~/.csm`. Keep the matching CLI for older or paused Runs.

## 下载和校验 / Download and verify

| 系统 / OS | 处理器 / CPU | 平台包 / Archive |
| --- | --- | --- |
| macOS | Apple silicon | [csm-0.4.0-darwin-arm64.tar.gz](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-darwin-arm64.tar.gz) |
| macOS | Intel | [csm-0.4.0-darwin-amd64.tar.gz](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-darwin-amd64.tar.gz) |
| Linux | ARM64 / aarch64 | [csm-0.4.0-linux-arm64.tar.gz](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-linux-arm64.tar.gz) |
| Linux | x86_64 | [csm-0.4.0-linux-amd64.tar.gz](https://github.com/GilbertXD/CSM/releases/download/v0.4.0/csm-0.4.0-linux-amd64.tar.gz) |

将两个下载文件放在同一个空目录中，在该目录打开终端。第一行以 Apple 芯片的 Mac 为例，按上表替换文件名。命令只检查所选压缩包，校验通过后解压、进入目录并打印版本。确认版本为 `0.4.0`。

```sh
file=csm-0.4.0-darwin-arm64.tar.gz
expected=$(awk -v f="$file" '$2 == f {print $1}' SHA256SUMS)
if command -v sha256sum >/dev/null 2>&1; then
  actual=$(sha256sum "$file")
else
  actual=$(shasum -a 256 "$file")
fi
if [ "${#expected}" -eq 64 ] && [ "${actual%% *}" = "$expected" ]; then
  tar -xzf "$file" &&
  cd "${file%.tar.gz}" &&
  ./payload/bin/csm version
else
  echo "Missing or mismatched SHA-256. Stop." >&2
  false
fi
```

校验值可发现下载损坏。若压缩包和校验清单同时被替换，校验通过也无法证明发布者身份。本版未提供发布者签名或 macOS 公证。来源存疑、校验失败或系统拦截时请停止安装，核对来源和本机策略，保留系统安全检查。

## 选择宿主 / Install for one host

在解压目录运行对应命令。桌面端与终端中的插件管理工具应使用同一配置。每次选择一个宿主，可以用同一平台包分别安装。已有同名插件或市场时先看下方升级步骤。

| 宿主 / Host | 安装 / Install | 核验 / Check |
| --- | --- | --- |
| Codex 桌面端或 CLI | `./install.sh codex` | `codex plugin list --marketplace csm-local --json`，确认 `csm@csm-local` 已启用 |
| Antigravity | `./install.sh antigravity` | `agy plugin list --json`，查看 `csm` |
| DeepSeek Harness | `./install.sh dsh web` | `dsh --profile web --dump-default-config`，在本机检查 `csm-skills` |

Codex 使用本地市场 `csm-local`，Antigravity 使用本地插件目录，DeepSeek Harness 使用所选 profile 的 `dsh.bundle`。请把两处 `web` 都换成实际 profile。对应的本地验证版本为 Codex CLI 0.171.0、agy 1.6.1 和 dsh 0.2.2-rc.5。宿主可能要求授权、初始化 profile 或下载依赖。只审核本次选择的包，避免将宿主完整配置粘贴到对话中。

安装脚本只注册 CSM 的三份 Skill 和用户选择的 Monitor。安装时不盘点执行器、不读取模型凭据、不改全局 PATH、不调用模型。请记下脚本输出的 `CSM package directory`。默认在 `~/.local/share/csm/packages/` 下创建带有宿主、版本及随机后缀的目录。也可指定 `CSM_INSTALL_DIR` 为父目录已存在的新路径。使用期间保留该目录。若安装中断，先检查上表中的注册状态，再处理部分注册。

### 第一次使用

刷新插件或重启宿主，在新会话中明确要求使用 CSM。支持斜杠命令的宿主也可用 `/csm`。

- 「用 CSM 做一次离线演示，只用 Fake。」
- 「给 CSM 接入 Pi，先检查缺少什么，不要发起模型调用。」
- 「请检查 CSM 的 Pi 适配器为什么不能用了，先不要修改。」

三个入口分别负责执行、接入和维护。安装包不预装厂商适配器。宿主按需检查指定的 CLI、登录条件和工具链。即使使用桌面端，执行器仍须有 CLI。新建适配器时可能需要构建工具。真实模型验收另行授权。实例仅在明确要求保存时创建。详见包内 `payload/docs/onboarding.md`。

### 可选 Monitor

安装时可运行 `./install.sh codex --monitor` 或 `./install.sh antigravity --monitor`。需要 Node.js 20 或更新版本。交互面板取决于宿主对 MCP Apps 的支持。DSH 仅注册 Skills。也可以在解压目录导出本地快照，将下方的 `RUN_ID` 换成已有任务标识。

```sh
node payload/monitor/start.mjs --snapshot RUN_ID > snapshot.html
```

快照可能包含项目数据，分享前请检查内容。Monitor 和三份 Skill 使用同一插件目录里的 `bin/csm`。缺少匹配文件时请重新安装。更换 Node 安装路径后也需要重新注册 Monitor。

## 升级、回退或卸载 / Upgrade, roll back or remove

先确认没有正在使用这份插件的任务。保留旧包及其执行器环境，尤其是尚未交付或暂停的任务。用解压目录里的 `./payload/bin/csm version` 查看 Core 版本、Git 提交和协议，用 `payload/csm-package.json` 核对平台和版本。本版使用 `m01.6`、`cepp/v2` 和存储格式 18。格式 12–17 的旧记录只能读取，继续这些任务时需保留原来匹配的 CLI 与状态目录。

只移除目标宿主中属于 CSM 的注册。Codex 需确认 `csm-local` 是本次安装创建的专用市场。DSH 需使用安装时的 profile。

| 宿主 / Host | 移除注册 / Remove registration |
| --- | --- |
| Codex | `codex plugin remove csm@csm-local`，仅当市场专用于 CSM 时再执行 `codex plugin marketplace remove csm-local` |
| Antigravity | `agy plugin uninstall csm` |
| DeepSeek Harness | `dsh plugin --profile web remove dsh-plugin-csm` |

升级或回退时，从目标版本的解压目录重新安装并核验。需要面板时再次传入 `--monitor`。各宿主独立升级。若只需维护某个执行器适配器，可通过 `csm-maintain` 单独处理。

确认宿主、面板、适配器构建和待恢复任务都已停用旧目录后，可以删除当时记录的那一份安装目录。卸载插件会保留 `~/.csm` 下的任务、工作树、执行器、资源和实例。先检查未合入的改动。交付操作见包内 `payload/docs/landing.md`，空间检查和历史清理见 `payload/docs/storage.md`。

## 许可证 / License

CSM 采用 MIT 许可证。许可全文见 `payload/LICENSE`，第三方声明见 `payload/THIRD_PARTY_NOTICES.txt`。Third-party components retain their own licenses. Build instructions are in the [release guide](https://github.com/GilbertXD/CSM/blob/v0.4.0/docs/release.md).
