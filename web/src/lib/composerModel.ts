import type { BotStatus, HarnessInfo, PermissionMode, SettingsData } from '../types';

export const ALL_PERMISSION_MODES: PermissionMode[] = ['auto', 'ask', 'plan'];

export const THINKING_LEVEL_ORDER = [
  'off',
  'minimal',
  'low',
  'medium',
  'high',
  'xhigh',
  'max',
] as const;

export type ThinkingLevel = (typeof THINKING_LEVEL_ORDER)[number];

const THINKING_LEVEL_RANK: Record<string, number> = Object.fromEntries(
  THINKING_LEVEL_ORDER.map((lvl, idx) => [lvl, idx])
);

const DEFAULT_LEVEL_PREFERENCE: ThinkingLevel[] = ['high', 'medium', 'low', 'xhigh', 'max', 'minimal', 'off'];

export interface ModelVariant {
  level: ThinkingLevel | '';
  modelId: string;
}

export interface GroupedModel {
  id: string;
  hasVariants: boolean;
  variants: ModelVariant[];
  defaultModelId: string;
}

export interface MatchedModelVariant {
  group: GroupedModel;
  variant: ModelVariant;
}

export function splitThinkingLevelSuffix(
  rawModel: string | null | undefined
): { base: string; level: ThinkingLevel } | null {
  const s = (rawModel || '').trim();
  if (!s) return null;
  const sepIdx = Math.max(s.lastIndexOf('-'), s.lastIndexOf(':'));
  if (sepIdx <= 0 || sepIdx >= s.length - 1) return null;
  const base = s.slice(0, sepIdx);
  if (!base || base.endsWith('/')) return null;
  const suffix = s.slice(sepIdx + 1).toLowerCase();
  if (!(suffix in THINKING_LEVEL_RANK)) return null;
  return { base, level: suffix as ThinkingLevel };
}

export function groupModelVariants(rawModels: readonly string[] | null | undefined): GroupedModel[] {
  const unique: string[] = [];
  const seen = new Set<string>();
  for (const raw of rawModels || []) {
    const id = (raw || '').trim();
    if (!id || seen.has(id)) continue;
    seen.add(id);
    unique.push(id);
  }
  if (unique.length === 0) return [];

  const suffixedByBase = new Map<string, Map<ThinkingLevel, string>>();
  const firstRawByBase = new Map<string, string>();
  for (const id of unique) {
    const split = splitThinkingLevelSuffix(id);
    if (!split) continue;
    let levelMap = suffixedByBase.get(split.base);
    if (!levelMap) {
      levelMap = new Map<ThinkingLevel, string>();
      suffixedByBase.set(split.base, levelMap);
      firstRawByBase.set(split.base, id);
    }
    if (!levelMap.has(split.level)) {
      levelMap.set(split.level, id);
    }
  }

  const mergedBases = new Set<string>();
  for (const [base, levelMap] of suffixedByBase.entries()) {
    if (levelMap.size >= 2) {
      mergedBases.add(base);
    }
  }

  const out: GroupedModel[] = [];
  const emittedBases = new Set<string>();

  for (const id of unique) {
    const split = splitThinkingLevelSuffix(id);
    const mergedBase = mergedBases.has(id)
      ? id
      : split && mergedBases.has(split.base)
        ? split.base
        : null;

    if (mergedBase) {
      if (emittedBases.has(mergedBase)) continue;
      emittedBases.add(mergedBase);

      const levelMap = suffixedByBase.get(mergedBase)!;
      const variants: ModelVariant[] = [];
      if (seen.has(mergedBase)) {
        variants.push({ level: '', modelId: mergedBase });
      }
      for (const lvl of THINKING_LEVEL_ORDER) {
        const modelId = levelMap.get(lvl);
        if (modelId) {
          variants.push({ level: lvl, modelId });
        }
      }

      let defaultModelId = firstRawByBase.get(mergedBase) || variants[0].modelId;
      for (const pref of DEFAULT_LEVEL_PREFERENCE) {
        const hit = levelMap.get(pref);
        if (hit) {
          defaultModelId = hit;
          break;
        }
      }

      out.push({
        id: mergedBase,
        hasVariants: true,
        variants,
        defaultModelId,
      });
      continue;
    }

    out.push({
      id,
      hasVariants: false,
      variants: [{ level: '', modelId: id }],
      defaultModelId: id,
    });
  }

  return out;
}

export function findGroupedModel(
  groups: readonly GroupedModel[],
  rawModel: string | null | undefined
): MatchedModelVariant | null {
  const target = (rawModel || '').trim();
  if (!target) return null;
  for (const group of groups) {
    for (const variant of group.variants) {
      if (variant.modelId === target) {
        return { group, variant };
      }
    }
  }
  for (const group of groups) {
    if (group.id === target) {
      const def =
        group.variants.find((v) => v.modelId === group.defaultModelId) || group.variants[0];
      return { group, variant: def };
    }
  }
  return null;
}

export function pickModelVariant(
  group: GroupedModel,
  preferredLevel?: ThinkingLevel | '' | null,
  query?: string
): string {
  if (!group.hasVariants) return group.defaultModelId;
  const q = (query || '').trim().toLowerCase();
  if (q) {
    const exactQueryMatches = group.variants.filter(
      (v) => v.modelId.toLowerCase().includes(q) && !group.id.toLowerCase().includes(q)
    );
    if (exactQueryMatches.length === 1) {
      return exactQueryMatches[0].modelId;
    }
  }
  if (preferredLevel) {
    const matched = group.variants.find((v) => v.level === preferredLevel);
    if (matched) return matched.modelId;
  }
  return group.defaultModelId;
}

export function splitCompactModelDisplay(
  rawModel: string | null | undefined,
  catalogModels: readonly string[] | null | undefined,
  fallbackLabel = ''
): { label: string; thinkingLevel: ThinkingLevel | null } {
  const trimmed = (rawModel || '').trim();
  if (!trimmed) {
    return { label: fallbackLabel, thinkingLevel: null };
  }
  if (catalogModels && catalogModels.length > 0) {
    const groups = groupModelVariants(catalogModels);
    const matched = findGroupedModel(groups, trimmed);
    if (matched && matched.group.hasVariants && matched.variant.level) {
      return {
        label: formatCompactModelName(matched.group.id, fallbackLabel),
        thinkingLevel: matched.variant.level,
      };
    }
  }
  return {
    label: formatCompactModelName(trimmed, fallbackLabel),
    thinkingLevel: null,
  };
}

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
