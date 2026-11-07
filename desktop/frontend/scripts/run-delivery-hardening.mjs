import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";

const cwd = fileURLToPath(new URL("../", import.meta.url));
const suites = [
 ["--test", "scripts/build-receipt.test.mjs"],
 ...["model-request-timings", "local-image-links", "mermaid-rendering"].map(name => ["--import", "tsx", `src/__tests__/${name}.test.tsx`]),
 ["--import", "tsx", "src/__tests__/terminal-transport.test.ts"],
];
for (const args of suites) {
 const result = spawnSync(process.execPath, args, { cwd, stdio: "inherit", env: process.env });
 if (result.error) throw result.error;
 if (result.status !== 0) process.exit(result.status ?? 1);
}
