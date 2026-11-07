import assert from "node:assert/strict";
import { existsSync, mkdtempSync, mkdirSync, readFileSync, readdirSync, rmSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { randomUUID } from "node:crypto";
import { basename, delimiter, dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";
import test from "node:test";
import { buildStoragePlan, desktopBuildEnvironment, ensureBuildStorage, readBuildStorage } from "./build-storage.mjs";

const scriptDirectory = dirname(fileURLToPath(import.meta.url));
const valid = {
  schemaVersion: 1,
  mountPoint: "/Volumes/Reasonix-storage-test",
  diskImage: "/Volumes/External-storage-test/Cache.sparsebundle",
  tmpDir: "/Volumes/Reasonix-storage-test/tmp",
  goCacheDir: "/Volumes/Reasonix-storage-test/cache/go",
};

function fixture(run, base = tmpdir()) {
  const root = mkdtempSync(join(base, "build-storage-test-"));
  mkdirSync(join(root, "desktop"));
  const config = value => writeFileSync(join(root, "desktop/build-storage.local"), JSON.stringify(value));
  try { return run({ root, config }); }
  finally { rmSync(root, { recursive: true, force: true }); }
}

test("an unconfigured checkout preserves the caller environment without creating storage", () => fixture(({ root }) => {
  const environment = { TMPDIR: "/caller/tmp", GOCACHE: "/caller/go", PATH: "/caller/bin", KEEP: "unchanged" };
  const before = { ...environment };
  assert.equal(readBuildStorage(root), null);
  assert.equal(ensureBuildStorage(root), null);
  assert.deepEqual(desktopBuildEnvironment(root, environment), {});
  assert.deepEqual(environment, before);
  assert.deepEqual(readdirSync(join(root, "desktop")), []);
}));

test("reading a valid configuration performs no mount or directory creation", () => fixture(({ root, config }) => {
  config(valid);
  assert.deepEqual(readBuildStorage(root), valid);
  assert.deepEqual(readdirSync(join(root, "desktop")), ["build-storage.local"]);
}));

test("rejects malformed schema and incomplete or relative paths", () => fixture(({ root, config }) => {
  for (const value of [
    null, {}, { ...valid, schemaVersion: 2 }, { ...valid, tmpDir: undefined },
    { ...valid, goCacheDir: false }, { ...valid, diskImage: "relative/Cache.sparsebundle" },
    { ...valid, mountPoint: "Volumes/cache" }, { ...valid, tmpDir: "tmp" },
  ]) {
    config(value);
    assert.throws(() => readBuildStorage(root));
  }
}));

test("refuses sibling-volume, traversal, root and non-image destinations", () => fixture(({ root, config }) => {
  for (const value of [
    { ...valid, mountPoint: "/tmp/Reasonix-storage-test" },
    { ...valid, diskImage: "/Volumes/External-storage-test/Cache.img" },
    { ...valid, tmpDir: valid.mountPoint },
    { ...valid, goCacheDir: "/Volumes/Reasonix-storage-test-elsewhere/cache" },
    { ...valid, tmpDir: valid.mountPoint + "/../../private/tmp" },
    { ...valid, goCacheDir: "/Users/example/Library/Caches/go" },
  ]) {
    config(value);
    assert.throws(() => readBuildStorage(root), /Build storage paths/);
  }
}));

test("rejects dot and parent components used as a volume name", () => fixture(({ root, config }) => {
  for (const mountPoint of ["/Volumes/.", "/Volumes/..", "/Volumes/cache/../other"]) {
    config({ ...valid, mountPoint, tmpDir: mountPoint + "/tmp", goCacheDir: mountPoint + "/cache" });
    assert.throws(() => readBuildStorage(root), /Build storage paths|Invalid/);
  }
}));

test("no-config CLI preserves command arguments and explicit cache/temporary settings", () => fixture(({ root }) => {
  const scripts = join(root, "desktop/scripts");
  mkdirSync(scripts);
  const script = join(scripts, "build-storage.mjs");
  writeFileSync(script, readFileSync(join(scriptDirectory, "build-storage.mjs")));
  const result = spawnSync(process.execPath, [script, "run", process.execPath, "-e",
    "process.stdout.write(JSON.stringify({argument:process.argv[1],tmp:process.env.TMPDIR,go:process.env.GOCACHE}))",
    "spaces and $literal"], {
    encoding: "utf8", env: { ...process.env, TMPDIR: tmpdir(), GOCACHE: "/explicit/no-write-cache" },
  });
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(JSON.parse(result.stdout), {
    argument: "spaces and $literal", tmp: tmpdir(), go: "/explicit/no-write-cache",
  });
}));

function mountedFixture(t, run) {
  const mount = process.env.REASONIX_STORAGE_TEST_MOUNT;
  if (!mount) return t.skip("set REASONIX_STORAGE_TEST_MOUNT to an already owned APFS build volume");
  const marker = JSON.parse(readFileSync(join(mount, ".reasonix-build-storage.json"), "utf8"));
  assert.equal(marker.format, "reasonix-build-storage-v1");
  assert.notEqual(statSync(mount).dev, statSync(dirname(mount)).dev, "fixture must be an already mounted volume");
  return fixture(({ root, config }) => {
    const value = { ...valid, mountPoint: mount, diskImage: marker.image, tmpDir: join(root, "fixture-tmp"), goCacheDir: join(root, "fixture-go-cache") };
    run({ root, config, value });
  }, join(mount, "tmp"));
}

test("mounted fixture creates only its tiny external caches and preserves explicit caller settings", t => mountedFixture(t, ({ root, config, value }) => {
  config(value);
  assert.deepEqual(ensureBuildStorage(root), value);
  assert.equal(statSync(value.tmpDir).dev, statSync(value.mountPoint).dev);
  assert.equal(statSync(value.goCacheDir).dev, statSync(value.mountPoint).dev);
  const environment = { PATH: "/caller/bin", GOCACHE: "/explicit/caller-cache" };
  const before = { ...environment };
  const selected = desktopBuildEnvironment(root, environment);
  assert.equal(selected.TMPDIR, value.tmpDir);
  assert.equal(selected.GOCACHE, environment.GOCACHE);
  assert.equal(selected.PATH, dirname(process.execPath) + delimiter + environment.PATH);
  assert.deepEqual(environment, before);
  assert.equal(desktopBuildEnvironment(root, { PATH: "" }).GOCACHE, value.goCacheDir);
  assert.equal(Object.hasOwn(selected, "CARGO_TARGET_DIR"), false, "target selection stays with Cargo/project configuration");
}));

test("rejects a cache ancestor pointing at SSD before creating its missing child", t => mountedFixture(t, ({ root, config, value }) => {
  const outside = join("/private/tmp", "build-storage-must-remain-absent-" + randomUUID());
  assert.equal(existsSync(outside), false);
  symlinkSync("/private/tmp", join(root, "escape"));
  config({ ...value, tmpDir: join(root, "escape", basename(outside)) });
  try {
    assert.throws(() => ensureBuildStorage(root), /outside the configured external volume/);
    assert.equal(existsSync(outside), false, "failure must precede creation through the SSD ancestor");
    assert.equal(existsSync(value.goCacheDir), false, "reject the first unsafe cache before creating later ones");
  } finally {
    // Only this UUID-named empty probe could exist if the regression returns.
    if (existsSync(outside)) rmSync(outside, { recursive: true, force: true });
  }
}));

test("rejects a symlink even when its target is another external directory", t => mountedFixture(t, ({ root, config, value }) => {
  const elsewhere = join(root, "other-directory");
  mkdirSync(elsewhere);
  symlinkSync(elsewhere, join(root, "alias"));
  config({ ...value, tmpDir: join(root, "alias", "must-not-create") });
  assert.throws(() => ensureBuildStorage(root), /outside the configured external volume/);
  assert.equal(existsSync(join(elsewhere, "must-not-create")), false);
}));

test("rejects a mounted-volume identity mismatch before creating any cache", t => mountedFixture(t, ({ root, config, value }) => {
  config({ ...value, diskImage: join(root, "wrong-image.sparsebundle") });
  assert.throws(() => ensureBuildStorage(root), /identity does not match/);
  assert.equal(existsSync(value.tmpDir), false);
  assert.equal(existsSync(value.goCacheDir), false);
}));

test("an absent configured volume fails without making a local fallback", () => fixture(({ root, config }) => {
  const mountPoint = "/Volumes/Reasonix-missing-fixture-" + randomUUID();
  config({ ...valid, mountPoint, diskImage: join(root, "absent.sparsebundle"), tmpDir: mountPoint + "/tmp", goCacheDir: mountPoint + "/cache" });
  assert.throws(() => ensureBuildStorage(root), /Connect the external build-storage drive/);
  assert.equal(existsSync(mountPoint), false);
}));

test("space remains the default and speed selects distinct local component caches", () => {
  const root = "/Users/example/project";
  const space = buildStoragePlan(valid, {}, root);
  assert.equal(space.mode, "space");
  assert.equal(space.goCacheDir, valid.goCacheDir);
  assert.equal(space.cargoTargetDir, undefined);
  const speed = buildStoragePlan(valid, { REASONIX_BUILD_STORAGE_MODE: "speed" }, root);
  assert.equal(speed.tmpDir, valid.tmpDir, "scratch data stays external in either mode");
  assert.equal(speed.goCacheDir, root + "/.build-cache.noindex/go-cache");
  assert.equal(new Set([speed.cargoTargetDir, speed.cuaTargetDir, speed.ptyTargetDir]).size, 3);
  assert.equal(buildStoragePlan({ ...valid, mode: "speed" }, { REASONIX_BUILD_STORAGE_MODE: "space" }, root).mode, "space");
  assert.throws(() => buildStoragePlan(valid, { REASONIX_BUILD_STORAGE_MODE: "typo" }), /space or speed/);
});

test("rejects invalid mode and unsafe local-root configuration without writing", () => fixture(({ root, config }) => {
  for (const value of [{ ...valid, mode: "fast" }, { ...valid, localCacheDir: "/" },
    { ...valid, localCacheDir: "/Volumes/cache/local" }, { ...valid, localCacheDir: "relative" },
    { ...valid, localCacheDir: "/tmp/../cache" }]) {
    config(value); assert.throws(() => readBuildStorage(root));
  }
}));

test("speed mode uses an owned local cache without changing existing external links", t => mountedFixture(t, ({ root, config, value }) => {
  // A tiny local fixture exercises routing only; it does not move real caches.
  fixture(({ root: localRoot }) => {
    const localCacheDir = join(localRoot, "hot-cache");
    config({ ...value, localCacheDir });
    const selected = desktopBuildEnvironment(root, { REASONIX_BUILD_STORAGE_MODE: "speed" });
    assert.equal(selected.GOCACHE, join(localCacheDir, "go-cache"));
    assert.equal(selected.CARGO_TARGET_DIR, join(localCacheDir, "tauri-target"));
    assert.equal(selected.REASONIX_CUA_TARGET_DIR, join(localCacheDir, "cua-target"));
    assert.equal(selected.REASONIX_PTY_TARGET_DIR, join(localCacheDir, "pty-target"));
    assert.equal(selected.REASONIX_PTY_BUNDLE_TARGET_DIR, join(localCacheDir, "pty-bundle-target"));
    assert.notEqual(selected.REASONIX_PTY_BUNDLE_TARGET_DIR, selected.CARGO_TARGET_DIR);
    assert.equal(selected.TMPDIR, value.tmpDir);
    assert.equal(JSON.parse(readFileSync(join(localCacheDir, ".reasonix-build-cache.json"))).owner, "reasonix-build-cache");
    const explicit = desktopBuildEnvironment(root, { REASONIX_BUILD_STORAGE_MODE: "speed", GOCACHE: "/explicit/go", CARGO_TARGET_DIR: "/explicit/cargo" });
    assert.equal(explicit.GOCACHE, "/explicit/go"); assert.equal(explicit.CARGO_TARGET_DIR, "/explicit/cargo");
    const space = desktopBuildEnvironment(root, { REASONIX_BUILD_STORAGE_MODE: "space" });
    assert.equal(space.GOCACHE, value.goCacheDir); assert.equal(Object.hasOwn(space, "CARGO_TARGET_DIR"), false);
  }, "/private/tmp");
}));

test("speed mode rejects nonowned or symlinked local caches", t => mountedFixture(t, ({ root, config, value }) => {
  fixture(({ root: localRoot }) => {
    const cache = join(localRoot, "cache"); mkdirSync(cache); writeFileSync(join(cache, "notes"), "keep");
    config({ ...value, localCacheDir: cache });
    assert.throws(() => desktopBuildEnvironment(root, { REASONIX_BUILD_STORAGE_MODE: "speed" }), /nonempty/);
    const alias = join(localRoot, "alias"); symlinkSync(cache, alias);
    config({ ...value, localCacheDir: alias });
    assert.throws(() => desktopBuildEnvironment(root, { REASONIX_BUILD_STORAGE_MODE: "speed" }), /symlink/);
    assert.equal(readFileSync(join(cache, "notes"), "utf8"), "keep");
  }, "/private/tmp");
}));
