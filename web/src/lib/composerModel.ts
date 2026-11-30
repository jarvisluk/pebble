import type { BotStatus, HarnessInfo, PermissionMode, SettingsData } from '../types';

export const ALL_PERMISSION_MODES: PermissionMode[] = ['auto', 'edit', 'ask', 'plan'];

export function resolveDefaultModel(globalModel: string, harnessId: string): string {
  const g = (globalModel || '').trim();
  if (!g) return '';
  if (!g.includes('/')) return g;
  return harnessId === '' || harnessId === 'opencode' || harnessId === 'pi' ? g : '';
}

export function resolveExplicitBotModel(
  bot?: Pick<BotStatus, 'model' | 'modelInherited'> | null
): string {
  if (!bot || bot.modelInherited) return '';
  return (bot.model || '').trim();
}

export function resolveHarnessDefaultModel(
  harnessId: string,
  settings?: Pick<SettingsData, 'defaultModel' | 'defaultModels' | 'harnesses'> | null
): string {
  const h = (harnessId || '').trim();
  const perHarness = h ? settings?.defaultModels?.[h]?.trim() || '' : '';
  if (perHarness) return perHarness;

  const globalDefault = resolveDefaultModel((settings?.defaultModel || '').trim(), h);
  if (globalDefault) return globalDefault;

  const harnessInfo = h ? settings?.harnesses?.find((item) => item.id === h) : undefined;
  return harnessInfo?.defaultModel?.trim() || '';
}

export function resolveEffectiveBotModel(
  bot?: Pick<BotStatus, 'harness' | 'model' | 'modelInherited'> | null,
  settings?: Pick<SettingsData, 'defaultHarness' | 'defaultModel' | 'defaultModels' | 'harnesses'> | null
): string {
  if (!bot) return '';

  const explicit = resolveExplicitBotModel(bot);
  if (explicit) return explicit;

  const populated = (bot.model || '').trim();
  if (populated) return populated;

  const harness = (bot.harness || settings?.defaultHarness || '').trim();
  return resolveHarnessDefaultModel(harness, settings);
}

export function formatCompactModelName(
  rawModel: string | null | undefined,
  fallbackLabel = ''
): string {
  let name = (rawModel || '').trim();
  if (!name) return fallbackLabel;

  const slashIdx = name.lastIndexOf('/');
  if (slashIdx !== -1) {
    const tail = name.slice(slashIdx + 1).trim();
    if (tail) {
      name = tail;
    }
  }

  name = name.replace(/-\d{8}$/, '').trim();
  return name || fallbackLabel;
}

export function resolveHarnessPermissionModes(
  harnessId?: string,
  harnesses?: HarnessInfo[]
): PermissionMode[] {
  const hInfo = harnesses?.find((h) => h.id === harnessId);
  const modes = hInfo?.permissions?.modes;
  if (modes && modes.length > 0) return modes;
  return ALL_PERMISSION_MODES;
}

export function clampPermissionMode(
  mode: PermissionMode | undefined,
  availableModes: PermissionMode[]
): PermissionMode {
  if (mode && availableModes.includes(mode)) return mode;
  return availableModes[0] || 'auto';
}
