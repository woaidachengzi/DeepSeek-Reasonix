import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import { Activity, RefreshCw, X } from "lucide-react";
import {
  onTauriBridgeConnectionRestored,
  onTauriBridgeEvent,
  tauriRunningWork,
  type TauriRunningWorkItem,
} from "../lib/tauriBridge";
import { useI18n, useT } from "../lib/i18n";
import "./TauriRunningWork.css";

export function TauriRunningWork({ sessionId }: { sessionId: string }) {
  const { locale } = useI18n();
  const [open, setOpen] = useState(false);
  const title = locale === "en" ? "Running work" : locale === "zh-TW" ? "執行中的任務" : "运行中的任务";
  return <>
    <button type="button" className="tauri-icon-button" aria-label={title} title={title} aria-haspopup="dialog" onClick={() => setOpen(true)}>
      <Activity size={17} aria-hidden="true" />
    </button>
    {open && <RunningWorkDialog sessionId={sessionId} title={title} onClose={() => setOpen(false)} />}
  </>;
}

function RunningWorkDialog({ sessionId, title, onClose }: { sessionId: string; title: string; onClose: () => void }) {
  const { locale } = useI18n();
  const t = useT();
  const en = locale === "en";
  const traditional = locale === "zh-TW";
  const heading = useId();
  const dialog = useRef<HTMLDialogElement>(null);
  const refreshButton = useRef<HTMLButtonElement>(null);
  const closeButton = useRef<HTMLButtonElement>(null);
  const refresh = useRef<() => void>(() => {});
  const [items, setItems] = useState<TauriRunningWorkItem[] | null>(null);
  const [failed, setFailed] = useState(false);

  useLayoutEffect(() => {
    const element = dialog.current;
    element?.showModal();
    return () => element?.close();
  }, []);

  useEffect(() => {
    let active = true;
    let inFlight = false;
    let needsRefresh = false;
    const read = async () => {
      if (!active) return;
      if (inFlight) {
        needsRefresh = true;
        return;
      }
      inFlight = true;
      try {
        const next = await tauriRunningWork(sessionId);
        if (active) {
          setItems(next);
          setFailed(false);
        }
      } catch {
        if (active) setFailed(true);
      } finally {
        inFlight = false;
        if (active && needsRefresh) {
          needsRefresh = false;
          void read();
        }
      }
    };

    refresh.current = () => void read();
    const events = onTauriBridgeEvent(event => {
      if (event.sessionId === sessionId && event.eventKind === "running_work_changed") {
        void read();
      }
    });
    const connection = onTauriBridgeConnectionRestored(refresh.current).catch(() => undefined);
    void events.then(read, read);
    return () => {
      active = false;
      void events.then(off => off(), () => {});
      void connection.then(off => off?.());
    };
  }, [sessionId]);

  const refreshLabel = en ? "Refresh" : traditional ? "重新整理" : "刷新";
  return <dialog ref={dialog} className="tauri-archives-panel tauri-running-work" aria-labelledby={heading}
    onKeyDown={event => {
      event.stopPropagation();
      if (event.key !== "Tab") return;
      if (event.shiftKey && document.activeElement === refreshButton.current) {
        event.preventDefault();
        closeButton.current?.focus();
      } else if (!event.shiftKey && document.activeElement === closeButton.current) {
        event.preventDefault();
        refreshButton.current?.focus();
      }
    }}
    onCancel={event => { event.preventDefault(); onClose(); }}>
    <header>
      <h2 id={heading}>{title}</h2>
      <div className="tauri-running-work__actions">
        <button ref={refreshButton} type="button" aria-label={refreshLabel} title={refreshLabel} onClick={() => refresh.current()}><RefreshCw size={16} aria-hidden="true" /></button>
        <button ref={closeButton} type="button" aria-label={t("common.close")} title={t("common.close")} onClick={onClose}><X size={18} aria-hidden="true" /></button>
      </div>
    </header>
    {failed ? <p role="alert">{en ? "Could not load running work. Try refreshing." : traditional ? "無法載入任務，請重新整理。" : "无法读取任务，请刷新重试。"}</p>
      : items === null ? <p role="status">{en ? "Loading…" : traditional ? "載入中…" : "正在读取…"}</p>
      : items.length === 0 ? <p role="status">{en ? "This session has no running or queued work." : traditional ? "目前對話沒有執行中或排隊的任務。" : "当前会话没有运行中或排队的任务。"}</p>
      : <div className="tauri-archives-panel__list" role="list">{items.map(item => <article key={`${item.kind}:${item.id}`} role="listitem">
        <div>
          <strong>{item.label || item.id}</strong>
          <small>{item.kind === "job" ? (en ? "Background task" : traditional ? "背景任務" : "后台任务") : (en ? "Subagent" : traditional ? "子代理程式" : "子智能体")}</small>
        </div>
        <span>{item.status === "queued" ? (en ? "Queued" : traditional ? "排隊中" : "排队中") : (en ? "Running" : traditional ? "執行中" : "运行中")}</span>
      </article>)}</div>}
  </dialog>;
}
