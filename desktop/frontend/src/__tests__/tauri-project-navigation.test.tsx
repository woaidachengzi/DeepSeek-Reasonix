// Run with the SVG/CSS/Tauri stub loaders, then --import tsx.
import assert from "node:assert/strict";
import { JSDOM } from "jsdom";

const dom = new JSDOM("<!doctype html><html><body><div id='root'></div></body></html>", { url: "http://localhost/", pretendToBeVisual: true });
Object.assign(globalThis, { window: dom.window, document: dom.window.document, HTMLElement: dom.window.HTMLElement, Event: dom.window.Event, MouseEvent: dom.window.MouseEvent, localStorage: dom.window.localStorage, IS_REACT_ACT_ENVIRONMENT: true });
Object.defineProperty(globalThis, "navigator", { value: dom.window.navigator, configurable: true });
(globalThis as typeof globalThis & { isTauri?: boolean }).isTauri = true;
(dom.window as unknown as { __TAURI__?: unknown }).__TAURI__ = { core: { invoke: () => Promise.resolve(null) } };
(globalThis as unknown as { __workbenchSessions: unknown[]; __previewFirstUsers: Record<string, string>; __workbenchPages: unknown[] }).__workbenchSessions = [
  { sessionId: "old-alpha", workspaceRoot: "/work/alpha", title: "新的会话" },
  { sessionId: "recent-beta", workspaceRoot: "/work/beta", title: "Beta task" },
];
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [
  { sessions: [
    { sessionId: "missing-alpha", title: "丢失文件会话", workspaceRoot: "/work/alpha", state: "missing", missing: true },
    { sessionId: "old-alpha", workspaceRoot: "/work/alpha", title: "新的会话" },
    { sessionId: "recent-beta", workspaceRoot: "/work/beta", title: "Beta task" },
  ], nextCursor: { position: 3, id: "recent-beta", snapshotId: "a".repeat(64) }, total: 4, source: "identity" },
  { sessions: [{ sessionId: "older-gamma", workspaceRoot: "/work/gamma", title: "Gamma task" }], nextCursor: null, total: 3, source: "identity" },
];
(globalThis as unknown as { __previewFirstUsers: Record<string, string> }).__previewFirstUsers = { "old-alpha": "整理报告并加测试" };
(globalThis as unknown as { __unavailableWorkspaceRoots: string[] }).__unavailableWorkspaceRoots = ["/work/alpha"];

(globalThis as typeof globalThis & { __savedProjectFolders: unknown[] }).__savedProjectFolders = [
  { root: "/work/empty", title: "Saved empty project" },
];

const React = await import("react");
const { act } = React;
const { createRoot } = await import("react-dom/client");
const { TauriSessionApp } = await import("../tauri/TauriChatWorkspace");
let root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.equal(document.querySelectorAll(".tauri-project-group").length, 3);
assert.ok(document.querySelector<HTMLButtonElement>('[aria-label="切换到项目 Saved empty project（历史会话尚未加载，先加载更多）"]')?.disabled);
assert.ok(document.querySelector('[aria-label="在 Saved empty project 中新建对话"]'));
assert.match(document.body.textContent ?? "", /整理报告并加测试/);
assert.ok((globalThis as unknown as { __tauriBridgeCalls: Array<{ name: string; args: { titles?: { sessionId: string; title: string }[] } }> }).__tauriBridgeCalls
  .some(call => call.name === "backfill_workbench_titles" && call.args.titles?.some(item => item.sessionId === "old-alpha" && item.title === "整理报告并加测试")), "default session title is replaced from the first user turn");
const calls = (globalThis as unknown as { __tauriBridgeCalls: Array<{ name: string; args: Record<string, string> }> }).__tauriBridgeCalls;
assert.ok(calls.some(call => call.name === "workbench_project_folders"));
assert.ok(calls.some(call => call.name === "set_tray_locale" && call.args.locale === "en"),
  "Auto language resolves navigator English and synchronizes the native tray on mount");
assert.ok(!calls.some(call => call.name === "set_desktop_language"),
  "runtime tray synchronization does not persist an explicit language over Auto");
assert.ok(calls.some(call => call.name === "bridge_session_previews"));
assert.ok(calls.some(call => call.name === "backfill_workbench_titles"));
const searchInput = document.querySelector<HTMLInputElement>('[aria-label="搜索会话和项目"]');
assert.ok(searchInput);
const searchFor = async (query: string) => {
  await act(async () => {
    Object.getOwnPropertyDescriptor(dom.window.HTMLInputElement.prototype, "value")!.set!.call(searchInput, query);
    searchInput.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  });
};
await searchFor("Beta task");
assert.ok(document.querySelector('.tauri-project-group[aria-label="beta"]'));
assert.equal(document.querySelector('.tauri-project-group[aria-label="alpha"]'), null);
assert.match(document.body.textContent ?? "", /仅搜索已加载的会话/);
await searchFor("Gamma task");
assert.match(document.body.textContent ?? "", /没有匹配的会话或项目/);
await searchFor("Saved empty project");
assert.ok(document.querySelector('.tauri-project-group[aria-label="Saved empty project"]'));
await act(async () => { document.querySelector<HTMLButtonElement>('[aria-label="清除会话搜索"]')?.click(); });
assert.equal(searchInput.value, "");
assert.equal(document.querySelectorAll(".tauri-project-group").length, 3);
const loadMore = document.querySelector<HTMLButtonElement>('[aria-label="加载更多会话"]');
assert.ok(loadMore);
await act(async () => { loadMore.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.body.textContent ?? "", /Gamma task/);
assert.equal(document.querySelector('[aria-label="加载更多会话"]'), null);
const continuationCall = calls.find(call => call.name === "workbench_session_page" && Boolean(call.args.cursor));
assert.ok(continuationCall, "continuation requests preserve the server cursor");
assert.equal((continuationCall.args.cursor as unknown as { snapshotId: string }).snapshotId, "a".repeat(64));

const missingRow = document.querySelector<HTMLButtonElement>('[aria-label="丢失文件会话（文件缺失）"]');
assert.ok(missingRow?.disabled);
assert.match(missingRow?.textContent ?? "", /文件缺失/);
assert.ok(document.querySelector<HTMLButtonElement>('[aria-label="删除对话 丢失文件会话"]'), "missing sessions remain explicitly deletable");
await act(async () => { await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.body.textContent ?? "", /工作区不可用/);
assert.ok(document.querySelector<HTMLButtonElement>('[aria-label="在 alpha 中新建对话"]')?.disabled);
assert.ok(!document.querySelector<HTMLButtonElement>('[aria-label="在 beta 中新建对话"]')?.disabled);

const select = document.querySelector<HTMLButtonElement>('[aria-label="切换到项目 beta"]');
assert.ok(select);
const alphaSelect = document.querySelector<HTMLButtonElement>('[aria-label="切换到项目 alpha（工作区不可用）"]');
assert.ok(alphaSelect);
await act(async () => { alphaSelect.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.ok(calls.some(call => call.name === "bridge_switch_session" && call.args.sessionId === "old-alpha"), "project switching skips the newest missing session");
await act(async () => { select.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.ok(calls.some(call => call.name === "bridge_switch_session" && call.args.sessionId === "recent-beta" && call.args.workspaceRoot === "/work/beta"));

const create = document.querySelector<HTMLButtonElement>('[aria-label="在 beta 中新建对话"]');
assert.ok(create);
const bridgeCallsBeforeDraft = calls.filter(call => call.name === "bridge_switch_session").length;
const rememberedBeforeDraft = calls.filter(call => call.name === "remember_workbench_session").length;
await act(async () => { create.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.body.textContent ?? "", /把复杂的事/);
assert.equal(calls.filter(call => call.name === "bridge_switch_session").length, bridgeCallsBeforeDraft, "new chat stays local until Send");
assert.equal(calls.filter(call => call.name === "remember_workbench_session").length, rememberedBeforeDraft, "an empty draft is not stored");
assert.ok(![...document.querySelectorAll<HTMLButtonElement>(".tauri-sidebar__session")].some(button => button.textContent?.trim() === "新对话"), "an empty draft has no sidebar row");
const composer = document.querySelector<HTMLTextAreaElement>(".tauri-composer textarea");
assert.ok(composer);
await act(async () => {
  Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value")!.set!.call(composer, "修复侧栏显示问题");
  composer.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
});
assert.equal(calls.filter(call => call.name === "bridge_switch_session").length, bridgeCallsBeforeDraft, "typing in a draft does not open a session");
await act(async () => { create.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.equal(document.querySelector<HTMLTextAreaElement>(".tauri-composer textarea")?.value, "", "new chat discards an unsent draft");
assert.equal(calls.filter(call => call.name === "bridge_switch_session").length, bridgeCallsBeforeDraft, "repeated New still does not open a session");
assert.equal(calls.filter(call => call.name === "remember_workbench_session").length, rememberedBeforeDraft, "repeated New still stores no row");
await act(async () => {
  const textarea = document.querySelector<HTMLTextAreaElement>(".tauri-composer textarea");
  assert.ok(textarea);
  Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value")!.set!.call(textarea, "修复侧栏显示问题");
  textarea.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
});
const pageReadsBeforeFirstSend = calls.filter(call => call.name === "workbench_session_page").length;
await act(async () => {
  document.querySelector<HTMLButtonElement>('[aria-label="发送消息"]')?.click();
  await new Promise(resolve => setTimeout(resolve, 130));
});
assert.ok(calls.some(call => call.name === "bridge_switch_session" && call.args.sessionId === "tauri-stub-session" && call.args.workspaceRoot === "/work/beta"));
assert.ok(calls.some(call => call.name === "bridge_submit" && call.args.sessionId === "tauri-stub-session"));
assert.ok(calls.some(call => call.name === "remember_workbench_session" && call.args.sessionId === "tauri-stub-session"), "first accepted send stores the session");
assert.ok(calls.filter(call => call.name === "workbench_session_page").length > pageReadsBeforeFirstSend, "first send refreshes the identity-backed sidebar");
assert.ok(calls.some(call => call.name === "backfill_workbench_titles" && JSON.stringify(call.args).includes("修复侧栏显示问题")));
assert.match(document.body.textContent ?? "", /修复侧栏显示问题/);
await act(async () => { root.unmount(); });

(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [
  { sessions: [{ sessionId: "stale-first-page", title: "旧快照" }], nextCursor: { position: 1, id: "stale-first-page", snapshotId: "b".repeat(64) }, total: 2, source: "identity" },
  new Error("session catalog changed while paging; restart the session list"),
  { sessions: [{ sessionId: "fresh-first-page", title: "新快照" }], nextCursor: null, total: 1, source: "legacy" },
];
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.body.textContent ?? "", /旧快照/);
const staleLoadMore = document.querySelector<HTMLButtonElement>('[aria-label="加载更多会话"]');
assert.ok(staleLoadMore);
await act(async () => { staleLoadMore.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.body.textContent ?? "", /新快照/);
assert.doesNotMatch(document.body.textContent ?? "", /旧快照/);
assert.equal(document.querySelector('[aria-label="加载更多会话"]'), null);
await act(async () => { root.unmount(); });

(globalThis as unknown as { __failSessionCatalogShadow: boolean }).__failSessionCatalogShadow = true;
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [
  { sessions: [{ sessionId: "identity-before-audit", title: "审计前身份页" }], nextCursor: null, total: 1, source: "identity" },
  { sessions: [{ sessionId: "legacy-after-audit-failure", title: "审计失败后的 JSON 回退" }], nextCursor: null, total: 1, source: "legacy" },
  { sessions: [{ sessionId: "verified-after-retry", title: "重查后身份目录" }], nextCursor: null, total: 1, source: "identity" },
];
root = createRoot(document.getElementById("root")!);
await act(async () => {
  root.render(React.createElement(TauriSessionApp));
  await new Promise(resolve => setTimeout(resolve, 0));
  await new Promise(resolve => setTimeout(resolve, 0));
});
assert.match(document.body.textContent ?? "", /审计失败后的 JSON 回退/);
assert.doesNotMatch(document.body.textContent ?? "", /审计前身份页/);
assert.match(document.body.textContent ?? "", /最多 50 条/);
const retryDirectory = document.querySelector<HTMLButtonElement>('[aria-label="刷新会话"]');
assert.ok(retryDirectory, "legacy fallback offers an explicit recheck");
await act(async () => { retryDirectory.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.body.textContent ?? "", /重查后身份目录/);
assert.doesNotMatch(document.body.textContent ?? "", /审计失败后的 JSON 回退/);
await act(async () => { root.unmount(); });

(globalThis as unknown as { __failSessionCatalogShadow: boolean }).__failSessionCatalogShadow = true;
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [
  { sessions: [{ sessionId: "unverified-audit-page", title: "审计失效后残留的身份页" }], nextCursor: null, total: 1, source: "identity" },
  new Error("legacy catalog unavailable"),
];
root = createRoot(document.getElementById("root")!);
await act(async () => {
  root.render(React.createElement(TauriSessionApp));
  await new Promise(resolve => setTimeout(resolve, 0));
  await new Promise(resolve => setTimeout(resolve, 0));
});
assert.doesNotMatch(document.body.textContent ?? "", /审计失效后残留的身份页/);
assert.match(document.body.textContent ?? "", /legacy catalog unavailable/);
assert.equal(document.querySelector('[aria-label="加载更多会话"]'), null);
await act(async () => { root.unmount(); });

(globalThis as unknown as { __failSessionCatalogShadow: boolean }).__failSessionCatalogShadow = false;
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [
  { sessions: [{ sessionId: "unverified-continuation-page", title: "续页回读失败后残留的身份页" }], nextCursor: { position: 1, id: "unverified-continuation-page", snapshotId: "c".repeat(64) }, total: 2, source: "identity" },
  new Error("session directory changed while paging"),
  new Error("session catalog shadow unavailable"),
];
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
const failedRestartLoadMore = document.querySelector<HTMLButtonElement>('[aria-label="加载更多会话"]');
assert.ok(failedRestartLoadMore);
await act(async () => { failedRestartLoadMore.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.doesNotMatch(document.body.textContent ?? "", /续页回读失败后残留的身份页/);
assert.match(document.body.textContent ?? "", /session catalog shadow unavailable/);
assert.equal(document.querySelector('[aria-label="加载更多会话"]'), null);
await act(async () => { root.unmount(); });

// Deletion recovery is sourced from SQLite even when the ordinary sidebar
// catalog cannot be loaded at all.
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [new Error("recent catalog unavailable")];
(globalThis as unknown as { __pendingSessionDeletes: unknown[] }).__pendingSessionDeletes = [
  { id: "orphan-pending-delete", title: "独立恢复记录" },
];
root = createRoot(document.getElementById("root")!);
await act(async () => {
  root.render(React.createElement(TauriSessionApp));
  await new Promise(resolve => setTimeout(resolve, 0));
  await new Promise(resolve => setTimeout(resolve, 0));
});
assert.match(document.body.textContent ?? "", /recent catalog unavailable/);
assert.match(document.body.textContent ?? "", /会话列表暂不可用/);
assert.doesNotMatch(document.body.textContent ?? "", /还没有对话，开始一个新话题吧/);
assert.match(document.body.textContent ?? "", /待完成删除/);
assert.ok(document.querySelector<HTMLButtonElement>('[aria-label="继续删除 独立恢复记录"]'));
await act(async () => { root.unmount(); });

// The standalone shadow check can be clean just before the guarded first-page
// command observes a new drift. A legacy page must stay labeled as legacy.
(globalThis as unknown as { __workbenchSessions: unknown[] }).__workbenchSessions = [
  { sessionId: "before-race", title: "审计时的身份页" },
];
(globalThis as unknown as { __pendingSessionDeletes: unknown[] }).__pendingSessionDeletes = [];
(globalThis as unknown as { __failSessionCatalogShadow: boolean }).__failSessionCatalogShadow = false;
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [
  { sessions: [{ sessionId: "before-race", title: "审计时的身份页" }], nextCursor: null, total: 1, source: "identity" },
  { sessions: [{ sessionId: "after-race", title: "漂移后的兼容页" }], nextCursor: null, total: 1, source: "legacy" },
];
localStorage.setItem("reasonix.tauri.default-workspace.v1", "/work/persisted");
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.querySelector(".tauri-workspace-button")?.textContent ?? "", /\/work\/persisted/, "a new Preview window restores the saved default workspace");
await act(async () => {
  document.querySelector<HTMLButtonElement>(".tauri-sidebar__new")?.click();
  const textarea = document.querySelector<HTMLTextAreaElement>(".tauri-composer textarea");
  assert.ok(textarea);
  Object.getOwnPropertyDescriptor(dom.window.HTMLTextAreaElement.prototype, "value")!.set!.call(textarea, "触发目录重查");
  textarea.dispatchEvent(new dom.window.Event("input", { bubbles: true }));
  document.querySelector<HTMLButtonElement>('[aria-label="发送消息"]')?.click();
  await new Promise(resolve => setTimeout(resolve, 130));
  await new Promise(resolve => setTimeout(resolve, 0));
});
assert.match(document.body.textContent ?? "", /漂移后的兼容页/);
assert.ok(calls.some(call => call.name === "bridge_switch_session" && call.args.workspaceRoot === "/work/persisted"), "sidebar New uses the saved default workspace on first Send");
assert.doesNotMatch(document.body.textContent ?? "", /审计时的身份页/);
assert.match(document.body.textContent ?? "", /最多 50 条/);
assert.ok(document.querySelector<HTMLButtonElement>('[aria-label="刷新会话"]'));
await act(async () => { root.unmount(); });

let rejectAudit!: (reason: Error) => void;
let resolveOldContinuation!: (page: unknown) => void;
const delayedAudit = new Promise<unknown>((_, reject) => { rejectAudit = reject; });
const delayedContinuation = new Promise<unknown>(resolve => { resolveOldContinuation = resolve; });
(globalThis as unknown as { __workbenchSessions: unknown[] }).__workbenchSessions = [
  { sessionId: "old-first", title: "旧身份首屏" },
];
(globalThis as unknown as { __sessionCatalogShadowResponses: unknown[] }).__sessionCatalogShadowResponses = [delayedAudit];
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [
  { sessions: [{ sessionId: "old-first", title: "旧身份首屏" }], nextCursor: { position: 0, id: "old-first", snapshotId: "d".repeat(64) }, total: 2, source: "identity" },
  delayedContinuation,
  { sessions: [{ sessionId: "fallback-first", title: "审计失败后的兼容首屏" }], nextCursor: null, total: 1, source: "legacy" },
];
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
await act(async () => {
  document.querySelector<HTMLButtonElement>('[aria-label="加载更多会话"]')?.click();
  await new Promise(resolve => setTimeout(resolve, 0));
});
await act(async () => { rejectAudit(new Error("shadow changed during continuation")); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.body.textContent ?? "", /审计失败后的兼容首屏/);
assert.match(document.body.textContent ?? "", /最多 50 条/);
await act(async () => {
  resolveOldContinuation({ sessions: [{ sessionId: "stale-second", title: "过时的身份续页" }], nextCursor: null, total: 2, source: "identity" });
  await new Promise(resolve => setTimeout(resolve, 0));
});
assert.doesNotMatch(document.body.textContent ?? "", /过时的身份续页/);
assert.match(document.body.textContent ?? "", /最多 50 条/);
await act(async () => { root.unmount(); });

// A manual rename can win while the first-message backfill request is in
// flight. Render the bridge's resolved title, never the stale candidate.
(globalThis as unknown as { __workbenchSessions: unknown[] }).__workbenchSessions = [
  { sessionId: "concurrent-rename", title: "新的会话", workspaceRoot: "/work/alpha" },
];
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [
  { sessions: [{ sessionId: "concurrent-rename", title: "新的会话", workspaceRoot: "/work/alpha" }], nextCursor: null, total: 1, source: "identity" },
];
(globalThis as unknown as { __previewFirstUsers: Record<string, string> }).__previewFirstUsers = {
  "concurrent-rename": "首条消息建议标题",
};
(globalThis as unknown as { __backfillTitleOverrides: Record<string, string> }).__backfillTitleOverrides = {
  "concurrent-rename": "用户手动标题",
};
(globalThis as unknown as { __sessionCatalogShadowResponses: unknown[] }).__sessionCatalogShadowResponses = [];
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.ok([...document.querySelectorAll<HTMLButtonElement>(".tauri-sidebar__session")]
  .some(button => button.textContent?.includes("用户手动标题")));
assert.ok(![...document.querySelectorAll<HTMLButtonElement>(".tauri-sidebar__session")]
  .some(button => button.textContent?.includes("首条消息建议标题")));
await act(async () => { root.unmount(); });

// A pending initial request is a loading state, not an empty history.
let resolveInitialPage!: (page: unknown) => void;
const delayedInitialPage = new Promise<unknown>(resolve => { resolveInitialPage = resolve; });
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [delayedInitialPage];
(globalThis as unknown as { __workbenchSessions: unknown[] }).__workbenchSessions = [];
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.body.textContent ?? "", /正在加载对话/);
assert.doesNotMatch(document.body.textContent ?? "", /还没有对话，开始一个新话题吧/);
await act(async () => {
  resolveInitialPage({ sessions: [{ sessionId: "loaded", title: "加载完成的会话" }], nextCursor: null, total: 1, source: "identity" });
  await new Promise(resolve => setTimeout(resolve, 0));
});
assert.match(document.body.textContent ?? "", /加载完成的会话/);
assert.doesNotMatch(document.body.textContent ?? "", /正在加载对话/);
await act(async () => { root.unmount(); });

// Empty project removal persists on remount; populated (including archived)
// roots stay protected even when a search hides their rows.
(globalThis as typeof globalThis & { __savedProjectFolders: unknown[] }).__savedProjectFolders = [{ root: "/work/removable", title: "可移除空项目" }];
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [];
(globalThis as unknown as { __workbenchSessions: unknown[] }).__workbenchSessions = [{ sessionId: "kept-chat", workspaceRoot: "/work/kept", title: "保留对话" }];
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.equal(document.querySelector('[aria-label="移除空项目 kept"]'), null);
const removeEmptyProject = () => document.querySelector<HTMLButtonElement>('[aria-label="移除空项目 可移除空项目"]');
assert.ok(removeEmptyProject());
(globalThis as typeof globalThis & { __removeProjectFolderFailure: boolean }).__removeProjectFolderFailure = true;
await act(async () => { removeEmptyProject()!.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.ok(removeEmptyProject(), "failed persistence leaves the project available for retry");
assert.match(document.body.textContent ?? "", /无法移除项目.*请重试移除/);
(globalThis as typeof globalThis & { __removeProjectFolderFailure: boolean }).__removeProjectFolderFailure = false;
await act(async () => { removeEmptyProject()!.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.equal(removeEmptyProject(), null);
assert.ok(document.querySelector('.tauri-project-group[aria-label="kept"]'), "removing a saved root preserves other conversations");
assert.ok(calls.some(call => call.name === "remove_workbench_project_folder" && call.args.root === "/work/removable"));
await act(async () => { root.unmount(); });
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.equal(removeEmptyProject(), null, "removed empty projects do not return after reload");
await act(async () => { root.unmount(); });

const missingProjectFixture = globalThis as typeof globalThis & {
  __savedProjectFolders: unknown[];
  __missingWorkspaceRoots: string[];
};
missingProjectFixture.__savedProjectFolders = [{ root: "/work/gone", title: "Gone folder" }];
missingProjectFixture.__missingWorkspaceRoots = ["/work/gone", "/work/kept"];
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
const missingProject = () => document.querySelector<HTMLButtonElement>('[aria-label="切换到项目 Gone folder（工作区不可用）"]');
const removeGoneCalls = () => calls.filter(call => call.name === "remove_workbench_project_folder" && call.args.root === "/work/gone");
const originalConfirm = window.confirm;
window.confirm = message => { assert.match(message, /\/work\/gone/); return false; };
assert.ok(missingProject());
await act(async () => { missingProject()!.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.ok(missingProject(), "cancelling preserves the saved project");
assert.equal(removeGoneCalls().length, 0);
assert.equal(document.querySelector('[aria-label="移除空项目 kept"]'), null, "missing folders with history remain protected");

window.confirm = () => { missingProjectFixture.__missingWorkspaceRoots = ["/work/kept"]; return true; };
await act(async () => { missingProject()!.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.ok(missingProject(), "native refusal preserves a folder that returned before confirmation");

missingProjectFixture.__missingWorkspaceRoots = ["/work/gone", "/work/kept"];
window.confirm = () => true;
await act(async () => { missingProject()!.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.equal(document.querySelector('.tauri-project-group[aria-label="Gone folder"]'), null);
const goneRemovals = removeGoneCalls();
assert.equal(Reflect.get(goneRemovals[goneRemovals.length - 1]!.args, "onlyIfMissing"), true);
assert.ok(document.querySelector('.tauri-project-group[aria-label="kept"]'));
window.confirm = originalConfirm;
missingProjectFixture.__missingWorkspaceRoots = [];
await act(async () => { root.unmount(); });

// The native picker and Storage page edit a Preview-only default used by New.
localStorage.removeItem("reasonix.tauri.default-workspace.v1");
(globalThis as unknown as { __chosenWorkspaceRoot: string }).__chosenWorkspaceRoot = "/work/chosen";
(globalThis as unknown as { __workbenchPages: unknown[] }).__workbenchPages = [
  { sessions: [], nextCursor: null, total: 0, source: "identity" },
];
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
await act(async () => { document.querySelector<HTMLButtonElement>(".tauri-workspace-button")?.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.equal(localStorage.getItem("reasonix.tauri.default-workspace.v1"), "/work/chosen", "native workspace selection persists the Preview default");
(globalThis as unknown as { __unavailableWorkspaceRoots: string[] }).__unavailableWorkspaceRoots = ["/work/chosen"];
await act(async () => { document.querySelector<HTMLButtonElement>(".tauri-sidebar__diagnostics")?.click(); });
await act(async () => { [...document.querySelectorAll<HTMLButtonElement>(".tauri-settings-nav-item")].find(button => ["存储", "Storage & paths"].includes(button.textContent?.trim() ?? ""))?.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.equal(document.querySelector<HTMLInputElement>('input[aria-label="新对话默认工作区"], input[aria-label="Default workspace for new chats"], input[aria-label="新對話的預設工作區"]')?.value, "/work/chosen", "Storage shows the saved default in the active locale");
assert.ok(document.querySelector(".tauri-storage-path__warning")?.textContent, "Storage warns when the saved folder is unavailable");
await act(async () => { [...document.querySelectorAll<HTMLButtonElement>(".tauri-storage-path__select")].find(button => ["清除", "Clear"].includes(button.textContent?.trim() ?? ""))?.click(); });
assert.equal(localStorage.getItem("reasonix.tauri.default-workspace.v1"), null, "Storage can clear the default workspace");
(globalThis as unknown as { __unavailableWorkspaceRoots: string[] }).__unavailableWorkspaceRoots = [];
(globalThis as unknown as { __chosenWorkspaceRoot: string }).__chosenWorkspaceRoot = "/work/restored";
await act(async () => { [...document.querySelectorAll<HTMLButtonElement>(".tauri-storage-path__select")].find(button => ["选择", "Choose"].includes(button.textContent?.trim() ?? ""))?.click(); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.equal(localStorage.getItem("reasonix.tauri.default-workspace.v1"), "/work/restored", "Storage can select another default workspace");
await act(async () => { root.unmount(); });
(globalThis as typeof globalThis & { __trayLocaleFailure?: boolean }).__trayLocaleFailure = true;
root = createRoot(document.getElementById("root")!);
await act(async () => { root.render(React.createElement(TauriSessionApp)); await new Promise(resolve => setTimeout(resolve, 0)); });
assert.match(document.body.textContent ?? "", /Could not update the tray language|托盘语言未能更新/,
  "native tray failure gives a retry instruction while the workbench stays usable");
assert.doesNotMatch(document.body.textContent ?? "", /private tray failure/);
await act(async () => { root.unmount(); });
console.log("tauri project navigation, native tray locale and legacy title backfill: OK");
