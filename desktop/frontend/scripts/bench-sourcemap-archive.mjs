import assert from "node:assert/strict";
import * as fs from "node:fs/promises";
import { createHash } from "node:crypto";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { archiveSourcemaps } from "./archive-sourcemaps.mjs";

const [baselinePath, generationPath, reportPath] = process.argv.slice(2);
assert(baselinePath && generationPath && reportPath,
  "Usage: node bench-sourcemap-archive.mjs BASELINE_MODULE SOURCE_GENERATION REPORT_JSON");
const hash = bytes => createHash("sha256").update(bytes).digest("hex");
const generation = await fs.realpath(generationPath);
const manifest = JSON.parse(await fs.readFile(join(generation, "manifest.json"), "utf8"));
assert.equal(manifest.owner, "reasonix-sourcemaps");
assert(manifest.files.length > 0 && manifest.files.length <= 20_000);
for (const file of manifest.files) {
  assert(typeof file.path === "string" && file.path.endsWith(".map") && !file.path.includes("\\")
    && file.path.split("/").every(part => part && part !== "." && part !== ".."));
  const path = join(generation, file.path), stat = await fs.lstat(path);
  assert(stat.isFile() && !stat.isSymbolicLink() && stat.size === file.size);
  assert.equal(hash(await fs.readFile(path)), file.sha256);
}
const baseline = (await import(pathToFileURL(resolve(baselinePath)).href)).archiveSourcemaps;
const scratch = await fs.mkdtemp(join(tmpdir(), "reasonix-sourcemap-abba-"));
const report = { format: "reasonix-sourcemap-benchmark-v1", sourceGeneration: generation,
  files: manifest.files.length, bytes: manifest.files.reduce((n, file) => n + file.size, 0),
  baselineSha256: hash(await fs.readFile(baselinePath)),
  candidateSha256: hash(await fs.readFile(fileURLToPath(new URL("archive-sourcemaps.mjs", import.meta.url)))),
  note: "ABBA on separate fixtures on the same volume. Includes 379 empty legacy commit directories. Does not flush OS/device caches or measure compilation.", samples: [] };
try {
  for (const [index, kind] of ["baseline", "candidate", "candidate", "baseline"].entries()) {
    const root = join(scratch, String(index)), dist = join(root, "dist"), archive = join(root, "archive");
    await fs.mkdir(archive, { recursive: true });
    for (let n = 0; n < 379; n++) await fs.mkdir(join(archive, n.toString(16).padStart(12, "0")));
    for (const file of manifest.files) {
      const target = join(dist, file.path); await fs.mkdir(dirname(target), { recursive: true });
      await fs.copyFile(join(generation, file.path), target);
    }
    const started = performance.now();
    const result = await (kind === "baseline" ? baseline : archiveSourcemaps)({ distDir: dist, archiveRoot: archive, commit: "abcdef123", dirty: true });
    const ms = performance.now() - started;
    assert.equal(result.files.length, manifest.files.length);
    assert.equal(result.warnings.length, 0);
    for (const file of result.files) {
      assert.equal(hash(await fs.readFile(join(result.generation, file.path))), file.sha256);
      await assert.rejects(fs.lstat(join(dist, file.path)), { code: "ENOENT" });
    }
    const sample = { kind, ms, timings: result.timings };
    report.samples.push(sample); console.log(JSON.stringify(sample));
    await fs.rm(root, { recursive: true });
  }
  const average = kind => { const rows = report.samples.filter(s => s.kind === kind); return rows.reduce((n, s) => n + s.ms, 0) / rows.length; };
  report.baselineAverageMs = average("baseline"); report.candidateAverageMs = average("candidate");
  report.reductionPercent = (1 - report.candidateAverageMs / report.baselineAverageMs) * 100;
  report.status = "passed";
} catch (error) { report.status = "failed"; report.error = error.stack; throw error; }
finally {
  await fs.mkdir(dirname(resolve(reportPath)), { recursive: true });
  await fs.writeFile(reportPath, JSON.stringify(report, null, 2) + "\n");
  await fs.rm(scratch, { recursive: true });
}
console.log(JSON.stringify({ baselineAverageMs: report.baselineAverageMs, candidateAverageMs: report.candidateAverageMs, reductionPercent: report.reductionPercent }));
