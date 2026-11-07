export interface ArchivedSourcemap {
  path: string;
  size: number;
  sha256: string;
}
export interface SourcemapArchiveResult {
  generation: string | null;
  files: ArchivedSourcemap[];
  removedGenerations: string[];
  warnings: string[];
  timings?: { copyAndSyncMs: number; publishAndCleanupMs: number; retentionMs: number; totalMs: number };
}
export function archiveSourcemaps(options: {
  distDir: string;
  archiveRoot: string;
  commit: string;
  channel?: string;
  dirty?: boolean;
  io?: typeof import("node:fs/promises");
}): Promise<SourcemapArchiveResult>;
