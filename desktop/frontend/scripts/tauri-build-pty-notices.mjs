import { copyFileSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, realpathSync, renameSync, rmSync, writeFileSync } from "node:fs";
import { basename, dirname, isAbsolute, join, relative, resolve, sep } from "node:path";

const reviewedLicenses = new Set([
  "MIT", "MIT OR Apache-2.0", "MIT/Apache-2.0", "BSD-3-Clause",
  "Unlicense OR MIT", "(MIT OR Apache-2.0) AND Unicode-3.0",
]);

export function lockedWorkerDependencies(metadata) {
  const packages = new Map(metadata.packages.map(dependency => [dependency.id, dependency]));
  const { root, nodes } = metadata.resolve;
  if (!packages.has(root)) throw new Error("PTY worker dependency metadata has no root package");
  const graph = new Map(nodes.map(node => [node.id, node.deps]));
  const selected = new Set([root]);
  for (const id of selected) {
    if (!packages.has(id) || !graph.has(id)) throw new Error(`Missing PTY worker dependency metadata for ${id}`);
    for (const { pkg, dep_kinds } of graph.get(id)) {
      if (dep_kinds.some(({ kind }) => kind !== "dev")) selected.add(pkg);
    }
  }
  selected.delete(root);
  return [...selected].map(id => packages.get(id));
}

export function writeRustPtyNotices(directory, target, dependencies) {
  const keys = new Set();
  const inventory = dependencies.map(dependency => {
    const { name, version, license, repository, manifest_path, license_file } = dependency;
    const key = `${name}@${version}`;
    if (!/^[\w-]+$/.test(name) || !/^[\w.+-]+$/.test(version) || keys.has(key)) {
      throw new Error(`Invalid or ambiguous PTY worker dependency ${key}`);
    }
    keys.add(key);
    if (!reviewedLicenses.has(license)) throw new Error(`Review the license for PTY worker dependency ${key}`);
    const source = realpathSync(dirname(manifest_path));
    const names = readdirSync(source, { withFileTypes: true })
      .filter(entry => entry.isFile() && /^(license|licence|copying|notice|copyright)/i.test(entry.name))
      .map(entry => entry.name);
    if (license_file) {
      const candidate = resolve(source, license_file);
      if (!isInside(source, candidate) || !lstatSync(candidate).isFile() || !isInside(source, realpathSync(candidate))) {
        throw new Error(`Invalid PTY worker license file for ${key}`);
      }
      names.push(relative(source, candidate));
    }
    const files = [...new Set(names)].sort().map(file => join(source, file));
    const destinations = files.map(file => `crates/${name}-${version}/${basename(file)}`);
    if (!files.length || new Set(destinations.map(path => path.toLowerCase())).size !== files.length) {
      throw new Error(`Missing or ambiguous notice files for PTY worker dependency ${key}`);
    }
    return { files, entry: { name, version, license, repository, files: destinations } };
  }).sort((a, b) => a.entry.name.localeCompare(b.entry.name, "en") || a.entry.version.localeCompare(b.entry.version, "en"));

  mkdirSync(dirname(directory), { recursive: true });
  const staging = mkdtempSync(join(dirname(directory), ".pty-notices-"));
  try {
    for (const { entry, files } of inventory) {
      for (const [index, file] of files.entries()) {
        const destination = join(staging, entry.files[index]);
        mkdirSync(dirname(destination), { recursive: true });
        copyFileSync(file, destination);
      }
    }
    const index = { target, dependencies: inventory.map(({ entry }) => entry) };
    writeFileSync(join(staging, "dependency-index.json"), `${JSON.stringify(index, null, 2)}\n`);
    rmSync(directory, { recursive: true, force: true });
    renameSync(staging, directory);
  } finally {
    rmSync(staging, { recursive: true, force: true });
  }
}

function isInside(directory, file) {
  const name = relative(directory, file);
  return name !== ".." && !name.startsWith(`..${sep}`) && !isAbsolute(name);
}
