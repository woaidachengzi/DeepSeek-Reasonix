import { createRequire } from "node:module";
import { defineConfig, searchForWorkspaceRoot, type Plugin } from "vite";
import react from "@vitejs/plugin-react";
import { execSync } from "node:child_process";
import { mkdir, writeFile } from "node:fs/promises";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { archiveSourcemaps } from "./scripts/archive-sourcemaps.mjs";

const devPort = Number(process.env.REASONIX_DESKTOP_VITE_PORT || "5173");
const configDir = dirname(fileURLToPath(import.meta.url));

// Stamps the build commit into the bundle so a minified crash stack can be mapped
// back to the sourcemap of the exact build. Falls back to "dev" off a git checkout.
function buildCommit(): string {
  if (process.env.REASONIX_COMMIT) return process.env.REASONIX_COMMIT;
  try {
    return execSync("git rev-parse --short HEAD", { cwd: configDir }).toString().trim();
  } catch {
    return "dev";
  }
}

function buildChannel(): string {
  return process.env.REASONIX_CHANNEL || "stable";
}

function buildDirty(): boolean {
  const explicit = process.env.REASONIX_PREVIEW_DIRTY;
  if (explicit === "0" || explicit === "1") return explicit === "1";
  try {
    return execSync("git status --porcelain --untracked-files=normal", { cwd: configDir }).toString().trim() !== "";
  } catch {
    return true;
  }
}

// On macOS ≤ 12 (Safari 15 WebKit) a crossorigin module/stylesheet fetched over the
// wails:// scheme is CORS-blocked (no Access-Control-Allow-Origin from the handler),
// so the bundle never loads and the window paints blank; newer WebKit tolerates it.
function stripCrossorigin(): Plugin {
  return {
    name: "strip-crossorigin",
    enforce: "post",
    transformIndexHtml: (html) => html.replace(/\s+crossorigin(?==["']|[\s/>])/g, ""),
  };
}

function archiveHiddenSourcemaps(commit: string, channel: string, dirty: boolean): Plugin {
  return {
    name: "archive-hidden-sourcemaps",
    apply: "build",
    async closeBundle() {
      const result = await archiveSourcemaps({
        distDir: resolve(configDir, "dist"), archiveRoot: resolve(configDir, "sourcemaps"),
        commit, channel, dirty,
      });
      for (const warning of result.warnings) this.warn(warning);
      if (result.timings) console.log(`Sourcemaps: ${result.files.length} files; copy/sync ${result.timings.copyAndSyncMs.toFixed(0)}ms, publish/cleanup ${result.timings.publishAndCleanupMs.toFixed(0)}ms, retention ${result.timings.retentionMs.toFixed(0)}ms; total ${result.timings.totalMs.toFixed(0)}ms`);
    },
  };
}

// Vite must empty dist before production builds so stale hashed assets disappear.
// Recreate the tracked placeholder afterwards so git status stays clean and
// Go's //go:embed all:frontend/dist still works on a fresh checkout.
function keepDistPlaceholder(): Plugin {
  return {
    name: "keep-dist-placeholder",
    apply: "build",
    closeBundle: async () => {
      const distDir = resolve(configDir, "dist");
      await mkdir(distDir, { recursive: true });
      await writeFile(resolve(distDir, ".gitkeep"), "\n");
    },
  };
}

const commit = buildCommit();
const channel = buildChannel();
// Capture before Vite empties dist, including its tracked .gitkeep placeholder.
const dirty = buildDirty();

const nodeModulePath = String.raw`[\\/]node_modules[\\/](?:\.pnpm[\\/][^\\/]+[\\/]node_modules[\\/])?`;
const vendorReact = new RegExp(`${nodeModulePath}(?:react|react-dom)(?:[\\/]|$)`);
const vendorMarkdown = new RegExp(
  `${nodeModulePath}(?:react-markdown|remark-gfm|remark-math|remark-parse|remark-rehype|rehype-katex|katex|unified|vfile|hast-util-to-jsx-runtime|html-url-attributes)(?:[\\/]|$)`,
);
const vendorHighlight = new RegExp(`${nodeModulePath}highlight\\.js(?:[\\/]|$)`);

// base: "./" so built asset URLs are relative. Wails serves the embedded dist from
// the app root over the wails:// scheme, where absolute "/assets/..." URLs 404.
export default defineConfig({
  // errorRecovery tells lightningcss to skip unparseable rules instead of
  // failing the whole build. Vite 8 + lightningcss 1.32.0 can reject valid
  // @keyframes in concatenated CSS bundles (heartbeat.css + styles.css).
  css: {
    lightningcss: { errorRecovery: true },
  },
  plugins: [react(), stripCrossorigin(), archiveHiddenSourcemaps(commit, channel, dirty), keepDistPlaceholder()],
  base: "./",
  define: { __BUILD_COMMIT__: JSON.stringify(commit), __BUILD_CHANNEL__: JSON.stringify(channel) },
  resolve: {
    alias: {
      // decode-named-character-reference (micromark/remark dependency) ships a
      // browser condition (index.dom.js) that calls document.createElement at
      // module scope. That explodes inside markdown.worker.ts (WorkerGlobalScope
      // has no document), killing the off-main-thread parse on first use. The
      // default entry is DOM-free and works in both window and worker, so pin
      // it for every bundle. The package is a direct devDependency so this
      // resolve works under pnpm's non-hoisted layout.
      "decode-named-character-reference": createRequire(import.meta.url).resolve("decode-named-character-reference"),
      // hast-util-from-html-isomorphic (rehype-katex dependency) has the same
      // shape: its browser entry constructs a DOMParser at module scope, which
      // WorkerGlobalScope lacks. Pin the isomorphic default (parse5) entry.
      "hast-util-from-html-isomorphic": createRequire(import.meta.url).resolve("hast-util-from-html-isomorphic"),
    },
  },
  build: {
    outDir: "dist",
    emptyOutDir: true,
    sourcemap: "hidden",
    target: "es2021",
    // Use terser for smaller output (esbuild is faster to build but produces
    // larger bundles). Disabled for dev builds via the default.
    minify: "terser",
    terserOptions: {
      compress: {
        // Keep warn/error so crash breadcrumbs still capture them; drop the noise.
        drop_console: ["log", "debug", "info", "trace"],
        passes: 2,
      },
      // Preserve names so minified crash stacks stay readable.
      keep_classnames: true,
      keep_fnames: true,
    },
    rolldownOptions: {
      output: {
        // Manual chunk splitting: keep the heavy markdown/math/code pipeline
        // in a separate chunk so it can be cached independently from the
        // app shell. The vendor chunk splits react+react-dom (stable, rarely
        // changes) from the markdown stack (changes more often).
        codeSplitting: {
          groups: [
            { name: "vendor-react", test: vendorReact },
            { name: "vendor-markdown", test: vendorMarkdown },
            { name: "vendor-highlight", test: vendorHighlight },
          ],
        },
      },
    },
    // Raise the warning limit — the markdown vendor chunk is legitimately large
    // (katex alone is ~300KB). The manual split ensures it's cached separately.
    chunkSizeWarningLimit: 600,
  },
  server: {
    // Bind IPv4 — unset host listens on ::1, and the Wails dev proxy's [::1]
    // dial fails on Windows hosts where IPv6 loopback is filtered.
    host: "127.0.0.1",
    port: devPort,
    strictPort: true,
    fs: {
      // Browser-dev theme mocks use the same embedded source assets as Wails.
      // Keep the allow-list narrow while retaining Vite's workspace root.
      allow: [searchForWorkspaceRoot(configDir), resolve(configDir, "../themes/official")],
    },
  },
});
