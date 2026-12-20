import { build } from "esbuild";
import { readFile, writeFile } from "node:fs/promises";
const ui = await build({entryPoints: ["app.js"], bundle: true, minify: true, write: false, target: "es2022", metafile: true});
const server = await build({
  entryPoints: ["server.mjs"], platform: "node", target: "node20", format: "esm",
  outfile: "dist/server.mjs", bundle: true, minify: true, metafile: true,
  banner: {js: 'import { createRequire } from "node:module"; const require = createRequire(import.meta.url);'}
});
const css = await readFile("style.css", "utf8");
const page = (await readFile("index.html", "utf8"))
  .replace("/*style*/", () => css)
  .replace("/*app*/", () => ui.outputFiles[0].text.replace(/<\/script/gi, "<\\/script"));
await writeFile("dist/monitor.html", page);
// Only packages contributing bytes to a shipped bundle need release notices.
const packages = new Set();
for (const {metafile} of [ui, server]) {
  for (const {inputs} of Object.values(metafile.outputs)) {
    for (const [path, {bytesInOutput}] of Object.entries(inputs)) {
      const dependency = path.match(/(?:^|\/)(node_modules\/(?:.*\/node_modules\/)?(?:@[^/]+\/)?[^/]+)/);
      if (bytesInOutput && dependency) packages.add(dependency[1]);
    }
  }
}
await writeFile("dist/packages.json", JSON.stringify([...packages].sort()) + "\n");
