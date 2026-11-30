import SwiftUI

struct SettingsContextTab: View {
    @Environment(HubStore.self) var hub
    @Environment(Router.self) private var router
    @Environment(\.palette) var p

    @Binding var error: String
    @Binding var saved: String
    @Binding var confirm: ConfirmItem?

    @State private var scAutoRotate = false
    @State private var scShowContextStats = false
    @State private var scRecentMessages = "16"
    @State private var scMinRotateTokens = "24000"
    @State private var scSeedMaxChars = "28000"
    @State private var scFallbackTtlSec = "300"
    @State private var scTouched = false

    @State var probeHarness = ""
    @State var probeProvider = ""
    @State var probeModel = ""
    @State var busy = ""

    var harnesses: [HarnessInfo] { settingsHarnessList(from: hub) }
    var installedHarnesses: [HarnessInfo] { installedHarnessList(from: hub) }

    private var baseDefaultHarness: String {
        if let dh = hub.settings?.defaultHarness, !dh.isEmpty { return dh }
        return installedHarnesses.first?.id ?? ""
    }

    private var baseScAutoRotate: Bool {
        hub.settings?.sessionContext?.autoRotate ?? false
    }

    private var baseScShowContextStats: Bool {
        hub.settings?.sessionContext?.showContextStats ?? false
    }

    private var baseScRecentMessages: Int {
        hub.settings?.sessionContext?.recentMessages ?? 16
    }

    private var baseScMinRotateTokens: Int {
        hub.settings?.sessionContext?.minRotateTokens ?? 24000
    }

    private var baseScSeedMaxChars: Int {
        hub.settings?.sessionContext?.seedMaxChars ?? 28000
    }

    private var baseScFallbackTtlSec: Int {
        hub.settings?.sessionContext?.fallbackTtlSec ?? 300
    }

    private var dirty: Bool {
        guard hub.settings != nil, scTouched else { return false }
        return scAutoRotate != baseScAutoRotate
            || scShowContextStats != baseScShowContextStats
            || scRecentMessages.trimmingCharacters(in: .whitespacesAndNewlines) != "\(baseScRecentMessages)"
            || scMinRotateTokens.trimmingCharacters(in: .whitespacesAndNewlines) != "\(baseScMinRotateTokens)"
            || scSeedMaxChars.trimmingCharacters(in: .whitespacesAndNewlines) != "\(baseScSeedMaxChars)"
            || scFallbackTtlSec.trimmingCharacters(in: .whitespacesAndNewlines) != "\(baseScFallbackTtlSec)"
    }

    var body: some View {
        contextStatsSection
        sessionContextSection
        cacheWindowsSection
            .task(id: hub.isConnected) {
                guard hub.isConnected else { return }
                _ = try? await hub.loadSettings()
                _ = try? await hub.loadContextStats()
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
                router.settingsDirty = false
                router.settingsSaveAction = nil
                router.settingsDiscardAction = nil
            }
            .onChange(of: dirty) { _, v in
                router.settingsDirty = v
                if v { registerHandlers() }
            }
            .onChange(of: hub.settings?.sessionContext) { _, _ in sync() }
            .onChange(of: hub.settings?.defaultHarness) { _, _ in sync() }
            .onChange(of: hub.settings?.harnesses) { _, _ in sync() }
    }

    // MARK: Card - Session Context Rotation

    private var sessionContextSection: some View {
        Section {
            Toggle(hub.t("sessionContextAutoRotate"), isOn: scBinding($scAutoRotate))
            Toggle(hub.t("sessionContextShowStats"), isOn: scBinding($scShowContextStats))

            HubFormField(label: hub.t("sessionContextRecentMessages")) {
                TextField(
                    hub.t("sessionContextRecentMessages"),
                    text: scBinding($scRecentMessages),
                    prompt: Text(hub.t("sessionContextRecentMessagesPh"))
                )
                .monoInput()
                .numberPadKeyboard()
                .hubInputField()
            }

            HubFormField(label: hub.t("sessionContextMinRotateTokens")) {
                TextField(
                    hub.t("sessionContextMinRotateTokens"),
                    text: scBinding($scMinRotateTokens),
                    prompt: Text(hub.t("sessionContextMinRotateTokensPh"))
                )
                .monoInput()
                .numberPadKeyboard()
                .hubInputField()
            }

            HubFormField(label: hub.t("sessionSeedMaxChars")) {
                TextField(
                    hub.t("sessionSeedMaxChars"),
                    text: scBinding($scSeedMaxChars),
                    prompt: Text("28000")
                )
                .monoInput()
                .numberPadKeyboard()
                .hubInputField()
            }

            HubFormField(label: hub.t("sessionContextFallbackTtl")) {
                TextField(
                    hub.t("sessionContextFallbackTtl"),
                    text: scBinding($scFallbackTtlSec),
                    prompt: Text(hub.t("sessionContextFallbackTtlPh"))
                )
                .monoInput()
                .numberPadKeyboard()
                .hubInputField()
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
        if !scTouched {
            scAutoRotate = baseScAutoRotate
            scShowContextStats = baseScShowContextStats
            scRecentMessages = "\(baseScRecentMessages)"
            scMinRotateTokens = "\(baseScMinRotateTokens)"
            scSeedMaxChars = "\(baseScSeedMaxChars)"
            scFallbackTtlSec = "\(baseScFallbackTtlSec)"
        }
        if probeHarness.isEmpty {
            probeHarness = baseDefaultHarness.isEmpty ? (installedHarnesses.first?.id ?? "") : baseDefaultHarness
        }
    }

    private func registerHandlers() {
        router.settingsDirty = dirty
        router.settingsSaveAction = { await saveAll() }
        router.settingsDiscardAction = {
            scTouched = false
            sync()
        }
    }

    private func saveAll() async -> Bool {
        error = ""
        saved = ""
        let rmStr = scRecentMessages.trimmingCharacters(in: .whitespacesAndNewlines)
        let mtStr = scMinRotateTokens.trimmingCharacters(in: .whitespacesAndNewlines)
        let smStr = scSeedMaxChars.trimmingCharacters(in: .whitespacesAndNewlines)
        let ttlStr = scFallbackTtlSec.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let rm = rmStr.isEmpty ? baseScRecentMessages : Int(rmStr), rm >= 0,
              let mt = mtStr.isEmpty ? baseScMinRotateTokens : Int(mtStr), mt >= 0,
              let sm = smStr.isEmpty ? baseScSeedMaxChars : Int(smStr), sm >= 0,
              let ttl = ttlStr.isEmpty ? baseScFallbackTtlSec : Int(ttlStr), ttl >= 0 else {
            self.error = hub.t("sessionContextInvalidNumber")
            return false
        }
        let payload: [String: Any] = [
            "autoRotate": scAutoRotate,
            "showContextStats": scShowContextStats,
            "recentMessages": min(100, rm),
            "minRotateTokens": mt,
            "seedMaxChars": sm,
            "fallbackTtlSec": ttl,
        ]
        do {
            try await hub.saveSessionContext(payload)
            scTouched = false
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
