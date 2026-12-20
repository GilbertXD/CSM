// Run against a disposable copy of the package. Never modify an installed bundle.
import assert from "node:assert/strict";
import { readFile, rename, writeFile } from "node:fs/promises";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

const { apply } = await import(pathToFileURL(resolve("index.js")));
let provider;
apply({ skills: { registerProvider(create) { provider = create(); } } });
const candidates = await provider.list();
const candidate = candidates.find(skill => skill.name === "csm");
const skill = await provider.get(candidate);
const path = JSON.parse(skill.content.split("\n")[0].split(": ")[1]);
const core = resolve(skill.resourceBase.path, "../../bin", process.platform === "win32" ? "csm.exe" : "csm");
assert.equal(path, core);
assert.equal(await provider.get({ name: "../csm" }), undefined);
const manifest = resolve(skill.resourceBase.path, "../../csm-package.json");
const original = await readFile(manifest, "utf8");
for (const change of [{ version: "wrong" }, { target: "other/other" }]) {
  await writeFile(manifest, JSON.stringify({ ...JSON.parse(original), ...change }));
  await assert.rejects(provider.get(candidate), /does not match/);
}
await writeFile(manifest, original);
await writeFile(core, "damaged");
await assert.rejects(provider.get(candidate), /does not match/);
await rename(core, core + ".missing");
assert.equal((await provider.list()).length, 3);
await assert.rejects(provider.get(candidate), { code: "ENOENT" });
