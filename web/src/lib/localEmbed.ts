import type {
  LocalEmbedInstallState,
  LocalEmbedModelInfo,
  MemoryEmbeddingConfig,
} from '../types';

export type MemoryEmbedMode = 'off' | 'local' | 'custom';

export const DEFAULT_LOCAL_EMBED_MODEL = 'embeddinggemma-300m';
export const DEFAULT_LOCAL_EMBED_IDLE_SEC = 300;
export const MAX_LOCAL_EMBED_IDLE_SEC = 3600;

const MIB = 1024 * 1024;

export function resolveMemoryEmbedMode(cfg?: MemoryEmbeddingConfig | null): MemoryEmbedMode {
  if (!cfg?.enabled) return 'off';
  return cfg.provider === 'local' ? 'local' : 'custom';
}

export function formatApproxSizeMB(bytes?: number): string {
  if (typeof bytes !== 'number' || !Number.isFinite(bytes) || bytes <= 0) return '';
  const mb = bytes / MIB;
  if (mb < 10) return `~${mb.toFixed(1)} MB`;
  return `~${Math.round(mb)} MB`;
}

export function formatContextLen(tokens?: number): string {
  if (typeof tokens !== 'number' || !Number.isFinite(tokens) || tokens <= 0) return '';
  if (tokens >= 1024 && tokens % 1024 === 0) return `${tokens / 1024}K`;
  if (tokens >= 1000) return `${Math.round(tokens / 1000)}K`;
  return String(Math.round(tokens));
}

export function formatLocalModelSpecs(
  model: Pick<LocalEmbedModelInfo, 'sizeBytes' | 'dims' | 'contextLen'>
): string {
  const parts: string[] = [];
  const size = formatApproxSizeMB(model.sizeBytes);
  if (size) parts.push(size);
  if (typeof model.dims === 'number' && model.dims > 0) {
    parts.push(`${model.dims}d`);
  }
  const ctx = formatContextLen(model.contextLen);
  if (ctx) parts.push(ctx);
  return parts.join(' · ');
}

export function formatInstallByteProgress(done?: number, total?: number): string {
  if (typeof total !== 'number' || !Number.isFinite(total) || total <= 0) return '';
  const safeDone =
    typeof done === 'number' && Number.isFinite(done) ? Math.max(0, Math.min(done, total)) : 0;
  const totalMb = total / MIB;
  const doneMb = safeDone / MIB;
  if (totalMb < 20) {
    return `${doneMb.toFixed(1)} / ${totalMb.toFixed(1)} MB`;
  }
  return `${Math.round(doneMb)} / ${Math.round(totalMb)} MB`;
}

export function calcInstallProgressPercent(
  install?: LocalEmbedInstallState | null
): number | null {
  if (!install?.active) return null;
  if (install.stage !== 'runtime' && install.stage !== 'model') return null;
  const total = install.bytesTotal;
  if (typeof total !== 'number' || !Number.isFinite(total) || total <= 0) return null;
  const done =
    typeof install.bytesDone === 'number' && Number.isFinite(install.bytesDone)
      ? Math.max(0, install.bytesDone)
      : 0;
  return Math.max(0, Math.min(100, Math.round((done / total) * 100)));
}

export function localEmbedStageKey(stage?: string): string | null {
  switch (stage) {
    case 'runtime':
      return 'memLocalStage_runtime';
    case 'extracting':
      return 'memLocalStage_extracting';
    case 'model':
      return 'memLocalStage_model';
    case 'verifying':
      return 'memLocalStage_verifying';
    case 'indexing':
      return 'memLocalStage_indexing';
    default:
      return null;
  }
}
