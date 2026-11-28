import SwiftUI

struct StageBotSwitcherMenuContent: View {
    @Environment(HubStore.self) private var hub
    @Environment(\.palette) private var p

    var selectedBotId: String
    var onSelect: (String) -> Void

    var body: some View {
        let selection = Binding<String>(
            get: { selectedBotId },
            set: { nextId in
                if !nextId.isEmpty {
                    onSelect(nextId)
                }
            }
        )
        Picker(hub.t("deskSwitchBot"), selection: selection) {
            ForEach(Array(hub.bots.enumerated()), id: \.element.id) { idx, bot in
                Label {
                    Text(bot.displayName)
                } icon: {
                    if let img = botAvatarMenuImage(
                        id: bot.id,
                        size: 18,
                        index: idx,
                        avatar: bot.avatar,
                        color: bot.color,
                        eye: p.eye
                    ) {
                        Image(platform: img)
                            .renderingMode(.original)
                    } else {
                        Image(systemName: "bubble.left")
                    }
                }
                .tag(bot.id)
            }
        }
        .pickerStyle(.inline)
        .labelsHidden()
    }
}

private struct StageBotSwitcherGlassRow: View {
    @Environment(\.palette) private var p

    let bot: BotStatus
    let index: Int
    let isSelected: Bool
    let isHighlighted: Bool
    let onHover: (Bool) -> Void
    let onSelect: () -> Void

    var body: some View {
        Button(action: onSelect) {
            HStack(spacing: 8) {
                Group {
                    if isSelected {
                        Image(systemName: "checkmark")
                            .font(.system(size: AppFont.caption, weight: .semibold))
                            .foregroundStyle(p.text)
                    } else {
                        Color.clear
                    }
                }
                .frame(width: 14, height: 14)

                BotAvatar(
                    id: bot.id,
                    size: 20,
                    index: index,
                    avatar: bot.avatar,
                    color: bot.color
                )

                Text(bot.displayName)
                    .font(.system(size: AppFont.body, weight: isSelected ? .semibold : .regular))
                    .foregroundStyle(p.text)
                    .lineLimit(1)
                    .truncationMode(.tail)

                Spacer(minLength: 8)
            }
            .padding(.horizontal, 10)
            .padding(.vertical, 7)
            .contentShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
            .background {
                if isHighlighted {
                    RoundedRectangle(cornerRadius: 10, style: .continuous)
                        .fill(Color.primary.opacity(0.10))
                }
            }
        }
        .buttonStyle(.plain)
        .onHover(perform: onHover)
    }
}

private struct StageBotSwitcherGlassList: View {
    let bots: [BotStatus]
    let selectedBotId: String
    let highlightedBotId: String?
    let onHoverBot: (String?) -> Void
    let onSelectBot: (String) -> Void

    var body: some View {
        let rows = VStack(alignment: .leading, spacing: 2) {
            ForEach(Array(bots.enumerated()), id: \.element.id) { idx, bot in
                StageBotSwitcherGlassRow(
                    bot: bot,
                    index: idx,
                    isSelected: bot.id == selectedBotId,
                    isHighlighted: bot.id == highlightedBotId,
                    onHover: { hovering in
                        onHoverBot(hovering ? bot.id : (highlightedBotId == bot.id ? nil : highlightedBotId))
                    },
                    onSelect: {
                        onSelectBot(bot.id)
                    }
                )
            }
        }

        if bots.count > 9 {
            ScrollView {
                rows
            }
            .frame(maxHeight: 330)
        } else {
            rows
        }
    }
}

struct StageBotSwitcher: View {
    @Environment(HubStore.self) private var hub
    @Environment(\.palette) private var p

    var selectedBotId: String
    var onSelect: (String) -> Void

    @State private var isPresented = false
    @State private var highlightedBotId: String?

    private var currentIndex: Int {
        hub.bots.firstIndex(where: { $0.id == selectedBotId }) ?? -1
    }

    private var currentBot: BotStatus? {
        currentIndex >= 0 ? hub.bots[currentIndex] : nil
    }

    private func handleKeyNav(_ action: HubDropdownKeyAction) {
        let ids = hub.bots.map(\.id)
        guard !ids.isEmpty else { return }
        switch action {
        case .moveDown:
            if let cur = highlightedBotId, let idx = ids.firstIndex(of: cur) {
                highlightedBotId = ids[(idx + 1) % ids.count]
            } else if let idx = ids.firstIndex(of: selectedBotId) {
                highlightedBotId = ids[(idx + 1) % ids.count]
            } else {
                highlightedBotId = ids.first
            }
        case .moveUp:
            if let cur = highlightedBotId, let idx = ids.firstIndex(of: cur) {
                highlightedBotId = ids[(idx - 1 + ids.count) % ids.count]
            } else if let idx = ids.firstIndex(of: selectedBotId) {
                highlightedBotId = ids[(idx - 1 + ids.count) % ids.count]
            } else {
                highlightedBotId = ids.last
            }
        case .confirm:
            let target = highlightedBotId ?? selectedBotId
            if !target.isEmpty {
                isPresented = false
                onSelect(target)
            }
        }
    }

    var body: some View {
        if let bot = currentBot {
            let avatarImg = botAvatarMenuImage(
                id: bot.id,
                size: 18,
                index: currentIndex,
                avatar: bot.avatar,
                color: bot.color,
                eye: p.eye
            )
            HubToolbarGlassDropdown(
                isPresented: $isPresented,
                helpText: hub.t("deskSwitchBot"),
                accessibilityValue: bot.displayName,
                onKeyNav: handleKeyNav
            ) {
                HStack(spacing: 6) {
                    if let avatarImg {
                        Image(platform: avatarImg)
                            .renderingMode(.original)
                    } else {
                        Image(systemName: "bubble.left")
                    }
                    Text(bot.displayName)
                        .font(.system(size: AppFont.secondary, weight: .semibold))
                        .lineLimit(1)
                        .truncationMode(.tail)
                    Image(systemName: "chevron.down")
                        .font(.system(size: AppFont.caption, weight: .semibold))
                        .foregroundStyle(.secondary)
                        .rotationEffect(.degrees(isPresented ? 180 : 0))
                        .animation(.easeOut(duration: 0.16), value: isPresented)
                }
                .padding(.horizontal, 4)
            } dropdownContent: {
                StageBotSwitcherGlassList(
                    bots: hub.bots,
                    selectedBotId: bot.id,
                    highlightedBotId: highlightedBotId,
                    onHoverBot: { highlightedBotId = $0 },
                    onSelectBot: { nextId in
                        isPresented = false
                        onSelect(nextId)
                    }
                )
            } nativeMenuContent: {
                StageBotSwitcherMenuContent(selectedBotId: bot.id, onSelect: onSelect)
            }
            .onChange(of: isPresented) { _, open in
                highlightedBotId = open ? bot.id : nil
            }
        }
    }
}
