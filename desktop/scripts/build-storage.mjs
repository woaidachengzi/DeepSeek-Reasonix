import { closeSync, constants, existsSync, fstatSync, lstatSync, mkdirSync, openSync, readFileSync, readdirSync, realpathSync, statSync, writeFileSync } from "node:fs";
import { delimiter, dirname, isAbsolute, relative, resolve, sep } from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";

const repositoryRoot = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const volumeDescriptors = new Map();

function within(parent, child) {
  const path = relative(parent, child);
  return path !== "" && !path.startsWith(".." + sep) && path !== ".." && !isAbsolute(path);
}

export function readBuildStorage(root = repositoryRoot) {
  const path = resolve(root, "desktop/build-storage.local");
  if (!existsSync(path)) return null;
  const config = JSON.parse(readFileSync(path, "utf8"));
  if (config.schemaVersion !== 1 || !["mountPoint", "diskImage", "tmpDir", "goCacheDir"].every(key => typeof config[key] === "string" && isAbsolute(config[key]))) {
    throw new Error("Invalid desktop/build-storage.local configuration");
  }
  if (!["mountPoint", "diskImage", "tmpDir", "goCacheDir"].every(key => resolve(config[key]) === config[key])
    || dirname(config.mountPoint) !== "/Volumes" || !config.diskImage.endsWith(".sparsebundle")
    || !within(config.mountPoint, config.tmpDir) || !within(config.mountPoint, config.goCacheDir)) {
    throw new Error("Build storage paths must use the configured external volume");
  }
  if (config.mode !== undefined && !["space", "speed"].includes(config.mode)) throw new Error("Build storage mode must be space or speed");
  if (config.localCacheDir !== undefined && (typeof config.localCacheDir !== "string" || !isAbsolute(config.localCacheDir)
    || resolve(config.localCacheDir) !== config.localCacheDir || config.localCacheDir === sep || config.localCacheDir.startsWith("/Volumes/"))) {
    throw new Error("localCacheDir must be a normalized local cache directory outside /Volumes");
  }
  return config;
}

export function buildStoragePlan(config, environment = process.env, root = repositoryRoot) {
  if (!config) return null;
  const mode = environment.REASONIX_BUILD_STORAGE_MODE || config.mode || "space";
  if (!["space", "speed"].includes(mode)) throw new Error("Build storage mode must be space or speed");
  const local = config.localCacheDir || resolve(root, ".build-cache.noindex");
  return { mode, localCacheDir: local, tmpDir: config.tmpDir,
    goCacheDir: mode === "speed" ? resolve(local, "go-cache") : config.goCacheDir,
    ...(mode === "speed" ? { cargoTargetDir: resolve(local, "tauri-target"),
      cuaTargetDir: resolve(local, "cua-target"), ptyTargetDir: resolve(local, "pty-target"),
      ptyBundleTargetDir: resolve(local, "pty-bundle-target") } : {}),
  };
}

function ensureLocalCache(path, externalDevice) {
  // Walk without recursive mkdir: reject existing symlinks before writing
  // through them. A copied configuration can explicitly share this cache.
  let current = sep;
  for (const part of path.split(sep).filter(Boolean)) {
    current = resolve(current, part);
    try { mkdirSync(current); } catch (error) { if (error.code !== "EEXIST") throw error; }
    const stat = lstatSync(current);
    if (!stat.isDirectory() || stat.isSymbolicLink() || stat.dev === externalDevice) throw new Error("Speed cache must be a real local directory, without symlink ancestors");
  }
  const marker = resolve(path, ".reasonix-build-cache.json");
  if (!existsSync(marker)) {
    if (readdirSync(path).length) throw new Error("Refusing to adopt a nonempty local cache directory");
    writeFileSync(marker, JSON.stringify({ owner: "reasonix-build-cache", schemaVersion: 1 }) + "\n", { flag: "wx" });
  }
  const stat = lstatSync(marker);
  const identity = stat.isFile() && !stat.isSymbolicLink() ? JSON.parse(readFileSync(marker, "utf8")) : null;
  if (identity?.owner !== "reasonix-build-cache" || identity.schemaVersion !== 1) throw new Error("Local cache ownership does not match");
  for (const name of ["go-cache", "tauri-target", "cua-target", "pty-target", "pty-bundle-target"]) {
    const child = resolve(path, name);
    try { mkdirSync(child); } catch (error) { if (error.code !== "EEXIST") throw error; }
    const stat = lstatSync(child);
    if (!stat.isDirectory() || stat.isSymbolicLink() || stat.dev !== statSync(path).dev) throw new Error("Unsafe local cache child");
  }
}

function holdVolume(config, device) {
  const held = volumeDescriptors.get(config.mountPoint);
  if (held !== undefined && fstatSync(held).dev === device) return;
  if (held !== undefined) { closeSync(held); volumeDescriptors.delete(config.mountPoint); }
  const fd = openSync(config.mountPoint, constants.O_RDONLY | (constants.O_DIRECTORY || 0) | (constants.O_NOFOLLOW || 0));
  try {
    if (fstatSync(fd).dev !== device || !mounted(config) || statSync(config.mountPoint).dev !== device) {
      throw new Error("External build storage changed while opening it.");
    }
    // Keep the volume busy during this build/test process and its synchronous
    // children. The OS closes this descriptor when the process exits.
    volumeDescriptors.set(config.mountPoint, fd);
  } catch (error) { closeSync(fd); throw error; }
}

function ensureExternalDirectory(mountPoint, path, device) {
  let current = mountPoint;
  // Create one component at a time. An existing child symlink is rejected
  // before any directory can be created through it on another disk.
  for (const part of relative(mountPoint, path).split(sep)) {
    if (lstatSync(mountPoint).isSymbolicLink() || statSync(mountPoint).dev !== device) {
      throw new Error("External build storage disappeared or changed.");
    }
    current = resolve(current, part);
    try { mkdirSync(current); } catch (error) { if (error.code !== "EEXIST") throw error; }
    const stat = lstatSync(current);
    if (!stat.isDirectory() || stat.isSymbolicLink() || stat.dev !== device
      || !within(realpathSync(mountPoint), realpathSync(current))) {
      throw new Error("Build-cache path resolves outside the configured external volume.");
    }
  }
}

function mounted(config) {
  try {
    return !lstatSync(config.mountPoint).isSymbolicLink()
      && statSync(config.mountPoint).dev !== statSync(dirname(config.mountPoint)).dev;
  } catch { return false; }
}

export function ensureBuildStorage(root = repositoryRoot) {
  const config = readBuildStorage(root);
  if (!config) return null;
  if (!mounted(config)) {
    if (process.platform !== "darwin" || !existsSync(config.diskImage)) throw new Error("Connect the external build-storage drive before building.");
    if (existsSync(config.mountPoint) && (lstatSync(config.mountPoint).isSymbolicLink() || readdirSync(config.mountPoint).length !== 0)) {
      throw new Error("Build-storage mount point is occupied; check desktop/build-storage.local.");
    }
    const result = spawnSync("/usr/bin/hdiutil", ["attach", "-nobrowse", "-noautoopen", "-mountpoint", config.mountPoint, config.diskImage], { encoding: "utf8" });
    if (result.error) throw result.error;
    if (result.status !== 0) throw new Error(`Could not mount external build storage: ${result.stderr.trim()}`);
  }
  const marker = JSON.parse(readFileSync(resolve(config.mountPoint, ".reasonix-build-storage.json"), "utf8"));
  if (!mounted(config) || marker.format !== "reasonix-build-storage-v1" || marker.image !== config.diskImage) {
    throw new Error("Mounted build-storage identity does not match its local configuration.");
  }
  const device = statSync(config.mountPoint).dev;
  holdVolume(config, device);
  for (const path of [config.tmpDir, config.goCacheDir]) {
    ensureExternalDirectory(config.mountPoint, path, device);
  }
  return config;
}

export function desktopBuildEnvironment(root = repositoryRoot, environment = process.env) {
  const config = ensureBuildStorage(root);
  if (!config) return {};
  const plan = buildStoragePlan(config, environment, root);
  if (plan.mode === "speed") ensureLocalCache(plan.localCacheDir, statSync(config.mountPoint).dev);
  return {
    REASONIX_BUILD_STORAGE_MODE: plan.mode,
    TMPDIR: plan.tmpDir,
    GOCACHE: environment.GOCACHE || plan.goCacheDir,
    ...(plan.mode === "speed" ? {
      CARGO_TARGET_DIR: environment.CARGO_TARGET_DIR || plan.cargoTargetDir,
      REASONIX_CUA_TARGET_DIR: environment.REASONIX_CUA_TARGET_DIR || plan.cuaTargetDir,
      REASONIX_PTY_TARGET_DIR: environment.REASONIX_PTY_TARGET_DIR || plan.ptyTargetDir,
      REASONIX_PTY_BUNDLE_TARGET_DIR: environment.REASONIX_PTY_BUNDLE_TARGET_DIR || plan.ptyBundleTargetDir,
    } : {}),
    PATH: dirname(process.execPath) + delimiter + (environment.PATH || ""),
  };
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const [action = "status", ...args] = process.argv.slice(2);
  if (action === "status") {
    const config = readBuildStorage();
    console.log(JSON.stringify({ configured: Boolean(config), mounted: config ? mounted(config) : false, ...config,
      plan: buildStoragePlan(config) }, null, 2));
  } else if (action === "mount") {
    console.log(ensureBuildStorage()?.mountPoint || "No external build storage configured");
  } else if (action === "run" && args.length) {
    const environment = { ...process.env };
    if (args[0] === "--mode") {
      environment.REASONIX_BUILD_STORAGE_MODE = args[1]; args.splice(0, 2);
      if (!["space", "speed"].includes(environment.REASONIX_BUILD_STORAGE_MODE) || !args.length) throw new Error("Usage: run --mode space|speed COMMAND ...");
      if (!readBuildStorage()) throw new Error("Explicit storage mode requires desktop/build-storage.local");
    }
    const result = spawnSync(args[0], args.slice(1), { stdio: "inherit", env: { ...environment, ...desktopBuildEnvironment(repositoryRoot, environment) } });
    if (result.error) throw result.error;
    process.exitCode = result.status ?? 1;
  } else throw new Error("Usage: node desktop/scripts/build-storage.mjs [status|mount|run COMMAND ...]");
}
