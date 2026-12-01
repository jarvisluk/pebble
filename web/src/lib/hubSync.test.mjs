import assert from 'node:assert/strict';
import test from 'node:test';
import {
  advanceEventSeqCursor,
  appendBoundedTaskChunk,
  mergeFetchedMessages,
  mergeTaskEventsBySeq,
} from './hubSync.ts';

function msg(id, text = id) {
  return {
    id,
    botId: 'bot1',
    role: 'assistant',
    text,
    createdAt: '2026-01-01T00:00:00Z',
  };
}

test('mergeFetchedMessages preserves concurrently arrived SSE messages without resurrecting pre-fetch trimmed/reset messages', () => {
  const fetched = [msg('m2'), msg('m3')];
  const current = [msg('m1'), msg('m2'), msg('m3'), msg('m4')];
  const preFetchIds = new Set(['m1', 'm2']);

  const merged = mergeFetchedMessages(fetched, current, preFetchIds);
  assert.deepEqual(
    merged.map((m) => m.id),
    ['m2', 'm3', 'm4']
  );

  // If no concurrent unseen messages arrived, return fetched directly.
  const noConcurrent = mergeFetchedMessages(fetched, [msg('m1'), msg('m2')], preFetchIds);
  assert.equal(noConcurrent, fetched);
});

test('appendBoundedTaskChunk caps per-task buffer length and evicts oldest task entries', () => {
  let map = {};
  map = appendBoundedTaskChunk(map, 't1', 'abcdef', 8, 2);
  map = appendBoundedTaskChunk(map, 't1', 'ghij', 8, 2);
  assert.equal(map.t1, 'cdefghij');

  map = appendBoundedTaskChunk(map, 't2', 'hello', 8, 2);
  assert.deepEqual(Object.keys(map), ['t1', 't2']);

  map = appendBoundedTaskChunk(map, 't3', 'world', 8, 2);
  assert.deepEqual(Object.keys(map), ['t2', 't3']);
  assert.equal(map.t1, undefined);
});

test('mergeTaskEventsBySeq deduplicates overlapping sequences and preserves order', () => {
  const prev = [
    { seq: 1, eventType: 'status', payload: {} },
    { seq: 2, eventType: 'tool_use', payload: {} },
  ];
  const more = [
    { seq: 2, eventType: 'tool_use', payload: {} },
    { seq: 3, eventType: 'message', payload: {} },
  ];
  const merged = mergeTaskEventsBySeq(prev, more);
  assert.deepEqual(
    merged.map((e) => e.seq),
    [1, 2, 3]
  );

  // Re-merging only duplicates returns original reference.
  assert.equal(mergeTaskEventsBySeq(merged, more), merged);
});

test('advanceEventSeqCursor advances monotonically and flags hub-restart sequence regressions', () => {
  assert.deepEqual(advanceEventSeqCursor(0, 10), { nextCursor: 10, regressed: false });
  assert.deepEqual(advanceEventSeqCursor(10, 15), { nextCursor: 15, regressed: false });
  assert.deepEqual(advanceEventSeqCursor(15, 15), { nextCursor: 15, regressed: false });
  assert.deepEqual(advanceEventSeqCursor(15, 1), { nextCursor: 1, regressed: true });
  assert.deepEqual(advanceEventSeqCursor(15, 0), { nextCursor: 15, regressed: false });
  assert.deepEqual(advanceEventSeqCursor(15, Number.NaN), { nextCursor: 15, regressed: false });
});
