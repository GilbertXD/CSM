import { build } from "esbuild";
import { readFile, writeFile } from "node:fs/promises";
const ui = await build({entryPoints: ["app.js"], bundle: true, minify: true, write: false, target: "es2022"});
await build({
  entryPoints: ["server.mjs"], platform: "node", target: "node20", format: "esm",
  outfile: "dist/server.mjs", bundle: true, minify: true,
  banner: {js: 'import { createRequire } from "node:module"; const require = createRequire(import.meta.url);'}
});
const css = await readFile("style.css", "utf8");
const page = (await readFile("index.html", "utf8"))
  .replace("/*style*/", () => css)
  .replace("/*app*/", () => ui.outputFiles[0].text.replace(/<\/script/gi, "<\\/script"));
await writeFile("dist/monitor.html", page);
