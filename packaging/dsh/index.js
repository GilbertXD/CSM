// Registration reads only package metadata. Open Core and the skill body on demand.
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { access, constants, lstat, readFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";

export const name = "csm-skills";
export const inject = ["skills"];

const metadata = file => JSON.parse(readFileSync(new URL(file, import.meta.url), "utf8"));

function payload(manifest) {
  // The single-platform installer places its payload beside the private provider.
  if (manifest.private && !manifest.csm) return { root: new URL("./", import.meta.url) };
  const os = { darwin: "darwin", linux: "linux", win32: "windows" }[process.platform];
  const arch = { x64: "amd64", arm64: "arm64" }[process.arch];
  if (manifest.csm?.layout !== "native-v1" || !os || !arch) {
    throw new Error(`Unsupported CSM package or platform: ${process.platform}/${process.arch}`);
  }
  return { root: new URL(`./native/${os}-${arch}/`, import.meta.url), target: `${os}/${arch}` };
}

async function corePath(root, target, version) {
  const info = JSON.parse(await readFile(new URL("csm-package.json", root), "utf8"));
  const core = new URL(process.platform === "win32" ? "bin/csm.exe" : "bin/csm", root);
  if (info.version !== version || (target && info.target !== target) ||
      !(await lstat(core)).isFile() ||
      createHash("sha256").update(await readFile(core)).digest("hex") !== info.core_sha256) {
    throw new Error("CSM Core does not match this package. Reinstall the CSM bundle.");
  }
  await access(core, constants.X_OK);
  return fileURLToPath(core);
}

export function apply(ctx) {
  const manifest = metadata("./package.json");
  const { root, target } = payload(manifest);
  const skills = Object.entries(metadata("./skills.json")).map(([skill, description]) => ({
    name: skill, description, provider: name, source: "bundled",
    invocation: { modelInvocable: true, userInvocable: true },
    path: fileURLToPath(new URL(`skills/${skill}/SKILL.md`, root)),
    resourceBase: { kind: "directory", path: fileURLToPath(new URL(`skills/${skill}/`, root)) },
  }));
  ctx.skills.registerProvider(() => ({
    name,
    async list() {
      return skills.map(skill => ({ ...skill, rank: 600, locator: skill.name }));
    },
    async get(candidate) {
      const skill = skills.find(x => x.name === candidate.name);
      if (!skill) return undefined;
      const core = await corePath(root, target, manifest.version);
      const raw = await readFile(skill.path, "utf8");
      const body = raw.replace(/^---\r?\n[\s\S]*?\r?\n---\r?\n/, "").trim();
      const permissions = "CSM writes to private state and temporary directories. " +
        "If DSH denies access, stop and explain the blocked operation. " +
        "Ask for approval for the exact command. Keep the user's permission preset unchanged.";
      return { ...skill, content: `CSM Core executable (JSON string): ${JSON.stringify(core)}\n\n${permissions}\n\n${body}` };
    },
  }));
}
