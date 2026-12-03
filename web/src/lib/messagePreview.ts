import type { ChatMessage } from '../types';

export function isSameTurnAndSession(a?: ChatMessage, b?: ChatMessage): boolean {
  if (!a || !b) return false;
  if (!a.sessionId || a.sessionId !== b.sessionId) return false;
  if (typeof a.turn !== 'number' || typeof b.turn !== 'number') return false;
  return a.turn > 0 && a.turn === b.turn;
}

export function messageTurnKey(m?: ChatMessage): string | null {
  if (!m?.botId || !m.sessionId || typeof m.turn !== 'number' || m.turn <= 0) {
    return null;
  }
  return `${m.botId}:${m.sessionId}:${m.turn}`;
}

export function isAgentReplyShadowedByAssistant(
  incoming: ChatMessage,
  opts: {
    currentLast?: ChatMessage;
    existingMessages?: ChatMessage[];
    seenAssistantTurnKeys?: Set<string>;
  } = {}
): boolean {
  if (incoming.role !== 'agent_reply') return false;
  const key = messageTurnKey(incoming);
  if (key && opts.seenAssistantTurnKeys?.has(key)) return true;
  if (opts.currentLast?.role === 'assistant' && isSameTurnAndSession(opts.currentLast, incoming)) {
    return true;
  }
  if (
    opts.existingMessages?.some(
      (msg) => msg.role === 'assistant' && isSameTurnAndSession(msg, incoming)
    )
  ) {
    return true;
  }
  return false;
}

export function pickLastPreviewMessage(messages: ChatMessage[]): ChatMessage | undefined {
  for (let i = messages.length - 1; i >= 0; i -= 1) {
    const m = messages[i];
    if (!m || m.role === 'context_rotation' || m.role === 'system') continue;
    if (
      m.role === 'agent_reply' &&
      messages.some((other) => other.role === 'assistant' && isSameTurnAndSession(other, m))
    ) {
      continue;
    }
    return m;
  }
  return undefined;
}
