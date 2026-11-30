import assert from "node:assert/strict";
import { mkdir, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { fileURLToPath } from "node:url";
import path from "node:path";
import { createServer } from "vite";
import { chromium } from "playwright";
import { load } from "../scripts/tauri-bridge-stub-loader.mjs";

// Browser plugin not available. Render real components in isolated headless
// Chrome; only native bridge operations are simulated. No user profile is read.
const root = fileURLToPath(new URL("../", import.meta.url));
const output = process.env.REASONIX_PARALLEL_QA_OUTPUT ?? path.join(tmpdir(), "reasonix-parallel-browser");
await mkdir(output, { recursive: true });
const stub = (await load(path.join(root, "src/lib/tauriBridge.ts"), {}, () => {})).source;
const fixture = `
import React from 'react';
import { createRoot } from 'react-dom/client';
import { TauriSessionApp } from '/src/tauri/TauriChatWorkspace.tsx';
import '/src/styles.css';
import '/src/tauri/tauriChatWorkspace.css';
globalThis.isTauri=true;
globalThis.__TAURI_INTERNALS__={invoke:async command=>command==='workspace_external_openers'?[]:null,metadata:{currentWindow:{label:'main'},currentWebview:{label:'main'}},transformCallback:()=>1};
globalThis.__TAURI_EVENT_PLUGIN_INTERNALS__={unregisterListener:()=>{}};
globalThis.__workbenchSessions=['a','b'].map(id=>({sessionId:id,title:'Task '+id.toUpperCase(),workspaceRoot:'/tmp/parallel'}));
globalThis.__historyBySession={a:[{role:'user',content:'Question A'}],b:[{role:'user',content:'Question B'}]};
globalThis.__parallelSessionStates={a:'running',b:'idle'};
globalThis.__runningWork={a:[
  {id:'job-1',kind:'job',label:'Build assets',status:'running',startedAt:10},
  {id:'subagent-1',kind:'subagent',label:'Review code',status:'queued',startedAt:0},
]};
globalThis.__snapshotSequence=10;
globalThis.__parallelLiveStates={a:{active:true,answer:{segments:['A public running response'],streaming:true},progress:{phase:'answering',tools:[]},truncated:false}};
localStorage.setItem('reasonix-lang','zh');
createRoot(document.getElementById('root')).render(<TauriSessionApp/>);
`;
const server = await createServer({
  root, configFile: path.join(root, "vite.config.ts"), server: { host: "127.0.0.1", port: 5199, strictPort: true },
  // Point dependency discovery at the real workspace behind the virtual fixture.
  optimizeDeps: {
    entries: ["src/tauri/TauriChatWorkspace.tsx"],
    holdUntilCrawlEnd: false,
    include: ["react", "react-dom/client", "react/jsx-dev-runtime", "react/jsx-runtime"],
  },
  plugins: [{ name: "parallel-session-qa", enforce: "pre",
    resolveId(id) { if (id === "/parallel-qa.tsx" || id === path.join(root, "parallel-qa.tsx")) return path.join(root, "parallel-qa.tsx"); },
    load(id) {
      const clean = id.split("?")[0];
      if (clean === path.join(root, "parallel-qa.tsx")) return fixture;
      if (clean === path.join(root, "src/lib/tauriBridge.ts")) return stub;
    },
    configureServer(s) { s.middlewares.use("/parallel-qa", async (req, res, next) => {
      if (!["", "/"].includes((req.url ?? "").split("?")[0])) return next();
      res.setHeader("Content-Type", "text/html; charset=utf-8");
      res.end(await s.transformIndexHtml("/parallel-qa", `<!doctype html><html lang='zh'><head><meta charset='utf-8'><meta name='viewport' content='width=device-width, initial-scale=1'><link rel='icon' href='data:,'><title>Reasonix parallel session QA</title></head><body><div id='root'></div><script type='module' src='/parallel-qa.tsx'></script></body></html>`));
    }); },
  }],
});
let browser;
let page;
const errors = [], checks = [], shots = [];
try {
  await server.listen();
  browser = await chromium.launch({ headless: true, executablePath: process.env.REASONIX_QA_CHROME ?? "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" });
  page = await browser.newPage({ viewport: { width: 1440, height: 1000 }, locale: "zh-CN" });
  page.on("pageerror", error => errors.push(error.message));
  page.on("console", message => { if (["error", "warning"].includes(message.type())) errors.push(message.text()); });
  await page.goto("http://127.0.0.1:5199/parallel-qa", { waitUntil: "commit" });
  await page.locator(".tauri-shell").waitFor({ timeout: 60000 });
  assert.equal(await page.title(), "Reasonix parallel session QA");
  const row = id => page.locator(".tauri-session-row").filter({ has: page.locator(".tauri-sidebar__session > span", { hasText: "Task " + id.toUpperCase() }) });
  const project = page.locator(".tauri-project-group").filter({ has: row("b") });
  const heading = project.locator(".tauri-project-group__heading");
  const rename = heading.getByRole("button", { name: /^重命名项目 / });
  const create = heading.getByRole("button", { name: /^在 .+ 中新建对话$/ });
  const archive = row("b").getByRole("button", { name: "归档对话 Task B" });
  const remove = row("b").getByRole("button", { name: "删除对话 Task B" });
  const actionStyle = button => button.evaluate(element => {
    const { opacity, pointerEvents } = getComputedStyle(element);
    return [opacity, pointerEvents];
  });
  const focused = button => button.evaluate(element => element.matches(":focus-visible"));
  const tabTo = async button => {
    for (let i = 0; i < 32; i++) {
      await page.keyboard.press("Tab");
      if (await focused(button)) return;
    }
    assert.fail("Sidebar action was not reachable by Tab");
  };
  for (const button of [rename, create, archive, remove]) {
    assert.deepEqual(await actionStyle(button), ["0", "none"], "hidden action must pass through pointer events");
  }
  await heading.hover();
  assert.deepEqual(await actionStyle(rename), ["1", "auto"]);
  await row("b").locator(".tauri-sidebar__session").hover();
  assert.deepEqual(await actionStyle(archive), ["1", "auto"]);
  await page.mouse.move(900, 500);
  await tabTo(rename);
  assert.deepEqual(await actionStyle(rename), ["1", "auto"]);
  await page.keyboard.press("Tab");
  assert(await focused(create));
  assert.deepEqual(await actionStyle(create), ["1", "auto"]);
  await page.keyboard.press("Shift+Tab");
  assert(await focused(rename));
  await page.keyboard.press("Enter");
  const titleInput = heading.getByRole("textbox", { name: /^重命名项目 / });
  await titleInput.waitFor();
  assert(await focused(titleInput));
  await page.keyboard.press("Escape");
  await tabTo(archive);
  assert.deepEqual(await actionStyle(archive), ["1", "auto"]);
  await page.keyboard.press("Tab");
  assert(await focused(remove));
  assert.deepEqual(await actionStyle(remove), ["1", "auto"]);
  await page.keyboard.press("Shift+Tab");
  assert(await focused(archive));
  const keyboardShot = "sidebar-keyboard-archive.png";
  await row("b").screenshot({ path: path.join(output, keyboardShot) });
  shots.push(keyboardShot);
  await page.keyboard.press("Enter");
  const archiveConfirmation = page.getByRole("group", { name: "确认归档对话", exact: true });
  await archiveConfirmation.getByText(/归档“Task B”/).waitFor();
  await archiveConfirmation.getByRole("button", { name: "取消" }).click();
  checks.push("sidebar actions pass pointer events at rest and reveal on hover or Tab; Enter opens project rename and archive confirmation");
  await row("a").locator(".tauri-sidebar__session").click();
  await page.getByText("A public running response", { exact: true }).waitFor();
  const workButton = page.getByRole("button", { name: "运行中的任务", exact: true });
  const workDialog = page.getByRole("dialog", { name: "运行中的任务" });
  const workReads = () => page.evaluate(() => globalThis.__tauriBridgeCalls.filter(call => call.name === "bridge_running_work"));
  assert.deepEqual(await workReads(), []);
  await page.getByRole("button", { name: "浏览工作区文件", exact: true }).focus();
  await page.keyboard.press("Tab");
  assert(await focused(workButton));
  await page.keyboard.press("Enter");
  await workDialog.getByText("Build assets", { exact: true }).waitFor();
  assert(await workDialog.getByRole("listitem").filter({ hasText: "Review code" }).getByText("排队中").isVisible());
  await page.keyboard.press("Shift+Tab");
  assert(await focused(workDialog.getByRole("button", { name: "关闭" })));
  await page.keyboard.press("Tab");
  assert(await focused(workDialog.getByRole("button", { name: "刷新" })));
  await workDialog.screenshot({ path: path.join(output, "running-work.png") });
  shots.push("running-work.png");
  await page.setViewportSize({ width: 900, height: 680 });
  const workBounds = await workDialog.boundingBox();
  assert(workBounds.x >= 0 && workBounds.x + workBounds.width <= 900);
  assert(workBounds.y >= 0 && workBounds.y + workBounds.height <= 680);
  await workDialog.screenshot({ path: path.join(output, "running-work-900.png") });
  shots.push("running-work-900.png");
  await page.setViewportSize({ width: 1440, height: 1000 });
  await page.evaluate(() => {
    globalThis.__runningWork.a = [];
    globalThis.__emitBridgeEvent({ eventKind: "running_work_changed", sessionId: "b", sequence: 11, payload: {} });
  });
  assert.equal((await workReads()).length, 1);
  await page.evaluate(() => {
    globalThis.__emitBridgeEvent({ eventKind: "running_work_changed", sessionId: "a", sequence: 12, payload: {} });
  });
  await workDialog.getByText("当前会话没有运行中或排队的任务。").waitFor();
  await page.evaluate(() => { globalThis.__runningWorkError = true; });
  await workDialog.getByRole("button", { name: "刷新" }).click();
  await workDialog.getByRole("alert").waitFor();
  await page.evaluate(() => { globalThis.__runningWorkError = false; });
  await workDialog.getByRole("button", { name: "刷新" }).click();
  await workDialog.getByText("当前会话没有运行中或排队的任务。").waitFor();
  await page.keyboard.press("Escape");
  await workDialog.waitFor({ state: "hidden" });
  assert(await workButton.evaluate(element => document.activeElement === element));
  assert((await workReads()).every(call => call.args.sessionId === "a"));
  checks.push("running work loads on opening, follows session events, retries failures and restores focus");
  assert.equal(await row("b").locator(".tauri-sidebar__session").isEnabled(), true);
  await page.locator(".tauri-composer textarea").fill("先分析，暂不修改文件");
  await page.getByRole("button", { name: "提交引导", exact: true }).click();
  await page.getByText("引导已提交", { exact: true }).waitFor();
  assert.equal(await page.locator(".tauri-composer textarea").inputValue(), "");
  assert(await page.evaluate(() => globalThis.__tauriBridgeCalls.some(call => call.name === "bridge_steer" && call.args.sessionId === "a")));
  assert(await page.getByText("A public running response", { exact: true }).isVisible());
  const steerBounds = await page.getByRole("button", { name: "提交引导", exact: true }).boundingBox();
  const stopBounds = await page.getByRole("button", { name: "停止生成", exact: true }).boundingBox();
  assert(steerBounds.x + steerBounds.width <= stopBounds.x, "steering and stop overlap");
  assert(await page.locator(".tauri-steering-card").getByText("先分析，暂不修改文件", {exact:true}).isVisible());
  await page.locator(".tauri-composer textarea").fill("不会提交的引导");
  await page.getByRole("button", {name:"取消引导",exact:true}).click();
  assert.equal(await page.locator(".tauri-composer textarea").inputValue(), "");
  assert.equal(await page.evaluate(() => globalThis.__tauriBridgeCalls.filter(call => call.name === "bridge_steer").length), 1);
  checks.push("guidance has explicit submit/cancel and displays submitted content");
  await page.locator(".tauri-composer textarea").fill("A unsent draft");
  await row("b").locator(".tauri-sidebar__session").click();
  await page.getByText("Question B", { exact: true }).waitFor();
  await workButton.click();
  await workDialog.getByText("当前会话没有运行中或排队的任务。").waitFor();
  assert.equal((await workReads()).at(-1).args.sessionId, "b");
  await page.keyboard.press("Escape");
  await workDialog.waitFor({ state: "hidden" });
  assert.equal(await page.locator(".tauri-composer textarea").inputValue(), "");
  await page.locator(".tauri-composer textarea").fill("B independent task");
  await page.getByRole("button", { name: "发送消息", exact: true }).click();
  await page.getByRole("button", { name: "停止生成", exact: true }).waitFor();
  assert(await page.evaluate(() => globalThis.__tauriBridgeCalls.some(call => call.name === "bridge_submit" && call.args.sessionId === "b")));
  checks.push("A remains selectable during B submission and drafts stay separate");
  await row("a").locator(".tauri-sidebar__session").click();
  await page.getByText("A public running response", { exact: true }).waitFor();
  assert.equal(await page.locator(".tauri-composer textarea").inputValue(), "A unsent draft");
  assert.equal(await page.evaluate(() => globalThis.__tauriBridgeCalls.filter(call => call.name === "bridge_cancel").length), 0);
  checks.push("returning to A restores public in-flight output without cancellation");
  await row("b").hover();
  const visibleBounds = await row("b").evaluate(element => {
    const badge = element.querySelector(".tauri-session-activity").getBoundingClientRect();
    const archive = element.querySelector(".tauri-session-row__archive").getBoundingClientRect();
    return { badgeRight: badge.right, archiveLeft: archive.left };
  });
  assert(visibleBounds.badgeRight <= visibleBounds.archiveLeft, "hover actions overlap activity badge");
  await page.mouse.move(900, 500);
  assert.equal(await row("b").locator(".tauri-session-row__delete").evaluate(element => getComputedStyle(element).opacity), "0");
  checks.push("background activity badge stays clear of disabled row actions");
  for (const theme of ["light", "dark"]) {
    await page.evaluate(theme => document.documentElement.setAttribute("data-theme", theme), theme);
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth), false);
    const name = `parallel-${theme}-1440.png`;
    await page.screenshot({ path: path.join(output, name) }); shots.push(name);
  }
  await page.getByRole("button", { name: "停止生成", exact: true }).click();
  await page.waitForFunction(() => globalThis.__tauriBridgeCalls.some(call => call.name === "bridge_cancel" && call.args.sessionId === "a"));
  assert.equal(await page.evaluate(() => globalThis.__tauriBridgeCalls.filter(call => call.name === "bridge_cancel" && call.args.sessionId === "b").length), 0);
  checks.push("Stop A does not submit cancellation for B");
  assert.equal(await page.locator("vite-error-overlay").count(), 0);
  assert.deepEqual(errors, []);
  await writeFile(path.join(output, "report.json"), JSON.stringify({ checks, errors, shots, browser: "Browser plugin not available; existing Playwright and headless Chrome", nativeBridge: "isolated simulation; actual core parallelism is covered by Go controller tests" }, null, 2));
  console.log(JSON.stringify({ checks, errors, shots }));
} catch (error) {
  await writeFile(path.join(output, "failure.json"), JSON.stringify({ error: String(error), errors, body: await page?.locator("body").innerText() }, null, 2));
  await page?.screenshot({ path: path.join(output, "failure.png"), timeout: 5000 }).catch(() => {});
  throw error;
} finally { await browser?.close(); await server.close(); }
