import type { BotTaskEvent, ChatMessage } from '../types';

export const MAX_TASK_CHUNK_CHARS = 131_072;
export const MAX_TASK_CHUNK_ENTRIES = 32;

/**
 * Merges fetched bot message history with any SSE/local messages that arrived
 * concurrently while the fetch was in flight. Messages that existed prior to the
 * fetch (`preFetchIds`) and are absent from `fetched` (e.g. after `/reset` or
 * history trimming) are not resurrected.
 */
export function mergeFetchedMessages(
  fetched: ChatMessage[],
  current: ChatMessage[],
  preFetchIds: ReadonlySet<string>
): ChatMessage[] {
  if (current.length === 0) return fetched;
  const fetchedIds = new Set<string>();
  for (const m of fetched) {
    if (m.id) fetchedIds.add(m.id);
  }
  const concurrent: ChatMessage[] = [];
  for (const m of current) {
    if (m.id && !fetchedIds.has(m.id) && !preFetchIds.has(m.id)) {
      concurrent.push(m);
    }
  }
  if (concurrent.length === 0) return fetched;
  return [...fetched, ...concurrent];
}

/**
 * Appends a live SSE task chunk while bounding both per-task buffer length and
 * the total number of tracked task entries so missed `task_completed` events
 * cannot grow memory unboundedly.
 */
export function appendBoundedTaskChunk(
  prev: Record<string, string>,
  taskId: string,
  chunk: string,
  maxChars = MAX_TASK_CHUNK_CHARS,
  maxEntries = MAX_TASK_CHUNK_ENTRIES
): Record<string, string> {
  if (!taskId || !chunk) return prev;
  const combined = (prev[taskId] || '') + chunk;
  const bounded = combined.length > maxChars ? combined.slice(combined.length - maxChars) : combined;
  const next: Record<string, string> = {};
  const keys = Object.keys(prev).filter((k) => k !== taskId);
  const keepFrom = Math.max(0, keys.length - (maxEntries - 1));
  for (let i = keepFrom; i < keys.length; i++) {
    next[keys[i]] = prev[keys[i]];
  }
  next[taskId] = bounded;
  return next;
}

/**
 * Deduplicates and appends task events by `seq`.
 */
export function mergeTaskEventsBySeq(prev: BotTaskEvent[], more: BotTaskEvent[]): BotTaskEvent[] {
  if (more.length === 0) return prev;
  const existing = new Set(prev.map((x) => x.seq));
  let added = false;
  const merged = [...prev];
  for (const ev of more) {
    if (!existing.has(ev.seq)) {
      existing.add(ev.seq);
      merged.push(ev);
      added = true;
    }
  }
  return added ? merged : prev;
}

/**
 * Advances the SSE event sequence cursor and detects hub restarts where the
 * server's monotonic sequence counter resets below the previously seen cursor.
 */
export function advanceEventSeqCursor(
  prevSeq: number,
  rawId: unknown
): { nextCursor: number; regressed: boolean } {
  if (typeof rawId !== 'number' || !Number.isFinite(rawId) || rawId <= 0) {
    return { nextCursor: prevSeq, regressed: false };
  }
  if (prevSeq > 0 && rawId < prevSeq) {
    return { nextCursor: rawId, regressed: true };
  }
  if (rawId > prevSeq) {
    return { nextCursor: rawId, regressed: false };
  }
  return { nextCursor: prevSeq, regressed: false };
}
