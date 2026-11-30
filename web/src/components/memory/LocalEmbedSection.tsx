import React from 'react';
import type { LocalEmbedModelInfo, LocalEmbedStatus, ResolvedLang } from '../../types';
import { translate } from '../../lib/i18n';
import {
  calcInstallProgressPercent,
  formatInstallByteProgress,
  formatLocalModelSpecs,
  localEmbedStageKey,
  MAX_LOCAL_EMBED_IDLE_SEC,
} from '../../lib/localEmbed';

interface LocalEmbedSectionProps {
  localEmbed: LocalEmbedStatus | null;
  loading: boolean;
  idleSec: string;
  mirrorUrl: string;
  installingModelId: string | null;
  cancellingInstall: boolean;
  switchingModelId: string | null;
  uninstallingModelId: string | null;
  unloadingServer: boolean;
  lang: ResolvedLang;
  onIdleSecChange: (value: string) => void;
  onMirrorUrlChange: (value: string) => void;
  onInstallModel: (modelId: string) => void;
  onCancelInstall: () => void;
  onUseModel: (model: LocalEmbedModelInfo) => void;
  onUninstallModel: (model: LocalEmbedModelInfo) => void;
  onUnloadServer: () => void;
}

export const LocalEmbedSection: React.FC<LocalEmbedSectionProps> = ({
  localEmbed,
  loading,
  idleSec,
  mirrorUrl,
  installingModelId,
  cancellingInstall,
  switchingModelId,
  uninstallingModelId,
  unloadingServer,
  lang,
  onIdleSecChange,
  onMirrorUrlChange,
  onInstallModel,
  onCancelInstall,
  onUseModel,
  onUninstallModel,
  onUnloadServer,
}) => {
  const t = (k: string, vars?: Record<string, string | number>) => translate(lang, k, vars);

  const install = localEmbed?.install;
  const anyInstallActive = Boolean(install?.active);
  const progressPct = calcInstallProgressPercent(install);
  const progressBytes =
    install?.stage === 'runtime' || install?.stage === 'model'
      ? formatInstallByteProgress(install.bytesDone, install.bytesTotal)
      : '';
  const stageKey = localEmbedStageKey(install?.stage);
  const stageText = stageKey ? t(stageKey) : install?.stage || '';
  const models = localEmbed?.models || [];
  const busyOther =
    installingModelId !== null || switchingModelId !== null || uninstallingModelId !== null;

  return (
    <div className="set-stack" id="sMemLocalPanel">
      <div className="hint">{t('memLocalHint')}</div>

      {localEmbed && !localEmbed.supported && (
        <div className="note" id="sMemLocalUnsupported">
          {t('memLocalUnsupported')}
        </div>
      )}

      {localEmbed ? (
        <div className="mem-local-status">
          <div className="row-inline-sm row-wrap">
            <span
              id="sMemLocalRuntimePill"
              className={`mp${localEmbed.runtimeInstalled ? ' ok' : ''}`}
            >
              {localEmbed.runtimeInstalled
                ? t('memLocalRuntimeReady')
                : t('memLocalRuntimeMissing')}
            </span>
            <span
              id="sMemLocalProcPill"
              className={`mp${localEmbed.running ? ' ok' : ''}`}
            >
              {localEmbed.running ? t('memLocalProcRunning') : t('memLocalProcIdle')}
            </span>
          </div>
          {localEmbed.running && (
            <button
              type="button"
              id="sMemLocalUnload"
              className="mp"
              disabled={unloadingServer}
              onClick={onUnloadServer}
            >
              {unloadingServer ? t('memLocalUnloading') : t('memLocalUnloadBtn')}
            </button>
          )}
        </div>
      ) : (
        loading && <div className="hint">{t('loadingEllipsis')}</div>
      )}

      {models.length > 0 && (
        <div className="mem-local-models" id="sMemLocalModels">
          {models.map((m) => {
            const isDownloadingThis = Boolean(anyInstallActive && install?.modelId === m.id);
            const isReady = Boolean(m.installed && localEmbed?.runtimeInstalled);
            const isActive = Boolean(m.active);
            const specs = formatLocalModelSpecs(m);

            return (
              <div key={m.id} className="mem-local-row" data-model-id={m.id}>
                <div className="mem-local-top">
                  <div className="mem-local-main">
                    <div className="mem-local-hd">
                      <span className="mem-local-name">{m.name}</span>
                      {m.recommended && (
                        <span className="mp">{t('memLocalRecommended')}</span>
                      )}
                      {m.installed && !isActive && (
                        <span className="mp">{t('memLocalInstalled')}</span>
                      )}
                    </div>
                    {specs && <div className="mem-local-specs">{specs}</div>}
                  </div>

                  <div className="mem-local-acts">
                    {isDownloadingThis ? (
                      <button
                        type="button"
                        id={`sMemLocalCancel_${m.id}`}
                        className="mp bad"
                        disabled={cancellingInstall}
                        onClick={onCancelInstall}
                      >
                        {cancellingInstall ? t('memLocalCancelling') : t('cancel')}
                      </button>
                    ) : !isReady ? (
                      <>
                        <button
                          type="button"
                          id={`sMemLocalInstall_${m.id}`}
                          className="mp go"
                          disabled={
                            !localEmbed?.supported || anyInstallActive || busyOther
                          }
                          onClick={() => onInstallModel(m.id)}
                        >
                          {installingModelId === m.id
                            ? t('memLocalStarting')
                            : t('memLocalInstallBtn')}
                        </button>
                        {m.installed && (
                          <button
                            type="button"
                            id={`sMemLocalUninstall_${m.id}`}
                            className="mp"
                            disabled={anyInstallActive || busyOther}
                            onClick={() => onUninstallModel(m)}
                          >
                            {uninstallingModelId === m.id
                              ? t('memLocalUninstalling')
                              : t('memLocalUninstallBtn')}
                          </button>
                        )}
                      </>
                    ) : isActive ? (
                      <>
                        <span className="mp ok">{t('memLocalActive')}</span>
                        <button
                          type="button"
                          id={`sMemLocalUninstall_${m.id}`}
                          className="mp"
                          disabled={anyInstallActive || busyOther}
                          onClick={() => onUninstallModel(m)}
                        >
                          {uninstallingModelId === m.id
                            ? t('memLocalUninstalling')
                            : t('memLocalUninstallBtn')}
                        </button>
                      </>
                    ) : (
                      <>
                        <button
                          type="button"
                          id={`sMemLocalUse_${m.id}`}
                          className="mp go"
                          disabled={anyInstallActive || busyOther}
                          onClick={() => onUseModel(m)}
                        >
                          {switchingModelId === m.id ? t('saving') : t('memLocalUseBtn')}
                        </button>
                        <button
                          type="button"
                          id={`sMemLocalUninstall_${m.id}`}
                          className="mp"
                          disabled={anyInstallActive || busyOther}
                          onClick={() => onUninstallModel(m)}
                        >
                          {uninstallingModelId === m.id
                            ? t('memLocalUninstalling')
                            : t('memLocalUninstallBtn')}
                        </button>
                      </>
                    )}
                  </div>
                </div>

                {isDownloadingThis && (
                  <div className="mem-local-prog">
                    <div className="mem-local-prog-hd">
                      <span>{stageText}</span>
                      {progressBytes && <span className="mono">{progressBytes}</span>}
                    </div>
                    <div
                      className="mem-local-bar"
                      role="progressbar"
                      aria-valuemin={0}
                      aria-valuemax={100}
                      aria-valuenow={progressPct ?? undefined}
                    >
                      <div
                        className={`mem-local-bar-fill${progressPct === null ? ' indet' : ''}`}
                        style={progressPct !== null ? { width: `${progressPct}%` } : undefined}
                      />
                    </div>
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}

      {install && !install.active && install.error && (
        <div className="msg-err" id="sMemLocalInstallErr">
          {install.error}
        </div>
      )}

      <div className="two">
        <div className="fld">
          <label htmlFor="sMemLocalIdleSec">{t('memLocalIdleSecLbl')}</label>
          <input
            id="sMemLocalIdleSec"
            type="number"
            min={0}
            max={MAX_LOCAL_EMBED_IDLE_SEC}
            className="mono"
            placeholder="300"
            value={idleSec}
            onChange={(e) => onIdleSecChange(e.target.value)}
          />
        </div>
        <div className="fld">
          <label htmlFor="sMemLocalMirrorUrl">{t('memLocalMirrorUrlLbl')}</label>
          <input
            id="sMemLocalMirrorUrl"
            className="mono"
            spellCheck={false}
            placeholder={t('memLocalMirrorUrlPh')}
            value={mirrorUrl}
            onChange={(e) => onMirrorUrlChange(e.target.value)}
          />
        </div>
      </div>
    </div>
  );
};
