import { useLayoutEffect, useRef, useState } from "react";
import { RefreshCw } from "lucide-react";
import { useI18n } from "../lib/i18n";
import { loadModelRequestTimings, type ModelRequestTiming } from "../lib/modelRequestTimings";
import { SettingsSection } from "../components/SettingsForm";

const COPY = {
  zh: { title: "模型请求诊断", hint: "查看当前会话最近的请求耗时与请求体大小。记录仅驻留内存，重建会话或服务后清空；未记录的数值显示为未知。各阶段存在包含关系，请勿直接相加。", refresh: "刷新请求记录", empty: "暂无记录。发送一条消息后刷新。", missing: "请先打开需要检查的会话。", error: "无法读取请求记录，请检查本地服务后重试。", stage: "阶段", request: "轮次 / 请求 / 尝试", duration: "耗时", bytes: "请求体", status: "HTTP 状态", unknown: "未知", stages: { tool_execution: "工具执行", agent_prepare: "上下文准备", wire_prepare: "请求序列化", http_attempt: "网络请求至响应头", first_output: "响应头至首个输出", first_published_output: "轮次开始至输出发布", first_published_text: "轮次开始至正文发布", stream_end: "响应流处理", http_retry_wait: "网络重试等待", agent_retry_wait: "任务重试等待", http_error_body: "错误响应读取", http_request_build: "请求构造失败" } },
  en: { title: "Model request diagnostics", hint: "Recent timings and serialized body sizes for this conversation. In-memory records reset on controller replacement or service restart. Missing values are unknown. Stages overlap; do not add them together.", refresh: "Refresh request records", empty: "No records yet. Send a message, then refresh.", missing: "Open the conversation to inspect first.", error: "Cannot read request records. Check the local service and retry.", stage: "Stage", request: "Round / request / attempt", duration: "Duration", bytes: "Body", status: "HTTP status", unknown: "Unknown", stages: { tool_execution: "Tool execution", agent_prepare: "Context preparation", wire_prepare: "Request serialization", http_attempt: "Network to response headers", first_output: "Headers to first output", first_published_output: "Round to published output", first_published_text: "Round to published text", stream_end: "Response stream", http_retry_wait: "HTTP retry wait", agent_retry_wait: "Agent retry wait", http_error_body: "Error response read", http_request_build: "Request build failure" } },
  "zh-TW": { title: "模型請求診斷", hint: "查看目前對話最近的請求耗時與請求本文大小。記錄僅駐留記憶體，重建對話或服務後清空；未記錄的數值顯示為未知。各階段存在包含關係，請勿直接相加。", refresh: "重新整理請求記錄", empty: "暫無記錄。傳送訊息後重新整理。", missing: "請先開啟需要檢查的對話。", error: "無法讀取請求記錄，請檢查本機服務後重試。", stage: "階段", request: "輪次 / 請求 / 嘗試", duration: "耗時", bytes: "請求本文", status: "HTTP 狀態", unknown: "未知", stages: { tool_execution: "工具執行", agent_prepare: "上下文準備", wire_prepare: "請求序列化", http_attempt: "網路請求至回應標頭", first_output: "標頭至首個輸出", first_published_output: "輪次開始至輸出發佈", first_published_text: "輪次開始至正文發佈", stream_end: "回應串流處理", http_retry_wait: "網路重試等待", agent_retry_wait: "任務重試等待", http_error_body: "錯誤回應讀取", http_request_build: "請求建構失敗" } },
};

export function TauriModelTimingSettings({ sessionId, api = loadModelRequestTimings }: {
  sessionId?: string;
  api?: typeof loadModelRequestTimings;
}) {
  const { locale } = useI18n();
  const c = COPY[locale];
  const [rows, setRows] = useState<ModelRequestTiming[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  const generation = useRef(0);
  const pending = useRef(false);
  useLayoutEffect(() => {
    generation.current++;
    pending.current = false;
    setRows([]); setError(false); setBusy(false);
    return () => { generation.current++; };
  }, [sessionId, api]);
  const refresh = async () => {
    if (!sessionId || pending.current) return;
    const owner = generation.current;
    pending.current = true;
    setBusy(true); setError(false);
    try {
      const next = await api(sessionId);
      if (owner === generation.current) setRows(next.slice(-256).reverse());
    } catch {
      if (owner === generation.current) { setRows([]); setError(true); }
    } finally {
      if (owner === generation.current) { pending.current = false; setBusy(false); }
    }
  };
  return <SettingsSection title={c.title} description={c.hint}>
    <div className="tauri-settings-actions"><button type="button" className="tauri-settings-button" disabled={!sessionId || busy} onClick={() => void refresh()} aria-busy={busy}><RefreshCw size={14} aria-hidden="true" />{c.refresh}</button></div>
    {error ? <p role="alert" className="tauri-diagnostic-error">{c.error}</p> : !rows.length && <p role="status">{sessionId ? c.empty : c.missing}</p>}
    {rows.length > 0 && <div className="model-timing-table" tabIndex={0} role="region" aria-label={c.title}><table><thead><tr><th>{c.stage}</th><th>{c.request}</th><th>{c.duration}</th><th>{c.bytes}</th><th>{c.status}</th></tr></thead><tbody>{rows.map((row, index) => <tr key={index}><td>{c.stages[row.stage as keyof typeof c.stages] ?? c.unknown}</td><td>{row.round || "—"} / {row.request || "—"} / {row.http_attempt || "—"}</td><td>{(row.elapsed_us / 1000).toLocaleString(locale, { maximumFractionDigits: 2 })} ms</td><td>{row.request_bytes == null ? c.unknown : `${row.request_bytes.toLocaleString(locale)} B`}</td><td>{row.status ?? "—"}</td></tr>)}</tbody></table></div>}
  </SettingsSection>;
}
