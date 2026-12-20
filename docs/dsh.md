# 在 DeepSeek Harness 里使用 CSM

`dsh-plugin-csm` 是一个 DSH 组合包。当前版本处于发布前验证阶段。它与 [GitHub Release 的安装器](distribution.md) 使用相同的插件名。一个 profile 只保留一种安装方式。

[DSH 的“发现”页](https://github.com/deepseek-ai/deepseek-harness/blob/master/docs/user/guide/plugin-market.zh.md#turn-on)按当前 profile 的索引源搜索，默认没有索引源。用户第一次需要添加一个受信任的索引地址。单独发布 npm 包不会让所有新安装的 DSH 自动搜到 CSM。

## 从“发现”页安装

1. 打开 **插件 → 实验性插件**，启用 **自定义插件索引**。
2. 在 **发现 → 添加索引源** 中粘贴索引 URL，点 **添加**，然后关闭索引源窗口。已有其他源时，用索引下拉菜单管理源。
3. 选中 **CSM · DeepSeek Harness 插件**，搜索 `CSM` 或 `任务编排`。核对包名、版本、注册表后点 **安装**。公开版应指向 `https://registry.npmjs.org/`，下文的本地预览使用本机临时端口。
4. 选择 **立即启用**。若提示重启，重启当前 profile。在已安装的详情页检查 `csm-skills` 是否运行中。

新建会话，输入下面这句话。命令后需要空格，使用已配置的模型可能计费。

> /csm 请检查包内 Core 的版本，列出已注册的执行器，不启动任务。

`/csm-expand` 帮助接入本地 CLI，`/csm-maintain` 用于诊断。插件不会自动安装真实执行器、修改全局 PATH 或启动 Monitor。如果同名技能来自别处，先核对 DSH 实际选中的技能目录。此包应位于 `dsh-plugin-csm/native/<平台>-<架构>/skills/` 下。加载时会检查对应 Core 的版本、平台和 SHA-256，校验失败请从可信来源重新安装。

## 发布前用本地索引体验

需要 Python 3.10+、真实 DSH 和 pnpm。候选包明确声明支持 DSH `0.2.2-rc.5` 和 `0.3.0-rc.4`，其余版本需先验证兼容性。测试环境可用 Node 24.24.0 和独立的 pnpm 12.4.2。Windows 上可把下文的 `python3` 换成 `python`。

在仓库根目录执行，已有 `dist/dsh` 候选包时跳过第一行。构建需要 Go、Git 和仓库依赖。

```sh
python3 -B packaging/build_dsh.py
python3 -B packaging/check_dsh_market.py --serve dist/dsh/preview/index.json dist/dsh/dsh-plugin-csm-0.4.0.tgz
```

把终端打印的 `http://127.0.0.1:端口/index.json` 用于上述第 2 步。服务只在本机临时端口提供索引、npm 元数据和候选包。保持终端打开，安装完成后移除该临时索引源并按 Ctrl+C 停止服务。再次启动会更换端口。测试时建议使用单独的 profile，避免在日常配置中留下临时注册表地址。公开发布后应从正式源重新安装。

### 直接安装本地文件

停止对应 profile，在候选包所在目录执行。使用其他命令行 profile 时替换 `web`。桌面版从自己的插件页管理，普通 CLI 不管理保留的 `desktop` profile。

```sh
dsh plugin --profile web add ./dsh-plugin-csm-0.4.0.tgz --offline --ignore-scripts
```

命令行安装前请校验同批 `SHA256SUMS`。macOS 用 `shasum -a 256 -c SHA256SUMS`，Linux 用 `sha256sum -c SHA256SUMS`，Windows 用 `Get-FileHash .\dsh-plugin-csm-0.4.0.tgz -Algorithm SHA256` 对照。Windows、macOS 和 Linux 均内置 x64、ARM64 原生程序。包未进行操作系统代码签名。首次安装无需 WSL 或编译工具链。

在插件页卸载，或停服后用 `dsh plugin --profile web remove dsh-plugin-csm`。卸载保留任务记录。删除索引源与卸载插件是两个独立操作。

## 发布者验收

使用干净的 Git 检出，审阅 `packaging/dsh/manifest.json` 及中英文文案。以下命令均不发布。两个联调脚本只接受可信的本地构建，它们会在临时目录启动真实 DSH 并执行包内程序。

```sh
python3 -B -m unittest discover -s packaging -p 'test_*.py'
python3 -B packaging/build_dsh.py
python3 -B packaging/check_dsh_market.py dist/dsh/preview/index.json dist/dsh/dsh-plugin-csm-0.4.0.tgz
python3 -B packaging/check_dsh_headless.py --slash dist/dsh/dsh-plugin-csm-0.4.0.tgz
npm publish ./dist/dsh/dsh-plugin-csm-0.4.0.tgz --dry-run --ignore-scripts --access public --offline
```

- 市场测试通过 DSH 的索引和插件管理服务，验证中英文搜索、指定版本安装、重启、详情、图标、技能、原生 Core 和卸载。测试源只监听回环地址。
- Headless 测试通过本地 Messages 服务返回固定的工具调用。DSH 真实加载技能并调用 Bash 或 PowerShell，运行 `version`、离线 Fake 任务和 `status`。该测试不衡量模型自行选择工具的效果。
- [DSH CI](../.github/workflows/dsh.yml) 面向 Linux x64 和 Windows x64、ARM64。构建出其他目标的二进制只证明可交叉编译。发布前应核对相应系统的实机测试结果。

### 正式发布顺序

1. 确认公开源代码、版本、MIT 和第三方声明、npm 包名归属以及发布账户权限。若需改名，同步更新 Cordis 补丁、安装器、测试和文档，重新验收。选定稳定的 HTTPS 索引地址。
2. 经发布者确认后，从已校验的原始 `.tgz` 发布 npm 包，避免从源码目录重新打包。首次使用 `npm publish ./dist/dsh/dsh-plugin-csm-0.4.0.tgz --ignore-scripts --access public`。妥善保留原包和校验清单。
3. npm 上可见后运行 `python3 -B packaging/build_dsh.py --published dist/dsh/dsh-plugin-csm-0.4.0.tgz`。脚本比对公共 npm 的版本和 SHA-512 完整性，取真实发布时间，成功才写入 `dist/dsh/index.json`。预览文件含构建时间，仅供试用。生成器面向首次上架，后续更新时合并需要保留的旧版本并按版本降序排列。
4. 将正式 `index.json` 放到 HTTPS 静态地址，确认直接返回 200、UTF-8 JSON、无重定向。图标已内嵌。用全新 profile 添加公开地址，搜索、安装并卸载，再向用户公布该地址。公开索引回滚时先撤回有问题的版本，提示已有用户自行停用或卸载。

参阅 [DSH 官方打包指南](https://github.com/deepseek-ai/deepseek-harness/blob/master/docs/user/develop/basic/publish.zh.md)和[索引发布规范](https://github.com/deepseek-ai/deepseek-harness/blob/master/docs/user/guide/plugin-market.zh.md#publish-an-index)。
