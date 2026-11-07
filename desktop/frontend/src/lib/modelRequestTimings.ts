import { invoke } from "@tauri-apps/api/core";

export interface ModelRequestTiming {
  stage: string;
  round: number;
  request: number;
  http_attempt: number;
  elapsed_us: number;
  request_bytes?: number | null;
  status?: number | null;
}

export function loadModelRequestTimings(sessionId: string): Promise<ModelRequestTiming[]> {
  return invoke<ModelRequestTiming[]>("model_request_timings", { request: { sessionId } });
}
