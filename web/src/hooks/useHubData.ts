import { useCallback, useRef } from 'react';
import type React from 'react';
import type {
  ActiveDesktopTarget,
  BotDetail,
  BotStatus,
  BotTask,
  ChatMessage,
  NodeInfo,
  PendingApproval,
  PendingQuestion,
  Ripple,
  ServerInfo,
  SettingsData,
  TakeoverRequest,
} from '../types';
import { api, fetchBotRipples, fetchBotTasks, fetchNodes } from '../lib/api';
import { mergeFetchedMessages } from '../lib/hubSync';
import { isAgentReplyShadowedByAssistant, pickLastPreviewMessage } from '../lib/messagePreview';
import type { BotStageState } from '../lib/stageTabs';

export interface UseHubDataOpts {
  t: (k: string, vars?: Record<string, string | number>) => string;
  showToast: (msg: string) => void;
  botsRef?: React.MutableRefObject<BotStatus[]>;
  msgsMapRef?: React.MutableRefObject<Record<string, ChatMessage[]>>;
  lastMapRef?: React.MutableRefObject<Record<string, ChatMessage>>;
  tasksMapRef?: React.MutableRefObject<Record<string, BotTask[]>>;
  activeBotIdRef: React.MutableRefObject<string | null>;
  activeBotDesktopTargetRef: React.MutableRefObject<string>;
  activeDeskTargetRef: React.MutableRefObject<ActiveDesktopTarget>;
  panelOpenRef: React.MutableRefObject<boolean>;
  panelDetailRef: React.MutableRefObject<BotDetail | null>;
  seenIdsRef: React.MutableRefObject<Set<string>>;
  modelsRef: React.MutableRefObject<Record<string, string[]>>;
  modelNamesRef: React.MutableRefObject<Record<string, Record<string, string>>>;
  modelsInFlightRef: React.MutableRefObject<Record<string, Promise<string[]> | undefined>>;
  setBots: React.Dispatch<React.SetStateAction<BotStatus[]>>;
  setTasksMap: React.Dispatch<React.SetStateAction<Record<string, BotTask[]>>>;
  setTaskChunksMap?: React.Dispatch<React.SetStateAction<Record<string, string>>>;
  setTaskToolMap?: React.Dispatch<React.SetStateAction<Record<string, string>>>;
  setTaskEventSeqMap?: React.Dispatch<React.SetStateAction<Record<string, number>>>;
  setBotStages?: React.Dispatch<React.SetStateAction<Record<string, BotStageState>>>;
  setRipplesMap: React.Dispatch<React.SetStateAction<Record<string, Ripple[]>>>;
  setNodes: React.Dispatch<React.SetStateAction<NodeInfo[]>>;
  setActiveBotId: React.Dispatch<React.SetStateAction<string | null>>;
  setMsgsMap: React.Dispatch<React.SetStateAction<Record<string, ChatMessage[]>>>;
  setLastMap: React.Dispatch<React.SetStateAction<Record<string, ChatMessage>>>;
  setUnreadMap: React.Dispatch<React.SetStateAction<Record<string, number>>>;
  setToolMap: React.Dispatch<React.SetStateAction<Record<string, string>>>;
  setSettings: React.Dispatch<React.SetStateAction<SettingsData | null>>;
  setModelsMap: React.Dispatch<React.SetStateAction<Record<string, string[]>>>;
  setModelNamesMap: React.Dispatch<React.SetStateAction<Record<string, Record<string, string>>>>;
  setTakeovers: React.Dispatch<React.SetStateAction<TakeoverRequest[]>>;
  setApprovals: React.Dispatch<React.SetStateAction<PendingApproval[]>>;
  setQuestions: React.Dispatch<React.SetStateAction<PendingQuestion[]>>;
  setServerInfo: React.Dispatch<React.SetStateAction<ServerInfo | null>>;
  setActiveDeskTarget: React.Dispatch<React.SetStateAction<ActiveDesktopTarget>>;
  setDeskTarget: React.Dispatch<React.SetStateAction<string>>;
  setPanelOpen: React.Dispatch<React.SetStateAction<boolean>>;
}

export function useHubData(opts: UseHubDataOpts) {
  const {
    t,
    showToast,
    botsRef,
    msgsMapRef,
    lastMapRef,
    tasksMapRef,
    activeBotIdRef,
    activeBotDesktopTargetRef,
    activeDeskTargetRef,
    panelOpenRef,
    panelDetailRef,
    seenIdsRef,
    modelsRef,
    modelNamesRef,
    modelsInFlightRef,
    setBots,
    setTasksMap,
    setTaskChunksMap,
    setTaskToolMap,
    setTaskEventSeqMap,
    setBotStages,
    setRipplesMap,
    setNodes,
    setActiveBotId,
    setMsgsMap,
    setLastMap,
    setUnreadMap,
    setToolMap,
    setSettings,
    setModelsMap,
    setModelNamesMap,
    setTakeovers,
    setApprovals,
    setQuestions,
    setServerInfo,
    setActiveDeskTarget,
    setDeskTarget,
    setPanelOpen,
  } = opts;

  const msgLoadSeqRef = useRef<Record<string, number>>({});
  const previewLoadSeqRef = useRef<Record<string, number>>({});
  const taskLoadSeqRef = useRef<Record<string, number>>({});
  const rippleLoadSeqRef = useRef<Record<string, number>>({});
  const msgUpdateSeqRef = useRef(0);
  const msgUpdatedVerRef = useRef<Map<string, number>>(new Map());

  const markMessageUpdated = useCallback((msgId: string) => {
    if (!msgId) return;
    const ver = ++msgUpdateSeqRef.current;
    const map = msgUpdatedVerRef.current;
    map.delete(msgId);
    map.set(msgId, ver);
    if (map.size > 2000) {
      const oldest = map.keys().next().value;
      if (oldest) map.delete(oldest);
    }
  }, []);

  const collectUpdatedSince = useCallback((items: ChatMessage[], sinceVer: number): Set<string> | undefined => {
    if (msgUpdateSeqRef.current <= sinceVer || items.length === 0) return undefined;
    let updated: Set<string> | undefined;
    const map = msgUpdatedVerRef.current;
    for (const m of items) {
      if (m.id && (map.get(m.id) ?? 0) > sinceVer) {
        if (!updated) updated = new Set<string>();
        updated.add(m.id);
      }
    }
    return updated;
  }, []);

  const loadMessages = useCallback(
    async (id: string, initial = false) => {
      const seq = (msgLoadSeqRef.current[id] || 0) + 1;
      msgLoadSeqRef.current[id] = seq;
      const fetchStartUpdateSeq = msgUpdateSeqRef.current;
      const preFetchIds = new Set(
        (msgsMapRef?.current[id] || []).map((m) => m.id).filter(Boolean)
      );
      try {
        const data = await api<{ messages?: ChatMessage[] }>(
          `/api/bots/${encodeURIComponent(id)}/messages?limit=200`
        );
        if (msgLoadSeqRef.current[id] !== seq) return;
        const list = data.messages || [];
        setMsgsMap((prev) => {
          const curList = prev[id] || [];
          const updatedIds = collectUpdatedSince(curList, fetchStartUpdateSeq);
          return {
            ...prev,
            [id]: mergeFetchedMessages(list, curList, preFetchIds, updatedIds),
          };
        });
        const curSnap = msgsMapRef?.current[id] || [];
        const snapUpdatedIds = collectUpdatedSince(curSnap, fetchStartUpdateSeq);
        const mergedForPreview = mergeFetchedMessages(list, curSnap, preFetchIds, snapUpdatedIds);
        const lastVisible = pickLastPreviewMessage(mergedForPreview);
        if (lastVisible) {
          setLastMap((prev) => {
            const cur = prev[id];
            if (
              cur?.id &&
              !preFetchIds.has(cur.id) &&
              !list.some((m) => m.id === cur.id) &&
              cur.id !== lastVisible.id
            ) {
              return prev;
            }
            if (
              cur?.id &&
              cur.id === lastVisible.id &&
              (msgUpdatedVerRef.current.get(cur.id) ?? 0) > fetchStartUpdateSeq
            ) {
              return prev;
            }
            return { ...prev, [id]: lastVisible };
          });
        } else {
          setLastMap((prev) => {
            const cur = prev[id];
            if (!cur) return prev;
            if (cur.id && !preFetchIds.has(cur.id)) return prev;
            const copy = { ...prev };
            delete copy[id];
            return copy;
          });
        }
        if (initial) {
          list.forEach((m) => {
            if (m.id) seenIdsRef.current.add(m.id);
          });
        }
      } catch (e) {
        if (msgLoadSeqRef.current[id] !== seq) return;
        if (e instanceof Error && e.message !== 'unauthorized') showToast(e.message);
      }
    },
    [collectUpdatedSince, showToast]
  );

  const loadBotTasks = useCallback(async (id: string) => {
    if (!id) return;
    const seq = (taskLoadSeqRef.current[id] || 0) + 1;
    taskLoadSeqRef.current[id] = seq;
    try {
      const list = await fetchBotTasks(id, { limit: 50 });
      if (taskLoadSeqRef.current[id] !== seq) return;
      setTasksMap((prev) => ({ ...prev, [id]: list }));
    } catch {}
  }, []);

  const loadBotRipples = useCallback(async (id: string) => {
    if (!id) return;
    const seq = (rippleLoadSeqRef.current[id] || 0) + 1;
    rippleLoadSeqRef.current[id] = seq;
    try {
      const list = await fetchBotRipples(id, { limit: 30 });
      if (rippleLoadSeqRef.current[id] !== seq) return;
      setRipplesMap((prev) => ({ ...prev, [id]: list }));
    } catch {}
  }, []);

  const refreshNodes = useCallback(async () => {
    try {
      const list = await fetchNodes();
      setNodes(list);
    } catch {}
  }, []);

  const loadBots = useCallback(async () => {
    const data = await api<{ bots?: BotStatus[]; server?: ServerInfo }>('/api/bots');
    setServerInfo(data.server ?? null);
    const list = data.bots || [];
    setBots(list);
    let requestedBot: string | null = null;
    try {
      requestedBot = new URLSearchParams(window.location.search).get('bot')?.trim() || null;
    } catch {}
    let saved: string | null = null;
    try {
      saved = localStorage.getItem('bothub.active');
    } catch {}
    let nextActive = activeBotIdRef.current;
    if (!list.some((b) => b.id === nextActive)) {
      if (requestedBot && list.some((b) => b.id === requestedBot)) {
        nextActive = requestedBot;
      } else {
        nextActive = list.some((b) => b.id === saved) ? saved : list[0]?.id || null;
      }
      setActiveBotId(nextActive);
    }
    if (nextActive) {
      await Promise.all([
        loadMessages(nextActive, true),
        loadBotTasks(nextActive),
        loadBotRipples(nextActive),
      ]);
    }
    await Promise.all(
      list
        .filter((b) => b.id !== nextActive)
        .map(async (b) => {
          const previewSeq = (previewLoadSeqRef.current[b.id] || 0) + 1;
          previewLoadSeqRef.current[b.id] = previewSeq;
          const activeMsgSeqAtStart = msgLoadSeqRef.current[b.id] || 0;
          const preFetchLastId = lastMapRef?.current[b.id]?.id || '';
          const fetchStartUpdateSeq = msgUpdateSeqRef.current;
          await Promise.all([
            (async () => {
              try {
                const d = await api<{ messages?: ChatMessage[] }>(
                  `/api/bots/${encodeURIComponent(b.id)}/messages?limit=10`
                );
                if (
                  previewLoadSeqRef.current[b.id] !== previewSeq ||
                  (msgLoadSeqRef.current[b.id] || 0) !== activeMsgSeqAtStart
                ) {
                  return;
                }
                const items = d.messages || [];
                items.forEach((item) => {
                  if (item.id) seenIdsRef.current.add(item.id);
                });
                const m = pickLastPreviewMessage(items);
                setLastMap((prev) => {
                  const cur = prev[b.id];
                  if (!m) {
                    if (!cur) return prev;
                    if (cur.id && cur.id !== preFetchLastId) return prev;
                    const copy = { ...prev };
                    delete copy[b.id];
                    return copy;
                  }
                  if (cur?.id && cur.id !== preFetchLastId && !items.some((item) => item.id === cur.id)) {
                    return prev;
                  }
                  if (
                    cur?.id &&
                    cur.id === m.id &&
                    (msgUpdatedVerRef.current.get(cur.id) ?? 0) > fetchStartUpdateSeq
                  ) {
                    return prev;
                  }
                  if (isAgentReplyShadowedByAssistant(m, { currentLast: cur })) {
                    return prev;
                  }
                  return { ...prev, [b.id]: m };
                });
              } catch {}
            })(),
            loadBotTasks(b.id),
            loadBotRipples(b.id),
          ]);
        })
    );
  }, [loadBotRipples, loadBotTasks, loadMessages]);

  const loadSettings = useCallback(async (fresh = false) => {
    const s = await api<SettingsData>(fresh ? '/api/settings?fresh=1' : '/api/settings');
    setSettings(s);
    return s;
  }, []);

  const loadModels = useCallback(async (harness: string, force = false): Promise<string[]> => {
    if (!harness) return [];
    const existing = modelsRef.current[harness];
    if (!force && existing && existing.length > 0) return existing;
    const inflight = modelsInFlightRef.current[harness];
    if (!force && inflight) {
      return inflight;
    }
    const req = api<{ models?: string[]; modelNames?: Record<string, string> }>(
      `/api/models?harness=${encodeURIComponent(harness)}`
    )
      .then((d) => {
        const list = d.models || [];
        if (list.length > 0 || force || modelsRef.current[harness] === undefined) {
          modelsRef.current = { ...modelsRef.current, [harness]: list };
          setModelsMap(modelsRef.current);
        }
        if (d.modelNames && Object.keys(d.modelNames).length > 0) {
          modelNamesRef.current = { ...modelNamesRef.current, [harness]: d.modelNames };
          setModelNamesMap(modelNamesRef.current);
        } else if (force && modelNamesRef.current[harness]) {
          const next = { ...modelNamesRef.current };
          delete next[harness];
          modelNamesRef.current = next;
          setModelNamesMap(next);
        }
        return modelsRef.current[harness] || list;
      })
      .catch(() => modelsRef.current[harness] || [])
      .finally(() => {
        if (modelsInFlightRef.current[harness] === req) {
          delete modelsInFlightRef.current[harness];
        }
      });
    modelsInFlightRef.current[harness] = req;
    return req;
  }, []);

  const resetModels = useCallback(() => {
    modelsRef.current = {};
    modelNamesRef.current = {};
    modelsInFlightRef.current = {};
    setModelsMap({});
    setModelNamesMap({});
  }, []);

  const refreshTakeovers = useCallback(async () => {
    try {
      const d = await api<{ items?: TakeoverRequest[] }>('/api/desktop/takeovers');
      setTakeovers(d.items || []);
    } catch {}
  }, []);

  const applyActiveDesktopTarget = useCallback(
    (next: ActiveDesktopTarget, notifyFallback = false) => {
      const prev = activeDeskTargetRef.current;
      const normalized: ActiveDesktopTarget = {
        target: next?.target || 'local',
        name: next?.name,
        temporary: !!next?.temporary,
        expiresAt: next?.expiresAt,
      };
      setActiveDeskTarget(normalized);
      if (!activeBotDesktopTargetRef.current) {
        setDeskTarget(normalized.target);
      }
      if (notifyFallback && prev.temporary && !normalized.temporary && normalized.target === 'local') {
        showToast(t('deskTargetFallback'));
      }
    },
    [showToast, t]
  );

  const refreshActiveDesktopTarget = useCallback(async () => {
    try {
      const d = await api<{ activeTarget?: ActiveDesktopTarget }>('/api/desktop/targets');
      if (d.activeTarget) {
        applyActiveDesktopTarget(d.activeTarget);
      }
    } catch {}
  }, [applyActiveDesktopTarget]);

  const selectDesktopTarget = useCallback(
    async (nextTarget: string) => {
      const want = nextTarget || 'local';
      setDeskTarget(want);
      try {
        const res = await api<{ activeTarget?: ActiveDesktopTarget }>('/api/desktop/target', {
          method: 'PUT',
          body: { target: want },
        });
        if (res.activeTarget) {
          applyActiveDesktopTarget(res.activeTarget);
          if (res.activeTarget.temporary) {
            showToast(t('deskTargetSwitched', { name: res.activeTarget.name || res.activeTarget.target }));
          } else {
            showToast(t('deskTargetFallback'));
          }
        }
      } catch (e) {
        if (e instanceof Error && e.message !== 'unauthorized') showToast(e.message);
      }
    },
    [applyActiveDesktopTarget, showToast, t]
  );

  const refreshQuestions = useCallback(async () => {
    try {
      const d = await api<{ items?: PendingQuestion[] }>('/api/questions');
      setQuestions(d.items || []);
    } catch {}
  }, []);

  const refreshApprovals = useCallback(async () => {
    try {
      const d = await api<{ items?: PendingApproval[] }>('/api/approvals');
      setApprovals(d.items || []);
    } catch {}
  }, []);

  const removeBotLocally = useCallback(
    (id: string) => {
      const remaining = (botsRef?.current || []).filter((b) => b.id !== id);
      const removedTaskIds = new Set((tasksMapRef?.current[id] || []).map((task) => task.id));

      setBots((prev) => prev.filter((b) => b.id !== id));

      if (panelDetailRef.current?.id === id && panelOpenRef.current) {
        setPanelOpen(false);
      }
      if (activeBotIdRef.current === id) {
        const nextActive = remaining[0]?.id || null;
        setActiveBotId(nextActive);
        try {
          if (nextActive) localStorage.setItem('bothub.active', nextActive);
          else localStorage.removeItem('bothub.active');
        } catch {}
        if (nextActive) void loadMessages(nextActive, true);
      }

      setMsgsMap((prev) => {
        if (!(id in prev)) return prev;
        const copy = { ...prev };
        delete copy[id];
        return copy;
      });
      setLastMap((prev) => {
        if (!(id in prev)) return prev;
        const copy = { ...prev };
        delete copy[id];
        return copy;
      });
      setUnreadMap((prev) => {
        if (!(id in prev)) return prev;
        const copy = { ...prev };
        delete copy[id];
        return copy;
      });
      setToolMap((prev) => {
        if (!(id in prev)) return prev;
        const copy = { ...prev };
        delete copy[id];
        return copy;
      });
      setTasksMap((prev) => {
        if (!(id in prev)) return prev;
        const copy = { ...prev };
        delete copy[id];
        return copy;
      });
      setRipplesMap((prev) => {
        if (!(id in prev)) return prev;
        const copy = { ...prev };
        delete copy[id];
        return copy;
      });
      setBotStages?.((prev) => {
        if (!(id in prev)) return prev;
        const copy = { ...prev };
        delete copy[id];
        return copy;
      });
      if (removedTaskIds.size > 0) {
        setTaskChunksMap?.((prev) => {
          let changed = false;
          const copy = { ...prev };
          for (const tid of removedTaskIds) {
            if (tid in copy) {
              delete copy[tid];
              changed = true;
            }
          }
          return changed ? copy : prev;
        });
        setTaskToolMap?.((prev) => {
          let changed = false;
          const copy = { ...prev };
          for (const tid of removedTaskIds) {
            if (tid in copy) {
              delete copy[tid];
              changed = true;
            }
          }
          return changed ? copy : prev;
        });
        setTaskEventSeqMap?.((prev) => {
          let changed = false;
          const copy = { ...prev };
          for (const tid of removedTaskIds) {
            if (tid in copy) {
              delete copy[tid];
              changed = true;
            }
          }
          return changed ? copy : prev;
        });
      }
    },
    [loadMessages]
  );


  return {
    loadMessages,
    markMessageUpdated,
    loadBotTasks,
    loadBotRipples,
    loadBots,
    loadSettings,
    loadModels,
    resetModels,
    refreshNodes,
    refreshTakeovers,
    applyActiveDesktopTarget,
    refreshActiveDesktopTarget,
    selectDesktopTarget,
    refreshQuestions,
    refreshApprovals,
    removeBotLocally,
  };
}
