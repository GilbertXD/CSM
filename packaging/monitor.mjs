// Resolve the Core next to this copy of the panel, even when the host copies it.
import { fileURLToPath } from "node:url";
process.env.CSM_MONITOR_CLI = fileURLToPath(new URL("../bin/csm", import.meta.url));
await import("./dist/server.mjs");
