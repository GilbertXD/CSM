## First run

Enable the bundle, start a new chat and include a space after the command.

> /csm Check the bundled Core version and list registered executors without starting a task.

Chat requires a configured model. Model usage may incur charges. Check the command and working directory before approving terminal access.

## Three commands

| Command | Example request |
| --- | --- |
| `/csm` | Ask a connected CLI to review the last commit. Show me a read-only plan first. |
| `/csm-expand` | Connect my local Pi CLI. Check prerequisites and ask before a live test. |
| `/csm-maintain` | Diagnose why a specified run stopped. Keep all run records. |

## Local environment

Native x64 and ARM64 binaries for Windows, macOS and Linux are included. No WSL, Go compiler or global `csm` command is required. Install and authorize external CLI agents separately. Removing the plugin leaves your run history intact.

Run records live in `.csm` under your home directory. A restricted shell may ask for permission to write there. Review the command and paths before approving it.

[Source](https://github.com/GilbertXD/CSM) · [Report a problem](https://github.com/GilbertXD/CSM/issues)
