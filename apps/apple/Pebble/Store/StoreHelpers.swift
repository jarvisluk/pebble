import Foundation

enum L {
    /// "zh-CN" 或 "en"，由 HubStore 根据偏好同步。
    static var lang = L.systemLang

    static var systemLang: String {
        (Bundle.main.preferredLocalizations.first ?? "en").lowercased().hasPrefix("zh") ? "zh-CN" : "en"
    }

    static func t(_ key: String, _ vars: [String: Any] = [:]) -> String {
        var s = (lang == "en" ? enStrings[key] : zhStrings[key]) ?? zhStrings[key] ?? key
        for (k, v) in vars { s = s.replacingOccurrences(of: "{\(k)}", with: "\(v)") }
        return s
    }
}

enum ConnState { case idle, connecting, connected, unauthorized, error }

func resolveDefaultModel(_ g: String, _ h: String) -> String {
    if g.isEmpty { return "" }
    if !g.contains("/") { return g }
    return h.isEmpty || h == "opencode" || h == "pi" ? g : ""
}

private let compactModelDateRegex = try? NSRegularExpression(pattern: "-\\d{8}$")

func resolveHarnessDefaultModel(_ harnessId: String, settings: SettingsData?) -> String {
    let harness = harnessId.trimmingCharacters(in: .whitespacesAndNewlines)
    if !harness.isEmpty {
        let perHarness = (settings?.defaultModels?[harness] ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        if !perHarness.isEmpty { return perHarness }
    }
    let globalResolved = resolveDefaultModel(
        (settings?.defaultModel ?? "").trimmingCharacters(in: .whitespacesAndNewlines),
        harness
    )
    if !globalResolved.isEmpty { return globalResolved }
    if !harness.isEmpty,
       let harnessDefault = settings?.harnesses?.first(where: { $0.id == harness })?.defaultModel?
           .trimmingCharacters(in: .whitespacesAndNewlines),
       !harnessDefault.isEmpty {
        return harnessDefault
    }
    return ""
}

func resolveEffectiveBotModel(_ bot: BotStatus, settings: SettingsData?) -> String {
    let explicit = bot.modelInherited == true
        ? ""
        : (bot.model ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
    if !explicit.isEmpty { return explicit }
    let inherited = (bot.model ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
    if !inherited.isEmpty { return inherited }
    return resolveHarnessDefaultModel(bot.harness ?? "", settings: settings)
}

func formatCompactModelName(_ rawModel: String, fallback: String) -> String {
    var s = rawModel.trimmingCharacters(in: .whitespacesAndNewlines)
    if s.isEmpty { return fallback }
    if let slashIdx = s.lastIndex(of: "/") {
        let tail = String(s[s.index(after: slashIdx)...]).trimmingCharacters(in: .whitespacesAndNewlines)
        if !tail.isEmpty {
            s = tail
        }
    }
    if let re = compactModelDateRegex {
        let stripped = re.stringByReplacingMatches(
            in: s,
            range: NSRange(s.startIndex..., in: s),
            withTemplate: ""
        ).trimmingCharacters(in: .whitespacesAndNewlines)
        if !stripped.isEmpty {
            s = stripped
        }
    }
    return s.isEmpty ? fallback : s
}

let thinkingLevelOrder = ["off", "minimal", "low", "medium", "high", "xhigh", "max"]
private let thinkingLevelSet = Set(thinkingLevelOrder)
private let thinkingLevelDefaultPreference = ["high", "medium", "low", "xhigh", "max", "minimal", "off"]

struct ModelVariant: Equatable, Hashable {
    let level: String
    let modelId: String
}

struct GroupedModel: Identifiable, Equatable {
    let id: String
    let hasVariants: Bool
    let variants: [ModelVariant]
    let defaultModelId: String
}

func splitThinkingLevelSuffix(_ rawModel: String) -> (base: String, level: String)? {
    let s = rawModel.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !s.isEmpty else { return nil }
    let dashIdx = s.lastIndex(of: "-")
    let colonIdx = s.lastIndex(of: ":")
    let sepIdx: String.Index
    switch (dashIdx, colonIdx) {
    case let (d?, c?): sepIdx = d > c ? d : c
    case let (d?, nil): sepIdx = d
    case let (nil, c?): sepIdx = c
    case (nil, nil): return nil
    }
    let nextIdx = s.index(after: sepIdx)
    guard sepIdx > s.startIndex, nextIdx < s.endIndex else { return nil }
    let base = String(s[..<sepIdx])
    guard !base.isEmpty, !base.hasSuffix("/") else { return nil }
    let suffix = String(s[nextIdx...]).lowercased()
    guard thinkingLevelSet.contains(suffix) else { return nil }
    return (base: base, level: suffix)
}

func groupModelVariants(_ rawModels: [String]) -> [GroupedModel] {
    var unique: [String] = []
    var seen: Set<String> = []
    for raw in rawModels {
        let id = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        if !id.isEmpty, seen.insert(id).inserted {
            unique.append(id)
        }
    }
    if unique.isEmpty { return [] }

    var suffixedByBase: [String: [String: String]] = [:]
    var firstRawByBase: [String: String] = [:]
    for id in unique {
        guard let split = splitThinkingLevelSuffix(id) else { continue }
        if suffixedByBase[split.base] == nil {
            suffixedByBase[split.base] = [:]
            firstRawByBase[split.base] = id
        }
        if suffixedByBase[split.base]?[split.level] == nil {
            suffixedByBase[split.base]?[split.level] = id
        }
    }

    var mergedBases: Set<String> = []
    for (base, levelMap) in suffixedByBase where levelMap.count >= 2 {
        mergedBases.insert(base)
    }

    var out: [GroupedModel] = []
    var emittedBases: Set<String> = []

    for id in unique {
        let split = splitThinkingLevelSuffix(id)
        let mergedBase: String?
        if mergedBases.contains(id) {
            mergedBase = id
        } else if let split, mergedBases.contains(split.base) {
            mergedBase = split.base
        } else {
            mergedBase = nil
        }

        if let mergedBase {
            if !emittedBases.insert(mergedBase).inserted { continue }
            let levelMap = suffixedByBase[mergedBase] ?? [:]
            var variants: [ModelVariant] = []
            if seen.contains(mergedBase) {
                variants.append(ModelVariant(level: "", modelId: mergedBase))
            }
            for lvl in thinkingLevelOrder {
                if let modelId = levelMap[lvl] {
                    variants.append(ModelVariant(level: lvl, modelId: modelId))
                }
            }
            var defaultId = firstRawByBase[mergedBase] ?? variants.first?.modelId ?? mergedBase
            for pref in thinkingLevelDefaultPreference {
                if let hit = levelMap[pref] {
                    defaultId = hit
                    break
                }
            }
            out.append(GroupedModel(
                id: mergedBase,
                hasVariants: true,
                variants: variants,
                defaultModelId: defaultId
            ))
            continue
        }

        out.append(GroupedModel(
            id: id,
            hasVariants: false,
            variants: [ModelVariant(level: "", modelId: id)],
            defaultModelId: id
        ))
    }

    return out
}

func findGroupedModel(_ groups: [GroupedModel], rawModel: String) -> (group: GroupedModel, variant: ModelVariant)? {
    let target = rawModel.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !target.isEmpty else { return nil }
    for group in groups {
        if let variant = group.variants.first(where: { $0.modelId == target }) {
            return (group, variant)
        }
    }
    for group in groups where group.id == target {
        if let def = group.variants.first(where: { $0.modelId == group.defaultModelId }) ?? group.variants.first {
            return (group, def)
        }
    }
    return nil
}

func pickModelVariant(_ group: GroupedModel, preferredLevel: String?, query: String = "") -> String {
    guard group.hasVariants else { return group.defaultModelId }
    let q = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    if !q.isEmpty {
        let exactMatches = group.variants.filter {
            $0.modelId.lowercased().contains(q) && !group.id.lowercased().contains(q)
        }
        if exactMatches.count == 1 {
            return exactMatches[0].modelId
        }
    }
    if let preferredLevel, !preferredLevel.isEmpty,
       let matched = group.variants.first(where: { $0.level == preferredLevel }) {
        return matched.modelId
    }
    return group.defaultModelId
}

func splitCompactModelDisplay(_ rawModel: String, catalogModels: [String]?, fallback: String) -> (label: String, thinkingLevel: String?) {
    let trimmed = rawModel.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmed.isEmpty else { return (fallback, nil) }
    if let catalogModels, !catalogModels.isEmpty {
        let groups = groupModelVariants(catalogModels)
        if let match = findGroupedModel(groups, rawModel: trimmed),
           match.group.hasVariants,
           !match.variant.level.isEmpty {
            return (formatCompactModelName(match.group.id, fallback: fallback), match.variant.level)
        }
    }
    return (formatCompactModelName(trimmed, fallback: fallback), nil)
}

private let isoLock = NSLock()
private let isoFracFormatter: ISO8601DateFormatter = {
    let f = ISO8601DateFormatter()
    f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    return f
}()
private let isoPlainFormatter: ISO8601DateFormatter = {
    let f = ISO8601DateFormatter()
    f.formatOptions = [.withInternetDateTime]
    return f
}()
private let hhmmEnFormatter: DateFormatter = {
    let f = DateFormatter()
    f.locale = Locale(identifier: "en_US")
    f.dateFormat = "h:mm a"
    return f
}()
private let hhmmZhFormatter: DateFormatter = {
    let f = DateFormatter()
    f.locale = Locale(identifier: "zh_CN")
    f.dateFormat = "HH:mm"
    return f
}()

func parseISO(_ s: String?) -> Date? {
    guard let s, !s.isEmpty else { return nil }
    isoLock.lock()
    defer { isoLock.unlock() }
    if let d = isoFracFormatter.date(from: s) { return d }
    return isoPlainFormatter.date(from: s)
}

private func hhmm(_ d: Date) -> String {
    isoLock.lock()
    defer { isoLock.unlock() }
    let f = L.lang == "en" ? hhmmEnFormatter : hhmmZhFormatter
    return f.string(from: d)
}

func formatShortTime(_ iso: String?) -> String {
    guard let d = parseISO(iso) else { return "" }
    let cal = Calendar.current
    if cal.isDateInToday(d) { return hhmm(d) }
    if cal.isDateInYesterday(d) { return L.t("yesterday") }
    let c = cal.dateComponents([.month, .day], from: d)
    return "\(c.month ?? 0)/\(c.day ?? 0)"
}

func formatStamp(_ iso: String?) -> String {
    guard let d = parseISO(iso) else { return "" }
    let cal = Calendar.current
    let t = hhmm(d)
    if cal.isDateInToday(d) { return "\(L.t("today")) \(t)" }
    if cal.isDateInYesterday(d) { return "\(L.t("yesterday")) \(t)" }
    let c = cal.dateComponents([.month, .day], from: d)
    return L.lang == "en" ? "\(c.month ?? 0)/\(c.day ?? 0) \(t)" : "\(c.month ?? 0)月\(c.day ?? 0)日 \(t)" // i18n:allow-cjk
}

private let previewCodeRegex = try? NSRegularExpression(pattern: "```[\\s\\S]*?```")
private let previewMdRegex = try? NSRegularExpression(pattern: "[#>*`_\\[\\]]")
private let previewWsRegex = try? NSRegularExpression(pattern: "\\s+")

func plainPreview(_ s: String) -> String {
    var out = s
    if let re = previewCodeRegex {
        out = re.stringByReplacingMatches(in: out, range: NSRange(out.startIndex..., in: out), withTemplate: NSRegularExpression.escapedTemplate(for: L.t("codeTag")))
    }
    if let re = previewMdRegex {
        out = re.stringByReplacingMatches(in: out, range: NSRange(out.startIndex..., in: out), withTemplate: "")
    }
    if let re = previewWsRegex {
        out = re.stringByReplacingMatches(in: out, range: NSRange(out.startIndex..., in: out), withTemplate: " ")
    }
    return out.trimmingCharacters(in: .whitespaces)
}

func formatClockTime(_ iso: String?) -> String {
    guard let d = parseISO(iso) else { return "" }
    return hhmm(d)
}

func countToolCalls(_ tools: [String]?) -> Int {
    guard let tools, !tools.isEmpty else { return 0 }
    var total = 0
    for item in tools {
        if let idx = item.lastIndex(of: "\u{00d7}"), let n = Int(item[item.index(after: idx)...]), n > 0 {
            total += n
        } else {
            total += 1
        }
    }
    return total
}

func formatDurationMs(_ ms: Double?) -> String {
    guard let ms, ms > 0 else { return "" }
    let sec = ms / 1000.0
    if sec < 60 { return String(format: "%.1fs", sec) }
    var mins = Int(sec / 60.0)
    var rem = Int((sec.truncatingRemainder(dividingBy: 60.0)).rounded())
    if rem == 60 {
        mins += 1
        rem = 0
    }
    return "\(mins)m \(rem)s"
}

func isSameTurnAssistant(_ candidate: ChatMessage, for agentReply: ChatMessage) -> Bool {
    guard agentReply.role == "agent_reply", candidate.role == "assistant" else { return false }
    guard let turn = agentReply.turn, turn > 0, candidate.turn == turn else { return false }
    let sidA = (agentReply.sessionId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
    let sidB = (candidate.sessionId ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
    if !sidA.isEmpty || !sidB.isEmpty {
        return sidA == sidB
    }
    return true
}

func isRedundantAgentReply(_ msg: ChatMessage, in list: [ChatMessage], currentLast: ChatMessage? = nil) -> Bool {
    guard msg.role == "agent_reply" else { return false }
    if let currentLast, isSameTurnAssistant(currentLast, for: msg) {
        return true
    }
    return list.contains(where: { isSameTurnAssistant($0, for: msg) })
}

func pickLastPreviewMessage(from list: [ChatMessage]) -> ChatMessage? {
    if let m = list.last(where: { msg in
        if msg.role == "context_rotation" || msg.role == "system" { return false }
        if isRedundantAgentReply(msg, in: list) { return false }
        return true
    }) {
        return m
    }
    return list.last(where: { $0.role != "context_rotation" }) ?? list.last
}
