import SwiftUI

struct ChatSettingsSheet: View {
    @Environment(HubStore.self) private var hub
    @Environment(\.palette) private var p
    @Environment(\.hubCompact) private var compact
    @Environment(\.dismiss) private var dismiss

    var botId: String
    @Binding var sendErr: String

    @State private var initializedForBotId = ""
    @State private var origHarness = ""
    @State private var origModel = ""
    @State private var origPermMode = "auto"

    @State private var initialHarness = ""
    @State private var draftHarness = ""
    @State private var draftModel = ""
    @State private var draftPermMode = "auto"
    @State private var expandedHarnesses: Set<String> = []
    @State private var loadingHarnesses: Set<String> = []
    @State private var searchQuery = ""
    @State private var saving = false
    @State private var err = ""

    private var botIndex: Int {
        hub.bots.firstIndex { $0.id == botId } ?? -1
    }

    private var bot: BotStatus? {
        botIndex >= 0 ? hub.bots[botIndex] : nil
    }

    private var pal: (accent: Color, text: Color, soft: Color) {
        p.bot(botId, botIndex, custom: bot?.color)
    }

    private var trimmedQuery: String {
        searchQuery.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private var orderedHarnesses: [HarnessInfo] {
        let installed = installedHarnessList(from: hub)
        var list: [HarnessInfo] = []
        var seen: Set<String> = []
        let primaryId = initialHarness.trimmingCharacters(in: .whitespacesAndNewlines)
        if !primaryId.isEmpty {
            if let match = hub.settings?.harnesses?.first(where: { $0.id == primaryId }) {
                list.append(match)
                seen.insert(match.id)
            } else {
                list.append(HarnessInfo(id: primaryId, label: primaryId, installed: true))
                seen.insert(primaryId)
            }
        }
        for h in installed where seen.insert(h.id).inserted {
            list.append(h)
        }
        if list.isEmpty, let all = hub.settings?.harnesses, !all.isEmpty {
            return all
        }
        return list
    }

    private var supportedPermModes: [String] {
        hub.supportedPermissionModes(for: draftHarness)
    }

    var body: some View {
        HubSheetScaffold(
            title: hub.t("chatSettings"),
            onClose: { dismiss() },
            actionTitle: hub.t("done"),
            actionDisabled: false,
            loading: saving,
            onAction: { Task { await saveAndClose() } }
        ) {
            sheetBody
        }
        .hubClearInitialFocus()
        .frame(
            minWidth: compact ? nil : 340,
            idealWidth: compact ? nil : 370,
            minHeight: compact ? nil : 400,
            idealHeight: compact ? nil : 480
        )
        .onAppear {
            seedDraftIfNeeded()
        }
        .task(id: botId) {
            await initializeAsync()
        }
    }

    private var sheetBody: some View {
        let harnesses = orderedHarnesses
        return VStack(spacing: 0) {
            ScrollView {
                VStack(alignment: .leading, spacing: 16) {
                    if !err.isEmpty {
                        StatusText(text: err, error: true)
                            .padding(.horizontal, 4)
                    }

                    if let primary = harnesses.first {
                        primaryHarnessSection(primary)
                    }

                    if harnesses.count > 1 {
                        VStack(spacing: 10) {
                            ForEach(Array(harnesses.dropFirst())) { harness in
                                collapsibleHarnessCard(harness)
                            }
                        }
                    }
                }
                .padding(.horizontal, 14)
                .padding(.top, 8)
                .padding(.bottom, 16)
            }
            .scrollDismissesKeyboard(.interactively)

            VStack(spacing: 0) {
                Rectangle()
                    .fill(p.s2)
                    .frame(height: 0.5)
                VStack(spacing: 10) {
                    if supportedPermModes.count > 1 {
                        HubMenuPicker(
                            title: hub.t("permMode"),
                            selection: $draftPermMode,
                            options: supportedPermModes.map { ($0, hub.t("permMode_\($0)")) }
                        )
                        .labeledContentStyle(HubLabeledContentStyle())
                        .font(.system(size: AppFont.body))
                        .padding(.horizontal, 12)
                        .padding(.vertical, 9)
                        .background(p.card, in: RoundedRectangle(cornerRadius: 12, style: .continuous))
                    }
                    HubSearchBar(text: $searchQuery, placeholder: hub.t("findModelPh"))
                }
                .padding(.horizontal, 14)
                .padding(.vertical, 10)
            }
            .background(p.page)
        }
    }

    @ViewBuilder
    private func primaryHarnessSection(_ harness: HarnessInfo) -> some View {
        let catalog = catalogModels(for: harness.id)
        let isLoading = loadingHarnesses.contains(harness.id)

        VStack(alignment: .leading, spacing: 6) {
            HStack(spacing: 6) {
                Text(harness.title)
                    .font(.system(size: AppFont.secondary, weight: .semibold))
                    .foregroundStyle(p.text2)
                if !catalog.isEmpty {
                    Text("\(catalog.count)")
                        .font(.system(size: AppFont.caption))
                        .foregroundStyle(p.mute)
                }
                Spacer(minLength: 6)
                if isLoading {
                    ProgressView()
                        .controlSize(.mini)
                } else {
                    Button {
                        Task { await loadModels(for: harness.id, force: true) }
                    } label: {
                        Image(systemName: "arrow.clockwise")
                            .font(.system(size: AppFont.caption, weight: .medium))
                            .foregroundStyle(p.mute)
                    }
                    .buttonStyle(.borderless)
                    .accessibilityLabel(hub.t("refresh"))
                }
            }
            .padding(.horizontal, 4)

            harnessModelRows(for: harness, isPrimary: true)
                .background(p.card, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
                .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
        }
    }

    @ViewBuilder
    private func collapsibleHarnessCard(_ harness: HarnessInfo) -> some View {
        let catalog = catalogModels(for: harness.id)
        let filtered = filteredModels(from: catalog)
        let isLoading = loadingHarnesses.contains(harness.id)
        let isManuallyExpanded = expandedHarnesses.contains(harness.id)
        let autoExpandForSearch = !trimmedQuery.isEmpty && !filtered.isEmpty
        let isExpanded = isManuallyExpanded || autoExpandForSearch
        let isSelectedHarness = draftHarness == harness.id

        VStack(spacing: 0) {
            HStack(spacing: 8) {
                Button {
                    withAnimation(.easeInOut(duration: 0.18)) {
                        if expandedHarnesses.contains(harness.id) {
                            expandedHarnesses.remove(harness.id)
                        } else {
                            expandedHarnesses.insert(harness.id)
                        }
                    }
                    if expandedHarnesses.contains(harness.id), (hub.models[harness.id] ?? []).isEmpty {
                        Task { await loadModels(for: harness.id, force: false) }
                    }
                } label: {
                    HStack(spacing: 6) {
                        Text(harness.title)
                            .font(.system(size: AppFont.body, weight: .medium))
                            .foregroundStyle(p.text)
                            .lineLimit(1)
                        if isSelectedHarness {
                            Circle()
                                .fill(pal.accent)
                                .frame(width: 6, height: 6)
                        }
                        if !catalog.isEmpty {
                            Text("\(catalog.count)")
                                .font(.system(size: AppFont.caption))
                                .foregroundStyle(p.mute)
                        }
                        Spacer(minLength: 6)
                        if isLoading {
                            ProgressView()
                                .controlSize(.mini)
                        }
                        Image(systemName: isExpanded ? "chevron.up" : "chevron.down")
                            .font(.system(size: AppFont.caption, weight: .semibold))
                            .foregroundStyle(p.mute)
                    }
                    .padding(.horizontal, 14)
                    .padding(.vertical, 11)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(ChatSettingsRowButtonStyle())

                if isExpanded && !isLoading {
                    Button {
                        Task { await loadModels(for: harness.id, force: true) }
                    } label: {
                        Image(systemName: "arrow.clockwise")
                            .font(.system(size: AppFont.caption, weight: .medium))
                            .foregroundStyle(p.mute)
                    }
                    .buttonStyle(.borderless)
                    .padding(.trailing, 12)
                    .accessibilityLabel(hub.t("refresh"))
                }
            }

            if isExpanded {
                Rectangle()
                    .fill(p.s2)
                    .frame(height: 0.5)
                harnessModelRows(for: harness, isPrimary: false)
            }
        }
        .background(p.card, in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
    }

    @ViewBuilder
    private func harnessModelRows(for harness: HarnessInfo, isPrimary: Bool) -> some View {
        let catalog = catalogModels(for: harness.id)
        let filtered = filteredModels(from: catalog)
        let isLoading = loadingHarnesses.contains(harness.id)
        let resolvedDefault = resolveHarnessDefaultModel(harness.id, settings: hub.settings)
        let showDefaultRow = matchesDefaultRow(resolvedDefault: resolvedDefault)
        let savedCustomModel: String? = {
            guard draftHarness == harness.id, !draftModel.isEmpty, !catalog.contains(draftModel) else {
                return nil
            }
            if trimmedQuery.isEmpty || draftModel.localizedCaseInsensitiveContains(trimmedQuery) {
                return draftModel
            }
            return nil
        }()
        let isTargetForCustom = (draftHarness == harness.id) || (draftHarness.isEmpty && isPrimary)
        let showCustomQueryRow = isTargetForCustom
            && !trimmedQuery.isEmpty
            && !catalog.contains(trimmedQuery)
            && savedCustomModel != trimmedQuery

        let hasCustomSaved = savedCustomModel != nil
        let hasLoadingRow = isLoading && catalog.isEmpty
        let hasNoMatchRow = !hasLoadingRow && filtered.isEmpty && !trimmedQuery.isEmpty && !showDefaultRow && !hasCustomSaved
        let hasEmptyCatalogRow = !hasLoadingRow && catalog.isEmpty && trimmedQuery.isEmpty
        let hasCatalogRows = !hasLoadingRow && !hasNoMatchRow && !hasEmptyCatalogRow && !filtered.isEmpty
        let hasTopRows = showDefaultRow || hasCustomSaved
        let hasAnyBeforeCustomQuery = hasTopRows || hasLoadingRow || hasNoMatchRow || hasEmptyCatalogRow || hasCatalogRows

        LazyVStack(spacing: 0) {
            if showDefaultRow {
                let isSelected = draftHarness == harness.id && draftModel.isEmpty
                Button {
                    selectModel(harnessId: harness.id, model: "")
                } label: {
                    HStack(spacing: 8) {
                        Text(hub.t("defaultModelLabel"))
                            .font(.system(size: AppFont.body, weight: isSelected ? .semibold : .regular))
                            .foregroundStyle(p.text)
                            .lineLimit(1)
                        if !resolvedDefault.isEmpty {
                            Text(formatCompactModelName(resolvedDefault, fallback: resolvedDefault))
                                .font(.system(size: AppFont.caption, design: .monospaced))
                                .foregroundStyle(p.mute)
                                .lineLimit(1)
                                .truncationMode(.middle)
                        }
                        Spacer(minLength: 8)
                        if isSelected {
                            Image(systemName: "checkmark")
                                .font(.system(size: AppFont.secondary, weight: .semibold))
                                .foregroundStyle(pal.accent)
                        }
                    }
                    .padding(.horizontal, 14)
                    .padding(.vertical, 10)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(ChatSettingsRowButtonStyle())
            }

            if let custom = savedCustomModel {
                let isSelected = draftHarness == harness.id && draftModel == custom
                if showDefaultRow {
                    rowDivider
                }
                modelOptionRow(model: custom, isSelected: isSelected) {
                    selectModel(harnessId: harness.id, model: custom)
                }
            }

            if hasLoadingRow {
                if hasTopRows {
                    rowDivider
                }
                HStack(spacing: 8) {
                    ProgressView()
                        .controlSize(.small)
                    Text(hub.t("loading"))
                        .font(.system(size: AppFont.secondary))
                        .foregroundStyle(p.mute)
                    Spacer()
                }
                .padding(.horizontal, 14)
                .padding(.vertical, 10)
            } else if hasNoMatchRow {
                if hasTopRows {
                    rowDivider
                }
                HStack {
                    Text(hub.t("noMatchingModels"))
                        .font(.system(size: AppFont.secondary))
                        .foregroundStyle(p.mute)
                    Spacer()
                }
                .padding(.horizontal, 14)
                .padding(.vertical, 10)
            } else if hasEmptyCatalogRow {
                if hasTopRows {
                    rowDivider
                }
                HStack {
                    Text(hub.t("noModels"))
                        .font(.system(size: AppFont.secondary))
                        .foregroundStyle(p.mute)
                    Spacer()
                }
                .padding(.horizontal, 14)
                .padding(.vertical, 10)
            } else if hasCatalogRows {
                ForEach(Array(filtered.enumerated()), id: \.element) { idx, model in
                    let isSelected = draftHarness == harness.id && draftModel == model
                    if hasTopRows || idx > 0 {
                        rowDivider
                    }
                    modelOptionRow(model: model, isSelected: isSelected) {
                        selectModel(harnessId: harness.id, model: model)
                    }
                }
            }

            if showCustomQueryRow {
                let isSelected = draftHarness == harness.id && draftModel == trimmedQuery
                if hasAnyBeforeCustomQuery {
                    rowDivider
                }
                Button {
                    selectModel(harnessId: harness.id, model: trimmedQuery)
                } label: {
                    HStack(spacing: 8) {
                        Image(systemName: "plus.circle")
                            .font(.system(size: AppFont.secondary))
                            .foregroundStyle(pal.accent)
                        Text(hub.t("useCustomModel", ["model": trimmedQuery]))
                            .font(.system(size: AppFont.secondary, weight: isSelected ? .semibold : .regular))
                            .foregroundStyle(p.text)
                            .lineLimit(1)
                            .truncationMode(.middle)
                        Spacer(minLength: 8)
                        if isSelected {
                            Image(systemName: "checkmark")
                                .font(.system(size: AppFont.secondary, weight: .semibold))
                                .foregroundStyle(pal.accent)
                        }
                    }
                    .padding(.horizontal, 14)
                    .padding(.vertical, 10)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
                }
                .buttonStyle(ChatSettingsRowButtonStyle())
            }
        }
    }

    private func modelOptionRow(model: String, isSelected: Bool, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            HStack(spacing: 8) {
                Text(model)
                    .font(.system(size: AppFont.secondary, weight: isSelected ? .semibold : .regular, design: .monospaced))
                    .foregroundStyle(p.text)
                    .lineLimit(1)
                    .truncationMode(.middle)
                Spacer(minLength: 8)
                if isSelected {
                    Image(systemName: "checkmark")
                        .font(.system(size: AppFont.secondary, weight: .semibold))
                        .foregroundStyle(pal.accent)
                }
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 10)
            .frame(maxWidth: .infinity, alignment: .leading)
            .contentShape(Rectangle())
        }
        .buttonStyle(ChatSettingsRowButtonStyle())
    }

    private var rowDivider: some View {
        Rectangle()
            .fill(p.s2)
            .frame(height: 0.5)
            .padding(.leading, 14)
    }

    private func catalogModels(for harnessId: String) -> [String] {
        var seen: Set<String> = []
        var out: [String] = []
        for raw in (hub.models[harnessId] ?? []) {
            let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
            if !trimmed.isEmpty, seen.insert(trimmed).inserted {
                out.append(trimmed)
            }
        }
        return out
    }

    private func filteredModels(from catalog: [String]) -> [String] {
        let q = trimmedQuery
        guard !q.isEmpty else { return catalog }
        return catalog.filter { $0.localizedCaseInsensitiveContains(q) }
    }

    private func matchesDefaultRow(resolvedDefault: String) -> Bool {
        let q = trimmedQuery
        if q.isEmpty { return true }
        if hub.t("defaultModelLabel").localizedCaseInsensitiveContains(q) { return true }
        if "default".localizedCaseInsensitiveContains(q) { return true }
        if !resolvedDefault.isEmpty && resolvedDefault.localizedCaseInsensitiveContains(q) { return true }
        return false
    }

    private func selectModel(harnessId: String, model: String) {
        draftHarness = harnessId
        draftModel = model
        draftPermMode = hub.clampPermissionMode(draftPermMode, harnessId: harnessId)
    }

    private func seedDraftIfNeeded() {
        guard initializedForBotId != botId else { return }
        initializedForBotId = botId
        applyInitialSnapshot()
    }

    private func applyInitialSnapshot() {
        let current = bot
        let rawHarness = (current?.harness ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let fallbackHarness = (hub.settings?.defaultHarness ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let resolvedHarness = rawHarness.isEmpty ? fallbackHarness : rawHarness
        let explicitModel = (current?.modelInherited == true ? "" : (current?.model ?? ""))
            .trimmingCharacters(in: .whitespacesAndNewlines)
        let resolvedPerm = hub.clampPermissionMode(current?.permissionMode, harnessId: resolvedHarness)

        origHarness = resolvedHarness
        origModel = explicitModel
        origPermMode = resolvedPerm

        initialHarness = resolvedHarness
        draftHarness = resolvedHarness
        draftModel = explicitModel
        draftPermMode = resolvedPerm
        expandedHarnesses = resolvedHarness.isEmpty ? [] : [resolvedHarness]
        searchQuery = ""
        err = ""
    }

    private func initializeAsync() async {
        let needsSettings = hub.settings == nil
        seedDraftIfNeeded()
        if needsSettings {
            _ = try? await hub.loadSettings()
            applyInitialSnapshot()
        }
        let targetHarness = draftHarness.isEmpty
            ? (installedHarnessList(from: hub).first?.id ?? "")
            : draftHarness
        if !targetHarness.isEmpty {
            expandedHarnesses.insert(targetHarness)
            if (hub.models[targetHarness] ?? []).isEmpty {
                await loadModels(for: targetHarness, force: false)
            }
        }
    }

    private func loadModels(for harnessId: String, force: Bool) async {
        guard !harnessId.isEmpty else { return }
        if !force, !(hub.models[harnessId] ?? []).isEmpty { return }
        loadingHarnesses.insert(harnessId)
        defer { loadingHarnesses.remove(harnessId) }
        do {
            _ = try await hub.loadModels(harnessId, force: force)
        } catch {
            if force {
                err = errText(error, hub.t("loadModelsFailed"))
            }
        }
    }

    private func saveAndClose() async {
        guard !saving else { return }
        let cleanHarness = draftHarness.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanModel = draftModel.trimmingCharacters(in: .whitespacesAndNewlines)
        let cleanPermMode = hub.clampPermissionMode(draftPermMode, harnessId: cleanHarness)

        let harnessChanged = cleanHarness != origHarness
        let modelChanged = cleanModel != origModel
        let permChanged = cleanPermMode != origPermMode

        var body: [String: Any] = [:]
        if harnessChanged {
            body["harness"] = cleanHarness
        }
        if modelChanged || (harnessChanged && cleanModel.isEmpty) {
            body["model"] = cleanModel
        }
        if permChanged {
            body["permissionMode"] = cleanPermMode
        }

        if body.isEmpty {
            dismiss()
            return
        }

        err = ""
        saving = true
        do {
            try await hub.updateBot(botId, body)
            sendErr = ""
            saving = false
            dismiss()
        } catch {
            err = errText(error, hub.t("updateFailed"))
            saving = false
        }
    }
}

private struct ChatSettingsRowButtonStyle: ButtonStyle {
    @State private var hovering = false

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .background(
                Rectangle()
                    .fill(
                        configuration.isPressed
                            ? Color.primary.opacity(0.08)
                            : (hovering ? Color.primary.opacity(0.04) : .clear)
                    )
            )
            .onHover { hovering = $0 }
    }
}
