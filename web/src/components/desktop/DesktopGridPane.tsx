import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { DesktopMachine, DesktopTarget, ResolvedLang, TakeoverRequest } from '../../types';
import { api } from '../../lib/api';
import { translate } from '../../lib/i18n';
import { useDesktopGridStream } from './useDesktopGridStream';

export type GridLayoutMode = 'grid' | 'split';

interface DesktopGridPaneProps {
  active: boolean;
  layout: GridLayoutMode;
  takeovers: TakeoverRequest[];
  lang: ResolvedLang;
  onOpenScreen: (target: string, label: string) => void;
  onTakeoversChange?: (items: TakeoverRequest[]) => void;
  onToast?: (msg: string) => void;
}

interface GridScreenItem {
  id: string;
  canonicalId: string;
  name: string;
  online: boolean;
  powerState?: string;
  owner?: string;
}

export const DesktopGridPane: React.FC<DesktopGridPaneProps> = ({
  active,
  layout,
  takeovers,
  lang,
  onOpenScreen,
  onTakeoversChange,
  onToast,
}) => {
  const t = (k: string, vars?: Record<string, string | number>) => translate(lang, k, vars);
  const [screens, setScreens] = useState<GridScreenItem[]>([]);
  const [waking, setWaking] = useState<Record<string, boolean>>({});
  const canvasMapRef = useRef<Record<string, HTMLCanvasElement | null>>({});

  const loadDirectory = useCallback(async () => {
    try {
      const data = await api<{
        machines?: DesktopMachine[];
        targets?: DesktopTarget[];
        takeovers?: TakeoverRequest[];
      }>('/api/desktop/targets');
      if (data.takeovers && onTakeoversChange) {
        onTakeoversChange(data.takeovers);
      }
      const next: GridScreenItem[] = [];
      const seen = new Set<string>();
      if (Array.isArray(data.machines) && data.machines.length > 0) {
        for (const m of data.machines) {
          const id = m.primaryTargetId || m.machineId;
          if (!id || seen.has(id)) continue;
          seen.add(id);
          next.push({
            id,
            canonicalId: m.canonicalId || m.machineId || id,
            name: m.name || id,
            online: m.online !== false,
            powerState: m.powerState,
            owner: m.screen?.owner,
          });
          for (const vs of m.virtualScreens || []) {
            if (!vs.id || seen.has(vs.id)) continue;
            seen.add(vs.id);
            next.push({
              id: vs.id,
              canonicalId: vs.canonicalId || vs.id,
              name: vs.name || vs.id,
              online: m.online !== false,
              powerState: vs.powerState,
              owner: vs.screen?.owner,
            });
          }
        }
      } else {
        for (const item of data.targets || []) {
          if (!item.id || seen.has(item.id)) continue;
          seen.add(item.id);
          next.push({
            id: item.id,
            canonicalId: item.id,
            name: item.name || item.id,
            online: true,
            powerState: item.powerState,
            owner: item.screen?.owner,
          });
        }
      }
      setScreens(next);
    } catch {}
  }, [onTakeoversChange]);

  useEffect(() => {
    if (!active) return;
    if (!document.hidden) void loadDirectory();
    const timer = window.setInterval(() => {
      if (!document.hidden) void loadDirectory();
    }, 8000);
    const onVisibility = () => {
      if (!document.hidden) void loadDirectory();
    };
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [active, loadDirectory]);

  const visibleScreens = useMemo(() => {
    if (layout === 'split') return screens.slice(0, 2);
    return screens;
  }, [layout, screens]);

  const targetIds = useMemo(() => visibleScreens.map((s) => s.id), [visibleScreens]);
  const { tileStates } = useDesktopGridStream({
    active,
    targets: targetIds,
    maxDim: 640,
    maxFps: 2,
    canvasMapRef,
  });

  const handleWake = async (e: React.MouseEvent, target: string) => {
    e.stopPropagation();
    setWaking((prev) => ({ ...prev, [target]: true }));
    try {
      await api('/api/desktop/power', {
        method: 'POST',
        body: { target, action: 'wake' },
      });
      await loadDirectory();
    } catch (err) {
      if (err instanceof Error && err.message !== 'unauthorized') {
        onToast?.(err.message);
      }
    } finally {
      setWaking((prev) => ({ ...prev, [target]: false }));
    }
  };

  if (visibleScreens.length === 0) {
    return (
      <div className="stage-grid-wrap">
        <div className="stage-grid-empty">{t('stageScreenEmpty')}</div>
      </div>
    );
  }

  return (
    <div className="stage-grid-wrap">
      <div className={`stage-screen-grid${layout === 'split' ? ' split' : ''}`}>
        {visibleScreens.map((sc) => {
          const takeover = takeovers.find(
            (to) => to.target === sc.id || to.target === sc.canonicalId
          );
          const liveSt = tileStates[sc.id] || (sc.online ? 'connecting' : 'offline');
          const isAsleep =
            liveSt === 'frozen' ||
            liveSt === 'stopped' ||
            sc.powerState === 'frozen' ||
            sc.powerState === 'stopped';
          const isOffline = !sc.online || liveSt === 'offline';
          const isPermDenied = liveSt === 'permission_denied';
          const isAi = sc.owner === 'ai';

          return (
            <div
              key={sc.id}
              role="button"
              tabIndex={0}
              className="stage-screen-tile"
              onClick={() => onOpenScreen(sc.id, sc.name)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' || e.key === ' ') {
                  e.preventDefault();
                  onOpenScreen(sc.id, sc.name);
                }
              }}
            >
              <canvas
                ref={(el) => {
                  canvasMapRef.current[sc.id] = el;
                }}
                className="stage-screen-canvas"
              />

              {(isAsleep || isOffline || isPermDenied) && (
                <div className="stage-screen-placeholder">
                  <span>
                    {isPermDenied
                      ? t('stageScreenPermDenied')
                      : isAsleep
                        ? t('stageScreenFrozen')
                        : t('stageScreenOffline')}
                  </span>
                  {isAsleep && (
                    <button
                      type="button"
                      className="stage-screen-wake"
                      disabled={Boolean(waking[sc.id])}
                      onClick={(e) => void handleWake(e, sc.id)}
                    >
                      {t('stageScreenWake')}
                    </button>
                  )}
                </div>
              )}

              <div className="stage-tile-overlay">
                <span className="stage-tile-label">
                  {takeover ? (
                    <span className="stage-tile-dot alert" />
                  ) : isAi ? (
                    <span className="stage-tile-dot busy" />
                  ) : null}
                  <span>{sc.name}</span>
                </span>
                {takeover && (
                  <button
                    type="button"
                    className="stage-tile-action"
                    onClick={(e) => {
                      e.stopPropagation();
                      onOpenScreen(sc.id, sc.name);
                    }}
                  >
                    {t('stageTakeoverAction')}
                  </button>
                )}
              </div>
            </div>
          );
        })}
      </div>
    </div>
  );
};
