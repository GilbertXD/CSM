import test from "node:test";
import metadata from "./package.json" with { type: "json" };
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
  assert.equal(open._meta.ui.resourceUri, `ui://csm/${metadata.version}/monitor.html`);
  assert.equal(open._meta["com.google.antigravity/ui"].entrypoints[0].type,"aux_pane");
  const {contents} = await client.readResource({uri:open._meta.ui.resourceUri});
  assert.match(contents[0].mimeType,/mcp-app/);
  assert.match(contents[0].text,/id="graph"/);
  assert.match(contents[0].text,/id="dag"/);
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

test("dynamic DAG retains actual edges, repeated dispatches and sanitized evidence", () => {
  const commit="1".repeat(40);
  const doc={run_id:"forum",status:"completed",revision:2,plan:{max_parallel:2,executor_limits:{pi:1,private:2,"/private":4},tasks:[
    {id:"db",role:"builder",instructions:"private"},{id:"ui",role:"builder"},
    {id:"api",role:"builder",depends_on:["db"]},{id:"merge",kind:"join",depends_on:["api","ui"]},
    {id:"test",role:"verifier",depends_on:["merge"]},{id:"review",role:"reviewer",depends_on:["test"]}
  ]},bindings:{ui:{instance:"pi-default",executor:"pi",resolution:{effective_permissions:{
    local_service:{allow:true,scope:["7890"],enforcement:"Enforced",source:"runtime",basis:"host_proxy_ports_only",secret:"private"}
  }}}},attempts:["db","ui","api","ui"].map((task_id,i)=>({
    attempt_id:i+1,task_id,mode:i===3?"review_repair":"build",feedback:"private",commit,
    started_at:"2026-12-14T05:51:01Z",finished_at:"2026-12-14T05:52:01Z"
  })),nodes:{db:{reused:true}},events:["reuse ui "+commit,"private"],task_resources:{ui:{skills:["design"],mcp_servers:["docs"],argv:["private"]}},
    worktrees:[{spec:{Branch:"csm/tree",RepoRoot:"private"},active_chain:["cp-001"]}],
    checks:[{id:"http",task_id:"test",passed:true,report:{verify_id:"verify-001",output:"private"}}],
    results:{db:{commit,source:0}},delivery:{final_commit:commit,verified_commit:commit,code_verified:true}};
  const d=detail(doc);
  assert.equal(d.plan.tasks.length,6);
  assert.deepEqual(d.plan.executorLimits,[["pi",1]]);
  assert.deepEqual(d.plan.tasks[3].deps,["api","ui"]);
  assert.equal(d.plan.tasks[0].reused,true);
  assert.equal(d.plan.tasks[1].reused,false);
  assert.equal(d.plan.tasks[0].branch,"csm/tree");
  assert.equal(d.plan.tasks[1].permissions[0].level,"Enforced");
  assert.deepEqual(d.plan.tasks[1].skills,["design"]);
  assert.equal(d.plan.tasks[4].checks[0].report,"verify-001");
  assert.equal(d.plan.attempts.length,4);
  assert.equal(d.reworks,1);
  assert.equal(d.replans,1);
  assert.ok(!JSON.stringify(d).includes("private"));
});

test("a challenged dispatch has no implied zero outputs or final delivery", () => {
  const doc={run_id:"forum",status:"interrupted",interrupt:{task_id:"api",kind:"plan_challenge",reason:"private"},
    plan:{tasks:[{id:"db",role:"builder",outputs:["private"]},{id:"api",role:"builder",depends_on:["db"]}]},
    attempts:[{task_id:"api",attempt_id:5,mode:"replan"}]};
  const p=detail(doc).plan;
  assert.equal(p.tasks[0].declaredOutputs,1);
  assert.equal(p.tasks[1].declaredOutputs,0);
  assert.equal(p.tasks[1].paused,true);
  assert.equal(p.tasks[1].wait,"plan_challenge");
  assert.equal(p.attempts[0].outputs,null);
  assert.ok(!p.final);
  assert.ok(!JSON.stringify(p).includes("private"));
});

test("Core wait reasons and partial request units survive without guessing", () => {
  const doc={run_id:"work",status:"running",plan:{tasks:[{id:"a",role:"builder"}]},
    nodes:{a:{state:"ready",wait_reason:"executor_limit"}},invalidated:["a"],
    usage_summary:{run_total:{provider_requests:{known_count:3,known_subtotal:71}}}};
  assert.equal(detail(doc).plan.requests,null);
  doc.usage_summary.run_total={model_turns:{known_count:2,known_subtotal:62,unknown_count:2},
    provider_requests:{known_count:1,known_subtotal:9,unknown_count:3}};
  const p=detail(doc).plan;
  assert.equal(p.tasks[0].state,"ready");
  assert.equal(p.tasks[0].wait,"executor_limit");
  assert.deepEqual(p.turns,{value:62,partial:true});
  assert.deepEqual(p.requests,{value:9,partial:true});
});

test("candidate retention projects pending vs confirmed states, distinguishes commits, and strips raw paths", () => {
  const origin="a".repeat(40), cand="b".repeat(40), joined="c".repeat(40);
  const baseDoc = {
    run_id:"forum-exp", status:"running", revision:1,
    plan:{max_parallel:2,tasks:[
      {id:"database",role:"builder",outputs:["private/db.py"]},
      {id:"backend",role:"builder",depends_on:["database"],inputs:["private/db.py"],outputs:["private/server.py"],revalidate_with:["forum-flow"]},
      {id:"join",kind:"join",depends_on:["backend"]},
      {id:"verify",role:"verifier",depends_on:["join"],checks:["forum-flow"]},
      {id:"review",role:"reviewer",depends_on:["verify"]}
    ]},
    nodes:{backend:{state:"completed",disposition:"pending_revalidation",retention_id:1}},
    results:{backend:{commit:cand,source:1,pending_revalidation:true,retention_id:1},join:{commit:joined,source:2}},
    retentions:[{
      retention_id:1,task_id:"backend",generation:1,plan_revision:1,
      strategy:"candidate_retained",reason:"declared_inputs_changed",disposition:"pending_revalidation",
      origin_commit:origin,origin_checkpoint:"cp-001",candidate_commit:cand,candidate_checkpoint:"cp-001",
      changed_inputs:["private/db.py"],required_checks:["forum-flow"],
      created_at:"2026-12-14T06:00:00Z",updated_at:"2026-12-14T06:00:02Z"
    }]
  };
  // Even if node.state were erroneously "completed", pending_revalidation must NEVER display as completed.
  const pending = detail(baseDoc).plan;
  const bePending = pending.tasks.find(t=>t.key==="backend");
  assert.equal(bePending.state,"pending_revalidation");
  assert.equal(bePending.pendingRevalidation,true);
  assert.equal(bePending.disposition,"pending_revalidation");
  assert.equal(bePending.commit,cand);
  assert.equal(bePending.verifiedCommit,"");
  assert.deepEqual(bePending.revalidateWith,["forum-flow"]);
  assert.equal(bePending.retentions[0].changedInputsCount,1);
  assert.ok(!JSON.stringify(pending).includes("private"));

  // Once confirmed on the integration commit, artifact commit and verified integration commit are distinct.
  baseDoc.results.backend.pending_revalidation = false;
  baseDoc.nodes.backend = {state:"completed",disposition:"confirmed",retention_id:1};
  baseDoc.retentions[0].disposition = "confirmed";
  baseDoc.retentions[0].verified_commit = joined;
  baseDoc.retentions[0].reports = [{verify_id:"verify-003"}];
  const confirmed = detail(baseDoc).plan;
  const beConfirmed = confirmed.tasks.find(t=>t.key==="backend");
  assert.equal(beConfirmed.state,"completed");
  assert.equal(beConfirmed.disposition,"confirmed");
  assert.equal(beConfirmed.commit,cand);
  assert.equal(beConfirmed.verifiedCommit,joined);
  assert.deepEqual(beConfirmed.retentions[0].reports,["verify-003"]);
});

test("revision dispatches and failed candidates remain distinct from explicit repairs", async () => {
  const {planDetail}=await import("./plan.mjs");
  const p=planDetail({plan:{tasks:[{id:"a",role:"builder"},{id:"b",role:"builder"}]},attempts:[{mode:"replan"},{mode:"verify_repair"}],
    schedule_history:[{a:{disposition:"direct_reuse",reused:true},b:{started_at:"2026-01-01T00:00:00Z"}}],
    nodes:{a:{disposition:"direct_reuse",reused:true,started_at:"2026-01-01T01:00:00Z"}},
    retentions:[{disposition:"confirmed"},{disposition:"repairing",reason:"verify_failed_unique_owner"}]});
  assert.equal(p.reworks,1);
  assert.deepEqual(p.stats,{retries:0,repairs:1,replanDispatches:1,directReuse:1,confirmed:1,failed:1});
});

test("static graphs isolate repeated IDs, private bodies and blocked dispatches",async()=>{
  const read=async (cmd,...args)=>{
    if(cmd==="runs")return {runs:[]};
    const revision=args.includes("--graph")?1:2;
    return {run_id:"sample",graph_version:"csm-static-v1",revision,status:"completed",
      graphs:[{graph_id:1},{graph_id:2}],plan:{tasks:[{id:"api",task:"secret"}]},
      results:{api:{version:revision,body:"secret"}},attempts:[
        {plan_revision:1,attempt_id:1,task_id:"api",round:1},
        {plan_revision:2,attempt_id:2,task_id:"api",round:2,model:"/private/secret"},
        {plan_revision:2,attempt_id:3,task_id:"api",not_dispatched:true}]};
  };
  const {current}=await snapshot("sample",read);
  assert.equal(current.replans,0);
  assert.equal(current.history[0].tasks[0].version,1);
  assert.equal(current.plan.tasks[0].version,2);
  assert.deepEqual(current.plan.attempts.map(a=>a.round),[2]);
  assert.equal(current.plan.attempts[0].tokens,null);
  assert.ok(!JSON.stringify(current).includes("secret"));
});

test("recovery shows only structured decisions, inherited tree and unknown attempts",()=>{
  const secret="PRIVATE_HOST_CONTEXT";
  const {plan}=detail({run_id:"incident",graph_version:"csm-static-v1",status:"interrupted",revision:2,
    plan:{tasks:[{id:"api",role:"builder"}]},interrupt:{task_id:"api",kind:"uncertain_effects",interrupt_id:secret},
    attempts:[{plan_revision:2,task_id:"api",attempt_id:4,step_id:"step-004-fake",feedback:secret,reservation_id:secret}],
    worktrees:[{graph_id:1,task_id:"prior",bound_graph:2,bound_task:"api",spec:{Branch:"csm/tree",WorktreePath:secret}}],
    recovery:{scene_sha256:secret,changed_paths:[secret]},
    recoveries:[{graph_id:2,task_id:"api",attempt_id:3,decision:"rollback",applied:true,summary:secret,
      scene_sha256:secret,preserved:{CommitSHA:"a".repeat(40),Ref:secret}},
      {graph_id:1,task_id:"api",decision:"abort",attempt_id:1},
      {graph_id:2,task_id:"api",decision:secret,attempt_id:4}]});
  assert.equal(plan.pause,"uncertain_effects");
  assert.equal(plan.attempts[0].uncertain,true);
  assert.equal(plan.tasks[0].branch,"csm/tree");
  assert.deepEqual(plan.tasks[0].resolutions,[{task:"api",seq:3,decision:"rollback",applied:true,preserved:"a".repeat(40),stage:"",external:""}]);
  assert.ok(!JSON.stringify(plan).includes(secret));
});

test("schema 18 distinguishes baseline restoration, failure and pending business decisions",()=>{
  const secret="PRIVATE_CHECKOUT";
  const doc={run_id:"auto",graph_version:"csm-static-v1",storage_schema_version:18,status:"failed",revision:1,
    plan:{tasks:[{id:"api",role:"builder"}]},nodes:{api:{state:"failed"}},
    attempts:[{plan_revision:1,task_id:"api",step_id:"step-001-fake",attempt_id:1,disposition:"failed",session_env_id:secret}],
    recoveries:[{graph_id:1,task_id:"api",attempt_id:1,decision:"rollback",stage:"restored",applied:true,
      external_effects:"unknown",summary:secret,preserved:{CommitSHA:"b".repeat(40),Ref:secret}}]};
  const {plan}=detail(doc);
  assert.equal(plan.tasks[0].state,"failed");
  assert.equal(plan.externalUnknown,true);
  assert.equal(plan.tasks[0].resolutions[0].stage,"restored");
  assert.ok(!JSON.stringify(plan).includes(secret));
  doc.recoveries[0]={...doc.recoveries[0],decision:"verify",stage:"verified",external_effects:"replay_safe"};
  doc.nodes.api.state="waiting";
  for (const kind of ["recovered","recovery_blocked","paused_limit","plan_challenge"]) {
    const {plan}=detail({...doc,status:"interrupted",interrupt:{kind,task_id:"api",interrupt_id:secret}});
    assert.equal(plan.pause,kind);
    assert.equal(plan.externalUnknown,false);
    assert.equal(plan.tasks[0].resolutions[0].stage,"verified");
    assert.equal(plan.tasks[0].wait,kind);
    assert.ok(!JSON.stringify(plan).includes(secret));
  }
});

test("plans awaiting the first graph do not fall back to fixed roles", () => {
  const {plan}=detail({run_id:"waiting",graph_version:"csm-static-v1",revision:0,
    status:"interrupted",plan:{tasks:null},interrupt:{kind:"plan_required",reason:"private"}});
  assert.equal(plan.revision,0);
  assert.equal(plan.pause,"plan_required");
  assert.deepEqual(plan.tasks,[]);
  assert.ok(!JSON.stringify(plan).includes("private"));
});

test("graph counts, retention and verification stay local to a revision", async () => {
  let reads=0;
  const read=async (cmd,...args)=>{
    if (cmd==="runs") return {runs:[]};
    reads++;
    const revision=args.includes("--graph") ? 1 : 2;
    return {run_id:"history",graph_version:"csm-static-v1",revision,status:"completed",
      graphs:[{graph_id:1},{graph_id:1},{graph_id:2}],
      plan:{tasks:revision===1?[{id:"same"},{id:"old"}]:[{id:"same"}]},
      retentions:[{task_id:"same",plan_revision:1,disposition:"confirmed"}],
      delivery:revision===1?{code_verified:true}:null};
  };
  const {current}=await snapshot("history",read);
  assert.equal(reads,2);
  assert.equal(current.history[0].tasks.length,2);
  assert.equal(current.history[0].stats.confirmed,1);
  assert.equal(current.history[0].verifiedDelivery,true);
  assert.equal(current.plan.tasks.length,1);
  assert.equal(current.plan.stats.confirmed,0);
  assert.equal(current.plan.verifiedDelivery,false);
});

test("invalid counts and nonnumeric cost strings are never presented as measurements", () => {
  const d=detail({run_id:"counts",status:"completed",plan:{tasks:[]},
    usage_summary:{run_total:{model_turns:{known_count:1,known_subtotal:-2}}},
    cost_report:{by_currency:{USD:{estimated_total:"private",known_subtotal:"private",priced_attempts:1}}}});
  assert.equal(d.plan.turns,null);
  assert.equal(d.cost.USD.estimated_total,null);
  assert.equal(d.cost.USD.known_subtotal,null);
  assert.ok(!JSON.stringify(d).includes("private"));
});

test("follow newest running launch even after stale updates, never select an unlocked ghost",async()=>{
  const base={readable:true,compatible:true,status:"running",active_lock:true};
  const available=[
    {...base,run_id:"old",started_at:"2026-01-01T10:00:00Z",updated_at:"2026-01-03T10:00:00Z"},
    {...base,run_id:"lost",started_at:"2026-01-04T10:00:00Z",active_lock:false},
    {...base,run_id:"new",started_at:"2026-01-02T10:00:00Z"},
    {...base,run_id:"invalid",compatible:false}
  ];
  const read=async(cmd,flag,id)=>cmd==="runs"?{runs:available}:{...available.find(r=>r.run_id===id)};
  assert.equal((await snapshot(undefined,read)).current.id,"new");
  assert.equal((await snapshot("old",read)).current.id,"old");
  assert.equal((await snapshot("lost",read)).current.status,"detached");
  available.push({...base,run_id:"next",started_at:"2026-01-05T10:00:00Z"});
  assert.equal((await snapshot(undefined,read)).current.id,"next");
});

test("only completed message subtotals are shown and marked partial",()=>{
  const field=n=>({known_count:1,known_subtotal:n,unknown_count:0,reasons:["incomplete_dispatch"]});
  const d=detail({status:"running",active_lock:true,run_id:"meter",plan:{tasks:[]},usage_summary:{run_total:{
    known_attempts:1,unknown_attempts:0,partial_attempts:1,completeness:"partial",
    total_tokens:field(71),input_tokens:field(60),cached_input_tokens:field(50),
    output_tokens:field(11),reasoning_tokens:field(8),model_turns:field(2)
  }}});
  assert.equal(d.partial,true);
  assert.equal(d.tokens,71);
  assert.deepEqual(d.plan.turns,{value:2,partial:true});
  assert.equal(d.plan.requests,null);
  assert.deepEqual(d.plan.reasoning,{value:8,partial:true});
  assert.equal(d.plan.cached.value,50);
});

test("automatic refresh follows launches, a manual pick pins and stale responses cannot overwrite it",async()=>{
  const {createFollower}=await import("./follow.mjs");
  const drawn=[],requests=[];
  let next="a",slow;
  const view=id=>({runs:[{id:next},{id:"old"}],current:{id}});
  const follower=createFollower(id=>{
    requests.push(id);
    if(slow) return slow.promise;
    return view(id??next);
  },data=>drawn.push(data.current.id),()=>assert.fail());
  follower.receive(view(next));
  next="b";
  await follower.refresh();
  slow={}; slow.promise=new Promise(resolve=>{ slow.resolve=resolve; });
  const pending=follower.refresh();
  follower.select("old");
  slow.resolve(view("b"));
  slow=null;
  await pending;
  next="c";
  await follower.refresh();
  assert.equal(follower.following,false);
  await follower.select();
  assert.deepEqual(drawn,["a","b","old","old","c"]);
  assert.deepEqual(requests,[undefined,undefined,"old","old",undefined]);
  assert.equal(follower.following,true);
});

test("execution stops expose only the category, effective limits and safe evidence", () => {
  const doc = {
    run_id:"protected", graph_version:"csm-static-v1", revision:1, status:"failed",
    time_limits:{run_ms:3600000, builder_ms:1200000, idle_ms:300000, exclude_pauses:true},
    plan:{tasks:[{id:"a",role:"builder"}]},
    bindings:{a:{executor:"pi",resolution:{policy:{idle_timeout_ms:22000}}}},
    error:{code:"quota_exhausted",message:"sensitive provider output"},
    attempts:[{task_id:"a",attempt_id:1,plan_revision:1,error:"quota_exhausted"}]
  };
  const p = detail(doc).plan;
  assert.equal(p.stopCode,"quota_exhausted");
  assert.equal(p.tasks[0].idle,22000);
  assert.deepEqual(p.timeLimits,{run:3600000,builder:1200000,excludePauses:true});
  assert.equal(p.attempts[0].error,"quota_exhausted");
  assert.ok(!JSON.stringify(p).includes("sensitive"));
  const paused = detail({...doc,error:null,status:"interrupted",
    interrupt:{task_id:"a",kind:"tool_loop",reason:"sensitive command"}}).plan;
  assert.equal(paused.pause,"tool_loop");
  assert.equal(paused.tasks[0].wait,"tool_loop");
  assert.ok(!JSON.stringify(paused).includes("sensitive"));
  assert.equal(detail({...doc,time_limits:undefined}).plan.timeLimits,null);
});
