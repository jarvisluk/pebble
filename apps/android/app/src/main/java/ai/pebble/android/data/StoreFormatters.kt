package ai.pebble.android.data

import ai.pebble.android.i18n.L
import java.time.Duration
import java.time.Instant
import java.time.LocalDate
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.util.Locale
import kotlin.math.roundToInt

enum class ConnState { IDLE, CONNECTING, CONNECTED, UNAUTHORIZED, ERROR }
enum class BotSortMode(val raw: String) { RECENT("recent"), MANUAL("manual") }

fun resolveDefaultModel(g: String, h: String): String {
    if (g.isEmpty()) return ""
    if (!g.contains("/")) return g
    return if (h.isEmpty() || h == "opencode" || h == "pi") g else ""
}

private val modelDateSuffixRegex = Regex("-\\d{8}$")

fun resolveHarnessDefaultModel(harness: String, settings: SettingsData?): String {
    val h = harness.trim()
    val perHarness = if (h.isNotEmpty()) settings?.defaultModels?.get(h).orEmpty().trim() else ""
    if (perHarness.isNotEmpty()) return perHarness
    val global = resolveDefaultModel(settings?.defaultModel.orEmpty().trim(), h)
    if (global.isNotEmpty()) return global
    val harnessInfo = if (h.isNotEmpty()) settings?.harnesses?.firstOrNull { it.id == h } else null
    return harnessInfo?.defaultModel.orEmpty().trim()
}

fun resolveEffectiveBotModel(bot: BotStatus?, settings: SettingsData?): String {
    val explicit = if (bot?.modelInherited == true) "" else bot?.model.orEmpty().trim()
    if (explicit.isNotEmpty()) return explicit
    val inherited = bot?.model.orEmpty().trim()
    if (inherited.isNotEmpty()) return inherited
    val harness = bot?.harness.orEmpty().trim().ifEmpty { settings?.defaultHarness.orEmpty().trim() }
    return resolveHarnessDefaultModel(harness, settings)
}

fun formatCompactModelName(rawModel: String, fallback: String): String {
    val trimmed = rawModel.trim()
    if (trimmed.isEmpty()) return fallback
    val slashIdx = trimmed.lastIndexOf('/')
    val withoutProvider = if (slashIdx >= 0) {
        trimmed.substring(slashIdx + 1).trim().ifEmpty { trimmed }
    } else {
        trimmed
    }
    val stripped = withoutProvider.replace(modelDateSuffixRegex, "").trim()
    return stripped.ifEmpty { fallback }
}

fun parseIsoInstant(s: String?): Instant? {
    if (s.isNullOrBlank()) return null
    return runCatching { Instant.parse(s) }.getOrNull()
}

private val hhmmEnFormatter: DateTimeFormatter = DateTimeFormatter.ofPattern("h:mm a", Locale.US)
private val hhmmZhFormatter: DateTimeFormatter = DateTimeFormatter.ofPattern("HH:mm", Locale.CHINA)
private val previewCodeRegex = Regex("```[\\s\\S]*?```")
private val previewMdRegex = Regex("[#>*`_\\[\\]]")
private val previewWsRegex = Regex("\\s+")

private fun formatHhMm(instant: Instant): String {
    val zdt = instant.atZone(ZoneId.systemDefault())
    val fmt = if (L.lang == "en") hhmmEnFormatter else hhmmZhFormatter
    return fmt.format(zdt)
}

fun formatShortTime(iso: String?): String {
    val inst = parseIsoInstant(iso) ?: return ""
    val zone = ZoneId.systemDefault()
    val date = inst.atZone(zone).toLocalDate()
    val today = LocalDate.now(zone)
    if (date == today) return formatHhMm(inst)
    if (date == today.minusDays(1)) return L.t("yesterday")
    return "${date.monthValue}/${date.dayOfMonth}"
}

fun formatStamp(iso: String?): String {
    val inst = parseIsoInstant(iso) ?: return ""
    val zone = ZoneId.systemDefault()
    val date = inst.atZone(zone).toLocalDate()
    val today = LocalDate.now(zone)
    val t = formatHhMm(inst)
    if (date == today) return "${L.t("today")} $t"
    if (date == today.minusDays(1)) return "${L.t("yesterday")} $t"
    return if (L.lang == "en") {
        "${date.monthValue}/${date.dayOfMonth} $t"
    } else {
        "${date.monthValue}月${date.dayOfMonth}日 $t" // i18n:allow-cjk
    }
}

fun formatClockTime(iso: String?): String {
    val inst = parseIsoInstant(iso) ?: return ""
    return formatHhMm(inst)
}

fun plainPreview(s: String): String {
    var out = s.replace(previewCodeRegex, L.t("codeTag"))
    out = out.replace(previewMdRegex, "")
    out = out.replace(previewWsRegex, " ")
    return out.trim()
}

fun formatLastMessagePreview(
    msg: ChatMessage,
    t: (String) -> String,
): String = when (msg.role) {
    "stage" -> {
        val st = msg.stage
        val label = st?.title?.takeIf { it.isNotBlank() }
            ?: st?.path?.substringAfterLast('/')?.takeIf { it.isNotBlank() }
            ?: t("stageLatestTab")
        "${t("stageCardSubmitted")}: $label"
    }
    "agent_reply" -> {
        val snippet = plainPreview(msg.body)
        val label = t("agentReplyLabel")
        if (snippet.isNotEmpty()) "$label: $snippet" else label
    }
    else -> {
        val prefix = if (msg.role == "user") t("youPrefix") else ""
        val txt = plainPreview(msg.body)
        val display = if (txt.isEmpty() && !msg.media.isNullOrEmpty()) "[${t("attachments")}]" else txt
        "$prefix$display"
    }
}

fun countToolCalls(tools: List<String>?): Int {
    if (tools.isNullOrEmpty()) return 0
    var total = 0
    for (item in tools) {
        val idx = item.lastIndexOf('\u00d7')
        val n = if (idx >= 0) item.substring(idx + 1).toIntOrNull() else null
        total += if (n != null && n > 0) n else 1
    }
    return total
}

fun formatDurationMs(ms: Double?): String {
    if (ms == null || ms <= 0.0) return ""
    val sec = ms / 1000.0
    if (sec < 60.0) return String.format(Locale.US, "%.1fs", sec)
    var mins = (sec / 60.0).toInt()
    var rem = (sec % 60.0).roundToInt()
    if (rem == 60) {
        mins += 1
        rem = 0
    }
    return "${mins}m ${rem}s"
}

fun formatCacheDurationSec(sec: Int): String {
    if (sec <= 0) return ""
    if (sec < 60) return "${sec}s"
    val mins = sec / 60
    val rem = sec % 60
    return if (rem == 0) "${mins}m" else "${mins}m ${rem}s"
}

fun formatCacheBounds(lowerSec: Int, upperSec: Int): String = when {
    lowerSec > 0 && upperSec > 0 -> "${lowerSec}\u2013${upperSec}s"
    lowerSec > 0 -> "\u2265${lowerSec}s"
    upperSec > 0 -> "\u2264${upperSec}s"
    else -> ""
}

fun formatCacheWindowTtl(profile: CacheWindowProfile): String {
    if (profile.status == "unsupported") return "\u2014"
    val est = formatCacheDurationSec(profile.estimatedTtlSec)
    val bounds = formatCacheBounds(profile.lowerBoundSec, profile.upperBoundSec)
    return when {
        est.isNotEmpty() && bounds.isNotEmpty() -> "~$est ($bounds)"
        est.isNotEmpty() -> "~$est"
        bounds.isNotEmpty() -> bounds
        else -> "\u2014"
    }
}

fun formatCacheTargetLabel(provider: String, model: String): String {
    val p = provider.trim()
    val m = model.trim()
    return when {
        p.isNotEmpty() && m.isNotEmpty() -> "$p / $m"
        m.isNotEmpty() -> m
        p.isNotEmpty() -> p
        else -> "\u2014"
    }
}

fun formatCompactTokens(tokens: Int): String {
    if (tokens <= 0) return "0"
    if (tokens < 1_000) return "$tokens"
    if (tokens < 100_000) {
        val raw = String.format(Locale.US, "%.1f", tokens / 1_000.0)
        return "${raw.removeSuffix(".0")}K"
    }
    if (tokens < 1_000_000) {
        return "${(tokens / 1_000.0).roundToInt()}K"
    }
    val raw = String.format(Locale.US, "%.1f", tokens / 1_000_000.0)
    return "${raw.removeSuffix(".0")}M"
}

fun formatPercent(rate: Double): String {
    val pct = if (rate > 1.0) {
        rate.roundToInt().coerceIn(0, 100)
    } else {
        (rate.coerceIn(0.0, 1.0) * 100.0).roundToInt()
    }
    return "$pct%"
}

fun ContextRotationRecord.effectiveNewContextTokens(): Int =
    if (actualFirstTurnContextTokens > 0) actualFirstTurnContextTokens else estSeedTokens

fun ContextRotationRecord.effectiveSavedTokens(): Int {
    if (actualFirstTurnContextTokens <= 0) return 0
    if (savedTokens != 0) return savedTokens
    return if (prevContextTokens > 0) prevContextTokens - actualFirstTurnContextTokens else 0
}

const val DEFAULT_CONTEXT_WINDOW_TOKENS = 300_000
const val MIN_CONTEXT_WINDOW_TOKENS = 16_000
const val MAX_CONTEXT_WINDOW_TOKENS = 4_000_000
const val DEFAULT_AUTO_COMPACT_THRESHOLD_PCT = 75
const val MIN_AUTO_COMPACT_THRESHOLD_PCT = 50
const val MAX_AUTO_COMPACT_THRESHOLD_PCT = 95

enum class ContextFillLevel { NORMAL, WARN, HIGH }

data class ContextFillState(
    val usedTokens: Int,
    val windowTokens: Int,
    val pct: Int,
    val fillRatio: Float,
    val level: ContextFillLevel,
)

fun computeContextFillState(
    session: SessionRecord?,
    fallbackWindowTokens: Int = DEFAULT_CONTEXT_WINDOW_TOKENS,
): ContextFillState? {
    val used = session?.lastContextTokens ?: 0
    if (used <= 0) return null
    val window = session?.contextWindowTokens?.takeIf { it > 0 }
        ?: fallbackWindowTokens.takeIf { it > 0 }
        ?: DEFAULT_CONTEXT_WINDOW_TOKENS
    val pct = ((used.toDouble() / window.toDouble()) * 100.0).roundToInt()
    val fillRatio = (used.toFloat() / window.toFloat()).coerceIn(0f, 1f)
    val level = when {
        pct >= 80 -> ContextFillLevel.HIGH
        pct >= 65 -> ContextFillLevel.WARN
        else -> ContextFillLevel.NORMAL
    }
    return ContextFillState(
        usedTokens = used,
        windowTokens = window,
        pct = pct,
        fillRatio = fillRatio,
        level = level,
    )
}

data class ContextThermalInfo(
    val contextTokens: Int,
    val isHot: Boolean,
    val idleSec: Long,
    val ttlSec: Int,
)

fun computeContextThermal(
    session: SessionRecord?,
    fallbackTtlSec: Int = 300,
    now: Instant = Instant.now(),
): ContextThermalInfo? {
    val ctxTokens = session?.lastContextTokens ?: 0
    if (ctxTokens <= 0) return null
    val ttl = (session?.effectiveTtlSec?.takeIf { it > 0 } ?: fallbackTtlSec).coerceAtLeast(1)
    val touchAt = parseIsoInstant(session?.lastCacheTouchAt)
    val idleSec = if (touchAt != null) {
        Duration.between(touchAt, now).seconds.coerceAtLeast(0L)
    } else {
        Long.MAX_VALUE
    }
    val isHot = touchAt != null && idleSec < ttl.toLong()
    return ContextThermalInfo(
        contextTokens = ctxTokens,
        isHot = isHot,
        idleSec = idleSec,
        ttlSec = ttl,
    )
}

fun localizedRotationReason(t: (String) -> String, reason: String): String {
    val clean = reason.trim().lowercase(Locale.US)
    return when (clean) {
        "cache_expired", "ttl_expired", "cold_cache" -> t("ctxRotReason_cache_expired")
        "low_hit_prob", "cost_optimal_uncertain_zone", "cost_saving" -> t("ctxRotReason_low_hit_prob")
        "context_limit", "context_full", "max_tokens" -> t("ctxRotReason_context_limit")
        "auto_compact" -> t("ctxRotReason_auto_compact")
        "manual" -> t("ctxRotReason_manual")
        "auto" -> t("ctxRotReason_auto")
        "" -> t("ctxRotCleanStart")
        else -> reason.trim().replace('_', ' ')
    }
}
