import * as filesystem from "node:fs/promises";
import { constants } from "node:fs";
import { createHash, randomUUID } from "node:crypto";
import { dirname, isAbsolute, join, relative, resolve, sep } from "node:path";

const OWNER = "reasonix-sourcemaps";
const SCHEMA = 1;
const STORE = ".reasonix-sourcemaps-v1";
const ACTIVE = ".publishing";
const COMMIT = /^(?:[a-f0-9]{7,64}|dev)$/i;
const GENERATION = /^g-\d{13}-[a-f0-9-]{36}$/;
const hash = data => createHash("sha256").update(data).digest("hex");
const missing = error => error?.code === "ENOENT";

function mapPath(value) {
  return typeof value === "string" && value.endsWith(".map") && !value.includes("\\")
    && !value.includes("\0") && !isAbsolute(value)
    && value.split("/").every(part => part && part !== "." && part !== "..");
}

async function safeDirectory(io, parent, name) {
  const path = join(parent, name);
  await io.mkdir(path).catch(error => { if (error.code !== "EEXIST") throw error; });
  const stat = await io.lstat(path);
  if (!stat.isDirectory() || stat.isSymbolicLink()) throw new Error(`Unsafe sourcemap archive directory: ${path}`);
  return path;
}

async function collectMaps(io, root, directory = root, depth = 0) {
  if (depth > 32) throw new Error("Sourcemap directory nesting exceeds the archive limit");
  const result = [];
  for (const entry of await io.readdir(directory, { withFileTypes: true })) {
    const path = join(directory, entry.name);
    if (entry.isDirectory()) result.push(...await collectMaps(io, root, path, depth + 1));
    else if (entry.name.endsWith(".map")) {
      if (!entry.isFile() || entry.isSymbolicLink()) throw new Error("Sourcemap source must be a regular file");
      const name = relative(root, path).split(sep).join("/");
      if (!mapPath(name)) throw new Error("Unsafe sourcemap source path");
      result.push({ path, name });
    }
  }
  return result.sort((a, b) => a.name.localeCompare(b.name));
}

async function readSource(io, path) {
  const file = await io.open(path, constants.O_RDONLY | (constants.O_NOFOLLOW || 0));
  try {
    const before = await file.stat();
    if (!before.isFile()) throw new Error("Sourcemap source must be a regular file");
    const data = await file.readFile();
    const after = await file.stat();
    if (data.byteLength !== before.size || before.size !== after.size || before.mtimeMs !== after.mtimeMs || before.ctimeMs !== after.ctimeMs) {
      throw new Error("Sourcemap source changed while reading");
    }
    return { data, dev: before.dev, ino: before.ino, size: before.size, mtimeMs: before.mtimeMs, ctimeMs: before.ctimeMs };
  } finally { await file.close(); }
}

async function unchanged(io, entry) {
  const current = await readSource(io, entry.path);
  return current.dev === entry.dev && current.ino === entry.ino && current.size === entry.size
    && current.mtimeMs === entry.mtimeMs && current.ctimeMs === entry.ctimeMs
    && hash(current.data) === entry.sha256;
}

async function sameSourceMetadata(io, entry) {
  const stat = await io.lstat(entry.path);
  return stat.isFile() && !stat.isSymbolicLink() && stat.dev === entry.dev && stat.ino === entry.ino
    && stat.size === entry.size && stat.mtimeMs === entry.mtimeMs && stat.ctimeMs === entry.ctimeMs;
}

function ownedManifest(value, commit, generation) {
  return value?.owner === OWNER && value.schemaVersion === SCHEMA && value.commit === commit
    && value.generation === generation && typeof value.dirty === "boolean"
    && typeof value.archivedAt === "string" && Number.isFinite(Date.parse(value.archivedAt))
    && Array.isArray(value.files) && value.files.length > 0 && value.files.length <= 20_000
    && value.files.every(file => mapPath(file.path) && /^[a-f0-9]{64}$/.test(file.sha256)
      && Number.isSafeInteger(file.size) && file.size >= 0)
    && new Set(value.files.map(file => file.path)).size === value.files.length;
}

// Treat unknown files, symlinks, incomplete generations and all flat legacy
// archives as unowned. Retention never guesses ownership from a directory name.
async function inspectGeneration(io, directory, commit, generation) {
  try {
    const stat = await io.lstat(directory);
    if (!stat.isDirectory() || stat.isSymbolicLink()) return null;
    try { await io.lstat(join(directory, ACTIVE)); return null; } catch (error) { if (!missing(error)) throw error; }
    const manifestPath = join(directory, "manifest.json");
    const manifestStat = await io.lstat(manifestPath);
    if (!manifestStat.isFile() || manifestStat.isSymbolicLink() || manifestStat.size > 4_000_000) return null;
    const manifest = JSON.parse(await io.readFile(manifestPath, "utf8"));
    if (!ownedManifest(manifest, commit, generation)) return null;
    const expected = new Set(["manifest.json", ...manifest.files.map(file => file.path)]);
    async function inventory(parent, prefix = "") {
      for (const entry of await io.readdir(parent, { withFileTypes: true })) {
        const name = prefix + entry.name;
        if (entry.isSymbolicLink()) return false;
        if (entry.isDirectory()) {
          if (![...expected].some(file => file.startsWith(name + "/")) || !await inventory(join(parent, entry.name), name + "/")) return false;
        } else if (!entry.isFile() || !expected.delete(name)) return false;
      }
      return true;
    }
    if (!await inventory(directory) || expected.size) return null;
    return { directory, commit, generation, archivedAt: manifest.archivedAt, dirty: manifest.dirty };
  } catch (error) {
    if (missing(error) || error instanceof SyntaxError) return null;
    throw error;
  }
}

async function managedGenerations(io, archiveRoot) {
  const records = [];
  for (const commitEntry of await io.readdir(archiveRoot, { withFileTypes: true })) {
    if (!COMMIT.test(commitEntry.name) || !commitEntry.isDirectory() || commitEntry.isSymbolicLink()) continue;
    const store = join(archiveRoot, commitEntry.name, STORE);
    let entries;
    try {
      const stat = await io.lstat(store);
      if (!stat.isDirectory() || stat.isSymbolicLink()) continue;
      entries = await io.readdir(store, { withFileTypes: true });
    } catch (error) { if (missing(error)) continue; throw error; }
    for (const entry of entries) {
      if (!GENERATION.test(entry.name) || !entry.isDirectory() || entry.isSymbolicLink()) continue;
      const record = await inspectGeneration(io, join(store, entry.name), commitEntry.name, entry.name);
      if (record) records.push(record);
    }
  }
  return records.sort((a, b) => b.archivedAt.localeCompare(a.archivedAt) || b.generation.localeCompare(a.generation));
}

async function prune(io, archiveRoot) {
  const records = await managedGenerations(io, archiveRoot);
  const commits = [...new Set(records.map(record => record.commit))].slice(0, 5);
  const keep = new Set();
  for (const commit of commits) {
    const generations = records.filter(record => record.commit === commit);
    for (const record of [...generations.slice(0, 2), ...generations.filter(record => record.dirty).slice(0, 2)]) keep.add(record.directory);
  }
  const removed = [];
  for (const record of records) {
    if (keep.has(record.directory)) continue;
    // Revalidate after choosing victims. Other publishers/pruners may have
    // completed meanwhile; never sweep stages or a publishing generation.
    if (!await inspectGeneration(io, record.directory, record.commit, record.generation)) continue;
    await io.rm(record.directory, { recursive: true, force: true });
    removed.push(record.directory);
  }
  return removed;
}

/** Copy an exact build's maps to a versioned archive, then remove dist copies.
 * The root may be an explicit symlink onto an external volume; child archive
 * directories may not be symlinks. Only new owned generations are pruned.
 */
export async function archiveSourcemaps({ distDir, archiveRoot, commit, channel = "stable", dirty = true, io = filesystem }) {
  const started = performance.now();
  const timings = {};
  if (typeof commit !== "string" || !COMMIT.test(commit)) throw new Error("Invalid sourcemap build commit");
  if (typeof dirty !== "boolean") throw new Error("Invalid sourcemap dirty-build flag");
  commit = commit.toLowerCase();
  const dist = await io.realpath(resolve(distDir));
  const maps = await collectMaps(io, dist);
  if (!maps.length) return { generation: null, files: [], removedGenerations: [], warnings: [] };
  if (maps.length > 20_000) throw new Error("Sourcemap file count exceeds the archive limit");
  await io.mkdir(resolve(archiveRoot), { recursive: true });
  const archive = await io.realpath(resolve(archiveRoot));
  if (archive === dist || archive.startsWith(dist + sep) || dist.startsWith(archive + sep)) throw new Error("Sourcemap archive and dist directories must be separate");
  const commitDirectory = await safeDirectory(io, archive, commit);
  const store = await safeDirectory(io, commitDirectory, STORE);
  const generation = `g-${Date.now()}-${randomUUID()}`;
  const stage = join(store, `.stage-${randomUUID()}`);
  const published = join(store, generation);
  const copied = [];
  const removedSources = [];
  let didPublish = false;
  await io.mkdir(stage);
  try {
    await io.writeFile(join(stage, ACTIVE), JSON.stringify({ owner: OWNER, generation, pid: process.pid }) + "\n", { flag: "wx", flush: true });
    const copyStarted = performance.now();
    // Bound outstanding I/O and buffers. Await every worker before handling a
    // failure, so stage cleanup cannot race a still-running copy or fsync.
    for (let index = 0; index < maps.length; index += 4) {
      const batch = await Promise.allSettled(maps.slice(index, index + 4).map(async entry => {
        const source = await readSource(io, entry.path);
        const sha256 = hash(source.data);
        const destination = join(stage, ...entry.name.split("/"));
        await io.mkdir(dirname(destination), { recursive: true });
        // copyFile works across volumes; only the final target-volume publish
        // uses rename. Verify copied bytes before deleting any dist map.
        await io.copyFile(entry.path, destination, constants.COPYFILE_EXCL);
        if (hash(await io.readFile(destination)) !== sha256) throw new Error("Sourcemap changed during archive copy");
        const file = await io.open(destination, "r");
        try { await file.sync(); } finally { await file.close(); }
        return { ...entry, ...source, data: undefined, sha256 };
      }));
      const failure = batch.find(result => result.status === "rejected");
      if (failure) throw failure.reason;
      copied.push(...batch.map(result => result.value));
    }
    timings.copyAndSyncMs = performance.now() - copyStarted;
    const manifest = {
      owner: OWNER, schemaVersion: SCHEMA, commit, generation, channel, dirty,
      archivedAt: new Date().toISOString(),
      files: copied.map(file => ({ path: file.name, size: file.size, sha256: file.sha256 })),
    };
    const serialize = () => {
      const text = JSON.stringify(manifest, null, 2) + "\n";
      if (Buffer.byteLength(text) > 4_000_000) throw new Error("Sourcemap manifest exceeds the archive limit");
      return text;
    };
    await io.writeFile(join(stage, "manifest.json"), serialize(), { flag: "wx", flush: true });
    await io.rename(stage, published);
    didPublish = true;
    const cleanupStarted = performance.now();
    for (const entry of copied) {
      if (!await sameSourceMetadata(io, entry)) throw new Error("Sourcemap source changed before dist cleanup");
    }
    for (const entry of copied) {
      if (!await unchanged(io, entry)) throw new Error("Sourcemap source changed during dist cleanup");
      await io.unlink(entry.path);
      removedSources.push(entry);
    }
    // Rank by completed publication, not stage creation. A slow publisher of
    // an older commit must not immediately prune its own only copy after other
    // commits finish while it is still protected by the publishing marker.
    manifest.archivedAt = new Date().toISOString();
    const completedManifest = join(published, `.manifest-${randomUUID()}`);
    await io.writeFile(completedManifest, serialize(), { flag: "wx", flush: true });
    await io.rename(completedManifest, join(published, "manifest.json"));
    await io.unlink(join(published, ACTIVE));
    timings.publishAndCleanupMs = performance.now() - cleanupStarted;
    const warnings = [];
    let removedGenerations = [];
    const retentionStarted = performance.now();
    try { removedGenerations = await prune(io, archive); }
    catch (error) { warnings.push(`Sourcemap archive saved; retention deferred: ${error.message}`); }
    timings.retentionMs = performance.now() - retentionStarted;
    timings.totalMs = performance.now() - started;
    return { generation: published, files: manifest.files, removedGenerations, warnings, timings };
  } catch (error) {
    if (didPublish) {
      // A cleanup failure must not silently leave dist partially stripped.
      // Never overwrite a newer build's replacement map when restoring.
      const restoreErrors = [];
      for (const entry of removedSources) {
        try { await io.copyFile(join(published, ...entry.name.split("/")), entry.path, constants.COPYFILE_EXCL); }
        catch (restoreError) { if (restoreError.code !== "EEXIST") restoreErrors.push(restoreError); }
      }
      if (restoreErrors.length) throw new AggregateError([error, ...restoreErrors], `Sourcemap cleanup failed; complete backup retained at ${published}`);
    }
    throw error;
  } finally {
    // The random stage is exclusively this call's. Concurrent/abandoned stages
    // and published generations are never removed by failure cleanup.
    if (!didPublish) await io.rm(stage, { recursive: true, force: true });
  }
}
