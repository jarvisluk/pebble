import SwiftUI

func formatCompactTokens(_ n: Int?) -> String {
    guard let n, n > 0 else { return "0" }
    if n < 1000 { return "\(n)" }
    if n < 100_000 {
        let k = Double(n) / 1000.0
        let raw = String(format: "%.1f", k)
        let clean = raw.hasSuffix(".0") ? String(raw.dropLast(2)) : raw
        return "\(clean)K"
    }
    if n < 1_000_000 {
        return "\(Int((Double(n) / 1000.0).rounded()))K"
    }
    let m = Double(n) / 1_000_000.0
    let raw = String(format: "%.1f", m)
    let clean = raw.hasSuffix(".0") ? String(raw.dropLast(2)) : raw
    return "\(clean)M"
}

func formatCompactChars(_ n: Int) -> String {
    guard n > 0 else { return "0" }
    return formatCompactTokens(n)
}

func formatHitRatePercent(_ rate: Double?) -> String {
    guard let rate, rate.isFinite else { return "—" }
    let pct: Int
    if rate > 1.0 && rate <= 100.0 {
        pct = Int(rate.rounded())
    } else {
        pct = Int((max(0.0, min(1.0, rate)) * 100.0).rounded())
    }
    return "\(pct)%"
}

func formatContextDurationSec(_ sec: Int) -> String {
    let clamped = max(0, sec)
    if clamped < 60 { return "\(clamped)s" }
    if clamped < 3600 {
        let m = clamped / 60
        let rem = clamped % 60
        return rem == 0 ? "\(m)m" : "\(m)m\(rem)s"
    }
    let h = clamped / 3600
    let m = (clamped % 3600) / 60
    return m == 0 ? "\(h)h" : "\(h)h\(m)m"
}

@MainActor
func contextRotationReasonLabel(_ reason: String, hub: HubStore) -> String {
    let clean = reason.trimmingCharacters(in: .whitespacesAndNewlines)
    switch clean {
    case "cache_expired", "cost_optimal_uncertain_zone", "manual":
        return hub.t("ctxRotationReason_\(clean)")
    case "cost_saving":
        return hub.t("ctxRotationReason_cost_optimal_uncertain_zone")
    case "":
        return hub.t("ctxRotationCleanStart")
    default:
        return clean.replacingOccurrences(of: "_", with: " ")
    }
}

func formatRotationTransition(_ rot: ContextRotationRecord) -> String {
    let prev = formatCompactTokens(rot.prevContextTokens)
    let nextVal = rot.effectiveNewTokens
    if nextVal <= 0 { return prev }
    let prefix = rot.isEstimatedNewTokens ? "~" : ""
    return "\(prev) → \(prefix)\(formatCompactTokens(nextVal))"
}

struct BotContextThermalState: Equatable {
    var tokens: Int
    var isHot: Bool
    var remainingSec: Int
    var effectiveTtlSec: Int
}

func computeBotContextThermalState(
    session: SessionRecord?,
    fallbackTtlSec: Int?,
    now: Date = Date()
) -> BotContextThermalState? {
    guard let session, let tokens = session.lastContextTokens, tokens > 0 else { return nil }
    let ttl = max(1, session.effectiveTtlSec ?? fallbackTtlSec ?? 300)
    let isHot: Bool
    let remaining: Int
    if let touchDate = parseISO(session.lastCacheTouchAt) {
        let elapsed = now.timeIntervalSince(touchDate)
        let rem = Double(ttl) - elapsed
        isHot = rem > 0
        remaining = max(0, Int(rem.rounded()))
    } else {
        isHot = false
        remaining = 0
    }
    return BotContextThermalState(tokens: tokens, isHot: isHot, remainingSec: remaining, effectiveTtlSec: ttl)
}

@MainActor
func formatAssistantContextFooter(msg: ChatMessage, hub: HubStore) -> String? {
    let ctx = msg.contextTokens ?? 0
    let hasRate = msg.cacheHitRate != nil
    guard ctx > 0 || hasRate else { return nil }

    var parts: [String] = []
    if ctx > 0 {
        parts.append(hub.t("ctxMsgTokens", ["tokens": formatCompactTokens(ctx)]))
    }

    // Strictly rely on server-computed Step-1 cacheHitRate; never fall back to
    // cacheRead/ctx when nil (backend intentionally clears cacheHitRate on
    // AggregatedOnly multi-step turns to avoid reporting fake intra-turn hits).
    if let rate = msg.cacheHitRate, rate.isFinite {
        let normalized = rate > 1.0 && rate <= 100.0 ? rate / 100.0 : rate
        if normalized > 0.005 {
            parts.append(hub.t("ctxMsgCached", ["pct": formatHitRatePercent(rate)]))
        } else {
            parts.append(hub.t("ctxMsgCold"))
        }
    }

    return parts.isEmpty ? nil : parts.joined(separator: " · ")
}

struct ContextWaterlineBadge: View {
    @Environment(HubStore.self) private var hub
    @Environment(\.palette) private var p
    @Environment(\.hubWindowVisible) private var windowVisible
    var session: SessionRecord?
    var botId: String? = nil
    var sessionContextOverride: SessionContextConfig? = nil

    @State private var now = Date()

    private var state: BotContextThermalState? {
        computeBotContextThermalState(
            session: session,
            fallbackTtlSec: hub.effectiveFallbackTtlSec(for: botId, override: sessionContextOverride),
            now: now
        )
    }

    var body: some View {
        if hub.showContextStatsInChat(for: botId, override: sessionContextOverride), let st = state {
            let thermal = hub.t(st.isHot ? "ctxThermalHot" : "ctxThermalCold")
            let label = "\(formatCompactTokens(st.tokens)) · \(thermal)"
            Text(label)
                .font(.system(size: AppFont.caption, weight: .semibold))
                .monospacedDigit()
                .foregroundStyle(st.isHot ? p.sageInk : p.mute)
                .lineLimit(1)
                .padding(.horizontal, 7)
                .padding(.vertical, 2)
                .background(st.isHot ? p.sage : p.s1, in: Capsule())
                .fixedSize()
                .task(id: "\(session?.lastCacheTouchAt ?? "")|\(st.effectiveTtlSec)|\(st.isHot)|\(windowVisible)") {
                    guard windowVisible, st.isHot else { return }
                    let wait = max(1, st.remainingSec + 1)
                    try? await Task.sleep(for: .seconds(wait))
                    if !Task.isCancelled {
                        now = Date()
                    }
                }
        }
    }
}

struct ContextRotationDivider: View {
    @Environment(HubStore.self) private var hub
    @Environment(\.palette) private var p
    var msg: ChatMessage
    var inSidebar: Bool = false

    @State private var expanded = false

    private var pillSummary: String {
        guard let rot = msg.rotation else {
            let trimmed = msg.body.trimmingCharacters(in: .whitespacesAndNewlines)
            return trimmed.isEmpty ? hub.t("ctxRotationCleanStart") : trimmed
        }
        var parts: [String] = [hub.t("ctxRotationCleanStart")]
        let transition = formatRotationTransition(rot)
        if !transition.isEmpty && rot.prevContextTokens > 0 {
            let saved = rot.effectiveSavedTokens
            if saved > 0 {
                parts.append("\(transition) (\(hub.t("ctxStatsSavedBadge", ["tokens": formatCompactTokens(saved)])))")
            } else {
                parts.append(transition)
            }
        }
        return parts.joined(separator: " · ")
    }

    var body: some View {
        VStack(spacing: 8) {
            HStack(spacing: 8) {
                Rectangle()
                    .fill(p.s2)
                    .frame(height: 0.5)
                    .frame(maxWidth: .infinity)

                Button {
                    guard msg.rotation != nil else { return }
                    withAnimation(.easeOut(duration: 0.18)) {
                        expanded.toggle()
                    }
                } label: {
                    HStack(spacing: 5) {
                        Image(systemName: "arrow.2.circlepath")
                            .font(.system(size: AppFont.caption, weight: .medium))
                        Text(pillSummary)
                            .font(.system(size: AppFont.caption, weight: .medium))
                            .monospacedDigit()
                            .lineLimit(1)
                            .minimumScaleFactor(0.85)
                        if msg.rotation != nil {
                            Image(systemName: "chevron.down")
                                .font(.system(size: AppFont.caption, weight: .semibold))
                                .rotationEffect(.degrees(expanded ? 180 : 0))
                        }
                    }
                    .foregroundStyle(p.text2)
                    .padding(.horizontal, 10)
                    .padding(.vertical, 4)
                    .background(inSidebar ? p.s2 : p.s1, in: Capsule())
                    .contentShape(Capsule())
                }
                .buttonStyle(.plain)
                .disabled(msg.rotation == nil)

                Rectangle()
                    .fill(p.s2)
                    .frame(height: 0.5)
                    .frame(maxWidth: .infinity)
            }

            if expanded, let rot = msg.rotation {
                rotationDetailCard(rot)
                    .transition(.opacity)
            }
        }
        .padding(.vertical, 2)
        .frame(maxWidth: .infinity)
    }

    @ViewBuilder
    private func rotationDetailCard(_ rot: ContextRotationRecord) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            detailRow(label: hub.t("ctxRotationDetailReason")) {
                Tag(text: contextRotationReasonLabel(rot.reason, hub: hub), bg: p.s1, fg: p.text2)
            }

            if rot.prevContextTokens > 0 || rot.effectiveNewTokens > 0 {
                detailRow(label: hub.t("ctxRotationDetailContext")) {
                    HStack(spacing: 6) {
                        Text(formatRotationTransition(rot))
                            .font(.system(size: AppFont.caption, design: .monospaced))
                            .foregroundStyle(p.text)
                        if rot.effectiveSavedTokens > 0 {
                            Tag(
                                text: hub.t("ctxStatsSavedBadge", ["tokens": formatCompactTokens(rot.effectiveSavedTokens)]),
                                bg: p.sage,
                                fg: p.sageInk
                            )
                        }
                    }
                }
            }

            if rot.idleSec > 0 || rot.effectiveTtlSec > 0 {
                detailRow(label: hub.t("ctxRotationDetailIdleTtl")) {
                    Text("\(formatContextDurationSec(rot.idleSec)) / \(formatContextDurationSec(rot.effectiveTtlSec))")
                        .font(.system(size: AppFont.caption, design: .monospaced))
                        .foregroundStyle(p.text2)
                }
            }

            detailRow(label: hub.t("ctxRotationDetailHitProb")) {
                Text(formatHitRatePercent(rot.hitProb))
                    .font(.system(size: AppFont.caption, design: .monospaced))
                    .foregroundStyle(p.text2)
            }

            if rot.seedMessages > 0 || rot.seedChars > 0 {
                detailRow(label: hub.t("ctxRotationDetailSeed")) {
                    Text(hub.t("ctxStatsSeedSummary", [
                        "msgs": rot.seedMessages,
                        "chars": formatCompactChars(rot.seedChars),
                    ]))
                    .font(.system(size: AppFont.caption))
                    .foregroundStyle(p.text2)
                }
            }

            if rot.memorySnapshotChars > 0 {
                detailRow(label: hub.t("ctxRotationDetailMemory")) {
                    Text(hub.t("ctxStatsMemSummary", ["chars": formatCompactChars(rot.memorySnapshotChars)]))
                        .font(.system(size: AppFont.caption))
                        .foregroundStyle(p.text2)
                }
            }

            let modelText = [rot.harness, rot.provider, rot.model]
                .compactMap { $0?.trimmingCharacters(in: .whitespacesAndNewlines) }
                .filter { !$0.isEmpty }
                .joined(separator: " / ")
            if !modelText.isEmpty {
                detailRow(label: hub.t("ctxRotationDetailModel")) {
                    Text(modelText)
                        .font(.system(size: AppFont.caption, design: .monospaced))
                        .foregroundStyle(p.text2)
                        .lineLimit(1)
                        .truncationMode(.middle)
                }
            }
        }
        .padding(12)
        .frame(maxWidth: 440, alignment: .leading)
        .background(inSidebar ? p.s1 : p.card, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
    }

    @ViewBuilder
    private func detailRow<Content: View>(label: String, @ViewBuilder value: () -> Content) -> some View {
        HStack(alignment: .center, spacing: 10) {
            Text(label)
                .font(.system(size: AppFont.caption))
                .foregroundStyle(p.mute)
            Spacer(minLength: 8)
            value()
        }
    }
}
