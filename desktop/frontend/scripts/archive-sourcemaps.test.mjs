import assert from "node:assert/strict";
import * as fs from "node:fs/promises";
import { createHash } from "node:crypto";
import { tmpdir } from "node:os";
import { basename, join } from "node:path";
import test from "node:test";
import { archiveSourcemaps } from "./archive-sourcemaps.mjs";

const STORE = ".reasonix-sourcemaps-v1";
const digest = data => createHash("sha256").update(data).digest("hex");
const exists = async path => fs.lstat(path).then(() => true, error => { if (error.code === "ENOENT") return false; throw error; });
const defer = () => { let resolve; const promise = new Promise(done => { resolve = done; }); return { promise, resolve }; };

async function fixture(t) {
  const root = await fs.realpath(await fs.mkdtemp(join(tmpdir(), "reasonix-sourcemap-unit-")));
  t.after(() => fs.rm(root, { recursive: true, force: true }));
  let tick = 0;
  const archiveRoot = join(root, "archive");
  const io = { ...fs, writeFile: async (path, data, options) => {
    // Give publications a deterministic clock, including parallel publishers.
    if (basename(path) === "manifest.json" || basename(path).startsWith(".manifest-")) {
      const manifest = JSON.parse(String(data));
      manifest.archivedAt = new Date(Date.UTC(2026, 0, 1, 0, 0, tick++)).toISOString();
      data = JSON.stringify(manifest, null, 2) + "\n";
    }
    return fs.writeFile(path, data, options);
  } };
  async function dist(label) {
    const path = join(root, "dist-" + label);
    await fs.mkdir(join(path, "assets"), { recursive: true });
    await fs.writeFile(join(path, "assets/a.js.map"), "map-a:" + label);
    await fs.writeFile(join(path, "assets/b.js.map"), "map-b:" + label);
    await fs.writeFile(join(path, "index.html"), "unchanged application document");
    return path;
  }
  async function publish(label, options = {}) {
    const distDir = await dist(label);
    return archiveSourcemaps({ distDir, archiveRoot, commit: "abcdef123", channel: "stable", dirty: true, io, ...options });
  }
  return { root, archiveRoot, io, dist, publish };
}

async function generations(archiveRoot, commit) {
  return fs.readdir(join(archiveRoot, commit, STORE)).then(entries => entries.filter(name => name.startsWith("g-")), error => {
    if (error.code === "ENOENT") return []; throw error;
  });
}

async function assertDist(dist, label) {
  assert.equal(await fs.readFile(join(dist, "assets/a.js.map"), "utf8"), "map-a:" + label);
  assert.equal(await fs.readFile(join(dist, "assets/b.js.map"), "utf8"), "map-b:" + label);
}

test("copies across the archive boundary, verifies an exact manifest, and publishes before removing dist", async t => {
  const f = await fixture(t);
  const distDir = await f.dist("copy");
  const renames = [], copies = [];
  const io = { ...f.io,
    rename: async (from, to) => {
      // Moving a source map across volumes would fail with EXDEV. Only the
      // private destination-volume directory may be renamed by this code.
      if (!from.startsWith(f.archiveRoot) || !to.startsWith(f.archiveRoot)) throw Object.assign(new Error("cross-device rename"), { code: "EXDEV" });
      renames.push([from, to]); return fs.rename(from, to);
    },
    copyFile: async (...args) => { copies.push(args.slice(0, 2)); return fs.copyFile(...args); },
    unlink: async path => {
      if (path.startsWith(distDir)) {
        const dirs = await generations(f.archiveRoot, "abcdef123");
        assert.equal(dirs.length, 1);
        const published = join(f.archiveRoot, "abcdef123", STORE, dirs[0]);
        const manifest = JSON.parse(await fs.readFile(join(published, "manifest.json"), "utf8"));
        assert.equal(manifest.owner, "reasonix-sourcemaps");
        for (const file of manifest.files) assert.equal(digest(await fs.readFile(join(published, file.path))), file.sha256);
      }
      return fs.unlink(path);
    },
  };
  const result = await archiveSourcemaps({ distDir, archiveRoot: f.archiveRoot, commit: "abcdef123", io });
  assert.equal(renames.length, 2);
  assert.equal(copies.length, 2);
  assert.equal(result.files.length, 2);
  const manifest = JSON.parse(await fs.readFile(join(result.generation, "manifest.json"), "utf8"));
  assert.equal(manifest.schemaVersion, 1);
  assert.equal(manifest.commit, "abcdef123");
  assert.equal(manifest.generation, basename(result.generation));
  assert.deepEqual(manifest.files.map(file => file.path), ["assets/a.js.map", "assets/b.js.map"]);
  for (const file of manifest.files) {
    const bytes = await fs.readFile(join(result.generation, file.path));
    assert.equal(file.sha256, digest(bytes)); assert.equal(file.size, bytes.length);
  }
  assert.equal(await exists(join(distDir, "assets/a.js.map")), false);
  assert.equal(await exists(join(distDir, "assets/b.js.map")), false);
  assert.equal(await fs.readFile(join(distDir, "index.html"), "utf8"), "unchanged application document");
  assert.equal(await exists(join(result.generation, ".publishing")), false);
});

test("retains the latest two generations and the latest two dirty builds", async t => {
  const f = await fixture(t);
  const dirty = [];
  for (let i = 0; i < 4; i++) dirty.push(await f.publish("dirty-" + i));
  assert.deepEqual((await generations(f.archiveRoot, "abcdef123")).sort(), dirty.slice(-2).map(r => basename(r.generation)).sort());
  const clean = [];
  for (let i = 0; i < 3; i++) clean.push(await f.publish("clean-" + i, { dirty: false }));
  assert.deepEqual((await generations(f.archiveRoot, "abcdef123")).sort(), [...dirty.slice(-2), ...clean.slice(-2)].map(r => basename(r.generation)).sort());
});

test("bounds new managed commits to five without touching flat legacy archives", async t => {
  const f = await fixture(t);
  const legacy = join(f.archiveRoot, "0000001");
  await fs.mkdir(legacy, { recursive: true });
  const oldManifest = '{"commit":"0000001","archivedAt":"2025-01-01"}\n';
  await fs.writeFile(join(legacy, "manifest.json"), oldManifest);
  await fs.writeFile(join(legacy, "assets__old.js.map"), "legacy map");
  for (let i = 1; i <= 7; i++) await f.publish("commit-" + i, { commit: String(i).padStart(7, "0") });
  const retained = [];
  for (let i = 1; i <= 7; i++) if ((await generations(f.archiveRoot, String(i).padStart(7, "0"))).length) retained.push(i);
  assert.deepEqual(retained, [3, 4, 5, 6, 7]);
  assert.equal(await fs.readFile(join(legacy, "manifest.json"), "utf8"), oldManifest);
  assert.equal(await fs.readFile(join(legacy, "assets__old.js.map"), "utf8"), "legacy map");
});

test("preserves unknown generations, extra files, symlinks and another publisher's stages", async t => {
  const f = await fixture(t);
  const first = await f.publish("unknown-extra");
  await fs.writeFile(join(first.generation, "keep-notes.txt"), "not owned by the archiver");
  const store = join(f.archiveRoot, "abcdef123", STORE);
  const foreign = join(store, "g-1000000000000-00000000-0000-0000-0000-000000000000");
  await fs.mkdir(foreign); await fs.writeFile(join(foreign, "manifest.json"), '{"schemaVersion":999,"owner":"someone-else"}');
  const stage = join(store, ".stage-other-process"); await fs.mkdir(stage); await fs.writeFile(join(stage, "active.map"), "in progress");
  const outside = join(f.root, "outside"); await fs.mkdir(outside); await fs.writeFile(join(outside, "keep.map"), "keep");
  const link = join(store, "g-1000000000000-11111111-1111-1111-1111-111111111111"); await fs.symlink(outside, link, "dir");
  for (let i = 0; i < 4; i++) await f.publish("prune-" + i);
  assert.equal(await fs.readFile(join(first.generation, "keep-notes.txt"), "utf8"), "not owned by the archiver");
  assert.equal(await exists(foreign), true);
  assert.equal(await fs.readFile(join(stage, "active.map"), "utf8"), "in progress");
  assert.equal(await fs.readFile(join(link, "keep.map"), "utf8"), "keep");
});

test("copy and publication failures preserve every dist map and remove only the call's own stage", async t => {
  for (const phase of ["copy", "publish", "corrupt-copy"]) await t.test(phase, async t => {
    const f = await fixture(t); const distDir = await f.dist(phase);
    const store = join(f.archiveRoot, "abcdef123", STORE); await fs.mkdir(store, { recursive: true });
    const foreign = join(store, ".stage-untouched"); await fs.mkdir(foreign);
    const io = { ...f.io,
      copyFile: async (from, to, flags) => {
        await fs.copyFile(from, to, flags);
        if (basename(from) === "b.js.map" && phase === "copy") throw Object.assign(new Error("injected copy failure"), { code: "EIO" });
        if (basename(from) === "b.js.map" && phase === "corrupt-copy") await fs.writeFile(to, "corrupted destination");
      },
      rename: async (...args) => {
        if (phase === "publish") throw Object.assign(new Error("injected publish failure"), { code: "EIO" });
        return fs.rename(...args);
      },
    };
    await assert.rejects(archiveSourcemaps({ distDir, archiveRoot: f.archiveRoot, commit: "abcdef123", io }));
    await assertDist(distDir, phase);
    assert.deepEqual(await fs.readdir(store), [".stage-untouched"]);
  });
});

test("dist cleanup failure restores maps already removed from the published copy", async t => {
  const f = await fixture(t); const distDir = await f.dist("unlink-fail");
  const io = { ...f.io, unlink: async path => {
    if (path === join(distDir, "assets/b.js.map")) throw Object.assign(new Error("injected unlink failure"), { code: "EIO" });
    return fs.unlink(path);
  } };
  await assert.rejects(archiveSourcemaps({ distDir, archiveRoot: f.archiveRoot, commit: "abcdef123", io }), /unlink failure/);
  await assertDist(distDir, "unlink-fail");
  const dirs = await generations(f.archiveRoot, "abcdef123"); assert.equal(dirs.length, 1);
  assert.equal(await exists(join(f.archiveRoot, "abcdef123", STORE, dirs[0], ".publishing")), true, "failed cleanup backup remains protected from retention");
});

test("refuses unsafe commit paths and archive child symlinks while supporting an explicit external archive-root link", async t => {
  const f = await fixture(t); const distDir = await f.dist("safe");
  for (const commit of ["../escape", "../../outside", "a/b", "a\\b", ".", "", "/tmp/escape", "ABC..123", "a".repeat(65)]) {
    await assert.rejects(archiveSourcemaps({ distDir, archiveRoot: f.archiveRoot, commit }), /Invalid sourcemap build commit/);
  }
  assert.equal(await exists(f.archiveRoot), false); await assertDist(distDir, "safe");
  const outside = join(f.root, "external-store"); await fs.mkdir(outside);
  await fs.mkdir(f.archiveRoot); await fs.symlink(outside, join(f.archiveRoot, "abcdef123"), "dir");
  await assert.rejects(archiveSourcemaps({ distDir, archiveRoot: f.archiveRoot, commit: "abcdef123" }), /Unsafe sourcemap archive directory/);
  assert.deepEqual(await fs.readdir(outside), []); await assertDist(distDir, "safe");
  const linkedRoot = join(f.root, "explicit-root-link"); await fs.symlink(outside, linkedRoot, "dir");
  const result = await archiveSourcemaps({ distDir, archiveRoot: linkedRoot, commit: "abcdef123", io: f.io });
  assert.ok(result.generation.startsWith(outside));
});

test("concurrent publications neither sweep active stages nor remove a publishing generation", async t => {
  const f = await fixture(t); const copying = defer(), releaseCopy = defer();
  const slowDist = await f.dist("slow-stage");
  const slowIO = { ...f.io, copyFile: async (...args) => {
    await fs.copyFile(...args);
    if (basename(args[0]) === "a.js.map") { copying.resolve(); await releaseCopy.promise; }
  } };
  const slow = archiveSourcemaps({ distDir: slowDist, archiveRoot: f.archiveRoot, commit: "abcdef123", io: slowIO });
  await copying.promise;
  const store = join(f.archiveRoot, "abcdef123", STORE);
  const stage = (await fs.readdir(store)).find(name => name.startsWith(".stage-")); assert.ok(stage);
  await Promise.all(Array.from({ length: 4 }, (_, i) => f.publish("parallel-" + i)));
  assert.equal(await exists(join(store, stage, "assets/a.js.map")), true);
  releaseCopy.resolve(); await slow;
  assert.equal((await generations(f.archiveRoot, "abcdef123")).length, 2);

  const publishedGate = defer(), releasePublished = defer(); let publishedPath;
  const activeDist = await f.dist("slow-publication");
  const activeIO = { ...f.io, rename: async (from, to) => {
    await fs.rename(from, to);
    if (basename(from).startsWith(".stage-")) { publishedPath = to; publishedGate.resolve(); await releasePublished.promise; }
  } };
  const active = archiveSourcemaps({ distDir: activeDist, archiveRoot: f.archiveRoot, commit: "1234567", io: activeIO });
  await publishedGate.promise;
  for (let i = 1; i <= 7; i++) await f.publish("other-" + i, { commit: String(i).padStart(7, "0") });
  assert.equal(await exists(join(publishedPath, ".publishing")), true);
  assert.equal(await exists(join(activeDist, "assets/a.js.map")), true);
  releasePublished.resolve(); const completedActive = await active;
  assert.equal(await exists(completedActive.generation), true, "slow publisher retains its just-completed archive");
  const counts = await Promise.all(["abcdef123", "1234567", ...Array.from({ length: 7 }, (_, i) => String(i + 1).padStart(7, "0"))].map(async commit => (await generations(f.archiveRoot, commit)).length > 0));
  assert.equal(counts.filter(Boolean).length, 5);
});

test("a build with no maps creates no archive", async t => {
  const f = await fixture(t); const distDir = join(f.root, "empty-dist"); await fs.mkdir(distDir);
  const result = await archiveSourcemaps({ distDir, archiveRoot: f.archiveRoot, commit: "dev" });
  assert.equal(result.generation, null); assert.equal(await exists(f.archiveRoot), false);
});

test("bounded copy workers settle before failed-stage cleanup", async t => {
  const f = await fixture(t); const distDir = await f.dist("batch-fail");
  let active = 0, peak = 0, removedWhileActive = false;
  const io = { ...f.io,
    copyFile: async (...args) => {
      active++; peak = Math.max(peak, active);
      try {
        await fs.copyFile(...args);
        if (basename(args[0]) === "b.js.map") throw new Error("batch failure");
      } finally { active--; }
    },
    rm: async (...args) => { if (active) removedWhileActive = true; return fs.rm(...args); },
  };
  await assert.rejects(archiveSourcemaps({ distDir, archiveRoot: f.archiveRoot, commit: "abcdef123", io }), /batch failure/);
  assert.ok(peak > 1 && peak <= 4); assert.equal(active, 0); assert.equal(removedWhileActive, false);
  await assertDist(distDir, "batch-fail");
});

test("source mutation after publishing preserves the replacement and protects the archive", async t => {
  const f = await fixture(t); const distDir = await f.dist("changed"); let published;
  const io = { ...f.io, rename: async (from, to) => {
    await fs.rename(from, to);
    if (basename(from).startsWith(".stage-")) {
      published = to; await fs.writeFile(join(distDir, "assets/a.js.map"), "newer map bytes");
    }
  } };
  await assert.rejects(archiveSourcemaps({ distDir, archiveRoot: f.archiveRoot, commit: "abcdef123", io }), /changed before dist cleanup/);
  assert.equal(await fs.readFile(join(distDir, "assets/a.js.map"), "utf8"), "newer map bytes");
  assert.equal(await exists(join(published, ".publishing")), true);
});

test("Vite captures clean source identity before emptyOutDir removes the tracked placeholder", async t => {
  const f = await fixture(t);
  const frontend = join(f.root, "frontend"); await fs.mkdir(join(frontend, "scripts"), { recursive: true });
  await fs.mkdir(join(frontend, "dist/assets"), { recursive: true });
  await fs.writeFile(join(frontend, "dist/.gitkeep"), "\n");
  await fs.writeFile(join(frontend, "package.json"), '{"type":"module"}\n');
  await fs.writeFile(join(frontend, ".gitignore"), "node_modules\ndist/*\n!dist/.gitkeep\nsourcemaps/\n");
  const { fileURLToPath, pathToFileURL } = await import("node:url");
  await fs.symlink(fileURLToPath(new URL("../node_modules", import.meta.url)), join(frontend, "node_modules"), "dir");
  for (const name of ["archive-sourcemaps.mjs", "archive-sourcemaps.d.mts"]) await fs.copyFile(fileURLToPath(new URL(name, import.meta.url)), join(frontend, "scripts", name));
  await fs.copyFile(fileURLToPath(new URL("../vite.config.ts", import.meta.url)), join(frontend, "vite.config.ts"));
  const { execFileSync } = await import("node:child_process");
  const git = (...args) => execFileSync("git", ["-C", frontend, ...args], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  git("init", "-q"); git("add", ".");
  git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture");
  assert.equal(git("status", "--porcelain").trim(), "");
  const env = {};
  for (const key of ["REASONIX_PREVIEW_DIRTY", "REASONIX_COMMIT"]) {
    env[key] = process.env[key]; delete process.env[key];
  }
  t.after(() => { for (const [key, value] of Object.entries(env)) { if (value === undefined) delete process.env[key]; else process.env[key] = value; } });
  const { default: config } = await import(pathToFileURL(join(frontend, "vite.config.ts")).href);
  // Exercise only the config's archiving hook with tiny maps. No production
  // transform or application build runs in this regression.
  await fs.unlink(join(frontend, "dist/.gitkeep"));
  await fs.writeFile(join(frontend, "dist/assets/client.js.map"), "fixture map");
  assert.match(git("status", "--porcelain"), /D dist\/\.gitkeep/);
  const plugin = config.plugins.flat(Infinity).find(plugin => plugin?.name === "archive-hidden-sourcemaps");
  assert.ok(plugin);
  await plugin.closeBundle.call({ warn: message => { throw new Error(message); } });
  const commit = git("rev-parse", "--short", "HEAD").trim();
  const saved = await generations(join(frontend, "sourcemaps"), commit);
  assert.equal(saved.length, 1);
  const manifest = JSON.parse(await fs.readFile(join(frontend, "sourcemaps", commit, STORE, saved[0], "manifest.json"), "utf8"));
  assert.equal(manifest.dirty, false, "Vite output cleanup must not reclassify a clean source build as dirty");
});
