import assert from "node:assert/strict";
import { JSDOM } from "jsdom";
const dom = new JSDOM("<!doctype html><div id='root'></div>", { url: "http://localhost" });
Object.assign(globalThis, { window: dom.window, document: dom.window.document, HTMLElement: dom.window.HTMLElement, localStorage: dom.window.localStorage, IS_REACT_ACT_ENVIRONMENT: true });
Object.defineProperty(globalThis, "navigator", { value: dom.window.navigator, configurable: true });
localStorage.setItem("reasonix-lang", "en");
const React = await import("react");
const { act } = React;
const { createRoot } = await import("react-dom/client");
const { LocaleProvider } = await import("../lib/i18n");
const { TauriModelTimingSettings } = await import("../tauri/TauriModelTimingSettings");
type Row = import("../lib/modelRequestTimings").ModelRequestTiming;
const root = createRoot(document.getElementById("root")!);
const calls: string[] = [];
let resolve!: (rows: Row[]) => void;
let mode = "ok";
const rows: Row[] = [
 {stage:"http_attempt",round:7,request:8,http_attempt:1,elapsed_us:1250,request_bytes:12345,status:413},
 {stage:"first_output",round:7,request:8,http_attempt:2,elapsed_us:2500},
];
const api = async (id: string) => {
 calls.push(id);
 if (mode === "error") throw new Error("private details never displayed");
 if (mode === "pending") return new Promise<Row[]>(r => { resolve = r; });
 return rows;
};
const render = async (sessionId?: string) => { await act(async () => root.render(<LocaleProvider><TauriModelTimingSettings sessionId={sessionId} api={api} /></LocaleProvider>)); };
const click = async () => { await act(async () => document.querySelector("button")!.click()); };
try {
 await render(); assert(document.querySelector("button")!.disabled); assert.equal(calls.length,0);
 await render("one"); assert.equal(calls.length,0,"no automatic diagnostic requests");
 await click(); assert.deepEqual(calls,["one"]); assert(document.body.textContent!.includes("12,345 B")); assert(document.body.textContent!.includes("413")); assert(document.body.textContent!.includes("Unknown"));
 assert.equal(rows[0].stage,"http_attempt","display must not mutate API rows");
 mode = "error"; await click(); assert(document.querySelector('[role="alert"]')); assert.equal(document.querySelector("table"),null); assert(!document.body.textContent!.includes("private details"));
 mode = "pending"; await click(); const old = resolve; assert(document.querySelector("button")!.disabled);
 await render("two"); assert(!document.querySelector("button")!.disabled); assert.equal(document.querySelector("table"),null);
 await act(async () => old(rows)); assert.equal(document.querySelector("table"),null,"stale old-session results must not render");
 console.log("PASS model timing panel: body bytes, 413, missing values, errors, explicit refresh and session fence");
} finally { await act(async () => root.unmount()); dom.window.close(); }
