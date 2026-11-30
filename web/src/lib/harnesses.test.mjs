import assert from 'node:assert/strict';
import test from 'node:test';
import { harnessSelectionLabel, installedHarnesses } from './harnesses.ts';

test('installedHarnesses returns only harnesses with installed === true', () => {
  assert.deepEqual(installedHarnesses(null), []);
  assert.deepEqual(installedHarnesses(undefined), []);
  assert.deepEqual(installedHarnesses({}), []);

  const settings = {
    harnesses: [
      { id: 'claude', label: 'Claude Code', installed: true },
      { id: 'codex', label: 'Codex', installed: false },
      { id: 'pi', label: 'Pi' },
      { id: 'opencode', label: 'OpenCode', installed: true },
    ],
  };
  assert.deepEqual(
    installedHarnesses(settings).map((h) => h.id),
    ['claude', 'opencode']
  );
});

test('harnessSelectionLabel formats installed, uninstalled, unknown, and empty ids', () => {
  const settings = {
    harnesses: [
      { id: 'claude', label: 'Claude Code', installed: true },
      { id: 'codex', label: 'Codex', installed: false },
      { id: 'bare', label: '', installed: true },
    ],
  };

  assert.equal(harnessSelectionLabel('', settings, 'Not installed'), 'Not installed');
  assert.equal(harnessSelectionLabel('claude', settings, 'Not installed'), 'Claude Code');
  assert.equal(harnessSelectionLabel('bare', settings, 'Not installed'), 'bare');
  assert.equal(harnessSelectionLabel('codex', settings, 'Not installed'), 'Codex (Not installed)');
  assert.equal(harnessSelectionLabel('grok', settings, 'Not installed'), 'grok (Not installed)');
  assert.equal(harnessSelectionLabel('claude', null, 'Not installed'), 'claude (Not installed)');
});
