import esbuild from "esbuild";
import fs from "node:fs";
import path from "node:path";

const outDir = path.resolve("../internal/server/assets");
fs.mkdirSync(outDir, { recursive: true });

await esbuild.build({
  entryPoints: ["src/main.tsx"],
  bundle: true,
  format: "esm",
  target: ["es2022"],
  jsx: "automatic",
  jsxImportSource: "preact",
  outfile: path.join(outDir, "app.js"),
  minify: true,
  sourcemap: false,
  logLevel: "info",
});

fs.copyFileSync(path.resolve("src/index.html"), path.join(outDir, "index.html"));
fs.copyFileSync(path.resolve("src/styles.css"), path.join(outDir, "app.css"));
console.log("Built desktop assets to", outDir);
