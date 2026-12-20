# CSM for DeepSeek Harness

在 DSH 中输入 `/csm 请检查包内 Core 版本，不启动执行器`。命令和任务之间请留空格。

- `/csm` 编排任务、检查输出、恢复指定的运行。
- `/csm-expand` 接入本机 CLI 执行器。
- `/csm-maintain` 诊断安装和运行问题。

在 DSH 的插件页安装到当前配置，选择立即启用或重启。npm 正式发布后，命令行用户可在停止对应配置后运行
`dsh plugin --profile web add dsh-plugin-csm`。卸载用
`dsh plugin --profile web remove dsh-plugin-csm`。卸载会保留工作记录。

本包提供 macOS、Linux 和原生 Windows 的 x64 与 ARM64 版本。安装不修改 PATH，
不下载执行器，不附带模型凭据。请只在受信任的项目中授权命令。调用模型可能收费。

## English

Install this bundle in your DSH profile and restart. Try
`/csm Check the bundled Core version without starting an executor`.
Use `/csm-expand` to connect a local CLI agent and `/csm-maintain` for diagnostics.
CSM includes native x64 and ARM64 binaries for macOS, Linux and Windows.
It has no install hooks, global commands, bundled models or credentials.
Review shell access and model costs before delegating work.
Removing the bundle leaves your run history intact.

[Source and license](https://github.com/GilbertXD/CSM) · [Report a problem](https://github.com/GilbertXD/CSM/issues)
