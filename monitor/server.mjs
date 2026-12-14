import metadata from "./package.json" with { type: "json" };
import { readFileSync } from "node:fs";
import { McpServer } from "@modelcontextprotocol/sdk/server/mcp.js";
import { StdioServerTransport } from "@modelcontextprotocol/sdk/server/stdio.js";
import { registerAppResource, registerAppTool, RESOURCE_MIME_TYPE } from "@modelcontextprotocol/ext-apps/server";
import { z } from "zod";
import { runId, snapshot } from "./state.mjs";

const html = readFileSync(new URL("./monitor.html", import.meta.url), "utf8");
const uri = `ui://csm/${metadata.version}/monitor.html`;
const server = new McpServer({name: "csm-monitor", version: metadata.version});
const errorText = "CSM could not read the run. Check the CLI, state directory and run ID.";

if (process.argv[2] === "--snapshot") {
  try {
    const state = await snapshot(process.argv[3]);
    state.runs = state.runs.filter(r => r.id === state.current?.id);
    const data = JSON.stringify(state).replaceAll("<", "\\u003c");
    process.stdout.write(html.replace("<!--snapshot-->", () =>
      `<script id="snapshot" type="application/json">${data}</script>`));
  } catch {
    console.error(errorText);
    process.exitCode = 1;
  }
} else {
  registerAppResource(server, "CSM Monitor", uri, {}, async () => ({
    contents: [{uri, mimeType: RESOURCE_MIME_TYPE, text: html, _meta: {ui: {prefersBorder: false}}}]
  }));
  for (const name of ["open_csm_monitor", "refresh_csm_monitor"]) {
    const open = name === "open_csm_monitor";
    registerAppTool(server, name, {
      title: "CSM Monitor",
      description: "Inspect a saved CSM workflow and replay its recorded node transitions.",
      inputSchema: z.object({run_id: z.string().regex(runId).optional()}),
      annotations: {readOnlyHint: true, destructiveHint: false, idempotentHint: true, openWorldHint: false},
      _meta: {
        ui: {resourceUri: uri, visibility: open ? ["model", "app"] : ["app"]},
        ...(open && {"com.google.antigravity/ui": {entrypoints: [{type: "aux_pane", title: "CSM Monitor"}]}})
      }
    }, async ({run_id}) => {
      try {
        const data = await snapshot(run_id);
        const r = data.current;
        const text = r?.plan ? `CSM · ${r.id} · ${r.status} · ${r.plan.tasks.length} tasks · ${r.plan.attempts.length} dispatches · ${r.reworks} repairs` : r ? `CSM · ${r.id} · ${r.status} · ${r.steps.map(s => s.role).join(" → ")}` : "No compatible CSM runs.";
        return {content: [{type: "text", text}], structuredContent: data};
      } catch {
        return {isError: true, content: [{type: "text", text: errorText}]};
      }
    });
  }
  await server.connect(new StdioServerTransport());
}
