import React, { useCallback, useEffect, useMemo, useState } from 'react';
import type {
  ConfirmOptions,
  ResolvedLang,
  SessionContextConfig,
  SettingsData,
} from '../../types';
import { api } from '../../lib/api';
import { translate } from '../../lib/i18n';
import { CacheWindowsCard, type CacheProbeEvent } from './CacheWindowsCard';
import { ContextStatsCard } from './ContextStatsCard';

interface ContextTabProps {
  active: boolean;
  settings: SettingsData | null;
  cacheProbeEvent: CacheProbeEvent | null;
  lang: ResolvedLang;
  onToast: (msg: string) => void;
  onConfirm: (opts: ConfirmOptions) => void;
  onSettingsUpdated: (s: SettingsData) => void;
  onLoadModels: (harness: string, force?: boolean) => Promise<string[]>;
  onPreloadAllModels: (list: SettingsData['harnesses'] | undefined, force?: boolean) => void;
  onDirtyChange: (dirty: boolean) => void;
  onSavingChange: (saving: boolean) => void;
  saveRef: React.MutableRefObject<(() => Promise<boolean>) | null>;
  resetRef: React.MutableRefObject<(() => void) | null>;
}

const DEFAULT_RECENT_MESSAGES = 16;
const DEFAULT_MIN_ROTATE_TOKENS = 24000;
const DEFAULT_SEED_MAX_CHARS = 28000;
const DEFAULT_FALLBACK_TTL_SEC = 300;

export const ContextTab: React.FC<ContextTabProps> = ({
  active,
  settings,
  cacheProbeEvent,
  lang,
  onToast,
  onConfirm,
  onSettingsUpdated,
  onLoadModels,
  onPreloadAllModels,
  onDirtyChange,
  onSavingChange,
  saveRef,
  resetRef,
}) => {
  const t = useCallback(
    (k: string, vars?: Record<string, string | number>) => translate(lang, k, vars),
    [lang]
  );

  const [scAutoRotate, setScAutoRotate] = useState(false);
  const [scShowContextStats, setScShowContextStats] = useState(false);
  const [scRecentMessages, setScRecentMessages] = useState(String(DEFAULT_RECENT_MESSAGES));
  const [scMinRotateTokens, setScMinRotateTokens] = useState(String(DEFAULT_MIN_ROTATE_TOKENS));
  const [scSeedMaxChars, setScSeedMaxChars] = useState(String(DEFAULT_SEED_MAX_CHARS));
  const [scFallbackTtlSec, setScFallbackTtlSec] = useState(String(DEFAULT_FALLBACK_TTL_SEC));
  const [touchedFields, setTouchedFields] = useState({
    scAutoRotate: false,
    scShowContextStats: false,
    scRecentMessages: false,
    scMinRotateTokens: false,
    scSeedMaxChars: false,
    scFallbackTtlSec: false,
  });
  const [err, setErr] = useState('');

  const baseline = useMemo(() => {
    const sc = settings?.sessionContext;
    return {
      scAutoRotate: sc?.autoRotate === true,
      scShowContextStats: sc?.showContextStats === true,
      scRecentMessages:
        typeof sc?.recentMessages === 'number'
          ? String(sc.recentMessages)
          : String(DEFAULT_RECENT_MESSAGES),
      scMinRotateTokens:
        typeof sc?.minRotateTokens === 'number' && sc.minRotateTokens >= 0
          ? String(sc.minRotateTokens)
          : String(DEFAULT_MIN_ROTATE_TOKENS),
      scSeedMaxChars:
        typeof sc?.seedMaxChars === 'number' && sc.seedMaxChars > 0
          ? String(sc.seedMaxChars)
          : String(DEFAULT_SEED_MAX_CHARS),
      scFallbackTtlSec:
        typeof sc?.fallbackTtlSec === 'number' && sc.fallbackTtlSec > 0
          ? String(sc.fallbackTtlSec)
          : String(DEFAULT_FALLBACK_TTL_SEC),
    };
  }, [settings]);

  const isDirty = useMemo(() => {
    if (!settings) return false;
    if (touchedFields.scAutoRotate && scAutoRotate !== baseline.scAutoRotate) return true;
    if (touchedFields.scShowContextStats && scShowContextStats !== baseline.scShowContextStats) return true;
    if (touchedFields.scRecentMessages && scRecentMessages.trim() !== baseline.scRecentMessages) return true;
    if (touchedFields.scMinRotateTokens && scMinRotateTokens.trim() !== baseline.scMinRotateTokens) return true;
    if (touchedFields.scSeedMaxChars && scSeedMaxChars.trim() !== baseline.scSeedMaxChars) return true;
    if (touchedFields.scFallbackTtlSec && scFallbackTtlSec.trim() !== baseline.scFallbackTtlSec) return true;
    return false;
  }, [
    settings,
    touchedFields,
    scAutoRotate,
    scShowContextStats,
    scRecentMessages,
    scMinRotateTokens,
    scSeedMaxChars,
    scFallbackTtlSec,
    baseline,
  ]);

  useEffect(() => {
    onDirtyChange(isDirty);
  }, [isDirty, onDirtyChange]);

  useEffect(() => {
    return () => {
      onDirtyChange(false);
      onSavingChange(false);
    };
  }, [onDirtyChange, onSavingChange]);

  const resetDrafts = useCallback(() => {
    setTouchedFields({
      scAutoRotate: false,
      scShowContextStats: false,
      scRecentMessages: false,
      scMinRotateTokens: false,
      scSeedMaxChars: false,
      scFallbackTtlSec: false,
    });
    setScAutoRotate(baseline.scAutoRotate);
    setScShowContextStats(baseline.scShowContextStats);
    setScRecentMessages(baseline.scRecentMessages);
    setScMinRotateTokens(baseline.scMinRotateTokens);
    setScSeedMaxChars(baseline.scSeedMaxChars);
    setScFallbackTtlSec(baseline.scFallbackTtlSec);
    setErr('');
  }, [baseline]);

  useEffect(() => {
    if (!settings) return;
    if (!touchedFields.scAutoRotate) setScAutoRotate(baseline.scAutoRotate);
    if (!touchedFields.scShowContextStats) setScShowContextStats(baseline.scShowContextStats);
    if (!touchedFields.scRecentMessages) setScRecentMessages(baseline.scRecentMessages);
    if (!touchedFields.scMinRotateTokens) setScMinRotateTokens(baseline.scMinRotateTokens);
    if (!touchedFields.scSeedMaxChars) setScSeedMaxChars(baseline.scSeedMaxChars);
    if (!touchedFields.scFallbackTtlSec) setScFallbackTtlSec(baseline.scFallbackTtlSec);
  }, [settings, baseline, touchedFields]);

  useEffect(() => {
    if (!active) return;
    onPreloadAllModels(settings?.harnesses);
  }, [active, settings?.harnesses, onPreloadAllModels]);

  const saveAll = useCallback(async (): Promise<boolean> => {
    onSavingChange(true);
    setErr('');
    try {
      const scChanged =
        scAutoRotate !== baseline.scAutoRotate ||
        scShowContextStats !== baseline.scShowContextStats ||
        scRecentMessages.trim() !== baseline.scRecentMessages ||
        scMinRotateTokens.trim() !== baseline.scMinRotateTokens ||
        scSeedMaxChars.trim() !== baseline.scSeedMaxChars ||
        scFallbackTtlSec.trim() !== baseline.scFallbackTtlSec;

      if (scChanged) {
        const rawRecent = scRecentMessages.trim();
        const parsedRecent = rawRecent === '' ? DEFAULT_RECENT_MESSAGES : Number.parseInt(rawRecent, 10);
        if (!Number.isFinite(parsedRecent) || parsedRecent < 0 || parsedRecent > 100) {
          setErr(t('sessionContextRecentRangeErr'));
          return false;
        }
        const parsedMinTok = Number.parseInt(scMinRotateTokens.trim(), 10);
        const parsedSeedMax = Number.parseInt(scSeedMaxChars.trim(), 10);
        const parsedFallback = Number.parseInt(scFallbackTtlSec.trim(), 10);
        const scPayload: SessionContextConfig = {
          autoRotate: scAutoRotate,
          showContextStats: scShowContextStats,
          recentMessages: parsedRecent,
          minRotateTokens:
            Number.isFinite(parsedMinTok) && parsedMinTok >= 0 ? parsedMinTok : DEFAULT_MIN_ROTATE_TOKENS,
          seedMaxChars:
            Number.isFinite(parsedSeedMax) && parsedSeedMax > 0 ? parsedSeedMax : DEFAULT_SEED_MAX_CHARS,
          fallbackTtlSec:
            Number.isFinite(parsedFallback) && parsedFallback > 0 ? parsedFallback : DEFAULT_FALLBACK_TTL_SEC,
        };
        const next = await api<SettingsData>('/api/settings', {
          method: 'PUT',
          body: { sessionContext: scPayload },
        });
        onSettingsUpdated(next);
      }

      setTouchedFields({
        scAutoRotate: false,
        scShowContextStats: false,
        scRecentMessages: false,
        scMinRotateTokens: false,
        scSeedMaxChars: false,
        scFallbackTtlSec: false,
      });
      onToast(t('saved'));
      return true;
    } catch (e) {
      if (e instanceof Error && e.message !== 'unauthorized') setErr(e.message);
      return false;
    } finally {
      onSavingChange(false);
    }
  }, [
    onSavingChange,
    scAutoRotate,
    scShowContextStats,
    scRecentMessages,
    scMinRotateTokens,
    scSeedMaxChars,
    scFallbackTtlSec,
    baseline,
    onSettingsUpdated,
    onToast,
    t,
  ]);

  useEffect(() => {
    saveRef.current = saveAll;
    resetRef.current = resetDrafts;
    return () => {
      saveRef.current = null;
      resetRef.current = null;
    };
  }, [saveRef, resetRef, saveAll, resetDrafts]);

  return (
    <div id="sTabContext" className="tab-pane tab-anim">
      {/* Card 1: Context Statistics */}
      <ContextStatsCard active={active} lang={lang} />

      {/* Card 2: Session Context Rotation */}
      <section id="sSessionContextCard" className="set-card">
        <div className="set-card-hd">
          <h2>{t('sessionContextTitle')}</h2>
        </div>
        <p className="set-card-desc">{t('sessionContextDesc')}</p>
        <div className="mem-toggle-row">
          <label htmlFor="sCtxAutoRotate">{t('sessionContextAutoRotate')}</label>
          <button
            type="button"
            id="sCtxAutoRotate"
            role="switch"
            aria-checked={scAutoRotate}
            className={`sw${scAutoRotate ? ' on' : ''}`}
            onClick={() => {
              setTouchedFields((prev) => ({ ...prev, scAutoRotate: true }));
              setScAutoRotate((v) => !v);
            }}
          />
        </div>
        <div className="mem-toggle-row">
          <label htmlFor="sCtxShowStats">{t('sessionContextShowStats')}</label>
          <button
            type="button"
            id="sCtxShowStats"
            role="switch"
            aria-checked={scShowContextStats}
            className={`sw${scShowContextStats ? ' on' : ''}`}
            onClick={() => {
              setTouchedFields((prev) => ({ ...prev, scShowContextStats: true }));
              setScShowContextStats((v) => !v);
            }}
          />
        </div>
        <div className="hint">{t('sessionContextShowStatsHint')}</div>
        <div className="two">
          <div className="fld">
            <label htmlFor="sCtxRecentMessages">{t('sessionContextRecentMessages')}</label>
            <input
              id="sCtxRecentMessages"
              type="number"
              min={0}
              max={100}
              className="mono"
              placeholder={String(DEFAULT_RECENT_MESSAGES)}
              value={scRecentMessages}
              onChange={(e) => {
                setTouchedFields((prev) => ({ ...prev, scRecentMessages: true }));
                setScRecentMessages(e.target.value);
              }}
            />
          </div>
          <div className="fld">
            <label htmlFor="sCtxMinRotateTokens">{t('sessionContextMinRotateTokens')}</label>
            <input
              id="sCtxMinRotateTokens"
              type="number"
              min={0}
              step={1000}
              className="mono"
              placeholder={String(DEFAULT_MIN_ROTATE_TOKENS)}
              value={scMinRotateTokens}
              onChange={(e) => {
                setTouchedFields((prev) => ({ ...prev, scMinRotateTokens: true }));
                setScMinRotateTokens(e.target.value);
              }}
            />
          </div>
          <div className="fld">
            <label htmlFor="sCtxSeedMaxChars">{t('sessionSeedMaxChars')}</label>
            <input
              id="sCtxSeedMaxChars"
              type="number"
              min={0}
              step={1000}
              className="mono"
              placeholder={String(DEFAULT_SEED_MAX_CHARS)}
              value={scSeedMaxChars}
              onChange={(e) => {
                setTouchedFields((prev) => ({ ...prev, scSeedMaxChars: true }));
                setScSeedMaxChars(e.target.value);
              }}
            />
          </div>
          <div className="fld">
            <label htmlFor="sCtxFallbackTtl">{t('sessionContextFallbackTtlSec')}</label>
            <input
              id="sCtxFallbackTtl"
              type="number"
              min={30}
              step={30}
              className="mono"
              placeholder={String(DEFAULT_FALLBACK_TTL_SEC)}
              value={scFallbackTtlSec}
              onChange={(e) => {
                setTouchedFields((prev) => ({ ...prev, scFallbackTtlSec: true }));
                setScFallbackTtlSec(e.target.value);
              }}
            />
          </div>
        </div>
        <div className="hint">{t('sessionContextHint')}</div>
      </section>

      {/* Card 2: Prompt Cache Windows */}
      <CacheWindowsCard
        active={active}
        settings={settings}
        lang={lang}
        cacheProbeEvent={cacheProbeEvent}
        onToast={onToast}
        onConfirm={onConfirm}
        onLoadModels={onLoadModels}
      />

      {err && (
        <div id="contextSettingsErr" className="msg-err">
          {err}
        </div>
      )}
    </div>
  );
};
