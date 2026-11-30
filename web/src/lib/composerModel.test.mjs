import assert from 'node:assert/strict';
import test from 'node:test';
import {
  clampPermissionMode,
  formatCompactModelName,
  resolveDefaultModel,
  resolveEffectiveBotModel,
  resolveExplicitBotModel,
  resolveHarnessDefaultModel,
  resolveHarnessPermissionModes,
} from './composerModel.ts';

test('resolveDefaultModel handles plain and provider-prefixed global models', () => {
  assert.equal(resolveDefaultModel('', 'claude'), '');
  assert.equal(resolveDefaultModel('  gpt-5.3-codex  ', 'codex'), 'gpt-5.3-codex');
  assert.equal(resolveDefaultModel('anthropic/claude-sonnet-4-5', 'opencode'), 'anthropic/claude-sonnet-4-5');
  assert.equal(resolveDefaultModel('anthropic/claude-sonnet-4-5', 'pi'), 'anthropic/claude-sonnet-4-5');
  assert.equal(resolveDefaultModel('anthropic/claude-sonnet-4-5', ''), 'anthropic/claude-sonnet-4-5');
  assert.equal(resolveDefaultModel('anthropic/claude-sonnet-4-5', 'claude'), '');
  assert.equal(resolveDefaultModel('openai/gpt-5', 'codex'), '');
});

test('resolveExplicitBotModel ignores inherited models and trims explicit values', () => {
  assert.equal(resolveExplicitBotModel(undefined), '');
  assert.equal(
    resolveExplicitBotModel({ model: 'claude-sonnet-4-5', modelInherited: true }),
    ''
  );
  assert.equal(
    resolveExplicitBotModel({ model: '  claude-opus-4-1  ', modelInherited: false }),
    'claude-opus-4-1'
  );
  assert.equal(
    resolveExplicitBotModel({ model: 'gpt-5.3-codex' }),
    'gpt-5.3-codex'
  );
});

test('resolveEffectiveBotModel follows explicit -> populated -> per-harness -> global -> harness default', () => {
  const settings = {
    defaultHarness: 'claude',
    defaultModel: 'anthropic/claude-sonnet-4-5-20250929',
    defaultModels: {
      codex: 'gpt-5.3-codex',
    },
    harnesses: [
      { id: 'claude', label: 'Claude Code', defaultModel: 'claude-sonnet-4-20250514' },
      { id: 'codex', label: 'Codex', defaultModel: 'o4-mini' },
      { id: 'opencode', label: 'OpenCode', defaultModel: 'opencode/big-pickle' },
      { id: 'pi', label: 'Pi' },
    ],
  };

  // Explicit bot model wins
  assert.equal(
    resolveEffectiveBotModel(
      { harness: 'claude', model: 'claude-opus-4-1-20250805', modelInherited: false },
      settings
    ),
    'claude-opus-4-1-20250805'
  );

  // Server-populated resolved model on inherited bot wins over settings fallbacks
  assert.equal(
    resolveEffectiveBotModel(
      { harness: 'claude', model: 'claude-haiku-4-5-20251001', modelInherited: true },
      settings
    ),
    'claude-haiku-4-5-20251001'
  );

  // Per-harness defaultModels entry when bot.model is empty
  assert.equal(
    resolveEffectiveBotModel(
      { harness: 'codex', model: '', modelInherited: true },
      settings
    ),
    'gpt-5.3-codex'
  );

  // Global provider-prefixed model applies to opencode & pi
  assert.equal(
    resolveEffectiveBotModel(
      { harness: 'opencode', model: '', modelInherited: true },
      settings
    ),
    'anthropic/claude-sonnet-4-5-20250929'
  );

  // Provider-prefixed global model does not apply to claude -> falls back to harnessInfo.defaultModel
  assert.equal(
    resolveEffectiveBotModel(
      { harness: 'claude', model: '', modelInherited: true },
      settings
    ),
    'claude-sonnet-4-20250514'
  );

  // Non-prefixed global default model applies to claude when no per-harness override
  assert.equal(
    resolveEffectiveBotModel(
      { harness: 'claude', model: '', modelInherited: true },
      { ...settings, defaultModel: 'claude-sonnet-4-5' }
    ),
    'claude-sonnet-4-5'
  );

  // Falls back to empty string when nothing is configured
  assert.equal(
    resolveEffectiveBotModel(
      { harness: 'pi', model: '', modelInherited: true },
      { defaultHarness: 'pi', defaultModel: '', harnesses: [{ id: 'pi', label: 'Pi' }] }
    ),
    ''
  );
  assert.equal(resolveEffectiveBotModel(undefined, settings), '');
});

test('resolveHarnessDefaultModel resolves per-harness, global, and harnessInfo defaults', () => {
  const settings = {
    defaultModel: 'anthropic/claude-sonnet-4-5',
    defaultModels: { codex: 'gpt-5.3-codex' },
    harnesses: [
      { id: 'claude', label: 'Claude Code', defaultModel: 'claude-sonnet-4' },
      { id: 'codex', label: 'Codex', defaultModel: 'o4-mini' },
      { id: 'opencode', label: 'OpenCode' },
    ],
  };

  assert.equal(resolveHarnessDefaultModel('codex', settings), 'gpt-5.3-codex');
  assert.equal(resolveHarnessDefaultModel('opencode', settings), 'anthropic/claude-sonnet-4-5');
  assert.equal(resolveHarnessDefaultModel('claude', settings), 'claude-sonnet-4');
  assert.equal(resolveHarnessDefaultModel('unknown', settings), '');
});

test('formatCompactModelName strips provider prefix, 8-digit date suffix, and falls back cleanly', () => {
  assert.equal(
    formatCompactModelName('anthropic/claude-sonnet-4-5-20250929', 'Claude Code'),
    'claude-sonnet-4-5'
  );
  assert.equal(
    formatCompactModelName('openrouter/anthropic/claude-3-7-sonnet-20250219', 'OpenCode'),
    'claude-3-7-sonnet'
  );
  assert.equal(
    formatCompactModelName('  claude-opus-4-1-20250805  ', 'Claude Code'),
    'claude-opus-4-1'
  );
  assert.equal(formatCompactModelName('gpt-5.3-codex', 'Codex'), 'gpt-5.3-codex');
  assert.equal(formatCompactModelName('gpt-4o-2024', 'Codex'), 'gpt-4o-2024');
  assert.equal(formatCompactModelName('', 'Claude Code'), 'Claude Code');
  assert.equal(formatCompactModelName('   ', 'Default'), 'Default');
  assert.equal(formatCompactModelName(undefined, 'OpenCode'), 'OpenCode');
  assert.equal(formatCompactModelName('-20250929', 'Default'), 'Default');
  assert.equal(formatCompactModelName('openai/', 'OpenCode'), 'openai/');
});

test('resolveHarnessPermissionModes and clampPermissionMode respect harness capabilities', () => {
  const harnesses = [
    { id: 'claude', label: 'Claude', permissions: { modes: ['auto', 'edit', 'ask', 'plan'] } },
    { id: 'codex', label: 'Codex', permissions: { modes: ['auto', 'plan'] } },
    { id: 'grok', label: 'Grok', permissions: { modes: ['auto'] } },
  ];

  assert.deepEqual(resolveHarnessPermissionModes('codex', harnesses), ['auto', 'plan']);
  assert.deepEqual(resolveHarnessPermissionModes('unknown', harnesses), ['auto', 'edit', 'ask', 'plan']);

  assert.equal(clampPermissionMode('plan', ['auto', 'plan']), 'plan');
  assert.equal(clampPermissionMode('edit', ['auto', 'plan']), 'auto');
  assert.equal(clampPermissionMode(undefined, ['edit', 'ask']), 'edit');
});
