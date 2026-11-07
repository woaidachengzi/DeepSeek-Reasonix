import assert from "node:assert/strict";
import test from "node:test";
import { mkdtemp, mkdir, readFile, rm, symlink, utimes, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { spawnSync } from "node:child_process";
import { join } from "node:path";
import { collectBuildArtifacts, fileDigest, freezeSource, runBuildPhase, snapshotBuildArtifacts, writeBuildReceipt } from "./build-receipt.mjs";

test("source identity detects staged, unstaged and untracked content changes", async () => {
 const root = await mkdtemp(join(tmpdir(),"build-source-"));
 const git = args => { const result=spawnSync("git",args,{cwd:root,encoding:"utf8"}); assert.equal(result.status,0,result.stderr); };
 try {
  git(["init","-q"]);
  await writeFile(join(root,"source.txt"),"baseline");
  git(["add","source.txt"]);
  git(["-c","user.name=Fixture","-c","user.email=fixture@example.invalid","commit","-qm","fixture"]);
  const clean=await freezeSource(root);
  assert.equal(clean.dirty,false);
  await writeFile(join(root,"source.txt"),"changed");
  const changed=await freezeSource(root);
  assert.notEqual(changed.diffSha256,clean.diffSha256);
  git(["add","source.txt"]);
  const staged=await freezeSource(root);
  assert.equal(staged.diffSha256,changed.diffSha256);
  await writeFile(join(root,"new.txt"),"first");
  const first=await freezeSource(root);
  await writeFile(join(root,"new.txt"),"second");
  const second=await freezeSource(root);
  assert.notEqual(first.untracked[0].sha256,second.untracked[0].sha256);
 } finally { await rm(root,{recursive:true,force:true}); }
});

test("receipts bind only fresh exact installer bytes and publish atomically", async () => {
 const root = await mkdtemp(join(tmpdir(), "build-receipt-"));
 try {
  await mkdir(join(root,"dmg"));
  await writeFile(join(root,"old.dmg"),"old");
  await utimes(join(root,"old.dmg"),1,1);
  const before = await snapshotBuildArtifacts(root);
  const started = Date.now() - 1000;
  await writeFile(join(root,"dmg","fresh.dmg"),"fresh installer");
  await utimes(join(root,"dmg","fresh.dmg"),1,1);
  await symlink(join(root,"dmg","fresh.dmg"),join(root,"alias.dmg"));
  const artifacts = await collectBuildArtifacts(root,started,before);
  assert.deepEqual(artifacts,[{path:"dmg/fresh.dmg",bytes:15,sha256:await fileDigest(join(root,"dmg","fresh.dmg"))}]);
  const receipt = {id:"fixture",status:"passed",artifacts};
  const path = await writeBuildReceipt(root,receipt);
  assert.deepEqual(JSON.parse(await readFile(path,"utf8")),receipt);
 } finally { await rm(root,{recursive:true,force:true}); }
});

test("failed or signalled phases cannot be recorded as passed", () => {
 for (const result of [{status:1},{status:null},{status:0,error:new Error("spawn failed")}]) {
  const receipt = {phases:[]};
  assert.throws(()=>runBuildPhase(receipt,"build","fake",[],{},()=>result));
  assert.equal(receipt.phases[0].status,"failed");
  assert(receipt.phases[0].elapsedMs >= 0);
 }
 const receipt = {phases:[]};
 runBuildPhase(receipt,"signature","fake",[],{},()=>({status:0}));
 assert.equal(receipt.phases[0].status,"passed");
});
