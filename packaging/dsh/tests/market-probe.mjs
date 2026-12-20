// Loaded as a Cordis row by a disposable DSH host. The headless agent runner
// is disabled so booting the profile cannot start a model turn.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { realpathSync } from "node:fs";
import { join } from "node:path";

export const name = "csm-market-probe";
export const inject = ["appReady", "appExit", "profileContext", "pluginManager", "pluginMarket", "skills"];

async function checkPayload(ctx, skills, pkg, version) {
  const platform = process.platform === "win32" ? "windows" : process.platform;
  const arch = process.arch === "x64" ? "amd64" : process.arch;
  const root = join(ctx.profileContext.dir, "node_modules", pkg, "native", platform + "-" + arch);
  const core = join(root, "bin", platform === "windows" ? "csm.exe" : "csm");
  assert.deepEqual(skills.map(item => item.name).sort(), ["csm", "csm-expand", "csm-maintain"]);
  for (const item of skills) {
    const skill = await ctx.skills.get(item.name);
    assert.equal(skill.provider, item.provider);
    assert.ok(skill.invocation.modelInvocable && skill.invocation.userInvocable);
    assert.equal(skill.resourceBase.kind, "directory");
    const dir = join(root, "skills", item.name);
    assert.equal(realpathSync(skill.resourceBase.path), realpathSync(dir));
    assert.equal(realpathSync(skill.path), realpathSync(join(dir, "SKILL.md")));
    const [header, ...body] = skill.content.split("\n");
    const prefix = "CSM Core executable (JSON string): ";
    assert.ok(header.startsWith(prefix) && body.join("\n").trim().length > 0);
    assert.equal(realpathSync(JSON.parse(header.slice(prefix.length))), realpathSync(core));
  }
  assert.equal(JSON.parse(execFileSync(core, ["version"], { timeout: 15000, encoding: "utf8" })).version, version);
}

async function check(ctx) {
  const { CSM_PHASE: phase, CSM_REGISTRY: registry, CSM_PACKAGE: pkg, CSM_VERSION: version } = process.env;
  const index = registry + "index.json";
  const { pluginMarket: market, pluginManager: manager } = ctx;
  const entry = await market.entry(index, pkg);
  const queries = ["CSM", "多智能体", "任务编排", "orchestration"];
  for (const text of queries) {
    const listing = await market.search(index, { text, sort: { kind: "relevance" }, offset: 0, limit: 50 });
    const match = listing.entries.find(item => item.name === pkg);
    assert.ok(match, "CSM absent from Discover results for " + text);
    assert.deepEqual(match, entry);
  }
  assert.equal(entry.defaultVersion, version, "CSM is not the recommended compatible version");
  const selected = entry.versions.find(item => item.version === version);
  assert.equal(selected.compatibility.compatible, true);
  assert.equal(selected.install.spec, pkg + "@" + version);
  assert.equal(selected.install.registry, registry);
  const active = phase === "installed";
  assert.equal(entry.installation.status, active ? "installed" : "not-installed");
  const bundle = (await manager.listBundles()).find(item => item.name === pkg);
  const skills = (await ctx.skills.list()).filter(item => item.provider === "csm-skills");
  if (active) {
    assert.ok(bundle?.installed && bundle.enabled && !bundle.error);
    assert.equal(bundle.version, version);
    assert.match(entry.icon, /^data:image\/svg\+xml;base64,/);
    assert.equal(bundle.meta.icon, entry.icon);
    for (const lang of ["en", "zh"]) {
      assert.match(entry.title[lang], /CSM/);
      assert.equal(bundle.meta.title[lang], entry.title[lang]);
      assert.equal(bundle.meta.description[lang], entry.description[lang]);
      const detail = await manager.readBundleDetail(pkg, lang === "zh" ? "zh-CN" : "en-US");
      assert.equal(detail.origin, "locale");
      assert.equal(detail.path, "locale/" + lang + ".md");
      for (const command of ["/csm ", "/csm-expand", "/csm-maintain"]) {
        assert.ok(detail.markdown.includes(command));
      }
    }
    await checkPayload(ctx, skills, pkg, version);
    console.log("Verified " + selected.install.spec + " with English and Chinese metadata, SVG, three skills and native Core");
  } else {
    assert.equal(bundle, undefined);
    assert.deepEqual(skills, []);
  }
  if (phase === "install") {
    const result = await manager.installBundle(selected.install.spec, {
      registry: selected.install.registry, expected: { name: pkg, version }, saveExact: true,
    });
    assert.ok(result.changed && ["applied", "restart-required"].includes(result.application),
      JSON.stringify(result));
    assert.equal(result.bundle, pkg);
    assert.equal(result.version, version);
    console.log("Discover matched " + selected.install.spec + " for " + queries.join(", "));
  }
  console.log("CSM market probe passed: " + phase);
}

export function apply(ctx) {
  ctx.appReady.onReady(() => {
    check(ctx).then(() => ctx.appExit(0), error => {
      console.error(error);
      ctx.appExit(1);
    });
  });
}
