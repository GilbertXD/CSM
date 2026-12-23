import metadata from "./package.json" with { type: "json" };
import { createFollower } from "./follow.mjs";
import { renderPlan } from "./plan-ui.js";
import { App } from "@modelcontextprotocol/ext-apps";

const app = new App({name: "CSM Monitor", version: metadata.version});
const $ = id => document.getElementById(id);
const put = (id, value) => { $(id).textContent = value; };
const snapshot = $("snapshot");
const reduce = matchMedia("(prefers-reduced-motion: reduce)");
const names = ["planner", "builder", "verifier", "reviewer", "finalize"];
const titles = ["Planner", "Builder", "Verifier", "Reviewer", "Finalize"];
const icons = [
  "M5 4h2m3 0h6M5 10h2m3 0h6M5 16h2m3 0h6",
  "M6 6l-4 4 4 4m8-8 4 4-4 4M12 3l-4 14",
  "M3 10l5 5 9-10",
  "M15 9a6 6 0 1 1-12 0 6 6 0 0 1 12 0Zm-2 4 5 5",
  "M5 17V3l11 3-11 4"
];
const statuses = {detached:"执行锁已释放 · 待核查",completed:"已完成",running:"运行中",interrupted:"等待回复",paused_limit:"额度暂停",
  failed:"失败",aborted:"已中止",canceled:"已取消",timed_out:"已超时"};
let current, index, timer;
const at = step => names.indexOf(step.role);
const y = i => 27.5 + 51 * i;
const roles = names.map((name, i) => {
  const row = document.createElement("button");
  row.className = "role";
  row.innerHTML = `<span class="symbol"><svg viewBox="0 0 20 20"><path d="${icons[i]}"/></svg></span>
    <span class="title">${titles[i]}<span class="sub"></span></span><span class="count"></span>`;
  row.onclick = () => choose(current.steps.findLastIndex(s => s.role === name));
  $("roles").append(row);
  return row;
});

function stop() {
  clearInterval(timer);
  timer = null;
  put("play", "▶ 回放");
}

function edge(a, b) {
  const from = y(a), to = y(b);
  if (a < b) return `M38.5 ${from+15}V${to-15}`;
  if (a === b) return `M27 ${from+10}C-2 ${from+32} -2 ${from-32} 27 ${from-10}`;
  const left = b === 0 ? 3 : 12;
  return `M23 ${from}Q${left} ${from} ${left} ${from-10}V${to+10}Q${left} ${to} 23 ${to}`;
}

function show(n, motion = false) {
  index = n;
  const steps = current.steps;
  const step = steps[n];
  const shown = steps.slice(0,n+1);
  const paths = new Set(["0:1","1:2","2:3","3:4"]);
  const used = new Set();
  let latest;
  for (let i=1; i<shown.length; i++) {
    latest = at(shown[i-1])+":"+at(shown[i]);
    paths.add(latest);
    used.add(latest);
  }
  // All SVG geometry comes from the five fixed role indices.
  $("edges").innerHTML = [...paths].map(key => {
    const [a,b] = key.split(":").map(Number);
    const d = edge(a,b);
    const travel = motion && key === latest && !reduce.matches
      ? `<circle r="3.5" class="moving"><animateMotion dur=".46s" path="${d}" fill="freeze"/></circle>` : "";
    return `<path class="edge ${used.has(key)?"used":""} ${a>=b?"back":""}" d="${d}"/>${travel}`;
  }).join("");
  for (const [i,row] of roles.entries()) {
    const visits = shown.filter(s => at(s) === i);
    row.classList.toggle("visited", visits.length > 0);
    row.classList.toggle("active", !!step && at(step) === i);
    row.disabled = !steps.some(s => at(s) === i);
    row.querySelector(".sub").textContent = current.modes[i] || "system";
    row.querySelector(".count").textContent = visits.length ? `×${visits.length}` : "—";
  }
  put("counter",`${n+1} / ${steps.length}`);
  for (const [i,btn] of Array.from($("strip").children).entries()) {
    btn.classList.toggle("past", i<n);
    btn.setAttribute("aria-current", String(i===n));
    if (i===n && motion) btn.scrollIntoView({block:"nearest",inline:"nearest"});
  }
  const state = {paused:"暂停",error:"中断",running:"执行中",done:"完成"};
  put("event", step ? `${String(current.omitted+n+1).padStart(2,"0")}  ${titles[at(step)]} · ${state[step.state]}` : "尚无已保存的节点");
  put("duration", step?.ms == null ? "—" : step.ms<1000 ? step.ms+" ms" : (step.ms/1000).toFixed(2)+" s");
  put("mode", timer ? "回放中" : current.omitted ? "最近 128 步" : "已保存");
}

function choose(n) { stop(); show(n); }
$("play").onclick = () => {
  if (timer) { choose(index); put("play", "▶ 继续"); return; }
  const start = index === current.steps.length-1 ? 0 : index;
  timer = setInterval(() => {
    const next = index+1;
    if (next === current.steps.length-1) stop();
    show(next,true);
  }, 880);
  put("play", "Ⅱ 暂停");
  show(start);
};

function render({runs, current: data}) {
  if (!snapshot) {
    const following=follower.following;
    $("follow").setAttribute("aria-pressed",String(following));
    put("follow",following?"跟随最新":runs[0]?.id!==data?.id?"查看最新":"已固定");
    put("origin","已更新 "+new Date().toLocaleTimeString("zh-CN",{hour12:false}));
  }
  const ids=runs.map(r=>r.id);
  if (ids.length!==$("runs").options.length || ids.some((id,i)=>$("runs").options[i]?.value!==id)) {
    $("runs").replaceChildren(...ids.map(id=>new Option(id,id)));
  }
  $("runs").disabled = !!snapshot || !runs.length;
  $("panel").hidden = !data;
  $("message").hidden = !!data;
  if (!data) {
    stop();
    current = null;
    put("message","暂无兼容的运行记录。启动 CSM 任务后刷新。");
    return;
  }
  $("runs").value = data.id;
  if (JSON.stringify(data) === JSON.stringify(current)) return;
  const advance = current?.id === data.id && current.steps.length < data.steps.length;
  stop();
  current = data;
  const r = runs.find(row => row.id === data.id);
  const status = statuses[data.status] || (data.status.endsWith("exhausted") ? "预算耗尽" : data.status);
  put("status",status);
  $("status").classList.toggle("running",data.status === "running");
  put("executor",[r?.executor || data.modes[1],data.simulated?"含模拟角色":""].filter(Boolean).join(" · "));
  put("nodesLabel",data.plan ? "本图节点" : "执行节点");
  put("loopsLabel",data.plan ? "本图派发" : "返工 / 修订");
  put("total",data.steps.length+data.omitted);
  put("loops",data.reworks+" / "+data.replans);
  put("tokens",data.tokens == null ? "—" : data.tokens.toLocaleString("en-US")+(data.partial?"+":""));
  put("proof",data.verified ? "✓ 交付提交已验证" : "无已验证交付提交");
  put("resumes",data.resumes==null ? "" : "恢复 "+data.resumes+" 次");
  $("fixed").hidden=!!data.plan;
  $("dynamic").hidden=!data.plan;
  if (data.plan) { renderPlan(data); return; }
  $("strip").replaceChildren(...data.steps.map((s,i) => {
    const btn = document.createElement("button");
    btn.title = `${i+1+data.omitted} · ${titles[at(s)]}`;
    btn.setAttribute("aria-label",btn.title);
    btn.onclick = () => choose(i);
    return btn;
  }));
  $("play").disabled = data.steps.length<2;
  show(data.steps.length-1,advance);
}

function error() {
  if (current) { put("origin","刷新失败 · 保留上次数据"); return; }
  stop();
  $("message").hidden = false;
  put("message","未能读取 CSM，检查 CLI 和状态目录后重试。");
  $("panel").hidden = true;
  if (current) $("runs").value = current.id;
}

const follower=createFollower(async id=>{
  const res=await app.callServerTool({name:"refresh_csm_monitor", arguments:id?{run_id:id}:{}});
  if (res.isError || !res.structuredContent) throw Error("refresh failed");
  return res.structuredContent;
},render,error);

window.addEventListener("resize", () => {
  if (current?.plan && !$("panel").hidden) renderPlan(current);
});

$("theme").onclick = () => {
  const root = document.documentElement;
  const dark = root.style.colorScheme ? root.style.colorScheme === "dark" : matchMedia("(prefers-color-scheme:dark)").matches;
  root.style.colorScheme = dark ? "light" : "dark";
};
if (snapshot) {
  $("refresh").remove();
  $("follow").remove();
  put("origin",`CSM ${metadata.version} · 快照`);
  render(JSON.parse(snapshot.textContent));
} else {
  put("origin",`CSM ${metadata.version} · 只读`);
  $("refresh").onclick = follower.refresh;
  $("runs").onchange = () => follower.select($("runs").value);
  $("follow").onclick = () => follower.select(follower.following ? current?.id : undefined);
  app.ontoolresult = r => follower.receive(r.structuredContent);
  app.onhostcontextchanged = ctx => {
    if (ctx.theme) document.documentElement.style.colorScheme = ctx.theme;
  };
  app.connect().then(() => {
    let poll;
    async function update() {
      clearTimeout(poll);
      if (document.hidden) return;
      if (!timer) await follower.refresh();
      clearTimeout(poll);
      if (!document.hidden) poll=setTimeout(update,current?.status==="running"?900:1800);
    }
    document.addEventListener("visibilitychange",update);
    update();
  }).catch(error);
}
