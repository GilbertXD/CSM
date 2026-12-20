# 把已验收的改动合入本地项目

工程任务完成后，代码仍在 CSM 管理的 Git 分支。评审通过和写入原项目是两个独立决定。只有用户明确要求合入时，宿主才执行 `runs land --apply`。命令只快进原项目当前检出的本地分支，不切换分支、不创建合并提交、不推送。

## 预览与执行

假设用户选择了 Run `demo`，要合入本地 `main`。如果启动 Run 时指定了 `--state-dir`，后续命令沿用相同目录。

```sh
csm runs diff --run-id demo
csm runs verification --run-id demo
csm runs land --run-id demo --branch main
```

核对预览中的项目路径 `repo`、目标分支 `branch`、目标当前提交 `expected_head`、已验收的提交 `commit` 和文件变化 `diff_stat`。目标必须在 Run 的起始提交上，工作区和暂存区必须干净。只有 `status` 为 `ready` 且获得用户授权时，才将预览中的两个完整提交号分别填入下列命令。

```sh
csm runs land --run-id demo --branch main \
  --apply --expected-head "$expected_head" --commit "$commit"
```

执行时重新核对审批、验收报告、检查点及 Git 状态。若目标已在已验收的提交上，返回 `already_landed`。如果目标已有其他提交、工作区有改动、文件冲突或 Git 操作尚未结束，先向用户说明情况并保留交付分支。不要重置原项目或自动变基。合入时请避免同时用其他工具修改原项目。若出现磁盘错误或强制终止，先查 `git status`、`git rev-parse HEAD` 和 `git diff --cached`，确认现场后再处理。

## 何时清理

用户同时授权清理时，可以在执行命令中附加 `--cleanup`。它会在合入后检查该 Run 各工作树，再移除干净的托管工作树和会话数据。发现未提交文件或被 Git 忽略的文件时，先保留现场。若命令返回非零且包含 `cleanup_error`，检查 `status`。若为 `landed` 或 `already_landed`，合入已完成。保存好要保留的文件后，可以重试带清理参数的命令。

单独执行 `csm runs cleanup --run-id demo` 也会保留分支和检查点，在引用及证据完整时仍可合入。需要进一步释放空间时，先用 `csm storage usage` 查看。清理默认保留最近 72 小时成功完成的 Run 的缓存。若要立即预览本次清理范围，可运行 `csm storage gc --run-id demo --merged-into main --older-than 0s`。释放引用后，依赖这些引用的合入检查可能无法再次通过。

## Local Git delivery

After review, preview the exact Run and the checked-out local branch using the commands above. Confirm the repository, both full commit IDs and the diff with the user before applying. A clean, unchanged base is required. The operation never pushes. A replay at the exact verified commit returns `already_landed`. Keep the delivery branch for manual integration if the target has moved.

Use `--cleanup` only with authorization to remove managed worktrees and session data. If `cleanup_error` accompanies `landed` or `already_landed`, the project already contains the verified commit. Save any local or ignored files before retrying cleanup. If a filesystem failure interrupts checkout, inspect HEAD, index and files before taking further action.
