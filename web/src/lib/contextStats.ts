import type { BotSessionInfo } from '../types';

function trimTrailingZero(s: string): string {
  return s.endsWith('.0') ? s.slice(0, -2) : s;
}

export function formatTokenCount(tokens?: number): string {
  if (typeof tokens !== 'number' || !Number.isFinite(tokens) || tokens <= 0) return '0';
  if (tokens >= 1_000_000) {
    if (tokens >= 100_000_000) return `${Math.round(tokens / 1_000_000)}M`;
    return `${trimTrailingZero((tokens / 1_000_000).toFixed(1))}M`;
  }
  if (tokens >= 99_950) {
    return `${Math.round(tokens / 1_000)}K`;
  }
  if (tokens >= 1_000) {
    return `${trimTrailingZero((tokens / 1_000).toFixed(1))}K`;
  }
  return String(Math.round(tokens));
}

export function formatDurationSec(sec?: number): string {
  const n = Math.max(0, Math.round(typeof sec === 'number' && Number.isFinite(sec) ? sec : 0));
  if (n < 60) return `${n}s`;
  if (n < 3600) {
    const m = Math.floor(n / 60);
    const s = n % 60;
    return s === 0 ? `${m}m` : `${m}m ${s}s`;
  }
  const h = Math.floor(n / 3600);
  const m = Math.floor((n % 3600) / 60);
  return m === 0 ? `${h}h` : `${h}h ${m}m`;
}

export interface CacheThermalState {
  contextTokens: number;
  ttlSec: number;
  elapsedSec: number;
  remainingSec: number;
  isHot: boolean;
  hasTouch: boolean;
}

export function computeCacheThermalState(
  session?: BotSessionInfo,
  fallbackTtlSec = 300,
  nowMs = Date.now()
): CacheThermalState | null {
  if (!session || typeof session.lastContextTokens !== 'number' || session.lastContextTokens <= 0) {
    return null;
  }
  const ttlSec =
    typeof session.effectiveTtlSec === 'number' && session.effectiveTtlSec > 0
      ? session.effectiveTtlSec
      : fallbackTtlSec > 0
        ? fallbackTtlSec
        : 300;
  const touchMs = session.lastCacheTouchAt ? Date.parse(session.lastCacheTouchAt) : NaN;
  const hasTouch = Number.isFinite(touchMs);
  const elapsedSec = hasTouch ? Math.max(0, (nowMs - touchMs) / 1000) : Infinity;
  const isHot = hasTouch && elapsedSec < ttlSec;
  const remainingSec = isHot ? Math.max(0, Math.ceil(ttlSec - elapsedSec)) : 0;
  return {
    contextTokens: session.lastContextTokens,
    ttlSec,
    elapsedSec,
    remainingSec,
    isHot,
    hasTouch,
  };
}

export function pickLatestSession(
  a?: BotSessionInfo,
  b?: BotSessionInfo
): BotSessionInfo | undefined {
  if (!a) return b;
  if (!b) return a;
  const aMs = a.lastCacheTouchAt ? Date.parse(a.lastCacheTouchAt) : NaN;
  const bMs = b.lastCacheTouchAt ? Date.parse(b.lastCacheTouchAt) : NaN;
  if (Number.isFinite(aMs) && Number.isFinite(bMs)) {
    return aMs >= bMs ? a : b;
  }
  if (Number.isFinite(aMs)) return a;
  if (Number.isFinite(bMs)) return b;
  return (a.turnCount || 0) >= (b.turnCount || 0) ? a : b;
}

export function rotationReasonKey(reason?: string): string | null {
  switch (reason) {
    case 'cache_expired':
    case 'cache_rotated':
      return 'ctxReasonCacheExpired';
    case 'cost_optimal_uncertain_zone':
    case 'cost_saving':
      return 'ctxReasonCostOptimal';
    case 'manual':
      return 'ctxReasonManual';
    default:
      return null;
  }
}

export function clampPercent(ratio?: number): number | null {
  if (typeof ratio !== 'number' || !Number.isFinite(ratio)) return null;
  return Math.round(Math.max(0, Math.min(1, ratio)) * 100);
}
