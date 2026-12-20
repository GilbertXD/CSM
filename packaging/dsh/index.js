// DSH bundled skill provider. Registration reads only the package's local index.
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";

export const name = "csm-skills";
export const inject = ["skills"];

export function apply(ctx) {
  const descriptions = JSON.parse(readFileSync(new URL("./skills.json", import.meta.url), "utf8"));
  const skills = Object.entries(descriptions).map(([skill, description]) => ({
    name: skill, description, provider: name, source: "bundled",
    invocation: { modelInvocable: true, userInvocable: true },
    path: fileURLToPath(new URL(`./skills/${skill}/SKILL.md`, import.meta.url)),
    resourceBase: { kind: "directory", path: fileURLToPath(new URL(`./skills/${skill}/`, import.meta.url)) },
  }));
  ctx.skills.registerProvider(() => ({
    name,
    async list() {
      // The bundled provider rank in DSH 0.2.2-rc.5 is 600.
      return skills.map(skill => ({ ...skill, rank: 600, locator: skill.name }));
    },
    async get(candidate) {
      const skill = skills.find(x => x.name === candidate.name);
      if (!skill) return undefined;
      const raw = await readFile(skill.path, "utf8");
      return { ...skill, content: raw.replace(/^---\r?\n[\s\S]*?\r?\n---\r?\n/, "").trim() };
    },
  }));
}
