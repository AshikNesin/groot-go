// Synced from groot-go: the vendored groot UI's import aliases and the
// routes the Vite dev server hands to the Go server. web/vite.config.ts
// uses both; keep the app's own settings there.
import { readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import path from "node:path";
import { brotliCompressSync, constants, gzipSync } from "node:zlib";
import type { Alias, Plugin } from "vite";

export function grootAliases(root: string): Alias[] {
  const v = (p: string) => path.resolve(root, "vendor/groot", p);
  return [
    { find: "@groot/ui", replacement: v("ui/src") },
    { find: "@groot/shell", replacement: v("shell/src") },
    { find: /^@groot\/jobs\/client$/, replacement: v("jobs/src/client/index.ts") },
    { find: "@groot/jobs", replacement: v("jobs/src") },
    { find: "@groot/core", replacement: v("core/src") },
    { find: "@", replacement: path.resolve(root, "src") },
  ];
}

/** Paths the Go server answers: the API, probes, MCP and OAuth. */
export const GO_ROUTES = ["/api", "/health", "/ready", "/mcp", "/oauth", "/.well-known"];

/**
 * Stores the built text files under assets/ compressed (app.js.gz and
 * app.js.br in place of app.js), so the Go binary embeds the small files and
 * groot/core/spa sends them without compressing anything at run time. A
 * client that accepts neither encoding gets the .gz unpacked. Fonts and
 * images are compressed already and stay as they are.
 */
export function precompress(): Plugin {
  const text = /\.(js|css|svg|json|txt|map)$/;
  let assets = "";
  return {
    name: "groot-precompress",
    apply: "build",
    configResolved(config) {
      assets = path.resolve(config.root, config.build.outDir, config.build.assetsDir);
    },
    closeBundle() {
      for (const name of readdirSync(assets)) {
        if (!text.test(name)) continue;
        const file = path.join(assets, name);
        const raw = readFileSync(file);
        writeFileSync(`${file}.gz`, gzipSync(raw, { level: 9 }));
        writeFileSync(
          `${file}.br`,
          brotliCompressSync(raw, {
            params: {
              [constants.BROTLI_PARAM_QUALITY]: constants.BROTLI_MAX_QUALITY,
              [constants.BROTLI_PARAM_SIZE_HINT]: raw.length,
            },
          }),
        );
        rmSync(file);
      }
    },
  };
}
