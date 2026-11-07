// Run through build-storage.mjs so logs, fixtures and caches stay external.
import { spawnSync } from "node:child_process";
import { closeSync, openSync, readFileSync } from "node:fs";
import { mkdtemp, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { freezeSource } from "../frontend/scripts/build-receipt.mjs";

const root = fileURLToPath(new URL("../../", import.meta.url));
const output = await mkdtemp(join(tmpdir(), "hardening-verification-"));
const frontend = join(root,"desktop/frontend");
const pnpm = script => ["pnpm",["--dir",frontend,script]];
const phases = [
 ["test-types",...pnpm("test:typecheck")],
 ["delivery",...pnpm("test:delivery-hardening")],
 ["build-contract",...pnpm("test:tauri-build-contract")],
 ["transcript",...pnpm("test:transcript")],
 ["tauri",...pnpm("test:tauri")],
 ["go","go",["test","-p","1","./internal/agent","./internal/desktopbridge","./internal/provider/...","./internal/boot","./internal/tool/builtin","./internal/imagepreview","./cmd/reasonix-desktop-bridge"]],
 ["race","go",["test","-race","./internal/desktopbridge","./internal/provider","./cmd/reasonix-desktop-bridge","-run","Test(ImageDelivery|AITrace|NativeModelTiming|ModelTimingBuffer|DesktopChart)","-count=1"]],
 ["rust-host","cargo",["test","--locked","--offline","--manifest-path","desktop/tauri/Cargo.toml"]],
 ["rust-terminal","cargo",["test","--locked","--offline","--manifest-path","desktop/terminal-runtime/Cargo.toml"]],
 ["browser",...pnpm("test:delivery-browser")],
 ["frontend-build",...pnpm("build")],
];
const selected = new Set(process.argv.slice(2));
for(const name of selected) if(!phases.some(phase=>phase[0]===name)) throw new Error(`Unknown verification phase: ${name}`);
const report = {schemaVersion:1,startedAt:new Date().toISOString(),source:await freezeSource(root),status:"running",phases:[]};
console.log(`Verification evidence: ${output}`);
try {
 for(const [name,command,args] of phases) {
  if(selected.size && !selected.has(name)) continue;
  const phase = {name,status:"running",log:`${name}.log`};
  report.phases.push(phase);
  const fd=openSync(join(output,phase.log),"wx",0o600);
  const start=performance.now();
  let result;
  try { result=spawnSync(command,args,{cwd:root,env:process.env,stdio:["ignore",fd,fd]}); }
  finally { closeSync(fd); phase.elapsedMs=Math.round(performance.now()-start); }
  phase.exitCode=result.status;
  phase.status=result.error||result.status!==0?"failed":"passed";
  await writeFile(join(output,"verification.json"),JSON.stringify(report,null,2)+"\n",{mode:0o600});
  console.log(`${phase.status.toUpperCase()} ${name} (${phase.elapsedMs} ms)`);
  if(phase.status!=="passed") {
   console.error(readFileSync(join(output,phase.log),"utf8").split("\n").slice(-65).join("\n"));
   throw result.error||new Error(`${name} failed`);
  }
 }
 report.sourceAfter=await freezeSource(root);
 report.sourceUnchanged=JSON.stringify(report.source)===JSON.stringify(report.sourceAfter);
 report.status=report.sourceUnchanged?"passed":"source-changed";
 if(!report.sourceUnchanged) process.exitCode=1;
} catch(error) { report.status="failed"; process.exitCode=1; console.error(error.message); }
finally {
 report.finishedAt=new Date().toISOString();
 await writeFile(join(output,"verification.json"),JSON.stringify(report,null,2)+"\n",{mode:0o600});
 console.log(`Verification receipt: ${join(output,"verification.json")}`);
}
