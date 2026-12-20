# CSM 安装、升级和卸载

一个平台包可以装到多个宿主。每次选择一个宿主，只注册 CSM 的三份 Skill。可选的 Monitor 需要单独启用。安装脚本不盘点执行器，不读取模型凭据，不改全局 PATH，也不调用模型。宿主的插件管理工具仍可能要求授权或下载它自己的依赖。

当前为本地候选包，尚未发布到公共插件市场。已有压缩包的用户无需检出仓库、编译 Core 或安装 Go。打包人员见文末。

## 选择并核对压缩包

| 系统 | Apple 芯片或其他 ARM64 | Intel / AMD 64 位 |
| --- | --- | --- |
| macOS | `darwin-arm64` | `darwin-amd64` |
| Linux | `linux-arm64` | `linux-amd64` |

只使用可信来源的包。对照可信的 `SHA256SUMS` 核对同名文件的 SHA-256，再解压。下面以 Apple 芯片的 Mac 为例，文件名换成你取得的版本。Linux 可用 `sha256sum "$file"`。

```sh
file=csm-0.4.0-dev.0-darwin-arm64.tar.gz
shasum -a 256 "$file"
```

```sh
tar -xzf "$file"
cd "${file%.tar.gz}"
```

校验和用于检查文件完整性。当前构建未提供发布者签名或 macOS 公证。遇到系统限制请先确认来源及本机策略。不要关闭系统安全检查。

## 选择一个宿主

在解压目录运行对应命令。需要能从终端运行该宿主的插件管理命令。桌面端与 CLI 应共用目标配置。已有同名插件或市场时先看下方升级步骤。

| 宿主 | 安装命令 | 检查方法 |
| --- | --- | --- |
| Codex 桌面端或 CLI | `./install.sh codex` | `codex plugin list --marketplace csm-local --json`，确认 `csm@csm-local` 已启用 |
| Antigravity | `./install.sh antigravity` | 安装时执行 `agy plugin validate --strict`。用 `agy plugin list --json` 查看 `csm` |
| DeepSeek Harness | `./install.sh dsh web` | 把 `web` 换成实际使用的 profile。用 `dsh --profile web --dump-default-config` 在本地检查 `csm-skills` 条目 |

注册流程使用 Codex 的本地市场、Antigravity 的插件目录和 DSH 的本地 `dsh.bundle`。对应的本地验证版本为 Codex CLI 0.171.0、agy 1.6.1 和 dsh 0.2.2-rc.5。DSH 使用当前 profile 的包管理器。首次添加时可能初始化 profile 或提示审核本地包的 Skills 权限。请只审核所选包。不要将宿主完整配置粘贴到对话中。

安装时记下 `CSM package directory`。默认在 `~/.local/share/csm/packages/` 下创建带有宿主、版本及随机后缀的独立目录。也可指定 `CSM_INSTALL_DIR` 为父目录已存在的新路径。Codex 市场、Monitor 或 DSH 链接可能直接引用这个目录，使用期间请保留。若安装中断，先检查上表中的注册状态，再决定是否移除部分注册。

### 第一次使用

重启宿主或按其提示刷新插件，在新会话中明确要求使用 CSM。支持斜杠命令的宿主也可用 `/csm`。

- 「给 CSM 接入 Pi，先检查缺少什么，不要发起模型调用。」
- 「用 CSM 做一次离线演示，只用 Fake。」
- 「请检查 CSM 的 Pi 适配器为什么不能用了，先不要修改。」

三个入口分别负责接入、执行和维护。安装包没有预制厂商适配器。宿主只会按请求检查指定的 CLI、登录条件和所需工具链。即使使用桌面端，执行器仍须有 CLI。适配器由 CSM 单独管理。接入时可能需要构建工具，真实模型验收另行授权。实例仅在明确要求保存时创建。详见包内 `payload/docs/onboarding.md`。

### 可选 Monitor

Codex 和 Antigravity 可在安装命令末尾添加 `--monitor`，如 `./install.sh codex --monitor`。需要包含 Monitor 的包和 Node.js 20 或更新版本。宿主能否显示交互面板取决于它对 MCP Apps 的支持。DSH 包仅注册 Skills。所有宿主均可按需在解压目录导出已有 Run 的本地快照，替换下方的 Run ID。

```sh
node payload/monitor/start.mjs --snapshot RUN_ID > snapshot.html
```

快照可能包含项目数据。分享前请先检查内容。Monitor 和三份 Skill 使用同一插件目录里的 `bin/csm`。缺少匹配文件时请重新安装。更换 Node 安装路径后也需要重新注册 Monitor。

## 升级、回退或卸载

1. 先确认没有正在使用这份插件的任务。保留旧包及其执行器环境，尤其是尚未交付或暂停的任务。用 `./payload/bin/csm version` 查看实际 Core 的版本、Git 提交和协议，用 `payload/csm-package.json` 查看包版本和平台。当前 Core 使用 `m01.6`、`cepp/v2` 和存储格式 18。格式 12–17 的旧记录只能读取。需要继续这些任务时请保留原来匹配的 CLI。
2. 只移除目标宿主中属于 CSM 的注册。Codex 需确认 `csm-local` 是本安装创建的专用市场。DSH 需使用安装时的 profile。

   | 宿主 | 移除注册 |
   | --- | --- |
   | Codex | `codex plugin remove csm@csm-local` 成功后执行 `codex plugin marketplace remove csm-local` |
   | Antigravity | `agy plugin uninstall csm` |
   | DeepSeek Harness | `dsh plugin --profile web remove dsh-plugin-csm` |

3. 升级或回退时，从目标版本的解压目录重新安装并按上表核验。需要面板时记得再次传入 `--monitor`。各宿主独立升级。修改一个执行器适配器时，只需通过 `csm-maintain` 维护该适配器。
4. 确认宿主、面板、适配器构建和待恢复任务都已停用旧目录后，可以删除当时记录的那一份安装目录。卸载插件会保留 `~/.csm` 下的任务、工作树、执行器、资源和实例。先检查未合入的改动。交付操作见包内 `payload/docs/landing.md`，空间检查和历史清理见 `payload/docs/storage.md`。

## 从仓库构建候选包

在可信 Git 检出中使用项目要求的 Go 工具链、Python 3.9+、Node.js 20+ 和 npm。使用干净的提交和空输出目录。默认构建本机平台，`--all` 交叉编译上表四个目标，`--target linux/amd64` 等可重复使用。跳过面板时省略第一行并在构建命令中添加 `--no-monitor`。

```sh
npm --prefix monitor ci --no-audit --no-fund
python3 -B packaging/build.py --out dist --all
(cd dist && shasum -a 256 -c SHA256SUMS)
```

每个压缩包包含预编译 Core、三份 Skill、接入脚本、Go SDK 与示例源码、CEPP v2 文档、三种宿主入口及可选的预构建 Monitor。平台包不保证所有执行器在各平台都能通过准入，例如当前宿主委托沙箱只支持 macOS。

同一提交和工具链下可以通过两次构建比较校验值。手动工作流 `.github/workflows/release.yml` 在 Linux 构建候选包，执行离线冒烟检查，并将压缩包及校验和保留为短期 Actions 构件。它不会打标签、创建 GitHub Release 或上传到插件市场。
