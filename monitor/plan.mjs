// Project only public state from Core. No prompt, argv, raw event, session,
// config, credential selector, repository path or verification output.
const id = v => typeof v === "string" && /^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(v) ? v : "";
const ref = v => typeof v === "string" && !v.startsWith("/") && !v.includes("..") && !v.includes("://") && /^[a-zA-Z0-9_.:/@+-]{1,160}$/.test(v) ? v : "";
const ids = a => Array.isArray(a) ? a.map(id).filter(Boolean) : [];
const hash = v => typeof v === "string" && /^[a-f0-9]{40,64}$/.test(v) ? v : "";
const time = v => typeof v === "string" && Number.isFinite(Date.parse(v)) ? Date.parse(v) : null;
const number = n => Number.isSafeInteger(n) && n >= 0 ? n : null;
export const money = v => typeof v==="string" && /^\d{1,30}(?:\.\d{1,30})?$/.test(v) ? v : null;
const tags = new Set(["Enforced","Configuration","Unsupported"]);

function permissions(snapshot) {
  return Object.entries(snapshot ?? {}).filter(([k,v]) => id(k) && tags.has(v?.enforcement))
    .map(([key,v]) => ({
      key, allow: typeof v.allow === "boolean" ? v.allow : null,
      scope: (v.scope ?? []).map(ref).filter(Boolean), level: v.enforcement,
      basis: id(v.basis), source: id(v.source), capability: id(v.capability)
    }));
}

function metric(field) {
  const value = number(field?.known_subtotal);
  return number(field?.known_count) > 0 && value != null ? {value, partial:field.unknown_count>0 || field.reasons?.includes("incomplete_dispatch")===true} : null;
}

export function planDetail(doc) {
  const limits=doc.time_limits;
  const timeLimits=limits ? {
    run:number(limits.run_ms), builder:number(limits.builder_ms),
    excludePauses:limits.exclude_pauses===true
  } : null;
  const stopCode=["quota_exhausted","tool_loop","timed_out","idle_timeout","auth_rejected"].includes(doc.error?.code) ? doc.error.code : "";
  const planning = doc.graph_version === "csm-static-v1" && doc.revision === 0;
  if (!Array.isArray(doc.plan?.tasks) && !planning) return null;
  const summary = doc.usage_summary;
  const prices = new Map((doc.cost_report?.attempts ?? []).map(a => [a.dispatch_id,a]));
  const usage = new Map((summary?.attempts ?? []).map(a => [a.dispatch_id,a]));
  const current = doc.graph_version === "csm-static-v1";
  const resolutions = (doc.recoveries ?? []).filter(r=>current && r.graph_id===doc.revision &&
    ["verify","accept","continue","rollback","abort"].includes(r.decision)).map(r=>({
      task:id(r.task_id), seq:number(r.attempt_id), decision:r.decision, applied:r.applied===true,
      preserved:hash(r.preserved?.CommitSHA),
      stage:["evidence","baseline","preserve","restore","restored","verified"].includes(r.stage) ? r.stage : "",
      external:["unknown","replay_safe"].includes(r.external_effects) ? r.external_effects : ""
    }));
  const attempts = (doc.attempts ?? []).filter(a=>!a.not_dispatched && (!current || a.plan_revision===doc.revision)).map(a => {
    const dispatch = doc.run_id+":attempt-"+a.attempt_id;
    const u = usage.get(dispatch), price=prices.get(dispatch);
    return {
      partial:u?.partial===true, mismatch:u?.observation==="receipt_mismatch",
      input:number(u?.input_tokens),cached:number(u?.cached_input_tokens),output:number(u?.output_tokens),reasoning:number(u?.reasoning_tokens),
      uncertain:current && !!a.step_id && (!a.disposition || ["allocating","intent","halt"].includes(a.disposition)),
      task:id(a.task_id), round:number(a.round), reason:id(a.round_reason), seq:number(a.attempt_id), mode:id(a.mode), revision:number(a.plan_revision),
      start:time(a.started_at), end:time(a.finished_at), commit:hash(a.commit), error:id(a.error),
      executor:id(a.executor), instance:id(a.instance), model:ref(u?.model || a.model), effort:id(a.effort),
      tokens:u?.known ? number(u.total_tokens) : null, requests:number(u?.provider_requests),
      scope:id(u?.provider_request_scope),
      estimate:money(price?.estimate), currency:id(price?.currency),
      reported:money(u?.provider_reported_cost), reportedCurrency:id(u?.provider_reported_currency),
      sandbox:id(a.boundary?.sandbox_mode),
      inputs:a.inputs ? Object.keys(a.inputs).length : null, outputs:a.outputs ? Object.keys(a.outputs).length : null,
      reports:ids(a.upstream_reports?.map(r => r.verify_id))
    };
  });
  const retentions = (doc.retentions ?? []).filter(r => !current || r.plan_revision===doc.revision).map(r => ({
    id: number(r.retention_id),
    task: id(r.task_id),
    generation: number(r.generation),
    revision: number(r.plan_revision),
    strategy: id(r.strategy),
    reason: id(r.reason),
    disposition: id(r.disposition),
    originCommit: hash(r.origin_commit),
    originBase: hash(r.origin_base),
    originCheckpoint: id(r.origin_checkpoint),
    originVerifiedCommit: hash(r.origin_verified_commit),
    newBase: hash(r.new_base),
    candidateCommit: hash(r.candidate_commit),
    candidateCheckpoint: id(r.candidate_checkpoint),
    changedInputsCount: Array.isArray(r.changed_inputs) ? r.changed_inputs.length : 0,
    requiredChecks: ids(r.required_checks),
    verifiedCommit: hash(r.verified_commit),
    reports: ids(r.reports?.map(x => x.verify_id)),
    repairAttempt: number(r.repair_attempt_id),
    start: time(r.created_at),
    end: time(r.updated_at)
  }));
  const tasks = (planning ? [] : doc.plan.tasks).map(t => {
    const key=id(t.id), role=id(t.role || t.kind || "executor");
    const b=doc.bindings?.[key], r=b?.resolution, res=doc.task_resources?.[key];
    const node=doc.nodes?.[key], result=doc.results?.[key];
    const tree=doc.worktrees?.[result?.source] ?? doc.worktrees?.findLast(w=>(w.bound_task ?? w.task_id)===key && (!current || (w.bound_graph ?? w.graph_id)===doc.revision));
    const latest=attempts.findLast(a=>a.task===key);
    const paused=doc.interrupt?.task_id===key;
    const pendingReval=result?.pending_revalidation===true;
    const taskRetentions=retentions.filter(x=>x.task===key);
    const latestRet=taskRetentions.at(-1) ?? null;
    const disposition=id(node?.disposition) || (pendingReval ? "pending_revalidation" : latestRet?.disposition || "");
    // Older plan schemas have no scheduler snapshot. Keep unrecorded waits unknown.
    // Never project a pending_revalidation candidate as completed or verified.
    const state=doc.active_lock===false && doc.status==="running" && (node?.state==="running" || !node?.state && latest && !latest.end) ? "detached" : node?.state==="failed" ? "failed" : paused ? "waiting" : pendingReval ? "pending_revalidation" :
      id(node?.state) || (doc.invalidated?.includes(key) ? "invalidated" :
      latest?.error ? "failed" : result?.commit ? "completed" :
      latest && !latest.end && doc.status==="running" ? "running" : "unknown");
    const verifiedCommit=role==="builder"
      ? hash(latestRet?.disposition==="confirmed" ? latestRet.verifiedCommit : "")
      : (role==="verifier" || role==="reviewer" ? hash(result?.commit) : "");
    return {
      key, role, idle:limits && b ? number(r?.policy?.idle_timeout_ms ?? 0) : null, resolutions:resolutions.filter(r=>r.task===key), deps:ids(t.depends_on), state, paused, wait:id(paused ? doc.interrupt.kind : node?.wait_reason),
      disposition, pendingRevalidation:pendingReval, revalidateWith:ids(t.revalidate_with),
      retentions:taskRetentions, verifiedCommit,
      declaredInputs:Array.isArray(t.inputs) ? t.inputs.length : 0, declaredOutputs:Array.isArray(t.outputs) ? t.outputs.length : 0,
      blocked:ids(node?.blocked_by), ready:time(node?.ready_at), start:time(node?.started_at),
      reused:node?.reused===true, version:number(result?.version), commit:hash(result?.commit),
      executor:id(b?.executor || t.executor), simulated:b?.simulated===true, instance:id(b?.instance),
      model:ref(r?.effective?.model?.value || latest?.model), effort:id(r?.effective?.effort?.value),
      permissions:permissions(r?.effective_permissions), skills:ids(res?.skills), mcp:ids(res?.mcp_servers),
      rules:(res?.rules ?? []).map(ref).filter(Boolean), instructions:res?.instructions===true,
      resources:(res?.pinned_resources ?? []).map(x=>({name:ref(x.id),version:number(x.version)})),
      branch:ref(tree?.spec?.Branch), cleaned:tree?.cleaned===true, checkpoints:ids(tree?.active_chain),
      checks:(doc.checks ?? []).filter(c=>c.task_id===key && (!current || c.graph_id===doc.revision)).map(c=>({
        name:id(c.id), reason:id(c.reason), category:id(c.failure_category),action:id(c.repair_action), passed:typeof c.passed==="boolean"?c.passed:null,
        report:id(c.report?.verify_id), digest:hash(c.report?.report_sha256), commit:hash(c.commit)
      }))
    };
  });
  const operations=[];
  for (const pass of [...(doc.schedule_history ?? []),doc.nodes ?? {}]) {
    for (const t of tasks) {
      const n=pass[t.key];
      if (!n?.started_at || ["builder","executor"].includes(t.role) || n.reused) continue;
      operations.push({task:t.key,mode:t.role,start:time(n.started_at),end:time(n.finished_at)});
    }
  }
  for (const r of retentions) {
    if (r.strategy==="candidate_retained" && r.start!=null) {
      operations.push({task:r.task,mode:r.disposition==="confirmed"?"confirmed":"candidate_retained",start:r.start,end:r.end});
    }
  }
  const used=new Set(tasks.map(t=>t.executor).filter(Boolean));
  const executorLimits=Object.entries(doc.plan?.executor_limits ?? {})
    .filter(([name,limit])=>used.has(name) && number(limit)>0)
    .sort(([a],[b])=>a.localeCompare(b));
  const totals=summary?.run_total;
  // Approval walks the graph again without doing any work. Exclude that
  // pass and system nodes from the Builder reuse count.
  const builders=tasks.filter(t=>t.role==="builder");
  const stats={
    retries:attempts.filter(a=>a.mode==="retry").length,
    repairs:attempts.filter(a=>a.mode==="verify_repair"||a.mode==="review_repair").length,
    replanDispatches:attempts.filter(a=>a.mode==="replan").length,
    directReuse:[...(doc.schedule_history ?? []),doc.nodes ?? {}].reduce((n,pass)=>{
      if (!Object.values(pass).some(t=>t?.started_at && !t.reused)) return n;
      return n+builders.filter(t=>pass[t.key]?.disposition==="direct_reuse").length;
    },0),
    confirmed:retentions.filter(r=>r.disposition==="confirmed").length,
    failed:retentions.filter(r=>r.disposition==="failed_revalidation" || r.reason.startsWith("verify_failed_")).length
  };
  return {tasks, attempts, operations, retentions, stats, timeLimits, stopCode, verifiedDelivery:doc.delivery?.code_verified===true, pause:id(doc.interrupt?.kind), externalUnknown:resolutions.some(r=>r.external==="unknown"), revision:number(doc.revision), parallel:number(doc.plan?.max_parallel), executorLimits,
    reworks:number(doc.rework_count) ?? attempts.filter(a=>["verify_repair","review_repair"].includes(a.mode)).length,
    input:metric(totals?.input_tokens),cached:metric(totals?.cached_input_tokens),uncached:metric(totals?.uncached_input_tokens),
    written:metric(totals?.cache_write_tokens),output:metric(totals?.output_tokens),reasoning:metric(totals?.reasoning_tokens),
    turns:metric(totals?.model_turns),
    // Legacy CLI totals combined incompatible units. Never relabel them as requests.
    requests:totals?.model_turns ? metric(totals.provider_requests) : null,
    withRetries:metric(totals?.requests_with_retries), final:hash(doc.delivery?.final_commit),
    verified:hash(doc.delivery?.verified_commit), branch:ref(doc.delivery?.branch)};
}
