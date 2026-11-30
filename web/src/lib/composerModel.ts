import type { BotStatus, HarnessInfo, PermissionMode, SettingsData } from '../types';

export const ALL_PERMISSION_MODES: PermissionMode[] = ['auto', 'ask', 'plan'];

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

export function normalizePermissionMode(
  mode: string | null | undefined
): PermissionMode | undefined {
  const normalized = (mode || '').trim().toLowerCase();
  if (normalized === 'edit') return 'ask';
  if (normalized === 'auto' || normalized === 'ask' || normalized === 'plan') {
    return normalized;
  }
  return undefined;
}

export function resolveHarnessPermissionModes(
  harnessId?: string,
  harnesses?: HarnessInfo[]
): PermissionMode[] {
  const hInfo = harnesses?.find((h) => h.id === harnessId);
  const modes = hInfo?.permissions?.modes;
  if (!modes || modes.length === 0) return ALL_PERMISSION_MODES;
  const resolved: PermissionMode[] = [];
  for (const mode of modes) {
    const canonical = normalizePermissionMode(mode);
    if (canonical && !resolved.includes(canonical)) {
      resolved.push(canonical);
    }
  }
  return resolved.length > 0 ? resolved : ALL_PERMISSION_MODES;
}

export function clampPermissionMode(
  mode: PermissionMode | string | null | undefined,
  availableModes: readonly PermissionMode[] = ALL_PERMISSION_MODES
): PermissionMode {
  const normalizedAvailable: PermissionMode[] = [];
  for (const candidate of availableModes) {
    const canonical = normalizePermissionMode(candidate);
    if (canonical && !normalizedAvailable.includes(canonical)) {
      normalizedAvailable.push(canonical);
    }
  }
  const modes = normalizedAvailable.length > 0 ? normalizedAvailable : ALL_PERMISSION_MODES;
  const normalized = normalizePermissionMode(mode);
  if (normalized && modes.includes(normalized)) return normalized;
  return modes[0] || 'auto';
}
