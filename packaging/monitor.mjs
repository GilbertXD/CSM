// Resolve the Core next to this copy of the panel, even when the host copies it.
import { fileURLToPath } from "node:url";
const core = process.platform === "win32" ? "../bin/csm.exe" : "../bin/csm";
process.env.CSM_MONITOR_CLI = fileURLToPath(new URL(core, import.meta.url));
await import("./dist/server.mjs");
