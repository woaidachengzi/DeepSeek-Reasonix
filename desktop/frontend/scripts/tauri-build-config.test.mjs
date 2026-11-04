import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { resolveMacOSProductName, resolveRustPtyBuild, resolveRustPtyCargoCommand } from "./tauri-build-config.mjs";
import { resolveBuildRunner, resolveBuildTarget, resolveBundleDirectory } from "./tauri-build-target.mjs";
import { lockedWorkerDependencies, writeRustPtyNotices } from "./tauri-build-pty-notices.mjs";

test("signature verification follows the actual build flavor and config order", () => {
  const directory = mkdtempSync(join(tmpdir(), "reasonix-build-config-"));
  try {
    const write = (name, config) => writeFileSync(join(directory, name), JSON.stringify(config));
    write("tauri.conf.json", { productName: "Reasonix Tauri Preview" });
    write("tauri.takeover.conf.json", { productName: "Reasonix Tauri" });
    assert.equal(resolveMacOSProductName(directory, []), "Reasonix Tauri Preview");
    write("tauri.macos.conf.json", { productName: "Platform" });
    assert.equal(resolveMacOSProductName(directory, []), "Platform");
    for (const args of [["--config", "tauri.takeover.conf.json"], ["-c", join(directory, "tauri.takeover.conf.json")], ["--config=tauri.takeover.conf.json"]]) {
      assert.equal(resolveMacOSProductName(directory, args), "Reasonix Tauri");
    }
    assert.equal(resolveMacOSProductName(directory, ["--config", "tauri.takeover.conf.json", "--config", '{"bundle":{"active":true}}']), "Reasonix Tauri");
    assert.equal(resolveMacOSProductName(directory, ["-c", "tauri.takeover.conf.json", '--config={"productName":"Last flavor"}']), "Last flavor");
    assert.equal(resolveMacOSProductName(directory, ["--", "--config", '{"productName":"Runner argument"}']), "Platform");
    for (const args of [["--config"], ["--config", "--debug"], ["--config", "missing.json"], ["--config", '{"productName":null}'], ["--config", '{"productName":"../Other"}']]) {
      assert.throws(() => resolveMacOSProductName(directory, args));
    }
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
});

test("Rust PTY pilot is explicit and isolated on each native platform", () => {
  const mac = "aarch64-apple-darwin";
  const linux = "x86_64-unknown-linux-gnu";
  const windows = "aarch64-pc-windows-msvc";
  assert.equal(resolveRustPtyBuild([], "darwin", mac), null);
  assert.equal(resolveRustPtyBuild(["--config", "tauri.cua.conf.json"], "darwin", mac), null);
  assert.equal(resolveRustPtyBuild([], "linux", linux), null);
  assert.equal(resolveRustPtyBuild([], "win32", windows), null);
  assert.throws(() => resolveRustPtyBuild(["--rust-pty"], "linux", "x86_64-unknown-linux-musl"), /native/);
  assert.throws(() => resolveRustPtyBuild(["--rust-pty"], "win32", "x86_64-pc-windows-gnu"), /native/);
  assert.throws(() => resolveRustPtyBuild(["--rust-pty"], "linux", windows), /native/);
  const macArgs = resolveRustPtyBuild(["--rust-pty"], "darwin", mac);
  const linuxArgs = resolveRustPtyBuild(["--rust-pty"], "linux", linux);
  const windowsArgs = resolveRustPtyBuild(["--rust-pty"], "win32", windows);
  assert.deepEqual(macArgs, ["--config", "tauri.cua.conf.json", "--config", "tauri.cua.rust-pty.conf.json"]);
  assert.deepEqual(linuxArgs, ["--config", "tauri.rust-pty.conf.json", "--bundles", "appimage"]);
  assert.deepEqual(windowsArgs, ["--config", "tauri.rust-pty.conf.json"]);
  assert.equal(resolveBuildTarget(linuxArgs, linux).extension, "");
  assert.equal(resolveBuildTarget(windowsArgs, windows).extension, ".exe");
  const directory = fileURLToPath(new URL("../../tauri/", import.meta.url));
  const config = name => JSON.parse(readFileSync(join(directory, name), "utf8"));
  const base = config("tauri.conf.json");
  const macPilot = config("tauri.cua.rust-pty.conf.json");
  const pilot = config("tauri.rust-pty.conf.json");
  assert.equal(resolveMacOSProductName(directory, macArgs), "Reasonix Tauri PTY Pilot");
  assert.equal(pilot.identifier, macPilot.identifier);
  assert.notEqual(pilot.identifier, base.identifier);
  assert.notEqual(pilot.productName, base.productName);
  // The Windows installer detects running processes by executable basename.
  assert.equal(pilot.mainBinaryName, "reasonix-tauri-pty-pilot");
  assert.deepEqual(base.bundle.externalBin, ["binaries/reasonix-desktop-bridge"]);
  assert.deepEqual(pilot.bundle.externalBin, [...base.bundle.externalBin, "binaries/reasonix-terminal-runtime"]);
  assert.deepEqual(pilot.bundle.resources, { "../terminal-runtime/target/generated-notices/": "terminal-runtime-notices/" });
  assert.deepEqual(pilot.plugins.updater.endpoints, []);
  assert.equal(pilot.bundle.createUpdaterArtifacts, false);
  assert.equal(pilot.bundle.windows.nsis.startMenuFolder, pilot.productName);
});

test("Windows cross pilot uses the portable overlay and a target-specific output", () => {
  const mac = "aarch64-apple-darwin";
  for (const target of ["x86_64-pc-windows-msvc", "aarch64-pc-windows-msvc"]) {
    for (const flags of [["--target", target], [`--target=${target}`], ["-t", target]]) {
      const args = resolveRustPtyBuild(["--rust-pty", ...flags], "darwin", mac);
      assert.deepEqual(args, ["--config", "tauri.rust-pty.conf.json", "--target", target]);
      const selection = resolveBuildTarget(args, mac);
      assert.equal(selection.extension, ".exe");
      assert.equal(resolveBuildRunner(selection, mac, "darwin"), "cargo-xwin");
      const directory = join(tmpdir(), "reasonix-tauri");
      assert.equal(resolveBundleDirectory(directory, args, target, "pilot-target"), join(directory, "pilot-target", target, "release", "bundle"));
    }
  }
  for (const flags of [["--debug"], ["--target"], ["--target", mac], ["--target=x86_64-pc-windows-gnu"],
    ["--target=x86_64-pc-windows-msvc", "--config", "other.json"], ["--rust-pty"]]) {
    assert.throws(() => resolveRustPtyBuild(["--rust-pty", ...flags], "darwin", mac));
  }
});

test("Windows worker static CRT flag is confined to the final executable", () => {
  const args = ["--manifest-path", "worker/Cargo.toml", "--locked", "--offline"];
  const command = resolveRustPtyCargoCommand(true, args, "target", "x86_64-pc-windows-msvc");
  assert.deepEqual(command, ["rustc", ...args, "--target-dir", "target", "--target", "x86_64-pc-windows-msvc",
    "--release", "--bin", "reasonix-terminal-runtime", "--", "-C", "target-feature=+crt-static"]);
  assert.deepEqual(resolveRustPtyCargoCommand(true, args, "target", "x86_64-pc-windows-msvc", "cargo-xwin"), ["xwin", ...command]);
  assert.deepEqual(resolveRustPtyCargoCommand(false, args, "target", "x86_64-unknown-linux-gnu"), [
    "build", ...args, "--target-dir", "target", "--target", "x86_64-unknown-linux-gnu", "--release", "--bin", "reasonix-terminal-runtime",
  ]);
});

test("standalone notices copy only exact resolved versions and fail closed on missing or unreviewed terms", () => {
  const directory = mkdtempSync(join(tmpdir(), "reasonix-pty-notices-"));
  try {
    const source = join(directory, "fixture-1.2.3");
    mkdirSync(join(source, "terms"), { recursive: true });
    writeFileSync(join(source, "LICENSE-APACHE"), "fixture Apache\n");
    writeFileSync(join(source, "terms", "MIT.txt"), "fixture MIT\n");
    writeFileSync(join(source, "README.md"), "not a notice\n");
    const dependency = { id: "active", name: "fixture", version: "1.2.3", license: "MIT OR Apache-2.0",
      repository: null, manifest_path: join(source, "Cargo.toml"), license_file: "terms/MIT.txt" };
    const node = (id, deps = []) => ({ id, deps: deps.map(([pkg, kind]) => ({ pkg, dep_kinds: [{ kind }] })) });
    const metadata = { packages: [{ id: "root" }, dependency, { id: "dev" }, { id: "other" }], resolve: {
      root: "root", nodes: [node("root", [["active", null], ["dev", "dev"]]), node("active"), node("dev"), node("other")],
    } };
    assert.deepEqual(lockedWorkerDependencies(metadata), [dependency]);
    const out = join(directory, "target", "generated-notices");
    const target = "x86_64-pc-windows-msvc";
    writeRustPtyNotices(out, target, lockedWorkerDependencies(metadata));
    const index = JSON.parse(readFileSync(join(out, "dependency-index.json"), "utf8"));
    assert.deepEqual(index, { target, dependencies: [{
      name: "fixture", version: "1.2.3", license: "MIT OR Apache-2.0", repository: null,
      files: ["crates/fixture-1.2.3/LICENSE-APACHE", "crates/fixture-1.2.3/MIT.txt"],
    }] });
    assert.equal(readFileSync(join(out, "crates/fixture-1.2.3/LICENSE-APACHE"), "utf8"), "fixture Apache\n");
    assert.equal(readFileSync(join(out, "crates/fixture-1.2.3/MIT.txt"), "utf8"), "fixture MIT\n");
    assert.equal(existsSync(join(out, "crates/fixture-1.2.3/README.md")), false);
    assert.throws(() => writeRustPtyNotices(out, target, [{ ...dependency, license: "GPL-3.0" }]), /Review the license/);
    assert.throws(() => writeRustPtyNotices(out, target, [{ ...dependency, license_file: "../LICENSE" }]), /Invalid PTY worker license/);
    assert.equal(JSON.parse(readFileSync(join(out, "dependency-index.json"), "utf8")).target, target);
    rmSync(join(source, "LICENSE-APACHE"));
    assert.throws(() => writeRustPtyNotices(out, target, [{ ...dependency, license_file: null }]), /Missing or ambiguous notice files/);
    writeRustPtyNotices(out, target, [{ ...dependency, version: "1.2.4" }]);
    assert.equal(existsSync(join(out, "crates/fixture-1.2.3")), false);
    assert.equal(readFileSync(join(out, "crates/fixture-1.2.4/MIT.txt"), "utf8"), "fixture MIT\n");
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
});
