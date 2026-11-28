import SwiftUI

struct SettingsModelsTab: View {
    @Environment(HubStore.self) var hub
    @Environment(Router.self) private var router
    @Environment(\.palette) var p
    @Environment(\.openURL) var openURL

    @Binding var error: String
    @Binding var saved: String
    @Binding var confirm: ConfirmItem?

    struct BotDraft: Equatable {
        var harness: String
        var model: String
    }

    @State private var defaultHarness = ""
    @State private var defaultHarnessTouched = false
    @State private var defaultPermMode = "auto"
    @State private var defaultPermModeTouched = false
    @State private var defaultModel = ""
    @State private var defaultTouched = false
    @State private var scAutoRotate = true
    @State private var scRecentMessages = "16"
    @State private var scMinRotateTokens = "24000"
    @State private var scFallbackTtlSec = "300"
    @State private var scTouched = false
    @State private var drafts: [String: BotDraft] = [:]
    @State private var touchedBots: Set<String> = []

    @State var probeHarness = ""
    @State var probeProvider = ""
    @State var probeModel = ""

    @State var moreEnginesOpen = false
    @State var expandedInstall: Set<String> = []
    @State var installTasks: [String: SetupTaskStatus] = [:]
    @State var loginTasks: [String: SetupTaskStatus] = [:]
    @State var pollTasks: [String: Task<Void, Never>] = [:]
    @State var copiedKey = ""
    @State var busy = ""

    var harnesses: [HarnessInfo] { settingsHarnessList(from: hub) }
    var installedHarnesses: [HarnessInfo] { installedHarnessList(from: hub) }
    var uninstalledHarnesses: [HarnessInfo] { harnesses.filter { $0.installed != true } }

    private var baseDefaultHarness: String {
        if let dh = hub.settings?.defaultHarness, !dh.isEmpty { return dh }
        return installedHarnesses.first?.id ?? ""
    }

    private var baseDefaultModel: String {
        let override = (hub.settings?.defaultModels?[baseDefaultHarness] ?? "").trimmingCharacters(in: .whitespaces)
        if !override.isEmpty { return override }
        return (hub.settings?.defaultModel ?? "").trimmingCharacters(in: .whitespaces)
    }

    private var baseDefaultPermMode: String {
        let m = (hub.settings?.defaultPermissionMode ?? "").trimmingCharacters(in: .whitespaces)
        return m.isEmpty ? "auto" : m
    }

    private var baseScAutoRotate: Bool {
        hub.settings?.sessionContext?.autoRotate ?? true
    }

    private var baseScRecentMessages: Int {
        hub.settings?.sessionContext?.recentMessages ?? 16
    }

    private var baseScMinRotateTokens: Int {
        hub.settings?.sessionContext?.minRotateTokens ?? 24000
    }

    private var baseScFallbackTtlSec: Int {
        hub.settings?.sessionContext?.fallbackTtlSec ?? 300
    }

    private var sessionContextChanged: Bool {
        guard scTouched else { return false }
        return scAutoRotate != baseScAutoRotate
            || scRecentMessages.trimmingCharacters(in: .whitespacesAndNewlines) != "\(baseScRecentMessages)"
            || scMinRotateTokens.trimmingCharacters(in: .whitespacesAndNewlines) != "\(baseScMinRotateTokens)"
            || scFallbackTtlSec.trimmingCharacters(in: .whitespacesAndNewlines) != "\(baseScFallbackTtlSec)"
    }

    private func origModel(_ b: BotStatus) -> String {
        (b.modelInherited == true ? "" : (b.model ?? "")).trimmingCharacters(in: .whitespaces)
    }

    private var botSnapshotKeys: [String] {
        hub.bots.map { "\($0.id)|\($0.harness ?? "")|\($0.model ?? "")|\($0.modelInherited ?? false)" }
    }

    private var botUpdates: [(id: String, harness: String, model: String)] {
        hub.bots.compactMap { b in
            guard touchedBots.contains(b.id), let d = drafts[b.id] else { return nil }
            let m = d.model.trimmingCharacters(in: .whitespaces)
            return d.harness != (b.harness ?? "") || m != origModel(b) ? (b.id, d.harness, m) : nil
        }
    }

    private var settingsChanged: Bool {
        guard hub.settings != nil else { return false }
        return (defaultHarnessTouched && defaultHarness != baseDefaultHarness)
            || (defaultPermModeTouched && defaultPermMode != baseDefaultPermMode)
            || (defaultTouched && defaultModel.trimmingCharacters(in: .whitespaces) != baseDefaultModel)
            || sessionContextChanged
    }

    private var dirty: Bool { settingsChanged || !botUpdates.isEmpty }

    var body: some View {
        defaultsAndBotsSection
        sessionContextSection
        cacheWindowsSection
        enginesSection
            .task(id: hub.isConnected) {
                guard hub.isConnected else { return }
                _ = try? await hub.loadSettings()
                try? await hub.refreshBots()
                _ = try? await hub.loadCacheWindows()
                sync()
            }
            .task(id: "\(hub.isConnected)|\(hub.modelsGeneration)|\(installedHarnesses.map(\.id).joined(separator: ","))") {
                guard hub.isConnected else { return }
                await preloadAllModels(force: false)
            }
            .task(id: "\(hub.isConnected)|\(hub.activeCacheProbes.isEmpty)") {
                guard hub.isConnected, !hub.activeCacheProbes.isEmpty else { return }
                while !Task.isCancelled && !hub.activeCacheProbes.isEmpty {
                    try? await Task.sleep(for: .seconds(5))
                    if Task.isCancelled { return }
                    _ = try? await hub.loadCacheWindows()
                }
            }
            .onAppear {
                sync()
                registerHandlers()
            }
            .onDisappear {
                for (_, t) in pollTasks { t.cancel() }
                pollTasks.removeAll()
                router.settingsDirty = false
                router.settingsSaveAction = nil
                router.settingsDiscardAction = nil
            }
            .onChange(of: dirty) { _, v in router.settingsDirty = v }
            .onChange(of: hub.settings?.defaultHarness) { _, _ in sync() }
            .onChange(of: hub.settings?.defaultPermissionMode) { _, _ in sync() }
            .onChange(of: hub.settings?.defaultModel) { _, _ in sync() }
            .onChange(of: hub.settings?.defaultModels) { _, _ in sync() }
            .onChange(of: hub.settings?.harnesses) { _, _ in sync() }
            .onChange(of: hub.settings?.sessionContext) { _, _ in sync() }
            .onChange(of: botSnapshotKeys) { _, _ in syncDrafts() }
    }

    // MARK: Card 3 - Defaults & Bot Overrides

    private var defaultsAndBotsSection: some View {
        Section(hub.t("globalAndBotModels")) {
            VStack(alignment: .leading, spacing: 3) {
                HubMenuPicker(
                    title: hub.t("defaultHarness"),
                    selection: Binding(
                        get: { defaultHarness },
                        set: { next in
                            guard next != defaultHarness else { return }
                            defaultHarness = next
                            defaultHarnessTouched = true
                            if !defaultModel.trimmingCharacters(in: .whitespaces).isEmpty {
                                defaultModel = ""
                                defaultTouched = true
                            }
                            saved = ""
                            Task { _ = try? await hub.loadModels(next) }
                        }
                    ),
                    options: installedHarnesses.map { ($0.id, $0.title) },
                    fallbackLabel: harnessLabelForSelection(defaultHarness, from: hub),
                    disabled: installedHarnesses.isEmpty
                )
                if installedHarnesses.isEmpty {
                    Text(hub.t("engineNoInstalled"))
                        .font(.system(size: AppFont.caption))
                        .foregroundStyle(p.mute)
                }
            }

            HubFormField(label: hub.t("defaultModel")) {
                ModelFieldRow(
                    title: hub.t("defaultModel"),
                    harness: defaultHarness,
                    text: Binding(
                        get: { defaultModel },
                        set: {
                            guard $0 != defaultModel else { return }
                            defaultModel = $0
                            defaultTouched = true
                            saved = ""
                        }
                    ),
                    placeholder: hub.t("globalDefaultPh"),
                    onError: { error = $0 }
                )
            }

            VStack(alignment: .leading, spacing: 3) {
                HubMenuPicker(
                    title: hub.t("permDefaultMode"),
                    selection: Binding(
                        get: { defaultPermMode },
                        set: {
                            guard $0 != defaultPermMode else { return }
                            defaultPermMode = $0
                            defaultPermModeTouched = true
                            saved = ""
                        }
                    ),
                    options: ["auto", "edit", "ask", "plan"].map { ($0, hub.t("permMode_\($0)")) }
                )
                Text(hub.t("permDefaultModeDesc"))
                    .font(.system(size: AppFont.caption))
                    .foregroundStyle(p.mute)
            }

            if hub.bots.isEmpty {
                Text(hub.t("noBotsInSettings")).foregroundStyle(.secondary)
            } else {
                ForEach(Array(hub.bots.enumerated()), id: \.element.id) { i, b in
                    let d = drafts[b.id] ?? BotDraft(harness: b.harness ?? "", model: origModel(b))
                    let per = (hub.settings?.defaultModels?[d.harness] ?? "").trimmingCharacters(in: .whitespaces)
                    let ph = per.isEmpty ? resolveDefaultModel(defaultModel.trimmingCharacters(in: .whitespaces), d.harness) : per
                    VStack(alignment: .leading, spacing: 8) {
                        HStack(spacing: 10) {
                            BotAvatar(id: b.id, size: 28, index: i, avatar: b.avatar, color: b.color)
                            VStack(alignment: .leading, spacing: 0) {
                                Text(b.displayName).font(.system(size: AppFont.body, weight: .semibold))
                                Text("@\(b.id)").font(.system(size: AppFont.caption, design: .monospaced)).foregroundStyle(.secondary)
                            }
                            Spacer()
                            let botHarnessLbl = harnessLabelForSelection(d.harness, from: hub)
                            if installedHarnesses.isEmpty {
                                Text(botHarnessLbl)
                                    .foregroundStyle(p.mute)
                            } else {
                                Menu {
                                    ForEach(installedHarnesses) { h in
                                        Button {
                                            guard h.id != d.harness else { return }
                                            drafts[b.id] = BotDraft(harness: h.id, model: "")
                                            touchedBots.insert(b.id)
                                            saved = ""
                                            Task { _ = try? await hub.loadModels(h.id) }
                                        } label: {
                                            if h.id == d.harness {
                                                Label(h.title, systemImage: "checkmark")
                                            } else {
                                                Text(h.title)
                                            }
                                        }
                                    }
                                } label: {
                                    (Text(botHarnessLbl).foregroundStyle(p.text2)
                                        + Text(" ")
                                        + Text(Image(systemName: "chevron.up.chevron.down"))
                                            .font(.system(size: AppFont.caption - 1, weight: .medium))
                                            .foregroundStyle(p.mute))
                                }
                                .buttonStyle(.plain)
                                .hubBorderlessMenu()
                                .menuIndicator(.hidden)
                                .fixedSize()
                            }
                        }
                        ModelFieldRow(
                            title: hub.t("statModel"),
                            harness: d.harness,
                            text: Binding(
                                get: { d.model },
                                set: {
                                    guard $0 != d.model else { return }
                                    var n = d
                                    n.model = $0
                                    drafts[b.id] = n
                                    touchedBots.insert(b.id)
                                    saved = ""
                                }
                            ),
                            placeholder: ph.isEmpty ? hub.t("inheritDefaultPh") : ph,
                            onError: { error = $0 }
                        )
                    }
                    .padding(.vertical, 2)
                }
            }

            Button { router.sheet = .createBot } label: {
                Label(hub.t("newBot"), systemImage: "plus")
            }
        }
    }

    // MARK: Card - Session Context Rotation

    private var sessionContextSection: some View {
        Section {
            Toggle(hub.t("sessionContextAutoRotate"), isOn: scBinding($scAutoRotate))

            HubFormField(label: hub.t("sessionContextRecentMessages")) {
                TextField(
                    hub.t("sessionContextRecentMessages"),
                    text: scBinding($scRecentMessages),
                    prompt: Text(hub.t("sessionContextRecentMessagesPh"))
                )
                .monoInput()
                .numberPadKeyboard()
            }

            HubFormField(label: hub.t("sessionContextMinRotateTokens")) {
                TextField(
                    hub.t("sessionContextMinRotateTokens"),
                    text: scBinding($scMinRotateTokens),
                    prompt: Text(hub.t("sessionContextMinRotateTokensPh"))
                )
                .monoInput()
                .numberPadKeyboard()
            }

            HubFormField(label: hub.t("sessionContextFallbackTtl")) {
                TextField(
                    hub.t("sessionContextFallbackTtl"),
                    text: scBinding($scFallbackTtlSec),
                    prompt: Text(hub.t("sessionContextFallbackTtlPh"))
                )
                .monoInput()
                .numberPadKeyboard()
            }
        } header: {
            Text(hub.t("sessionContextTitle"))
        } footer: {
            Text(hub.t("sessionContextDesc"))
        }
    }

    private func scBinding<T: Equatable>(_ binding: Binding<T>) -> Binding<T> {
        Binding(
            get: { binding.wrappedValue },
            set: {
                guard $0 != binding.wrappedValue else { return }
                binding.wrappedValue = $0
                scTouched = true
                saved = ""
            }
        )
    }

    // MARK: Actions & Sync

    private func sync() {
        guard hub.settings != nil else { return }
        if !defaultHarnessTouched { defaultHarness = baseDefaultHarness }
        if !defaultPermModeTouched { defaultPermMode = baseDefaultPermMode }
        if !defaultTouched { defaultModel = baseDefaultModel }
        if !scTouched {
            scAutoRotate = baseScAutoRotate
            scRecentMessages = "\(baseScRecentMessages)"
            scMinRotateTokens = "\(baseScMinRotateTokens)"
            scFallbackTtlSec = "\(baseScFallbackTtlSec)"
        }
        if probeHarness.isEmpty {
            probeHarness = baseDefaultHarness.isEmpty ? (installedHarnesses.first?.id ?? "") : baseDefaultHarness
        }
        syncDrafts()
    }

    private func syncDrafts() {
        let validIds = Set(hub.bots.map(\.id))
        for id in drafts.keys where !validIds.contains(id) {
            drafts.removeValue(forKey: id)
        }
        for b in hub.bots where !touchedBots.contains(b.id) {
            drafts[b.id] = BotDraft(harness: b.harness ?? "", model: origModel(b))
        }
    }

    private func registerHandlers() {
        router.settingsDirty = dirty
        router.settingsSaveAction = { await saveAll() }
        router.settingsDiscardAction = {
            defaultHarnessTouched = false
            defaultPermModeTouched = false
            defaultTouched = false
            scTouched = false
            touchedBots = []
            drafts = [:]
            sync()
        }
    }

    private func saveAll() async -> Bool {
        error = ""
        saved = ""
        var scPayload: [String: Any]? = nil
        if sessionContextChanged {
            let rmStr = scRecentMessages.trimmingCharacters(in: .whitespacesAndNewlines)
            let mtStr = scMinRotateTokens.trimmingCharacters(in: .whitespacesAndNewlines)
            let ttlStr = scFallbackTtlSec.trimmingCharacters(in: .whitespacesAndNewlines)
            guard let rm = rmStr.isEmpty ? baseScRecentMessages : Int(rmStr), rm >= 0,
                  let mt = mtStr.isEmpty ? baseScMinRotateTokens : Int(mtStr), mt >= 0,
                  let ttl = ttlStr.isEmpty ? baseScFallbackTtlSec : Int(ttlStr), ttl >= 0 else {
                self.error = hub.t("sessionContextInvalidNumber")
                return false
            }
            var dict: [String: Any] = [
                "autoRotate": scAutoRotate,
                "recentMessages": min(100, rm),
                "minRotateTokens": mt,
                "fallbackTtlSec": ttl,
            ]
            if let seedMax = hub.settings?.sessionContext?.seedMaxChars, seedMax > 0 {
                dict["seedMaxChars"] = seedMax
            }
            scPayload = dict
        }
        do {
            let hasLegacyOverride = !(hub.settings?.defaultModels?[defaultHarness] ?? "").trimmingCharacters(in: .whitespaces).isEmpty
            let patch: [String: String]? = (defaultTouched || defaultHarnessTouched) && hasLegacyOverride
                ? [defaultHarness: ""]
                : nil
            try await hub.saveModelsSettings(
                changed: settingsChanged,
                defaultHarness: defaultHarness,
                defaultPermissionMode: defaultPermMode,
                defaultModel: defaultModel.trimmingCharacters(in: .whitespaces),
                defaultModelsPatch: patch,
                sessionContext: scPayload,
                botUpdates: botUpdates
            )
            defaultHarnessTouched = false
            defaultPermModeTouched = false
            defaultTouched = false
            scTouched = false
            touchedBots = []
            drafts = [:]
            sync()
            router.settingsDirty = false
            saved = hub.t("settingsSaved")
            return true
        } catch {
            self.error = errText(error, hub.t("saveFailed"))
            return false
        }
    }

    func preloadAllModels(force: Bool) async {
        let ids = installedHarnesses.map(\.id)
        await withTaskGroup(of: Void.self) { group in
            for id in ids {
                group.addTask { @MainActor in
                    _ = try? await hub.loadModels(id, force: force)
                }
            }
        }
    }

    func run(_ key: String, _ fail: String, _ op: @escaping () async throws -> String?) {
        error = ""
        saved = ""
        busy = key
        Task {
            do {
                if let msg = try await op() { saved = msg }
            } catch {
                self.error = errText(error, hub.t(fail))
            }
            busy = ""
        }
    }
}
