// Run: node --import tsx src/__tests__/local-image-links.test.tsx
// The native adapter is stubbed: no file association or application is opened.
import assert from "node:assert/strict";
import { JSDOM } from "jsdom";

const dom = new JSDOM("<!doctype html><html><body></body></html>", {
  url: "https://reasonix.local/",
  pretendToBeVisual: true,
});
Object.assign(globalThis, {
  window: dom.window,
  document: dom.window.document,
  HTMLElement: dom.window.HTMLElement,
  Node: dom.window.Node,
  localStorage: dom.window.localStorage,
  IS_REACT_ACT_ENVIRONMENT: true,
});
Object.defineProperty(globalThis, "navigator", { value: dom.window.navigator, configurable: true });
const host = globalThis as typeof globalThis & { isTauri?: boolean };
host.isTauri = true;
const nativeCalls: Array<{ command: string; args?: Record<string, unknown> }> = [];
const win = dom.window as unknown as {
  __TAURI_INTERNALS__: { invoke: (command: string, args?: Record<string, unknown>) => Promise<unknown> };
};
win.__TAURI_INTERNALS__ = { invoke: async (command, args) => {
  nativeCalls.push({ command, args });
  if (command === "local_path_openers") return {
    openers: [{ id: "local-editor", name: "Local Editor", kind: "editor" }], preferred: "",
  };
  if (command === "save_local_path_as") return "";
} };

const { createElement: h, act, StrictMode } = await import("react");
const { createRoot } = await import("react-dom/client");
const { RichMarkdownLink } = await import("../components/githubLink");
const { MarkdownImagePreviewContext, MarkdownImageResolverContext } = await import("../components/MarkdownImageContext");
const { LocalPathActionContext } = await import("../components/SourceReferenceContext");
const { ToastProvider } = await import("../lib/toast");
const { t } = await import("../lib/i18n");
type View = import("../lib/markdownImage").MarkdownImageView;
type Preview = import("../components/MarkdownImageContext").MarkdownImagePreview;
type Resolver = (source: string) => Promise<View>;

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

const path = "/workspace/reports/豪鹏科技 原图.svg";
const previewURL = "data:image/png;base64,FIXTURE";
const openCommands = () => nativeCalls.filter(call => call.command === "open_local_path" || call.command === "open_local_path_with");
function clearNativeCalls() { nativeCalls.length = 0; }

interface SurfaceOptions {
  path?: string;
  resolver?: Resolver | null;
  preview?: ((image: Preview) => void) | null;
  remote?: ((path: string) => void) | null;
  strict?: boolean;
}

async function surface(initial: SurfaceOptions) {
  const container = document.createElement("div");
  document.body.append(container);
  const root = createRoot(container);
  const render = async (options: SurfaceOptions) => {
    const filePath = options.path ?? path;
    let body: import("react").ReactElement = h(ToastProvider, null,
      h(LocalPathActionContext.Provider, { value: options.remote ?? null },
        h(MarkdownImageResolverContext.Provider, { value: options.resolver ?? null },
          h(MarkdownImagePreviewContext.Provider, { value: options.preview ?? null },
            h(RichMarkdownLink, { href: new URL(`file://${filePath}`).href, children: "Original chart" }),
          ),
        ),
      ),
    );
    if (options.strict) body = h(StrictMode, null, body);
    await act(async () => root.render(body));
  };
  await render(initial);
  const anchor = () => {
    const value = container.querySelector<HTMLAnchorElement>("a");
    assert.ok(value, "original file link should remain accessible");
    return value;
  };
  const click = async (button = 0) => {
    await act(async () => { anchor().dispatchEvent(new dom.window.MouseEvent(button === 0 ? "click" : "auxclick", {
      button, bubbles: true, cancelable: true,
    })); });
  };
  const menu = async () => {
    await act(async () => { anchor().dispatchEvent(new dom.window.MouseEvent("contextmenu", {
      bubbles: true, cancelable: true, clientX: 24, clientY: 24,
    })); });
    const value = document.querySelector<HTMLElement>('[role="menu"]');
    assert.ok(value, "local file context menu should be available");
    return value;
  };
  const choose = async (label: string) => {
    const value = await menu();
    const action = Array.from(value.querySelectorAll<HTMLButtonElement>('[role="menuitem"]'))
      .find(item => item.textContent?.includes(label));
    assert.ok(action, `missing explicit file action: ${label}`);
    await act(async () => action.click());
  };
  const unmount = async () => { await act(async () => root.unmount()); container.remove(); };
  return { container, render, click, menu, choose, unmount };
}

// Default activation of every supported extension uses the owned image path.
for (const extension of ["svg", "SVG", "png", "jpg", "jpeg", "gif", "webp"]) {
  clearNativeCalls();
  const resolved: string[] = [];
  const previews: Preview[] = [];
  const source = `/workspace/reports/中文 原图.${extension}`;
  const resolver: Resolver = async value => { resolved.push(value); return { url: previewURL, filename: "Owned chart" }; };
  const view = await surface({ path: source, resolver, preview: image => previews.push(image), strict: true });
  await view.click();
  await view.click(1);
  assert.deepEqual(resolved, [source, source], `${extension} clicks must use the decoded workspace path`);
  assert.equal(previews.length, 2, `${extension} opens a preview on left and middle clicks`);
  assert.ok(previews.every(image => image.url === previewURL), "only resolved pixels reach the viewer");
  assert.equal(openCommands().length, 0, "default image activation cannot launch a system-associated VM application");
  await view.click(2);
  assert.equal(previews.length, 2, "right-button auxclick is not a preview activation");
  await view.unmount();
}

// Explicit native actions remain available; the preview action is distinct.
{
  clearNativeCalls();
  let resolutions = 0;
  const previews: Preview[] = [];
  const view = await surface({ resolver: async () => { resolutions++; return { url: previewURL }; }, preview: image => previews.push(image) });
  const menu = await view.menu();
  const previewAction = Array.from(menu.querySelectorAll<HTMLButtonElement>('[role="menuitem"]'))
    .find(item => /preview|预览/i.test(item.textContent ?? ""));
  assert.ok(previewAction, "the file menu exposes an internal preview action");
  await act(async () => previewAction.click());
  assert.equal(previews.length, 1);
  await view.choose(t("externalOpener.openDefault"));
  assert.deepEqual(openCommands().slice(-1)[0], { command: "open_local_path", args: { path } }, "system association is used only when explicitly selected");
  await view.choose("Local Editor");
  assert.deepEqual(openCommands().slice(-1)[0], { command: "open_local_path_with", args: { path, id: "local-editor" } });
  await view.choose(t("externalOpener.reveal"));
  assert.equal(nativeCalls[nativeCalls.length - 1]?.command, "reveal_local_path");
  await view.choose(t("externalOpener.saveAs"));
  assert.equal(nativeCalls[nativeCalls.length - 1]?.command, "save_local_path_as");
  assert.equal(resolutions, 1, "explicit external actions do not resolve or accidentally preview the image again");
  await view.unmount();
}

// Other documents and surfaces without both image adapters retain their host flow.
for (const options of [
  { path: "/workspace/report.pdf", scoped: true },
  { path: "/workspace/report.svg.txt", scoped: true },
  { path: "/workspace/report.png", scoped: false },
] as const) {
  clearNativeCalls();
  let resolutions = 0;
  let previews = 0;
  const view = await surface({ path: options.path,
    resolver: options.scoped ? async () => { resolutions++; return { url: previewURL }; } : null,
    preview: options.scoped ? () => { previews++; } : null,
  });
  await view.click();
  assert.deepEqual(openCommands(), [{ command: "open_local_path", args: { path: options.path } }]);
  assert.equal(resolutions + previews, 0, "a non-image or unscoped path must not use an image-only adapter");
  await view.unmount();
}

// A rejected/missing image must never fall back to a native external opener.
for (const fail of [
  async () => ({ url: "", errorCode: "forbidden" }),
  async () => ({ url: "", errorCode: "not-found" }),
  async () => ({ url: previewURL, errorCode: "forbidden" }),
  async () => { throw new Error("fixture image resolver failed"); },
  () => { throw new Error("fixture synchronous image resolver failure"); },
] satisfies Resolver[]) {
  clearNativeCalls();
  let previews = 0;
  const view = await surface({ resolver: fail, preview: () => { previews++; } });
  await view.click();
  assert.equal(previews, 0);
  assert.equal(openCommands().length, 0, "rejected images cannot bypass workspace ownership through a file association");
  assert.equal(view.container.querySelectorAll(".toast--error").length, 1, "resolution failures are visible and recoverable");
  await view.unmount();
}

// Superseded clicks cannot open stale results for the same file.
{
  clearNativeCalls();
  const first = deferred<View>(), second = deferred<View>();
  const previews: Preview[] = [];
  let request = 0;
  const view = await surface({ resolver: () => (++request === 1 ? first.promise : second.promise), preview: image => previews.push(image) });
  await view.click();
  await view.click();
  await act(async () => first.resolve({ url: "data:image/png;base64,OLD" }));
  assert.equal(previews.length, 0, "a slow earlier click cannot open over a newer request");
  await act(async () => second.resolve({ url: previewURL }));
  assert.equal(previews.length, 1);
  assert.equal(previews[0].url, previewURL);
  assert.equal(openCommands().length, 0);
  await view.unmount();
}

// Returning to an identical path/callback does not revive an older owner.
for (const mode of ["path", "resolver", "preview"] as const) {
  clearNativeCalls();
  const stale = deferred<View>();
  const previews: Preview[] = [];
  const preview = (image: Preview) => previews.push(image);
  const resolver: Resolver = () => stale.promise;
  const initial = { path, resolver, preview };
  const view = await surface(initial);
  await view.click();
  await view.render({ ...initial,
    ...(mode === "path" ? { path: "/workspace/other.svg" }
      : mode === "resolver" ? { resolver: async () => ({ url: previewURL }) }
        : { preview: (image: Preview) => previews.push(image) }),
  });
  await view.render(initial);
  await act(async () => stale.resolve({ url: "data:image/png;base64,STALE" }));
  assert.equal(previews.length, 0, `${mode} ABA cannot activate a result from an earlier mounted owner`);
  assert.equal(view.container.querySelector(".toast--error"), null);
  assert.equal(openCommands().length, 0);
  await view.unmount();
}

// Old failures are silent after session/path replacement; unmounted links are inert.
{
  clearNativeCalls();
  const stale = deferred<View>();
  let previews = 0;
  const preview = () => { previews++; };
  const view = await surface({ resolver: () => stale.promise, preview });
  await view.click();
  await view.render({ path: "/workspace/current.svg", resolver: async () => ({ url: previewURL }), preview });
  await act(async () => stale.reject(new Error("stale forbidden result")));
  assert.equal(view.container.querySelector(".toast--error"), null, "old sessions cannot show errors in the current session");
  const detached = deferred<View>();
  await view.render({ resolver: () => detached.promise, preview });
  await view.click();
  await view.unmount();
  await act(async () => detached.resolve({ url: previewURL }));
  assert.equal(previews, 0, "an unmounted original-file link cannot open the image viewer");
  assert.equal(openCommands().length, 0);
}

// Remote file ownership takes precedence over every local preview/native path.
{
  clearNativeCalls();
  const remote: string[] = [];
  let resolutions = 0;
  let previews = 0;
  const view = await surface({ remote: file => remote.push(file),
    resolver: async () => { resolutions++; return { url: previewURL }; }, preview: () => { previews++; },
  });
  await view.click();
  await view.click(1);
  await act(async () => { view.container.querySelector("a")!.dispatchEvent(new dom.window.MouseEvent("contextmenu", { bubbles: true, cancelable: true })); });
  assert.deepEqual(remote, [path, path], "both activation gestures stay with the owning remote session");
  assert.equal(resolutions + previews, 0);
  assert.equal(nativeCalls.length, 0, "remote paths must not be resolved or opened on this Mac");
  assert.equal(document.querySelector('[role="menu"]'), null, "remote surfaces do not expose a local external-opener menu");
  await view.unmount();
}

dom.window.close();
console.log("local image links: owned internal previews, explicit external actions, failure isolation, races and remote precedence passed");
