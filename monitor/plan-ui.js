const $ = id => document.getElementById(id);
const names = {uncertain_effects:"旧版中断", recovered:"已核验，等待继续", recovery:"历史续做",
  recovery_blocked:"恢复受阻", paused_limit:"等待额度恢复", verify:"检查基线", verified:"基线已核验", restored:"已恢复基线",
  evidence:"检查执行记录", baseline:"检查工作树", preserve:"保全变更", restore:"恢复工作树",
  accept:"接受现场候选",continue:"保留现场继续",rollback:"回滚工作树",abort:"终止",completed:"完成",running:"执行中",verifying:"验证中",ready:"就绪",waiting:"等待",
  pending_revalidation:"保留待复验",direct_reuse:"直接复用",baseline_migrated:"基线迁移",
  candidate_retained:"保留待复验",confirmed:"复验通过",failed_revalidation:"复验失败",
  repaired:"定向修复",repairing:"定向修复中",rebuilt:"重新构建",rebuild:"重新构建",
  revoked:"已撤销",conflict:"重放冲突",drift_blocked:"输出漂移阻断",
  declared_inputs_changed:"声明输入变更",global_path_changed:"全局或契约路径变更",
  output_path_changed_upstream:"上游改动本任务输出",unmapped_upstream_change:"上游改动超出声明输入",
  input_output_overlap:"输入输出路径重叠",binding_or_task_changed:"任务或绑定变更",
  plan_revision_changed:"计划修订变化",no_verified_chain:"缺少已验证历史链",
  previously_failed_candidate:"已失败候选防循环",verification_spec_changed:"验收定义变更",
  verify_failed_unique_owner:"复验失败(唯一责任人)",verify_failed_ambiguous:"复验失败(责任不明)",
  upstream_verify_failed:"上游验证失败撤销",upstream_changed:"上游再次变更",
  upstream_revise:"上游评审返工",explicit_revise:"显式要求返工",merge_conflict:"补丁重放冲突",
  output_drift:"产物摘要或模式漂移",recovered_before_replay:"重放前崩溃恢复",
  invalidated:"待复验",failed:"失败",unknown:"未记录",build:"构建",review_repair:"评审返工",
  verify_repair:"验证返工",retry:"重试",replan:"重新派发",join:"汇合",verifier:"验证",reviewer:"评审",
  dependencies:"等待前驱",review_required:"等待评审",plan_required:"等待重新规划",executor_limit:"执行器并发上限",max_parallel:"运行并发上限",
  plan_challenge:"执行器对计划提出异议",challenge_evidence_required:"需要补充异议证据",
  run_stopped:"运行暂停或停止",git_refs:"验证占用 Git 引用",previous_attempt:"等待先前尝试",
  provider_requests:"供应商请求",model_turns:"模型回合",retries_included:"含重试请求"};
const title = s => Object.hasOwn(names,s) ? names[s] : s;
const duration = n => n<1000 ? n+" ms" : n<60000 ? (n/1000).toFixed(1)+" s" : Math.floor(n/60000)+"m "+Math.floor(n%60000/1000)+"s";
const metric = m => m ? m.value.toLocaleString()+(m.partial?"+":"") : "—";
const short = s => s.slice(0,10);
function el(tag,text,cls) {
  const e=document.createElement(tag);
  if (text!=null) e.textContent=text;
  if (cls) e.className=cls;
  return e;
}

// Compute positions from actual dependencies. Rows are layout only.
function graph(tasks, select) {
  const dag=$("dag"), pos=new Map(), rows=[];
  let remaining=tasks;
  while (remaining.length) {
    const row=remaining.filter(t=>t.deps.every(k=>pos.has(k)));
    if (!row.length) break;
    row.forEach((t,i)=>pos.set(t.key,{row:rows.length,i}));
    rows.push(row);
    remaining=remaining.filter(t=>!pos.has(t.key));
  }
  const width=Math.max(280,...rows.map(r=>r.length*144))+24;
  for (const p of pos.values()) {
    p.x=(width-24)*(p.i+0.5)/rows[p.row].length;
    p.y=p.row*82+4;
  }
  const canvas=el("div",null,"canvas");
  canvas.style.width=width+"px";
  canvas.style.height=rows.length*82-18+"px";
  const svg=document.createElementNS("http://www.w3.org/2000/svg","svg");
  svg.setAttribute("width",width);svg.setAttribute("height",rows.length*82);
  svg.setAttribute("aria-hidden","true");
  canvas.append(svg);
  for (const t of tasks) {
    const to=pos.get(t.key);
    if (!to) continue;
    for (const dep of t.deps) {
      const from=pos.get(dep);
      const line=document.createElementNS(svg.namespaceURI,"path");
      const y=from.y+54, mid=y+13;
      const via=to.row-from.row>1 ? "H"+(width-12)+"V"+(to.y-14) : "";
      line.setAttribute("d",`M${from.x} ${y}V${mid}${via}H${to.x}V${to.y-2}m-4 -5l4 5 4 -5`);
      line.setAttribute("class","link");
      line.dataset.from=dep;line.dataset.to=t.key;
      svg.append(line);
    }
    const n=el("button",null,"node");
    n.style.left=(to.x-66)+"px";n.style.top=to.y+"px";
    n.dataset.key=t.key;n.dataset.state=t.state;
    n.append(el("b",t.key),el("span",(t.executor || title(t.role))+" · "+title(t.state)));
    n.title=t.key+" · "+title(t.state)+(t.wait?" · "+title(t.wait):"");
    n.onclick=()=>select(t.key);
    canvas.append(n);
  }
  dag.replaceChildren(canvas);
}

function timeline(p,select) {
  const rows=[...p.attempts,...p.operations].filter(a=>a.start!=null).sort((a,b)=>a.start-b.start);
  const box=$("timeline");
  box.replaceChildren();
  if (!rows.length) { $("span").textContent="尚无记录";return; }
  const origin=rows[0].start, end=Math.max(...rows.map(r=>r.end ?? r.start)), total=Math.max(1,end-origin);
  $("span").textContent="记录跨度 "+duration(end-origin);
  for (const a of rows) {
    const row=el("button",null,"barRow");
    row.dataset.key=a.task;
    row.onclick=()=>select(a.task);
    const track=el("div",null,"track"), bar=el("div",null,"bar");
    bar.style.left=100*(a.start-origin)/total+"%";
    bar.style.width=100*((a.end ?? a.start)-a.start)/total+"%";
    if (a.mode.endsWith("repair")) bar.classList.add("repair");
    track.append(bar);
    row.append(el("b",a.task),track,el("span",a.end ? duration(a.end-a.start) : "未结束"));
    row.title=a.task+" · "+title(a.mode)+" · "+new Date(a.start).toLocaleTimeString();
    box.append(row);
  }
}

function inspect(p,key) {
  const task=p.tasks.find(t=>t.key===key), box=$("inspect");
  box.replaceChildren();
  const t=task ?? {key,state:"已移出当前计划",deps:[],blocked:[],branch:"",checkpoints:[],checks:[],retentions:[],revalidateWith:[]};
  document.querySelectorAll("#dynamic button[data-key]").forEach(b=>b.setAttribute("aria-pressed",String(b.dataset.key===key)));
  document.querySelectorAll(".link").forEach(e=>e.classList.toggle("selected",e.dataset.from===key||e.dataset.to===key));
  const line=(label,value)=>{
    if (!value) return;
    const row=el("div",null,"detail");
    row.append(el("span",label),el("div",value));box.append(row);
  };
  const badge=t.disposition ? " · "+title(t.disposition) : (t.reused ? " · 有复用记录" : "");
  box.append(el("strong",t.key+" · "+title(t.state)+badge));
  if (t.version) line("结果版本","v"+t.version);
  line("前驱",t.deps.join(" + "));
  line("等待",[title(t.wait),...t.blocked].filter(Boolean).join(" · "));
  if (t.start && t.ready) line("就绪至启动",duration(t.start-t.ready));
  if (t.executor) line("执行器",[t.executor,t.instance].filter(Boolean).join(" / "));
  if (t.role==="builder" || t.role==="executor") {
    if (t.role==="builder") {
      line("输入范围",t.declaredInputs ? t.declaredInputs+" 个声明路径" : "工作树基线");
      line("输出范围",t.declaredOutputs ? t.declaredOutputs+" 个声明路径" : "依任务说明，未单列路径");
      line("复验策略",t.revalidateWith?.length ? t.revalidateWith.join(", ") : "未启用");
    }
    line("模型 / 强度",[t.model || "原生默认",t.effort || "原生默认"].join(" / "));
    line("技能",t.skills.join(", "));line("MCP",t.mcp.join(", "));
    line("规则",t.rules.join(", "));if(t.instructions) line("指令","已装配");
    line("资源",t.resources.map(x=>x.name+"@"+x.version).join(", "));
    if (t.permissions.length) {
      const details=el("details");
      details.append(el("summary","权限与保障 · "+t.permissions.length+" 项"));
      for (const d of t.permissions) {
        const item=el("div",null,"permission");
        item.append(el("b",d.key+" · "+(d.allow==null?"默认":d.allow?"允许":"禁止")),el("span",d.level+" · "+d.source),
          el("small",[d.scope.join(", "),d.capability,d.basis].filter(Boolean).join(" / ")));
        details.append(item);
      }
      box.append(details);
    } else line("权限","未记录快照");
  }
  for (const a of p.attempts.filter(a=>a.task===key)) {
    const info=["#"+a.seq+" "+title(a.mode),a.executor,a.instance,a.model,a.effort,a.sandbox,
      a.tokens==null?"Token 未知":a.tokens.toLocaleString()+" tokens",
      a.requests==null?null:(title(a.scope)||"计数口径未知")+" "+a.requests,
      a.estimate ? "估算 "+a.currency+" "+a.estimate : null,
      a.reported ? "供应商报告 "+a.reportedCurrency+" "+a.reported : null,
      a.uncertain?"执行结果未确认":null,a.inputs==null?null:"输入版本 "+a.inputs,a.outputs==null?null:"产物版本 "+a.outputs,...a.reports,short(a.commit),a.error];
    line("尝试 #"+a.seq+(a.round?" · 第 "+a.round+" 轮 "+a.reason:""),info.filter(Boolean).join(" · "));
  }
  for (const r of t.resolutions) {
    line("恢复记录 #"+r.seq,[title(r.stage || r.decision),r.applied?"":"未完成",
      r.external==="unknown"?"外部影响未确认":r.external==="replay_safe"?"有安全重试依据":"",
      r.preserved?"保全提交 "+short(r.preserved):""].filter(Boolean).join(" · "));
  }
  line("工作树",t.branch+(t.cleaned?" · 已清理":""));
  line("检查点",t.checkpoints.join(" → "));
  if (t.role==="builder") {
    line("产物提交",t.commit);
    if (t.verifiedCommit) line("集成验证提交",t.verifiedCommit);
  } else {
    line("集成验证提交",t.commit);
  }
  for (const r of t.retentions ?? []) {
    const info=[
      "#"+r.id+" "+title(r.strategy),
      title(r.disposition),
      r.reason ? title(r.reason) : null,
      r.originCommit ? "原产物 "+short(r.originCommit)+(r.originCheckpoint?"("+r.originCheckpoint+")":"") : null,
      r.candidateCommit ? "候选 "+short(r.candidateCommit)+(r.candidateCheckpoint?"("+r.candidateCheckpoint+")":"") : null,
      r.verifiedCommit ? "集成验证 "+short(r.verifiedCommit) : null,
      r.reports?.length ? r.reports.join(", ") : null,
      r.repairAttempt ? "修复尝试 #"+r.repairAttempt : null
    ];
    line("保留决策 · v"+r.revision,info.filter(Boolean).join(" · "));
  }
  for(const c of t.checks) {
    line(c.report||"未执行",[c.name,c.passed==null?"跳过":c.passed?"通过":"失败",c.reason,short(c.commit),c.digest?"SHA-256 "+short(c.digest):""].filter(Boolean).join(" · "));
  }
}

let selected,run,lastPause,chosen;
export function renderPlan(data) {
  if(run!==data.id) chosen=null;
  const graphs=[...(data.history??[]),data.plan];
  const p=graphs.find(g=>g.revision===chosen)??data.plan;
  const picker=el("select");
  picker.setAttribute("aria-label","选择任务图");
  for(const g of graphs) {
    const option=el("option","图 "+g.revision+(g===data.plan?" · 当前":""));
    option.value=String(g.revision);
    option.selected=g===p;
    picker.append(option);
  }
  picker.onchange=()=>{chosen=Number(picker.value);selected=null;renderPlan(data);};
  $("revision").replaceChildren(picker," · 并发上限 "+(p.parallel??"—"));
  const cost=Object.entries(data.cost??{}).filter(([,c])=>c.estimated_total!=null || c.priced_attempts>0 && c.known_subtotal!=null)
    .map(([unit,c])=>unit+" "+(c.estimated_total ?? (c.known_subtotal+"+"))).join(" / ");
  $("usage").textContent=["本图 "+p.attempts.length+(p.attempts.some(a=>a.uncertain)?" 次尝试（含未确认）":" 次派发"),"Run 模型回合 "+metric(data.plan.turns),"供应商请求 "+metric(data.plan.requests),
    data.plan.withRetries?"含重试请求 "+metric(data.plan.withRetries):"","估算费用 "+(cost||"未计价")].filter(Boolean).join("  ·  ");
  if (p.pause) $("usage").append(el("small",title(p.pause)));
  if (p.externalUnknown) $("usage").append(el("small","外部影响未确认。恢复本地文件无法撤销外部操作。"));
  if (p.stats) {
    const s=p.stats;
    $("usage").append(el("small",`重试 ${s.retries} · 返工 ${s.repairs} · 重规划派发 ${s.replanDispatches} · Builder 直接复用 ${s.directReuse} · 候选复验通过 ${s.confirmed} / 失败 ${s.failed}`));
  }
  if ([p.turns,p.requests,p.withRetries].some(m=>m?.partial)||data.partial||cost.includes("+")) {
    $("usage").append(el("small","＋ 表示仅统计已知部分，— 表示未报告"));
  }
  const select=key=>{selected=key;inspect(p,key);};
  graph(p.tasks,select);
  timeline(p,select);
  const paused=p.tasks.find(t=>t.paused);
  const active=paused ?? p.tasks.find(t=>["running","verifying","failed"].includes(t.state));
  const last=p.attempts.findLast(a=>a.mode.endsWith("repair"));
  if (run!==data.id || (paused && lastPause!==paused.key) || !p.tasks.some(t=>t.key===selected)) selected=active?.key ?? last?.task ?? p.tasks[0]?.key;
  lastPause=paused?.key;
  run=data.id;
  select(selected);
  $("delivery").textContent=p.final ? [p.branch,"交付 "+short(p.final),"验证 "+(short(p.verified)||"—")].join(" · ") :
    paused ? [paused.key,title(paused.wait),"尚未交付"].join(" · ") : "";
}
