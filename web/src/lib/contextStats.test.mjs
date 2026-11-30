import assert from 'node:assert/strict';
import test from 'node:test';
import {
  clampPercent,
  computeCacheThermalState,
  formatDurationSec,
  formatTokenCount,
  pickLatestSession,
  rotationReasonKey,
} from './contextStats.ts';

test('formatTokenCount formats compact K and M token counts', () => {
  assert.equal(formatTokenCount(0), '0');
  assert.equal(formatTokenCount(undefined), '0');
  assert.equal(formatTokenCount(850), '850');
  assert.equal(formatTokenCount(8400), '8.4K');
  assert.equal(formatTokenCount(10600), '10.6K');
  assert.equal(formatTokenCount(11800), '11.8K');
  assert.equal(formatTokenCount(18400), '18.4K');
  assert.equal(formatTokenCount(24000), '24K');
  assert.equal(formatTokenCount(131400), '131K');
  assert.equal(formatTokenCount(142000), '142K');
  assert.equal(formatTokenCount(642000), '642K');
  assert.equal(formatTokenCount(1250000), '1.3M');
  assert.equal(formatTokenCount(2000000), '2M');
});

test('formatDurationSec formats seconds, minutes, and hours', () => {
  assert.equal(formatDurationSec(45), '45s');
  assert.equal(formatDurationSec(300), '5m');
  assert.equal(formatDurationSec(325), '5m 25s');
  assert.equal(formatDurationSec(3600), '1h');
  assert.equal(formatDurationSec(3900), '1h 5m');
});

test('computeCacheThermalState evaluates hot vs cold against effective and fallback TTL', () => {
  const now = Date.parse('2026-11-29T12:10:00Z');
  assert.equal(computeCacheThermalState(undefined, 300, now), null);
  assert.equal(computeCacheThermalState({ lastContextTokens: 0 }, 300, now), null);

  const hot = computeCacheThermalState(
    {
      lastContextTokens: 24000,
      lastCacheTouchAt: '2026-11-29T12:07:00Z',
      effectiveTtlSec: 300,
    },
    600,
    now
  );
  assert.ok(hot);
  assert.equal(hot.isHot, true);
  assert.equal(hot.ttlSec, 300);
  assert.equal(hot.remainingSec, 120);

  const cold = computeCacheThermalState(
    {
      lastContextTokens: 24000,
      lastCacheTouchAt: '2026-11-29T12:04:00Z',
    },
    300,
    now
  );
  assert.ok(cold);
  assert.equal(cold.isHot, false);
  assert.equal(cold.ttlSec, 300);
  assert.equal(cold.remainingSec, 0);

  const noTouch = computeCacheThermalState({ lastContextTokens: 12000 }, 300, now);
  assert.ok(noTouch);
  assert.equal(noTouch.isHot, false);
  assert.equal(noTouch.hasTouch, false);
});

test('pickLatestSession selects newer cache touch timestamp', () => {
  const older = { lastContextTokens: 10000, lastCacheTouchAt: '2026-11-29T12:00:00Z', turnCount: 2 };
  const newer = { lastContextTokens: 18000, lastCacheTouchAt: '2026-11-29T12:05:00Z', turnCount: 3 };
  assert.equal(pickLatestSession(older, newer), newer);
  assert.equal(pickLatestSession(newer, older), newer);
  assert.equal(pickLatestSession(undefined, older), older);
});

test('rotationReasonKey and clampPercent map values safely', () => {
  assert.equal(rotationReasonKey('cache_expired'), 'ctxReasonCacheExpired');
  assert.equal(rotationReasonKey('cost_optimal_uncertain_zone'), 'ctxReasonCostOptimal');
  assert.equal(rotationReasonKey('manual'), 'ctxReasonManual');
  assert.equal(rotationReasonKey('custom_reason'), null);
  assert.equal(clampPercent(0.914), 91);
  assert.equal(clampPercent(0), 0);
  assert.equal(clampPercent(1.5), 100);
  assert.equal(clampPercent(undefined), null);
});
