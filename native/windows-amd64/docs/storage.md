# 文件交付与空间回收

在宿主里可以直接说「把这次任务生成的报告交到项目旁边的新目录，保留原件」或「检查 CSM 占了多少空间，先列出可清理项」。以下命令供宿主或终端用户核对。使用插件时把 `csm` 换成该插件里 `bin/csm` 的完整路径。

## 文件交付

普通任务的文本和结构化结果用 `csm status --run-id "$id" --result "$node"` 读取。若任务在默认私有目录里生成了文件，完成后可以选择要交付的文件。假设任务标识是 `task`，其中有 `report.pdf` 和 `images/stock.png`。

```sh
csm runs export --run-id "$id" --task-id task \
  --file report.pdf --file images/stock.png --to ./inventory-report
```

先核对目标路径、文件名、字节数和 SHA-256。目标的上级目录必须存在，目标目录必须在 Run 存储区之外且尚不存在。将本次预览返回的 `preview_digest` 放入变量 `digest`，获得交付授权后执行。

```sh
csm runs export --run-id "$id" --task-id task \
  --file report.pdf --file images/stock.png --to ./inventory-report \
  --apply --preview-digest "$digest"
```

命令在目标父目录里的临时目录准备文件，复核摘要后一次性改名。若目标被占用或源文件内容改变，停止交付。文件以当前用户私有权限保存，源文件保留。预览记录的是**此刻的文件内容**。结果正文的摘要不能证明这些文件自任务结束以来从未变动。导出后还应按任务要求检查实际内容。

- 每个 `--file` 接受一个普通文件相对路径。隐藏路径、目录、符号链接、多重硬链接和特殊文件不接受。
- 多图任务可添加 `--graph N`。后续图继续使用同一个工作目录时，只能选最后一次使用它的节点。旧版结果正文仍可按版本读取。
- 直接工作区的文件已经在用户指定的目录中。Git 工作树的交付按[本地合入流程](landing.md)处理。

## 空间占用

```sh
csm storage usage
csm storage usage --run-id "$id"
csm storage gc
```

默认路径是 `~/.csm/runs`。如果用了 `--state-dir` 或 `CSM_STATE_DIR`，所有命令沿用该根目录。用量按 Run 内普通文件的逻辑字节统计，细分工作树、私有工作目录、任务记录和结果。总量还包含 Run 元数据，不含外部项目的 Git 对象、宿主缓存和全局插件安装。稀疏文件、硬链接或文件系统压缩会让实际释放空间与统计值不同。

| 对象 | 处理方式 |
| --- | --- |
| 托管工作树 | 授权合入后用 `runs land --apply … --cleanup`，或终态下单独用 `runs cleanup`。后者保留交付分支与检查点。先保存未提交和被忽略的文件。 |
| 执行步骤的标准输出、错误日志及执行器原生会话文件 | `storage gc` 只预览。已完成的 Run 默认保留 72 小时，其他终态保留 14 天。显式清理工作树时也会清除原生会话。 |
| 本地 CSM 分支和检查点引用 | 仅在指定单个 Run 和 `--merged-into` 时考虑。详见下文。 |
| 结果正文、私有工作目录、用量、执行回执、验收报告、Run 历史 | 保留。未交付文件不会因为任务变旧而消失。 |

没有定时清理服务。正在运行、暂停、未解决、仍持有执行锁、历史格式、无法读取或仍有托管工作树的任务不参加常规回收。查看 `skipped` 中的原因。日志可能包含排障线索，删除前先保存仍需要的内容。

## 确认回收

```sh
csm storage gc --run-id "$id" --older-than 72h
csm storage gc --run-id "$id" --older-than 72h --apply --preview-digest "$digest"
```

第二条命令使用第一条返回的摘要。先核对列出的文件和引用，再决定是否执行。省略 `--run-id` 会考虑整个状态根。应用时重新锁定候选 Run，检查文件和状态是否一致。预览过期时重新核对。删除过程中出现磁盘错误或被强制终止，已经删除的文件不会自动还原，应重新查看占用。

如果已验收的提交已经合入本地 `main`，托管工作树已经清理，并且用户希望立即删除冗余引用，先运行下面的预览。

```sh
csm storage gc --run-id "$id" --older-than 0s --merged-into main
```

确认后在同一命令后追加 `--apply --preview-digest "$digest"`。这也会列入本次 Run 的日志和原生会话文件。只删除记录匹配且已被目标分支包含的引用。保留未合入提交、已变动或被检出的分支、未知引用。目标和待删引用通过 Git 事务核对，不推送，也不运行 Git 对象清理。删除后不能再用该交付分支执行 `runs land`，仍可从保留的仓库提交查看差异和已存验收记录。

## Export and cleanup

Use the bundled CLI and the original Run store. Preview selected files from a completed private task with `runs export`. Check their paths and hashes. To publish to a new directory, repeat the command with `--apply --preview-digest "$digest"`. Originals remain private. For Git projects, see [local landing](landing.md).

`storage usage` counts logical bytes. `storage gc` previews old step logs and native session files after worktree cleanup. Defaults are 72 hours for successful Runs and 14 days for other terminal Runs. No background process removes data. Results, scratch files and reports stay available. Use `--run-id` and `--merged-into` together to include merged CSM refs. Inspect the exact list and repeat with the returned digest and `--apply` only after approval.
