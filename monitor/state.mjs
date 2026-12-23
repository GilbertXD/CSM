import { money, planDetail } from "./plan.mjs";
import { execFile } from "node:child_process";
import { promisify } from "node:util";

const exec = promisify(execFile);
export const runId = /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/;
const roles = ["planner", "builder", "verifier", "reviewer", "finalize"];
const label = s => typeof s === "string" && /^[a-z0-9_-]{1,64}$/i.test(s) ? s : "";
const count = n => Number.isSafeInteger(n) && n >= 0 ? n : 0;

async function cli(...args) {
  const { stdout } = await exec(process.env.CSM_MONITOR_CLI || "csm", args, {timeout: 6000, maxBuffer: 8 << 20});
  return JSON.parse(stdout);
}

// Only export identifiers, state transitions and counters. Never forward raw CLI data.
export function detail(doc) {
  const steps = [];
  const plan = planDetail(doc);
  for (const event of doc.trace?.events ?? []) {
    const role = event.node;
    if (!roles.includes(role)) continue;
    if (event.type === "node_started") {
      steps.push({role, version: count(event.plan_version), state: "running", ms: null});
    } else if (steps.at(-1)?.role === role) {
      const last = steps.at(-1);
      if (event.type === "node_finished") {
        last.state = "done";
        last.ms = count(event.duration_ms);
      } else if (event.type === "interrupted") last.state = "paused";
      else if (event.type === "node_error") last.state = "error";
    }
  }
  const last = steps.at(-1);
  if (last?.state === "running" && doc.status !== "running") {
    last.state = ["interrupted", "paused_limit"].includes(doc.status) ? "paused" : "error";
  }
  const unified = doc.usage_summary?.run_total;
  const usage = doc.executor_usage ?? doc.token_usage?.run_total;
  let tokens = null;
  let partial = false;
  let unknownAttempts = 0;
  let workflowCoverage = null;
  if (unified) {
    tokens = unified.known_attempts > 0 ? count(unified.total_tokens?.known_subtotal) : null;
    unknownAttempts = count(unified.unknown_attempts);
    partial = unified.completeness==="partial" || count(unified.partial_attempts)>0 || unknownAttempts > 0 || count(unified.total_tokens?.unknown_count) > 0;
    workflowCoverage = label(unified.workflow_coverage);
  } else if (usage) {
    tokens = usage.known_steps > 0 ? count(usage.total_tokens) : null;
    unknownAttempts = count(usage.unknown_steps);
    partial = unknownAttempts > 0;
  }
  const cost = doc.cost_report?.by_currency
    ? Object.fromEntries(
        Object.entries(doc.cost_report.by_currency)
          .filter(([k]) => /^[A-Z]{2,8}$/.test(k))
          .map(([k, v]) => [k, {
            known_subtotal: money(v?.known_subtotal),
            estimated_total: money(v?.estimated_total),
            priced_attempts: count(v?.priced_attempts)
          }])
      )
    : null;
  return {
    plan, id: doc.run_id, status: doc.status==="running" && doc.active_lock===false ? "detached" : label(doc.status), steps: steps.slice(-128),
    omitted: Math.max(0, steps.length - 128),
    modes: roles.slice(0, 4).map(role => label(doc.role_modes?.[role])),
    verified: doc.delivery?.code_verified === true,
    simulated: !!plan?.tasks.some(t=>t.simulated) || doc.simulated === true || doc.state?.build_result?.simulated === true,
    tokens,
    partial,
    unknown_attempts: unknownAttempts,
    workflow_coverage: workflowCoverage,
    cost,
    reworks: plan?.reworks ?? count(doc.state?.quotas?.rework_count),
    replans: plan ? (doc.graph_version==="csm-static-v1" ? count(doc.replans) : Math.max(0,plan.revision-1)) : count(doc.state?.quotas?.replan_count),
    resumes: plan && doc.resume_count==null ? null : count(doc.resume_count)
  };
}

export async function snapshot(id, read = cli) {
  if (id !== undefined && !runId.test(id)) throw Error("Invalid run ID");
  // Core lists by last write, which can move old runs above a new one.
  const list = await read("runs", "list", "--limit", "0");
  const active = r => Number(r.status==="running" && r.active_lock===true);
  const start = r => Date.parse(r.started_at) || Date.parse(r.updated_at) || 0;
  const runs = list.runs.filter(r => r.readable && r.compatible && runId.test(r.run_id))
    .sort((a,b) => active(b)-active(a) || start(b)-start(a))
    .slice(0,30)
    .map(r => ({id: r.run_id, status: label(r.status), executor: label(r.builder_executor)}));
  const selected = id ?? runs[0]?.id;
  if (!selected) return {runs, current: null};
  const rates = process.env.CSM_MONITOR_RATES;
  const doc = await read("status", "--run-id", selected, ...(rates ? ["--rates", rates] : []));
  if (doc.run_id !== selected) throw Error("Mismatched run ID");
  if (!runs.some(r => r.id === selected)) runs.push({id: selected, status: label(doc.status)});
  const current=detail(doc);
  if (doc.graph_version==="csm-static-v1" && current.plan) {
    current.history=[];
    const seen = new Set();
    for (const {graph_id:g} of doc.graphs ?? []) {
      if (!Number.isSafeInteger(g) || g<1 || g>=doc.revision || seen.has(g)) continue;
      seen.add(g);
      const prior=await read("status","--run-id",selected,"--graph",String(g),...(rates?["--rates",rates]:[]));
      if (prior.run_id!==selected || prior.revision!==g) throw Error("Mismatched graph");
      const plan=planDetail(prior);
      if (plan) current.history.push(plan);
    }
  }
  return {runs,current};
}
