import { createHash, randomUUID } from "node:crypto";
import { spawnSync } from "node:child_process";
import { createReadStream } from "node:fs";
import { mkdir, readdir, lstat, rename, writeFile } from "node:fs/promises";
import { join, relative } from "node:path";

export async function fileDigest(path) {
  const hash = createHash("sha256");
  for await (const chunk of createReadStream(path)) hash.update(chunk);
  return hash.digest("hex");
}

export function sourceIdentity(root) {
  const git = args => {
    const result = spawnSync("git", args, { cwd: root, encoding: "utf8", maxBuffer: 32 << 20 });
    if (result.error || result.status !== 0) throw new Error("Cannot establish build source identity");
    return result.stdout;
  };
  const commit = git(["rev-parse", "HEAD"]).trim();
  const status = git(["status", "--porcelain", "--untracked-files=normal"]);
  const diff = git(["diff", "HEAD", "--binary"]);
  // Hash untracked, nonignored source files too. Store no source contents in
  // the receipt; Git's normal ignore rules exclude local credentials/caches.
  const untracked = git(["ls-files", "--others", "--exclude-standard", "-z"]).split("\0").filter(Boolean);
  return { commit, dirty: Boolean(status), status, diffSha256: createHash("sha256").update(diff).digest("hex"), untracked };
}

export async function freezeSource(root) {
  const source = sourceIdentity(root);
  const files = [];
  for (const path of source.untracked) {
    const stat = await lstat(join(root, path));
    if (!stat.isFile()) throw new Error("Untracked build sources must be regular files");
    files.push({ path, sha256: await fileDigest(join(root, path)) });
  }
  delete source.untracked;
  return { ...source, untracked: files };
}

// Snapshot before and after packaging. Reproducible archives may preserve an
// old mtime; filesystem identity and content still distinguish a new output.
export async function snapshotBuildArtifacts(directory) {
  const files = [];
  async function visit(parent) {
    let entries;
    try { entries = await readdir(parent, { withFileTypes: true }); }
    catch (error) { if (error.code === "ENOENT") return; throw error; }
    for (const entry of entries) {
      if (entry.isSymbolicLink()) continue;
      const path = join(parent, entry.name);
      if (entry.isDirectory()) await visit(path);
      else if (entry.isFile() && /\.(?:dmg|exe|msi|AppImage|deb|rpm|appimage|sig|gz)$/i.test(entry.name)) {
        const stat = await lstat(path);
        files.push({ path: relative(directory, path), bytes: stat.size, sha256: await fileDigest(path), mtimeMs: stat.mtimeMs, ctimeMs: stat.ctimeMs, ino: stat.ino });
      }
    }
  }
  await visit(directory);
  return files.sort((a, b) => a.path.localeCompare(b.path));
}

export async function collectBuildArtifacts(directory, startedAt, before) {
  const previous = new Map((before || []).map(file => [file.path, file]));
  return (await snapshotBuildArtifacts(directory))
    .filter(file => before ? JSON.stringify(previous.get(file.path)) !== JSON.stringify(file) : file.mtimeMs >= startedAt)
    .map(({path, bytes, sha256}) => ({path, bytes, sha256}));
}

export async function writeBuildReceipt(directory, receipt) {
  await mkdir(directory, { recursive: true });
  const name = `build-${receipt.id}.json`;
  const stage = join(directory, `.${name}-${randomUUID()}.tmp`);
  await writeFile(stage, JSON.stringify(receipt, null, 2) + "\n", { mode: 0o600, flag: "wx" });
  await rename(stage, join(directory, name));
  return join(directory, name);
}

export function runBuildPhase(receipt, phase, command, args, options, runner = spawnSync) {
  const started = performance.now();
  const row = { phase, status: "running", startedAt: new Date().toISOString() };
  receipt.phases.push(row);
  try {
    const result = typeof command === "function" ? command() : runner(command, args, options);
    row.exitCode = result.status;
    row.status = result.error || result.status !== 0 ? "failed" : "passed";
    if (result.error) throw result.error;
    if (result.status !== 0) throw new Error(`${phase} failed (exit ${result.status ?? "signal"})`);
    return result;
  } catch (error) { row.status = "failed"; throw error; }
  finally { row.elapsedMs = Math.round(performance.now() - started); }
}
