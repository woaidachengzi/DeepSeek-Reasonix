import { existsSync, readFileSync } from "node:fs";
import { join, resolve } from "node:path";

export function resolveRustPtyBuild(args, hostPlatform, hostTriple) {
  if (!args.includes("--rust-pty")) return null;
  if (args.length !== 1) {
    throw new Error("--rust-pty selects the complete PTY pilot configuration and cannot be combined with other Tauri arguments");
  }
  if (hostPlatform === "darwin" && /^(aarch64|x86_64)-apple-darwin$/.test(hostTriple)) {
    return ["--config", "tauri.cua.conf.json", "--config", "tauri.cua.rust-pty.conf.json"];
  }
  const pilot = ["--config", "tauri.rust-pty.conf.json"];
  if (hostPlatform === "linux" && /^(aarch64|x86_64)-unknown-linux-gnu$/.test(hostTriple)) {
    // A .deb would install the shared bridge name into /usr/bin. The AppImage
    // keeps both adjacent binaries inside the pilot's own mount.
    return [...pilot, "--bundles", "appimage"];
  }
  if (hostPlatform === "win32" && /^(aarch64|x86_64)-pc-windows-msvc$/.test(hostTriple)) {
    return pilot;
  }
  throw new Error("--rust-pty requires a native macOS, Linux GNU, or Windows MSVC x64/ARM64 build host");
}

export function resolveRustPtyCargoCommand(windows, workerCargoArgs, workerTarget, target) {
  return [
    windows ? "rustc" : "build", ...workerCargoArgs, "--target-dir", workerTarget,
    "--target", target, "--release", "--bin", "reasonix-terminal-runtime",
    // Pass the feature to this final executable only. Cargo still applies its
    // normal target rustflags, including caller-supplied encoded flags.
    ...(windows ? ["--", "-C", "target-feature=+crt-static"] : []),
  ];
}

// Mirror the JSON build flavors used in this repository, in Tauri merge order.
// Fail closed on unsupported syntax instead of verifying an old Preview app.
export function resolveMacOSProductName(directory, args) {
  const configs = [JSON.parse(readFileSync(join(directory, "tauri.conf.json"), "utf8"))];
  const platform = join(directory, "tauri.macos.conf.json");
  if (existsSync(platform)) configs.push(JSON.parse(readFileSync(platform, "utf8")));
  for (let i = 0; i < args.length && args[i] !== "--"; i++) {
    let source;
    if (args[i] === "--config" || args[i] === "-c") source = args[++i];
    else if (args[i].startsWith("--config=")) source = args[i].slice("--config=".length);
    else continue;
    if (!source || source.startsWith("-")) throw new Error("--config requires JSON or a configuration path");
    configs.push(JSON.parse(source.trimStart().startsWith("{") ? source : readFileSync(resolve(directory, source), "utf8")));
  }
  let productName;
  for (const config of configs) {
    if (Object.hasOwn(config, "productName")) productName = config.productName;
  }
  if (typeof productName !== "string" || !productName.trim() || /[/\\]/.test(productName)) {
    throw new Error("The merged Tauri configuration must define a valid productName for signature verification");
  }
  return productName;
}
