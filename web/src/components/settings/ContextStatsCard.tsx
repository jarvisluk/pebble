import React, { useCallback, useEffect, useRef, useState } from 'react';
import type { ContextRotationRecord, ContextStatsSummary, ResolvedLang } from '../../types';
import { fetchContextStats } from '../../lib/api';
import {
  clampPercent,
  formatDurationSec,
  formatTokenCount,
  rotationReasonKey,
} from '../../lib/contextStats';
import { translate } from '../../lib/i18n';
import { formatShortTime } from '../../lib/theme';

interface ContextStatsCardProps {
  active: boolean;
  lang: ResolvedLang;
}

export const ContextStatsCard: React.FC<ContextStatsCardProps> = ({ active, lang }) => {
  const t = useCallback(
    (k: string, vars?: Record<string, string | number>) => translate(lang, k, vars),
    [lang]
  );

  const [stats, setStats] = useState<ContextStatsSummary | null>(null);
  const [loading, setLoading] = useState(false);
  const [err, setErr] = useState('');
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const loadStats = useCallback(async () => {
    setLoading(true);
    try {
      const data = await fetchContextStats({ days: 30, limit: 20 });
      if (!mountedRef.current) return;
      setStats(data);
      setErr('');
    } catch (e) {
      if (!mountedRef.current) return;
      if (e instanceof Error && e.message !== 'unauthorized') {
        setErr(e.message);
      }
    } finally {
      if (mountedRef.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    if (!active) return;
    void loadStats();
  }, [active, loadStats]);

  const reasonLabel = (reason?: string): string => {
    const key = rotationReasonKey(reason);
    if (key) return t(key);
    return reason || t('ctxRotCleanStart');
  };

  const hitPct =
    stats && stats.cacheEvalCount > 0 ? clampPercent(stats.totalCacheHitRate) : null;
  const kpiHitRate = hitPct !== null ? `${hitPct}%` : '—';
  const kpiRotations = stats ? String(stats.rotationCount) : '—';
  const kpiAvgCtx =
    stats && stats.avgFirstTurnContextTokens > 0
      ? formatTokenCount(stats.avgFirstTurnContextTokens)
      : '—';
  const kpiSaved = stats
    ? stats.totalSavedTokens > 0
      ? formatTokenCount(stats.totalSavedTokens)
      : stats.totalSavedTokens < 0
        ? `-${formatTokenCount(Math.abs(stats.totalSavedTokens))}`
        : '0'
    : '—';

  const rotations: ContextRotationRecord[] = Array.isArray(stats?.recentRotations)
    ? stats.recentRotations
    : [];

  return (
    <section id="sContextStatsCard" className="set-card">
      <div className="set-card-hd">
        <h2>{t('ctxStatsTitle')}</h2>
        <button
          type="button"
          id="sContextStatsRefresh"
          className="mp"
          disabled={loading}
          onClick={() => void loadStats()}
        >
          {loading ? t('loading') : t('ctxStatsRefresh')}
        </button>
      </div>
      <p className="set-card-desc">{t('ctxStatsDesc', { days: stats?.days || 30 })}</p>

      <div className="ctx-kpi-grid">
        <div className="ctx-kpi">
          <b className="ctx-kpi-val">{kpiHitRate}</b>
          <span className="ctx-kpi-lbl">{t('ctxStatsKpiHitRate')}</span>
        </div>
        <div className="ctx-kpi">
          <b className="ctx-kpi-val">{kpiRotations}</b>
          <span className="ctx-kpi-lbl">{t('ctxStatsKpiRotations')}</span>
        </div>
        <div className="ctx-kpi">
          <b className="ctx-kpi-val">{kpiAvgCtx}</b>
          <span className="ctx-kpi-lbl">{t('ctxStatsKpiAvgContext')}</span>
        </div>
        <div className="ctx-kpi">
          <b className="ctx-kpi-val">{kpiSaved}</b>
          <span className="ctx-kpi-lbl">{t('ctxStatsKpiSaved')}</span>
        </div>
      </div>

      <div className="set-subsec-hd">
        <h3>{t('ctxStatsRecentTitle')}</h3>
      </div>

      {rotations.length === 0 ? (
        <div className="set-card-desc">
          {loading && !stats ? t('loading') : t('ctxStatsRecentEmpty')}
        </div>
      ) : (
        <div className="ctx-rot-list">
          {rotations.map((r) => {
            const isAutoCompact = r.reason === 'auto_compact';
            const fromText = formatTokenCount(r.prevContextTokens);
            const hasAfter = r.actualFirstTurnContextTokens > 0;
            const tokenRangeText = isAutoCompact
              ? hasAfter
                ? `${fromText} → ${formatTokenCount(r.actualFirstTurnContextTokens)}`
                : fromText
              : `${fromText} → ${hasAfter ? formatTokenCount(r.actualFirstTurnContextTokens) : `~${formatTokenCount(r.estSeedTokens)}`}`;
            const modelMeta = [r.harness, r.model].filter(Boolean).join(' · ');
            const timeText = formatShortTime(r.createdAt, lang);
            return (
              <div key={r.id} className="ctx-rot-item">
                <div className="ctx-rot-top">
                  <div className="ctx-rot-id-group">
                    <span className="ctx-rot-bot">{r.botId}</span>
                    <span className="mp">{reasonLabel(r.reason)}</span>
                  </div>
                  <div className="ctx-rot-nums">
                    <span className="ctx-rot-tokens">{tokenRangeText}</span>
                    {r.savedTokens > 0 && (
                      <span className="mp ctx-rot-saved">
                        -{formatTokenCount(r.savedTokens)}
                      </span>
                    )}
                    {timeText && <span className="ctx-rot-time">{timeText}</span>}
                  </div>
                </div>
                {isAutoCompact ? (
                  modelMeta && (
                    <div className="ctx-rot-meta">
                      <span>{modelMeta}</span>
                    </div>
                  )
                ) : (
                  <div className="ctx-rot-meta">
                    <span>
                      {t('ctxRotIdleTtl', {
                        idle: formatDurationSec(r.idleSec),
                        ttl: formatDurationSec(r.effectiveTtlSec),
                      })}
                    </span>
                    <span>
                      {t('ctxRotSeedMeta', {
                        msgs: r.seedMessages,
                        chars: formatTokenCount(r.seedChars),
                      })}
                    </span>
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}

      {err && <div className="msg-err">{err}</div>}
    </section>
  );
};
