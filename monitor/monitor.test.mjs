import test from "node:test";
import assert from "node:assert/strict";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StdioClientTransport } from "@modelcontextprotocol/sdk/client/stdio.js";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { snapshot, detail } from "./state.mjs";

test("reject invalid IDs before launching the CLI", async () => {
  let calls = 0;
  for (const id of ["../x", "--help", "x".repeat(65)]) {
    await assert.rejects(snapshot(id, () => calls++));
  }
  assert.equal(calls, 0);
});

test("rework, partial usage and cancellation are preserved without raw fields", () => {
  const events = ["planner","builder","verifier","builder"].flatMap(node =>
    [{node,type:"node_started",summary:"private"}, {node,type:"node_finished",duration_ms:2}]);
  events.pop();
  const data = detail({run_id:"run",status:"canceled",trace:{events},builder_auth:"private",
    token_usage:{run_total:{known_steps:1,unknown_steps:1,total_tokens:48}}});
  assert.deepEqual(data.steps.map(s => s.role),["planner","builder","verifier","builder"]);
  assert.equal(data.steps.at(-1).state,"error");
  assert.equal(data.partial,true);
  assert.equal(data.tokens,48);
  assert.ok(!JSON.stringify(data).includes("private"));
});

test("ignore damaged and incompatible runs, reject mismatched status",async () => {
  const read = async cmd => cmd === "runs" ? {runs:[{run_id:"bad",readable:false}]} : {run_id:"other"};
  assert.deepEqual(await snapshot(undefined,read),{runs:[], current:null});
  await assert.rejects(snapshot("run",read),/Mismatched/);
});

test("bundled MCP tool, aux_pane entrypoint and resource work over stdio", async t => {
  const dir = await mkdtemp(join(tmpdir(),"csm-panel-"));
  const client = new Client({name:"csm-test",version:"1"});
  t.after(async () => { await client.close(); await rm(dir,{recursive:true,force:true}); });
  await client.connect(new StdioClientTransport({command:process.execPath,args:["dist/server.mjs"],
    env:{PATH:process.env.PATH, HOME:dir, CSM_STATE_DIR:dir, CSM_PLUGINS_DIR:join(dir,"plugins")}}));
  const {tools} = await client.listTools();
  const open = tools.find(t => t.name === "open_csm_monitor");
  assert.ok(open.annotations.readOnlyHint);
  assert.equal(open._meta["com.google.antigravity/ui"].entrypoints[0].type,"aux_pane");
  const {contents} = await client.readResource({uri:open._meta.ui.resourceUri});
  assert.match(contents[0].mimeType,/mcp-app/);
  assert.match(contents[0].text,/id="graph"/);
  for (const tool of tools) {
    const result = await client.callTool({name:tool.name, arguments:{}});
    assert.deepEqual(result.structuredContent,{runs:[],current:null});
  }
});

test("task plan counters preserve partial and unknown token usage", () => {
  const data = detail({executor_usage: {known_steps: 1, unknown_steps: 2, total_tokens: 123}});
  assert.equal(data.tokens, 123);
  assert.equal(data.partial, true);
  assert.equal(detail({executor_usage: {known_steps: 0, unknown_steps: 2, total_tokens: 0}}).tokens, null);
});

test("unified usage_summary and multi-currency cost_report preserve coverage and unknown totals", () => {
  const data = detail({
    run_id: "r1",
    status: "completed",
    usage_summary: {
      run_total: {
        known_attempts: 1,
        unknown_attempts: 1,
        workflow_coverage: "partial_external_host_excluded",
        total_tokens: { known_subtotal: 1200, known_count: 1, unknown_count: 1 }
      }
    },
    cost_report: {
      by_currency: {
        TEST: { currency: "TEST", priced_attempts: 1, known_subtotal: "2.5", estimated_total: null }
      }
    }
  });
  assert.equal(data.tokens, 1200);
  assert.equal(data.partial, true);
  assert.equal(data.unknown_attempts, 1);
  assert.equal(data.workflow_coverage, "partial_external_host_excluded");
  assert.deepEqual(data.cost, { TEST: { known_subtotal: "2.5", estimated_total: null, priced_attempts: 1 } });
});
