import { copyFileSync, existsSync, lstatSync, mkdirSync, readFileSync, realpathSync, renameSync, symlinkSync, writeFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { resolveBridgeGoToolchain, resolveBuildRunner, resolveBuildTarget, resolveBundleDirectory } from "./tauri-build-target.mjs";
import { resolveMacOSProductName, resolveRustPtyBuild, resolveRustPtyCargoCommand } from "./tauri-build-config.mjs";
import { lockedWorkerDependencies, writeRustPtyNotices } from "./tauri-build-pty-notices.mjs";
import { randomUUID } from "node:crypto";
import { collectBuildArtifacts, fileDigest, freezeSource, runBuildPhase, snapshotBuildArtifacts, writeBuildReceipt } from "./build-receipt.mjs";
import { desktopBuildEnvironment } from "../../scripts/build-storage.mjs";

const scriptDirectory = dirname(fileURLToPath(import.meta.url));
const repositoryRoot = resolve(scriptDirectory, "../../..");
const tauriDirectory = join(repositoryRoot, "desktop", "tauri");
const sidecarDirectory = join(tauriDirectory, "binaries");
const tauriBinary = join(
  repositoryRoot,
  "desktop",
  "frontend",
  "node_modules",
  "@tauri-apps", "cli", "tauri.js",
);

if (Number(process.versions.node.split(".")[0]) < 24) {
  throw new Error(`Node 24 or newer is required; found ${process.version}`);
}

const buildStartedAt = Date.now();
const receipt = { schemaVersion: 1, id: `${buildStartedAt}-${randomUUID()}`, startedAt: new Date(buildStartedAt).toISOString(), status: "running", node: process.version, platform: process.platform, phases: [], artifacts: [] };
let receiptDirectory = join(tauriDirectory, "target", "build-receipts");
let receiptBundleDirectory;
let receiptArtifactsBefore;
let receiptPlaceholder;
let receiptPlaceholderBytes;
try {
receipt.source = await freezeSource(repositoryRoot);
const buildEnvironment = { ...process.env, ...desktopBuildEnvironment(repositoryRoot) };
const currentGo = spawnSync("go", ["version"], { cwd: repositoryRoot, encoding: "utf8", env: buildEnvironment });
if (currentGo.error) throw currentGo.error;
if (currentGo.status !== 0) throw new Error("could not determine the Go toolchain (go version failed)");
const goToolchain = resolveBridgeGoToolchain(currentGo.stdout, readFileSync(join(repositoryRoot, "go.mod"), "utf8"));
receipt.goToolchain = goToolchain;

const hostTriple = spawnSync("rustc", ["--print", "host-tuple"], { encoding: "utf8", env: buildEnvironment });
if (hostTriple.error) throw hostTriple.error;
if (hostTriple.status !== 0 || !hostTriple.stdout.trim()) {
  throw new Error("could not determine the Rust host target triple");
}

const rawArguments = process.argv.slice(2);
if (rawArguments[0] === "--") rawArguments.shift();
const nativeTarget = hostTriple.stdout.trim();
const rustPtyArguments = resolveRustPtyBuild(rawArguments, process.platform, nativeTarget);
const bundleArguments = rustPtyArguments ?? rawArguments;
const { target: requestedTarget, windows: windowsBuild, extension, goEnv } = resolveBuildTarget(bundleArguments, nativeTarget);
const defaultRunner = resolveBuildRunner({ target: requestedTarget, windows: windowsBuild }, nativeTarget, process.platform);
const macOSBuild = requestedTarget.endsWith("-apple-darwin");
const bridgeBinary = join(
  sidecarDirectory,
  `reasonix-desktop-bridge-${requestedTarget}${extension}`,
);
mkdirSync(sidecarDirectory, { recursive: true });
if (rustPtyArguments) {
  const workerDirectory = join(repositoryRoot, "desktop", "terminal-runtime");
  const workerTarget = buildEnvironment.REASONIX_PTY_TARGET_DIR || join(workerDirectory, "target");
  const workerCargoArgs = ["--manifest-path", join(workerDirectory, "Cargo.toml"), "--locked", "--offline"];
  const workerMetadata = spawnSync("cargo", [
    "metadata", ...workerCargoArgs, "--format-version", "1", "--filter-platform", requestedTarget,
  ], { cwd: repositoryRoot, encoding: "utf8", env: buildEnvironment });
  if (workerMetadata.error) throw workerMetadata.error;
  if (workerMetadata.status !== 0) throw new Error(`Could not resolve locked PTY worker dependencies: ${workerMetadata.stderr.trim()}`);
  const dependencies = lockedWorkerDependencies(JSON.parse(workerMetadata.stdout));
  if (macOSBuild) {
    // The macOS pilot ships the Cua edition's existing notices. Their exact
    // crate coverage and target must match the locked worker dependencies.
    const noticesPath = join(repositoryRoot, "desktop", "cua-runtime", "generated-notices", "dependency-index.json");
    const notices = JSON.parse(readFileSync(noticesPath, "utf8"));
    if (notices.target !== requestedTarget) throw new Error("Build the Cua notices for the PTY pilot's macOS target first");
    const covered = new Set(notices.dependencies.map(({ name, version }) => `${name}@${version}`));
    for (const dependency of dependencies) {
      if (!covered.has(`${dependency.name}@${dependency.version}`)) {
        throw new Error(`Cua notices do not cover the PTY worker dependency ${dependency.name}@${dependency.version}`);
      }
    }
  } else {
    // Bundle resource paths stay canonical even when compilation caches move.
    writeRustPtyNotices(join(workerDirectory, "target", "generated-notices"), requestedTarget, dependencies);
  }
  const workerBuild = runBuildPhase(receipt, "rust-pty-worker", () => spawnSync("cargo", resolveRustPtyCargoCommand(windowsBuild, workerCargoArgs, workerTarget, requestedTarget, defaultRunner), {
    cwd: repositoryRoot, stdio: "inherit", env: buildEnvironment,
  }));
  if (workerBuild.error) throw workerBuild.error;
  if (workerBuild.status !== 0) throw new Error("PTY worker build failed");
  const workerBinary = join(workerTarget, requestedTarget, "release", `reasonix-terminal-runtime${extension}`);
  const worker = lstatSync(workerBinary);
  if (!worker.isFile() || (!windowsBuild && !(worker.mode & 0o111))) {
    throw new Error("Rust PTY pilot requires the exact executable worker for its target");
  }
  copyFileSync(
    workerBinary,
    join(sidecarDirectory, `reasonix-terminal-runtime-${requestedTarget}${extension}`),
  );
}
runBuildPhase(receipt, "test-types", () => spawnSync(process.execPath, [join(repositoryRoot, "desktop/frontend/node_modules/typescript/bin/tsc"), "--noEmit", "-p", "tsconfig.test.json"], { cwd: join(repositoryRoot, "desktop/frontend"), stdio: "inherit", env: buildEnvironment }));
runBuildPhase(receipt, "delivery-regression", () => spawnSync(process.execPath, [join(scriptDirectory, "run-delivery-hardening.mjs")], { cwd: repositoryRoot, stdio: "inherit", env: buildEnvironment }));
const bridgeBuild = runBuildPhase(receipt, "go-bridge", () => spawnSync("go", ["build", "-trimpath", "-o", bridgeBinary, "./cmd/reasonix-desktop-bridge"], {
  cwd: repositoryRoot,
  env: { ...buildEnvironment, ...goEnv, GOTOOLCHAIN: goToolchain },
  stdio: "inherit",
}));
if (bridgeBuild.error) throw bridgeBuild.error;
if (bridgeBuild.status !== 0) throw new Error("Go bridge build failed");

const sourceCommit = spawnSync("git", ["rev-parse", "--verify", "HEAD"], {
  cwd: repositoryRoot,
  encoding: "utf8",
});
const previewCommit = sourceCommit.status === 0 && /^[0-9a-f]{40,64}$/i.test(sourceCommit.stdout.trim())
  ? sourceCommit.stdout.trim()
  : "unknown";
const sourceStatus = spawnSync("git", ["status", "--porcelain", "--untracked-files=normal"], {
  cwd: repositoryRoot,
  encoding: "utf8",
});
const previewDirty = previewCommit !== "unknown" && (sourceStatus.status !== 0 || sourceStatus.stdout.trim() !== "");
console.log(`Preview source: ${previewCommit}${previewDirty ? " (uncommitted changes)" : ""}`);
// Vite empties dist before building. Keep the tracked placeholder so a local
// package build does not leave a clean source checkout marked as modified.
const frontendPlaceholder = join(repositoryRoot, "desktop", "frontend", "dist", ".gitkeep");
const placeholderBytes = existsSync(frontendPlaceholder) ? readFileSync(frontendPlaceholder) : null;
receiptPlaceholder = frontendPlaceholder; receiptPlaceholderBytes = placeholderBytes;
// Tauri must sign the app before bundling the DMG. Signing only the standalone
// .app after `tauri build` leaves the copy already sealed in the DMG invalid.
const macOSProductName = macOSBuild ? resolveMacOSProductName(tauriDirectory, bundleArguments) : null;
const adHocMacOSBuild = macOSBuild && !process.env.APPLE_SIGNING_IDENTITY;
const cargoTargetDirectory = rustPtyArguments
  ? buildEnvironment.REASONIX_PTY_BUNDLE_TARGET_DIR || buildEnvironment.CARGO_TARGET_DIR || join(tauriDirectory, "target", "terminal-pty-pilot.noindex")
  : buildEnvironment.CARGO_TARGET_DIR;
const bundleDirectory = resolveBundleDirectory(tauriDirectory, bundleArguments, requestedTarget, cargoTargetDirectory);
receiptBundleDirectory = bundleDirectory;
receiptArtifactsBefore = await snapshotBuildArtifacts(bundleDirectory);
receiptDirectory = join(dirname(bundleDirectory), "build-receipts");
receipt.target = requestedTarget;
receipt.arguments = bundleArguments;
receipt.storageMode = buildEnvironment.REASONIX_BUILD_STORAGE_MODE || "space";
// Keep development bundles out of app search. The compatibility alias retains
// Tauri's normal output path; the actual directory is excluded by Spotlight.
if (macOSBuild) {
  const macosDirectory = join(bundleDirectory, "macos");
  const storageDirectory = join(bundleDirectory, "macos.noindex");
  mkdirSync(bundleDirectory, { recursive: true });
  if (existsSync(macosDirectory) && !lstatSync(macosDirectory).isSymbolicLink()) {
    if (existsSync(storageDirectory)) throw new Error("both macOS bundle directories exist; preserve them and resolve the conflict before building");
    renameSync(macosDirectory, storageDirectory);
  }
  mkdirSync(storageDirectory, { recursive: true });
  if (!existsSync(macosDirectory)) symlinkSync("macos.noindex", macosDirectory, "dir");
  if (realpathSync(macosDirectory) !== realpathSync(storageDirectory)) throw new Error("macOS bundle alias points outside its expected storage directory");
}
if (defaultRunner && !bundleArguments.some(arg => arg === "--runner" || arg.startsWith("--runner="))) {
  bundleArguments.push("--runner", defaultRunner);
}
const tauri = runBuildPhase(receipt, "frontend-rust-bundle", () => spawnSync(process.execPath, [tauriBinary, "build", ...bundleArguments], {
  cwd: tauriDirectory,
  env: {
    ...buildEnvironment,
    REASONIX_PREVIEW_COMMIT: previewCommit,
    REASONIX_PREVIEW_DIRTY: previewDirty ? "1" : "0",
    ...(cargoTargetDirectory ? { CARGO_TARGET_DIR: cargoTargetDirectory } : {}),
    ...(adHocMacOSBuild ? { APPLE_SIGNING_IDENTITY: "-" } : {}),
  },
  stdio: "inherit",
}));
if (placeholderBytes !== null) {
  mkdirSync(dirname(frontendPlaceholder), { recursive: true });
  writeFileSync(frontendPlaceholder, placeholderBytes);
}
if (tauri.error) throw tauri.error;
if (tauri.status !== 0) throw new Error("Tauri build failed");

// Verify the exact .app Tauri placed into the bundle. A local preview uses
// ad-hoc signing; official builds keep their Developer ID signature.
if (macOSBuild) {
  const appBundle = join(bundleDirectory, "macos", `${macOSProductName}.app`);
  if (rustPtyArguments) {
    const worker = lstatSync(join(appBundle, "Contents", "MacOS", "reasonix-terminal-runtime"));
    if (!worker.isFile() || !(worker.mode & 0o111)) throw new Error("Signed PTY pilot is missing its executable worker");
  }
  const signing = runBuildPhase(receipt, "macos-signature", () => spawnSync("codesign", ["--verify", "--deep", "--strict", appBundle], {
    stdio: "inherit",
  }));
  receipt.appExecutable = { path: join(appBundle, "Contents", "MacOS", "reasonix-tauri"), sha256: await fileDigest(join(appBundle, "Contents", "MacOS", "reasonix-tauri")) };
  if (signing.error) throw signing.error;
  if (signing.status !== 0) throw new Error("Signature verification failed");
}

receipt.artifacts = await collectBuildArtifacts(bundleDirectory, buildStartedAt, receiptArtifactsBefore);
if (macOSBuild) {
  for (const artifact of receipt.artifacts.filter(item => item.path.endsWith(".dmg"))) {
    runBuildPhase(receipt, "dmg-integrity", () => spawnSync("hdiutil", ["verify", join(bundleDirectory, artifact.path)], { stdio: "inherit" }));
  }
}
receipt.status = "passed";
} catch (error) {
  receipt.status = "failed";
  // Paths/credentials from spawned processes are not copied into the receipt.
  console.error(error instanceof Error ? error.message : "Build failed");
  process.exitCode = 1;
} finally {
  if (receiptPlaceholder && receiptPlaceholderBytes !== null && receiptPlaceholderBytes !== undefined) {
    mkdirSync(dirname(receiptPlaceholder), { recursive: true });
    writeFileSync(receiptPlaceholder, receiptPlaceholderBytes);
  }
  try {
    receipt.sourceAfter = await freezeSource(repositoryRoot);
    receipt.sourceUnchanged = JSON.stringify(receipt.source) === JSON.stringify(receipt.sourceAfter);
    if (!receipt.sourceUnchanged) { receipt.status = "failed"; process.exitCode = 1; console.error("Source changed during build; review the receipt and rebuild from a stable baseline"); }
    if (receiptBundleDirectory && !receipt.artifacts.length) receipt.artifacts = await collectBuildArtifacts(receiptBundleDirectory, buildStartedAt, receiptArtifactsBefore);
    receipt.finishedAt = new Date().toISOString();
    receipt.elapsedMs = Date.now() - buildStartedAt;
    console.log(`Build receipt: ${await writeBuildReceipt(receiptDirectory, receipt)}`);
  } catch (error) {
    process.exitCode = 1;
    console.error("Cannot finalize build receipt:", error instanceof Error ? error.message : "unknown error");
  }
}
