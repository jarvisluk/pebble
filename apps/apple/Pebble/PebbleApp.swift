import SwiftUI

@main
struct PebbleApp: App {
    #if os(iOS)
    @UIApplicationDelegateAdaptor(AppDelegate.self) private var appDelegate
    @State private var hub = HubStore()
    @State private var router = Router()

    var body: some Scene {
        WindowGroup {
            RootView()
                .hubTrackWindowVisibility()
                .hubApplyTheme(hub.themePref)
                .environment(hub)
                .environment(router)
        }
    }
    #elseif os(macOS)
    private let regressionConfig: RegressionLaunchConfig?
    @NSApplicationDelegateAdaptor(MacAppDelegate.self) private var appDelegate
    @State private var hub: HubStore
    @State private var host = DesktopHostManager.shared
    @State private var router: Router

    init() {
        let reg = RegressionLaunchConfig.fromProcessEnvironment()
        self.regressionConfig = reg
        let initialTheme = reg?.initialRoute?.theme ?? reg?.theme
        let initialLang = reg?.initialRoute?.lang ?? reg?.lang
        _hub = State(initialValue: HubStore(
            autoConnect: false,
            ephemeralPrefs: reg != nil,
            initialThemePref: initialTheme,
            initialLangPref: initialLang
        ))
        let r = Router()
        if let initialRoute = reg?.initialRoute {
            r.pendingDeepLink = initialRoute
        }
        _router = State(initialValue: r)
    }

    var body: some Scene {
        WindowGroup("Pebble", id: "main") {
            MacWindowRootView(appDelegate: appDelegate, regressionConfig: regressionConfig)
                .frame(minWidth: 760, minHeight: 540)
                .environment(hub)
                .environment(host)
                .environment(router)
                .handlesExternalEvents(preferring: ["*"], allowing: ["*"])
        }
        .defaultSize(width: 1220, height: 780)
        .commands {
            CommandGroup(replacing: .appSettings) {
                Button(hub.t("settings")) {
                    NotificationCenter.default.post(name: .hubOpenSettings, object: nil)
                }
                .keyboardShortcut(",", modifiers: .command)
            }
            CommandGroup(after: .newItem) {
                Button(hub.t("newBot")) {
                    NotificationCenter.default.post(name: .hubNewBot, object: nil)
                }
                .keyboardShortcut("n", modifiers: .command)

                Button(hub.t("searchBot")) {
                    NotificationCenter.default.post(name: .hubFocusSearch, object: nil)
                }
                .keyboardShortcut("k", modifiers: .command)
            }
        }

        MenuBarExtra {
            MacMenuBarContent()
                .environment(hub)
                .environment(host)
        } label: {
            MacMenuBarLabel(appDelegate: appDelegate)
        }
    }
    #endif
}

#if os(macOS)
private struct MacMenuBarLabel: View {
    var appDelegate: MacAppDelegate
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        Label("Pebble", image: "MenuBarIcon")
            .onAppear {
                appDelegate.onReopenWindow = {
                    openWindow(id: "main")
                }
                DispatchQueue.main.asyncAfter(deadline: .now() + 0.15) {
                    let hasMain = NSApp.windows.contains { $0.canBecomeMain && $0.isVisible }
                    if !hasMain {
                        openWindow(id: "main")
                    }
                }
            }
    }
}
private struct MacWindowRootView: View {
    @Environment(HubStore.self) private var hub
    @Environment(DesktopHostManager.self) private var host
    @Environment(Router.self) private var router
    @Environment(\.openWindow) private var openWindow

    var appDelegate: MacAppDelegate
    var regressionConfig: RegressionLaunchConfig? = nil
    @State private var showMacPermsUnbox = false
    @State private var checkingMacPerms = false
    @State private var pendingRemoteConnect: (link: String, token: String)? = nil

    private var skipMacPermsUnbox: Bool {
        ProcessInfo.processInfo.environment["PEBBLE_E2E_SKIP_UNBOX"] == "1"
    }

    private var isRegressionMode: Bool {
        regressionConfig != nil
    }

    private var showSetup: Bool {
        if isRegressionMode { return false }
        return !host.ready || host.snapshot.mode.isEmpty || host.snapshot.activeUrl.isEmpty
    }

    private func checkAndShowMacPermsUnbox() async {
        guard !isRegressionMode, !skipMacPermsUnbox, !checkingMacPerms, !showMacPermsUnbox, !PermissionsManager.shared.unboxDone else { return }
        checkingMacPerms = true
        defer { checkingMacPerms = false }
        await PermissionsManager.shared.refresh()
        if PermissionsManager.shared.hasUngrantedCore {
            showMacPermsUnbox = true
        } else {
            PermissionsManager.shared.markUnboxDone()
        }
    }

    private var endpointTaskId: String {
        if let reg = regressionConfig {
            return "regression|\(reg.url)|\(reg.token)"
        }
        return "\(host.snapshot.mode)|\(host.snapshot.activeUrl)|\(host.snapshot.activeToken)"
    }

    private func handleMacDeepLink(_ url: URL) {
        handleAppDeepLink(
            url,
            hub: hub,
            router: router,
            compact: false,
            canNavigate: !showSetup && !showMacPermsUnbox,
            regressionConfig: regressionConfig
        )
    }

    var body: some View {
        let effectiveDark = PlatformAppearance.shared.resolvedDark(themePref: hub.themePref)
        let effectivePalette = Palette(dark: effectiveDark)
        Group {
            if showSetup {
                MacSetupView()
            } else if showMacPermsUnbox {
                UnboxPermissionsView(onDone: { showMacPermsUnbox = false })
            } else {
                RootView()
            }
        }
        .environment(\.palette, effectivePalette)
        .tint(effectivePalette.accent)
        .font(.system(size: AppFont.body))
        .environment(\.colorScheme, effectiveDark ? .dark : .light)
        .hubApplyTheme(hub.themePref)
        .hubTrackWindowVisibility()
        .macSeamlessWindowToolbar()
        .deepLinkConfirmationAlerts(active: router.sheet == nil)
        .onAppear {
            appDelegate.onReopenWindow = {
                openWindow(id: "main")
            }
            router.onMacConfirmedConnect = { link, token in
                if host.ready {
                    Task { await host.startRemote(link: link, token: token) }
                } else {
                    pendingRemoteConnect = (link: link, token: token)
                }
            }
            if let envBot = ProcessInfo.processInfo.environment["PEBBLE_E2E_BOT_ID"]?
                .trimmingCharacters(in: .whitespacesAndNewlines),
               !envBot.isEmpty {
                router.queueOpenBot(envBot)
            }
            PushManager.shared.onDeepLink = { url in
                handleMacDeepLink(url)
            }
            if !isRegressionMode {
                host.startDaemonIfNeeded()
            }
        }
        .onOpenURL { url in
            handleMacDeepLink(url)
        }
        .onChange(of: host.ready) { _, ready in
            if ready && !isRegressionMode {
                Task { await PermissionsManager.shared.refresh() }
                if let pending = pendingRemoteConnect {
                    pendingRemoteConnect = nil
                    Task { await host.startRemote(link: pending.link, token: pending.token) }
                }
            }
        }
        .onChange(of: showSetup) { wasSetup, isSetup in
            if isSetup {
                showMacPermsUnbox = false
            } else if !isRegressionMode && !skipMacPermsUnbox && wasSetup && !PermissionsManager.shared.unboxDone {
                Task { await checkAndShowMacPermsUnbox() }
            }
        }
        .onChange(of: hub.settings?.onboarding?.needsSetup) { _, needs in
            if needs == true && !isRegressionMode && !skipMacPermsUnbox && !showSetup && !PermissionsManager.shared.unboxDone {
                Task { await checkAndShowMacPermsUnbox() }
            }
        }
        .onReceive(NotificationCenter.default.publisher(for: .hubOpenUnboxPermissions)) { _ in
            if !isRegressionMode && !showSetup {
                showMacPermsUnbox = true
            }
        }
        .task(id: endpointTaskId) {
            if let reg = regressionConfig {
                await hub.connectManagedEndpoint(
                    url: reg.url,
                    token: reg.token,
                    isRemote: false
                )
                return
            }
            let snap = host.snapshot
            if !snap.mode.isEmpty && !snap.activeUrl.isEmpty {
                await hub.connectManagedEndpoint(
                    url: snap.activeUrl,
                    token: snap.activeToken,
                    isRemote: snap.mode == "remote"
                )
            } else {
                hub.disconnectManagedEndpoint()
                router.closeBot()
                router.desktop = nil
                router.sheet = nil
            }
        }
        .onReceive(NotificationCenter.default.publisher(for: .hubOpenSettings)) { _ in
            if !showSetup && !showMacPermsUnbox {
                router.openSettings(compact: false)
            }
        }
        .onReceive(NotificationCenter.default.publisher(for: .hubNewBot)) { _ in
            if !showSetup && !showMacPermsUnbox && hub.isConnected {
                router.sheet = .createBot
            }
        }
    }
}

private struct MacMenuBarContent: View {
    @Environment(HubStore.self) private var hub
    @Environment(DesktopHostManager.self) private var host
    @Environment(\.openWindow) private var openWindow

    var body: some View {
        Button(hub.t("macOpenApp")) {
            NSApp.activate(ignoringOtherApps: true)
            openWindow(id: "main")
        }
        Button(hub.t("macSwitchMode")) {
            Task {
                await host.resetMode()
                NSApp.activate(ignoringOtherApps: true)
                openWindow(id: "main")
            }
        }
        if !host.snapshot.dataDir.isEmpty {
            Button(hub.t("macOpenDataDir")) {
                host.openDataDir()
            }
        }
        if host.snapshot.mode == "remote" {
            Divider()
            Toggle(hub.t("macAllowNode"), isOn: Binding(
                get: { host.snapshot.allowNode },
                set: { next in Task { await host.setLocalNode(enabled: next) } }
            ))
        }
        if host.snapshot.canFailover {
            Button(hub.t("macFailover")) {
                Task { await host.failoverToLocal() }
            }
        }
        if host.snapshot.canFailback {
            Button(hub.t("macFailback")) {
                Task { await host.failbackToRemote() }
            }
        }
        Divider()
        Button(hub.t("macQuit")) {
            host.shutdown()
            NSApp.terminate(nil)
        }
    }
}
#endif

enum SheetRoute: Identifiable, Equatable {
    case connect(scan: Bool)
    case createBot
    case botInfo(String)

    var id: String {
        switch self {
        case let .connect(scan): return "connect-\(scan)"
        case .createBot: return "create"
        case let .botInfo(botId): return "botInfo-\(botId)"
        }
    }
}

enum SettingsGroup: String, CaseIterable, Identifiable {
    case app
    case host

    var id: String { rawValue }

    var titleKey: String {
        switch self {
        case .app: return "settingsGroupApp"
        case .host: return "settingsGroupHost"
        }
    }

    var tabs: [SettingsTab] {
        switch self {
        case .app: return [.general]
        case .host: return [.models, .context, .memory, .desktop, .remote]
        }
    }
}

enum SettingsTab: String, CaseIterable, Identifiable, Hashable {
    case general
    case models
    case context
    case memory
    case desktop
    case remote

    var id: String { rawValue }

    var group: SettingsGroup {
        switch self {
        case .general: return .app
        case .models, .context, .memory, .desktop, .remote: return .host
        }
    }

    var titleKey: String {
        switch self {
        case .general: return "tabGeneral"
        case .models: return "tabModels"
        case .context: return "tabContext"
        case .memory: return "tabMemory"
        case .desktop: return "tabDesktop"
        case .remote: return "tabRemote"
        }
    }

    var icon: String {
        switch self {
        case .general: return "gearshape"
        case .models: return "cpu"
        case .context: return "square.stack.3d.up"
        case .memory: return "brain"
        case .desktop: return "display"
        case .remote: return "network"
        }
    }
}

struct DesktopPresentation: Identifiable, Equatable {
    let id = UUID()
    var target: String
    var botId: String? = nil
}

@MainActor
@Observable
final class Router {
    var selected: String?
    var pendingBotId: String? = nil
    var preferredColumn: NavigationSplitViewColumn = .sidebar
    var sheet: SheetRoute?
    var detailOpen = false
    var desktop: DesktopPresentation?
    var botStages: [String: BotStageState] = [:]
    var inSettings = false
    var settingsTab: SettingsTab? = nil
    var settingsDirty = false
    var settingsSaving = false
    var requestLeaveSettings = false
    var pendingSettingsTab: SettingsTab? = nil
    @ObservationIgnored private var settingsHandlerOwner: SettingsTab? = nil
    var pendingDeepLink: DeepLinkRoute? = nil
    var pendingConnectConfirm: PendingDeepLinkConnect? = nil
    var pendingInterruptConfirm: PendingDeepLinkInterrupt? = nil
    @ObservationIgnored var onMacConfirmedConnect: ((String, String) -> Void)? = nil
    @ObservationIgnored var deepLinkRouteSeq = 0
    @ObservationIgnored var settingsSaveAction: (() async -> Bool)? = nil
    @ObservationIgnored var settingsDiscardAction: (() -> Void)? = nil

    func queueOpenBot(_ id: String) {
        let trimmed = id.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        pendingBotId = trimmed
    }

    func consumePendingBotIfAvailable(bots: [BotStatus]) {
        guard let target = pendingBotId, !target.isEmpty else { return }
        guard bots.contains(where: { $0.id == target }) else { return }
        pendingBotId = nil
        openBot(target)
    }

    func openBot(_ id: String) {
        if pendingBotId == id { pendingBotId = nil }
        if case .botInfo = sheet { sheet = nil }
        leaveSettings()
        selected = id
        preferredColumn = .detail
        if desktop != nil {
            if desktop?.botId != id {
                desktop?.botId = id
            }
            clearUnreadLatestStage(botId: id)
        }
    }

    func closeBot() {
        detailOpen = false
        selected = nil
        preferredColumn = .sidebar
    }

    func openSettings(compact: Bool) {
        desktop = nil
        if compact {
            detailOpen = false
            inSettings = true
            settingsTab = nil
            preferredColumn = .sidebar
        } else {
            detailOpen = false
            inSettings = true
            if settingsTab == nil {
                settingsTab = .general
            }
            preferredColumn = .sidebar
        }
    }

    func selectSettingsTab(_ tab: SettingsTab) {
        if settingsTab == tab || settingsSaving { return }
        if settingsDirty {
            pendingSettingsTab = tab
        } else {
            settingsTab = tab
        }
    }

    func registerSettingsHandlers(
        for tab: SettingsTab,
        dirty: Bool,
        save: @escaping () async -> Bool,
        discard: @escaping () -> Void
    ) {
        settingsHandlerOwner = tab
        settingsDirty = dirty
        settingsSaveAction = save
        settingsDiscardAction = discard
    }

    func updateSettingsDirty(for tab: SettingsTab, dirty: Bool) {
        guard settingsHandlerOwner == nil || settingsHandlerOwner == tab else { return }
        settingsHandlerOwner = tab
        settingsDirty = dirty
    }

    func clearSettingsHandlers(for tab: SettingsTab) {
        guard settingsHandlerOwner == tab else { return }
        clearSettingsDirty()
    }

    func clearSettingsDirty() {
        settingsDirty = false
        settingsSaving = false
        requestLeaveSettings = false
        pendingSettingsTab = nil
        settingsHandlerOwner = nil
        settingsSaveAction = nil
        settingsDiscardAction = nil
    }

    func requestSettingsBack(fallback: (() -> Void)? = nil) {
        if settingsSaving { return }
        if settingsDirty {
            requestLeaveSettings = true
        } else if let fallback {
            fallback()
        } else {
            leaveSettings()
        }
    }

    func requestExitSettings() {
        requestSettingsBack()
    }

    func leaveSettings() {
        inSettings = false
        clearSettingsDirty()
        preferredColumn = selected == nil ? .sidebar : .detail
    }

    func hasUnreadLatestStage(_ botId: String) -> Bool {
        guard let id = botStages[botId]?.unreadLatestStageId else { return false }
        return !id.isEmpty
    }

    func clearUnreadLatestStage(botId: String) {
        guard var st = botStages[botId], st.unreadLatestStageId != nil else { return }
        st.unreadLatestStageId = nil
        botStages[botId] = st
    }

    func selectStageTab(botId: String, tabId: String, newTabTitle: String) {
        var st = StageStateOps.ensureNonEmpty(botStages[botId] ?? BotStageState(), newTabTitle: newTabTitle)
        st.activeTabId = tabId
        st.unreadLatestStageId = nil
        botStages[botId] = st
    }

    func closeStageTab(botId: String, tabId: String, newTabTitle: String) {
        let cur = botStages[botId] ?? BotStageState()
        botStages[botId] = StageStateOps.close(cur, tabId: tabId, newTabTitle: newTabTitle)
    }

    func stripFileTabs(newTabTitle: String) {
        for (bid, st) in botStages {
            let filtered = st.tabs.filter { $0.kind != .files && $0.kind != .file }
            if filtered.count != st.tabs.count {
                var next = st
                next.tabs = filtered
                botStages[bid] = StageStateOps.ensureNonEmpty(next, newTabTitle: newTabTitle)
            }
        }
    }

    func ensureStageTab(botId: String, newTabTitle: String) {
        let bid = botId.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !bid.isEmpty else { return }
        if botStages[bid]?.tabs.isEmpty ?? true {
            botStages[bid] = StageStateOps.ensureNonEmpty(botStages[bid] ?? BotStageState(), newTabTitle: newTabTitle)
        }
    }

    func openStage(botId: String?, tab: StageTab, replaceNew: Bool = false) {
        let bid = (botId ?? selected ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        sheet = nil
        leaveSettings()
        detailOpen = false
        if !bid.isEmpty {
            var cur = botStages[bid] ?? BotStageState()
            cur = replaceNew ? StageStateOps.replaceNewOrOpen(cur, tab: tab) : StageStateOps.upsert(cur, tab: tab, activate: true)
            cur.unreadLatestStageId = nil
            botStages[bid] = cur
            if selected != bid {
                openBot(bid)
            }
        }
        let target = (tab.kind == .desktop ? (tab.target ?? "local") : "local")
        let presBotId = bid.isEmpty ? nil : bid
        if desktop == nil {
            desktop = DesktopPresentation(target: target, botId: presBotId)
        } else {
            if desktop?.botId != presBotId {
                desktop?.botId = presBotId
            }
            if tab.kind == .desktop, desktop?.target != target {
                desktop?.target = target
            }
        }
    }

    func openStage(botId: String?, ref: StageRef) {
        let tab = StageStateOps.tab(
            from: ref,
            botId: botId,
            filesTitle: L.t("stageFilesTab"),
            desktopTitle: L.t("stageDesktopTab"),
            newTabTitle: L.t("stageNewTab")
        )
        openStage(botId: botId, tab: tab, replaceNew: false)
    }

    func openLatestStage(botId: String, latestStage: StageRef?) {
        if let latestStage {
            openStage(botId: botId, ref: latestStage)
            return
        }
        if let existing = botStages[botId], !existing.tabs.isEmpty {
            clearUnreadLatestStage(botId: botId)
            sheet = nil
            leaveSettings()
            detailOpen = false
            let target = existing.activeTab?.target ?? "local"
            if desktop == nil {
                desktop = DesktopPresentation(target: target, botId: botId)
            } else {
                if desktop?.botId != botId {
                    desktop?.botId = botId
                }
                if !target.isEmpty, desktop?.target != target {
                    desktop?.target = target
                }
            }
            return
        }
        openStage(botId: botId, tab: StageStateOps.newTab(title: L.t("stageNewTab")), replaceNew: false)
    }

    func openDesktop(_ target: String = "local", botId: String? = nil) {
        let resolved = target.trimmingCharacters(in: .whitespacesAndNewlines)
        let dest = resolved.isEmpty ? "local" : resolved
        let tab = StageStateOps.desktopTab(target: dest, title: L.t("stageDesktopTab"))
        openStage(botId: botId ?? selected, tab: tab, replaceNew: false)
    }

    func openFiles(botId: String, path: String? = nil) {
        let clean = (path ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let tab = clean.isEmpty
            ? StageStateOps.filesTab(title: L.t("stageFilesTab"))
            : StageStateOps.fileTab(path: clean)
        openStage(botId: botId, tab: tab, replaceNew: false)
    }

    func openTask(botId: String, task: BotTask, replaceNew: Bool = false) {
        let tab = StageStateOps.taskTab(task: task)
        openStage(botId: botId, tab: tab, replaceNew: replaceNew)
    }

    func openTask(botId: String, taskId: String, title: String? = nil, replaceNew: Bool = false) {
        let tab = StageStateOps.taskTab(taskId: taskId, title: title, botId: botId, defaultTitle: L.t("stageTaskTab"))
        openStage(botId: botId, tab: tab, replaceNew: replaceNew)
    }

    func openRipple(botId: String, ripple: Ripple, replaceNew: Bool = false) {
        let tab = StageStateOps.rippleTab(ripple: ripple)
        openStage(botId: botId, tab: tab, replaceNew: replaceNew)
    }

    func openRipple(botId: String, rippleId: String, title: String? = nil, replaceNew: Bool = false) {
        let tab = StageStateOps.rippleTab(rippleId: rippleId, title: title, botId: botId, defaultTitle: L.t("stageRippleTab"))
        openStage(botId: botId, tab: tab, replaceNew: replaceNew)
    }

    func handleStageOpen(_ ev: StageOpenEvent) {
        let targetBot = (ev.botId ?? selected ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        guard !targetBot.isEmpty else { return }
        let tab = StageStateOps.tab(
            from: ev,
            filesTitle: L.t("stageFilesTab"),
            desktopTitle: L.t("stageDesktopTab"),
            newTabTitle: L.t("stageNewTab")
        )
        let alreadyInStageForBot = desktop != nil && (desktop?.botId == targetBot || selected == targetBot)
        let shouldAutoActivate = alreadyInStageForBot || (ev.autoOpen == true)

        var cur = botStages[targetBot] ?? BotStageState()
        cur = StageStateOps.upsert(cur, tab: tab, activate: shouldAutoActivate || cur.activeTabId.isEmpty)
        cur.unreadLatestStageId = shouldAutoActivate ? nil : (ev.id ?? tab.id)
        botStages[targetBot] = cur

        if ev.autoOpen == true && !alreadyInStageForBot {
            openStage(botId: targetBot, tab: tab, replaceNew: false)
        }
    }

    func closeStage() {
        withAnimation(.easeInOut(duration: 0.22)) {
            desktop = nil
        }
    }
}

#if os(iOS)
private final class PendingInterruptDarwinObserver {
    static let shared = PendingInterruptDarwinObserver()
    private var started = false

    private init() {}

    func start() {
        guard !started else { return }
        started = true
        let center = CFNotificationCenterGetDarwinNotifyCenter()
        CFNotificationCenterAddObserver(
            center,
            Unmanaged.passUnretained(self).toOpaque(),
            { _, _, _, _, _ in
                DispatchQueue.main.async {
                    NotificationCenter.default.post(
                        name: PebbleSharedStore.pendingInterruptNotification,
                        object: nil
                    )
                }
            },
            PebbleSharedStore.pendingInterruptDarwinName as CFString,
            nil,
            .deliverImmediately
        )
    }
}
#endif

struct RootView: View {
    @Environment(HubStore.self) private var hub
    @Environment(Router.self) private var router
    @Environment(\.horizontalSizeClass) private var hsc
    @Environment(\.scenePhase) private var phase
    @Environment(\.hubWindowVisible) private var windowVisible
    @State private var resumingFromBackground = false

    private var showGate: Bool {
        if hub.managedMode {
            return hub.connState == .unauthorized || (hub.connState == .error && hub.bots.isEmpty)
        }
        return hub.activeServer == nil
            || hub.connState == .unauthorized
            || (hub.connState == .error && hub.bots.isEmpty)
            || (hub.connState == .connecting && hub.bots.isEmpty)
    }

    var body: some View {
        let dark = PlatformAppearance.shared.resolvedDark(themePref: hub.themePref)
        let palette = Palette(dark: dark)
        let resolvedScheme: ColorScheme = dark ? .dark : .light
        #if os(macOS)
        let compact = false
        let macStage = true
        #else
        let compact = hsc == .compact
        let macStage = false
        #endif
        @Bindable var r = router
        Group {
            if showGate {
                #if os(macOS)
                VStack(spacing: 14) {
                    StatusText(text: hub.connError.isEmpty ? hub.t("connFailed") : hub.connError)
                    HStack(spacing: 10) {
                        Button(hub.t("retry")) {
                            Task { await hub.reconnect() }
                        }
                        .buttonStyle(.borderedProminent)
                        Button(hub.t("macSwitchMode")) {
                            Task { await DesktopHostManager.shared.resetMode() }
                        }
                        .buttonStyle(.bordered)
                    }
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .background(palette.page)
                #else
                ConnectView(startScan: false, isGate: true)
                #endif
            } else if macStage, let pres = router.desktop {
                DesktopView(
                    initialTarget: pres.target,
                    initialBotId: pres.botId ?? router.selected,
                    onClose: { router.closeStage() }
                )
                .id(pres.id)
                .transition(.opacity)
            } else {
                NavigationSplitView(preferredCompactColumn: $r.preferredColumn) {
                    Group {
                        if router.inSettings && !compact {
                            SettingsSidebarView(compact: compact)
                        } else {
                            BotListView(compact: compact)
                        }
                    }
                    .navigationSplitViewColumnWidth(min: 260, ideal: 300, max: 400)
                } detail: {
                    NavigationStack {
                        if router.inSettings && !compact {
                            SettingsView(tab: router.settingsTab ?? .general)
                        } else if let id = router.selected, hub.bots.contains(where: { $0.id == id }) {
                            ChatView(botId: id)
                                .id(id)
                                .transition(.opacity)
                        } else {
                            VStack(spacing: 8) {
                                Image(systemName: "bubble.left.and.bubble.right")
                                    .font(.system(size: 28))
                                    .foregroundStyle(palette.mute)
                                Text(hub.isConnected ? hub.t("selectBotHint") : hub.t("connectHost"))
                                    .font(.system(size: AppFont.title, weight: .semibold))
                                    .foregroundStyle(palette.text)
                                    .multilineTextAlignment(.center)
                            }
                            .padding(24)
                            .frame(maxWidth: .infinity, maxHeight: .infinity)
                            .background(palette.page.ignoresSafeArea())
                            .navigationTitle("")
                            .inlineNavTitle()
                        }
                    }
                    .animation(.easeInOut(duration: 0.2), value: router.selected)
                }
                .hubSplitInspector(isPresented: $r.detailOpen) {
                    Group {
                        if r.detailOpen, let id = router.selected, hub.bots.contains(where: { $0.id == id }) {
                            BotDetailView(botId: id, isPresented: $r.detailOpen)
                                .id(id)
                        } else {
                            Color.clear
                        }
                    }
                    .inspectorColumnWidth(min: 320, ideal: 360, max: 440)
                    .overlay(alignment: .leading) {
                        Rectangle()
                            .fill(platformSeparatorColor)
                            .frame(width: 0.5)
                            .ignoresSafeArea()
                    }
                    .environment(\.palette, palette)
                    .environment(\.hubCompact, compact)
                    .environment(\.hubWindowVisible, windowVisible)
                    .environment(router)
                    .environment(hub)
                    .tint(palette.accent)
                    .buttonBorderShape(.capsule)
                    .font(.system(size: AppFont.body))
                    .environment(\.colorScheme, resolvedScheme)
                }
            }
        }
        .tint(palette.accent)
        .buttonBorderShape(.capsule)
        .font(.system(size: AppFont.body))
        .environment(\.palette, palette)
        .environment(\.hubCompact, compact)
        .environment(\.colorScheme, resolvedScheme)
        .sheet(item: $r.sheet) { route in
            SheetHost(route: route)
                .deepLinkConfirmationAlerts(
                    active: DeepLinkRoute.shouldPresentConfirmationOnSheet(
                        macStage: macStage,
                        hasDesktop: router.desktop != nil
                    )
                )
                .environment(\.palette, palette)
                .environment(\.hubCompact, compact)
                .environment(\.hubWindowVisible, windowVisible)
                .environment(router)
                .environment(hub)
                .tint(palette.accent)
                .buttonBorderShape(.capsule)
                .font(.system(size: AppFont.body))
                .environment(\.colorScheme, resolvedScheme)
        }
        .onChange(of: router.selected) { _, id in
            if id == nil { router.detailOpen = false }
        }
        #if os(iOS)
        .deepLinkConfirmationAlerts(active: router.sheet == nil && router.desktop == nil)
        .fullScreenCover(item: $r.desktop) { pres in
            DesktopView(
                initialTarget: pres.target,
                initialBotId: pres.botId ?? router.selected
            )
            .deepLinkConfirmationAlerts(active: true)
            .environment(\.palette, palette)
            .environment(\.hubCompact, compact)
            .environment(\.hubWindowVisible, windowVisible)
            .environment(router)
            .environment(hub)
            .tint(palette.accent)
            .buttonBorderShape(.capsule)
            .environment(\.colorScheme, resolvedScheme)
        }
        #endif
        .onChange(of: hub.pendingStageOpen) { _, ev in
            guard let ev else { return }
            router.handleStageOpen(ev)
            hub.pendingStageOpen = nil
        }
        .onChange(of: showGate) { _, gate in
            if gate {
                router.sheet = nil
                router.desktop = nil
                router.closeBot()
            } else {
                applyPendingDeepLinkIfReady(compact: compact)
                if hub.connState == .connected {
                    router.consumePendingBotIfAvailable(bots: hub.bots)
                }
            }
        }
        .onChange(of: phase) { old, new in
            if new == .active {
                if old == .background {
                    resumingFromBackground = true
                    Task {
                        await hub.resume()
                        resumingFromBackground = false
                        #if os(iOS)
                        drainPendingIntentInterruptIfConnected()
                        #endif
                    }
                } else {
                    #if os(iOS)
                    drainPendingIntentInterruptIfConnected()
                    #endif
                }
            }
        }
        .onAppear {
            #if os(iOS)
            PendingInterruptDarwinObserver.shared.start()
            PushManager.shared.onDeepLink = { url in
                handleAppDeepLink(url, hub: hub, router: router, compact: compact)
            }
            drainPendingIntentInterruptIfConnected()
            #endif
            applyPendingDeepLinkIfReady(compact: compact)
            if hub.connState == .connected {
                router.consumePendingBotIfAvailable(bots: hub.bots)
            }
        }
        #if os(iOS)
        .onReceive(NotificationCenter.default.publisher(for: PebbleSharedStore.pendingInterruptNotification)) { _ in
            drainPendingIntentInterruptIfConnected()
        }
        .onOpenURL { url in
            handleAppDeepLink(url, hub: hub, router: router, compact: compact)
        }
        #endif
        .onChange(of: hub.bots.map(\.id)) { _, _ in
            if hub.connState == .connected {
                router.consumePendingBotIfAvailable(bots: hub.bots)
            }
        }
        .onChange(of: hub.connState) { _, st in
            applyPendingDeepLinkIfReady(compact: compact)
            if st == .connected {
                router.consumePendingBotIfAvailable(bots: hub.bots)
                #if os(iOS)
                drainPendingIntentInterruptIfConnected()
                #endif
            }
        }
        .onChange(of: router.pendingDeepLink) { _, _ in
            applyPendingDeepLinkIfReady(compact: compact)
        }
        .onChange(of: router.pendingBotId) { _, _ in
            if hub.connState == .connected {
                router.consumePendingBotIfAvailable(bots: hub.bots)
            }
        }
    }

    #if os(iOS)
    private func drainPendingIntentInterruptIfConnected() {
        guard hub.isConnected, !resumingFromBackground else { return }
        if let pendingBotId = PebbleSharedStore.consumePendingInterrupt() {
            Task { _ = try? await hub.interruptBot(pendingBotId) }
        }
    }
    #endif

    private func applyPendingDeepLinkIfReady(compact: Bool) {
        guard hub.isConnected, !showGate, let pending = router.pendingDeepLink else { return }
        router.pendingDeepLink = nil
        if let pendingInterrupt = DeepLinkRoute.pendingInterrupt(from: pending) {
            router.pendingInterruptConfirm = pendingInterrupt
            return
        }
        if let theme = pending.theme {
            hub.themePref = theme
        }
        if let lang = pending.lang {
            hub.langPref = lang
        }
        applyDeepLinkAction(pending.action, hub: hub, router: router, compact: compact)
    }
}

private struct DeepLinkConfirmationAlertsModifier: ViewModifier {
    @Environment(HubStore.self) private var hub
    @Environment(Router.self) private var router
    var active: Bool

    func body(content: Content) -> some View {
        let connectBinding = Binding<Bool>(
            get: { active && router.pendingConnectConfirm != nil },
            set: { presented in
                if !presented { router.pendingConnectConfirm = nil }
            }
        )
        let interruptBinding = Binding<Bool>(
            get: { active && router.pendingConnectConfirm == nil && router.pendingInterruptConfirm != nil },
            set: { presented in
                if !presented { router.pendingInterruptConfirm = nil }
            }
        )
        content
            .alert(hub.t("connectHost"), isPresented: connectBinding, presenting: router.pendingConnectConfirm) { pending in
                Button(hub.t("cancel"), role: .cancel) {
                    router.pendingConnectConfirm = nil
                }
                Button(hub.t("connect")) {
                    router.pendingConnectConfirm = nil
                    executeConfirmedConnect(pending)
                }
            } message: { pending in
                Text("\(hub.t("connAddr")): \(pending.displayTarget)")
            }
            .alert(hub.t("stopOutput"), isPresented: interruptBinding, presenting: router.pendingInterruptConfirm) { pending in
                Button(hub.t("cancel"), role: .cancel) {
                    router.pendingInterruptConfirm = nil
                }
                Button(hub.t("stopOutput"), role: .destructive) {
                    router.pendingInterruptConfirm = nil
                    executeConfirmedInterrupt(pending)
                }
            } message: { pending in
                let botName = hub.bots.first(where: { $0.id == pending.botId })?.displayName ?? pending.botId
                Text(botName)
            }
    }

    private func executeConfirmedConnect(_ pending: PendingDeepLinkConnect) {
        if let theme = pending.theme {
            hub.themePref = theme
        }
        if let lang = pending.lang {
            hub.langPref = lang
        }
        if let botId = pending.botId, !botId.isEmpty {
            router.queueOpenBot(botId)
        }
        #if os(iOS)
        if !normalizeAddress(pending.link).cleanAddress.isEmpty {
            hub.connState = .connecting
        }
        Task { try? await hub.addAndConnectServer(label: "", address: pending.link, token: pending.token) }
        #else
        if let handler = router.onMacConfirmedConnect {
            handler(pending.link, pending.token)
        } else {
            Task { await DesktopHostManager.shared.startRemote(link: pending.link, token: pending.token) }
        }
        #endif
    }

    private func executeConfirmedInterrupt(_ pending: PendingDeepLinkInterrupt) {
        if let theme = pending.theme {
            hub.themePref = theme
        }
        if let lang = pending.lang {
            hub.langPref = lang
        }
        Task { _ = try? await hub.interruptBot(pending.botId) }
    }
}

private extension View {
    func deepLinkConfirmationAlerts(active: Bool) -> some View {
        modifier(DeepLinkConfirmationAlertsModifier(active: active))
    }
}

@MainActor
private func handleAppDeepLink(
    _ url: URL,
    hub: HubStore,
    router: Router,
    compact: Bool,
    canNavigate: Bool = true,
    regressionConfig: RegressionLaunchConfig? = nil
) {
    guard let route = DeepLinkRoute.parse(url) else { return }

    switch DeepLinkRoute.decide(route, regressionConfig: regressionConfig) {
    case .reject:
        return
    case let .confirmConnect(pending):
        router.pendingDeepLink = nil
        router.pendingConnectConfirm = pending
        return
    case let .confirmInterrupt(pending):
        if hub.isConnected && canNavigate {
            router.pendingDeepLink = nil
            router.pendingInterruptConfirm = pending
        } else {
            router.pendingDeepLink = route
        }
        return
    case let .apply(approvedRoute):
        if let theme = approvedRoute.theme {
            hub.themePref = theme
        }
        if let lang = approvedRoute.lang {
            hub.langPref = lang
        }

        switch approvedRoute.action {
        case .appearance, .interrupt:
            return
        case let .connect(link, token, botId):
            // Only reachable when regressionConfig is active and link passed strict loopback validation.
            router.pendingDeepLink = nil
            if let botId, !botId.isEmpty {
                router.queueOpenBot(botId)
            }
            #if os(macOS)
            hub.connState = .connecting
            Task { await hub.connectManagedEndpoint(url: link, token: token ?? "", isRemote: false) }
            #else
            if !normalizeAddress(link).cleanAddress.isEmpty {
                hub.connState = .connecting
            }
            Task { try? await hub.addAndConnectServer(label: "", address: link, token: token ?? "") }
            #endif
            return
        default:
            break
        }

        if hub.isConnected && canNavigate {
            router.pendingDeepLink = nil
            applyDeepLinkAction(approvedRoute.action, hub: hub, router: router, compact: compact)
        } else {
            router.pendingDeepLink = approvedRoute
        }
    }
}

@MainActor
private func applyDeepLinkAction(
    _ action: DeepLinkAction,
    hub: HubStore,
    router: Router,
    compact: Bool
) {
    router.deepLinkRouteSeq += 1
    let routeSeq = router.deepLinkRouteSeq

    switch action {
    case .connect, .interrupt, .appearance:
        break
    case let .bot(botId, panel):
        switch panel {
        case .chat:
            if hub.bots.contains(where: { $0.id == botId }) {
                router.sheet = nil
                router.desktop = nil
                router.detailOpen = false
                router.openBot(botId)
            } else {
                router.queueOpenBot(botId)
            }
        case .detail:
            router.sheet = nil
            router.desktop = nil
            router.openBot(botId)
            router.detailOpen = true
        case .info:
            router.desktop = nil
            router.detailOpen = false
            router.openBot(botId)
            router.sheet = .botInfo(botId)
        case .files:
            router.openFiles(botId: botId)
        case .stage:
            let latest = hub.bots.first(where: { $0.id == botId })?.latestStage
            if router.selected != botId {
                router.openBot(botId)
            }
            router.openLatestStage(botId: botId, latestStage: latest)
        }
    case let .settings(tab):
        router.sheet = nil
        router.desktop = nil
        router.detailOpen = false
        router.clearSettingsDirty()
        let mappedTab = tab.flatMap { SettingsTab(rawValue: $0.rawValue) }
        if compact {
            let wasInSettings = router.inSettings
            router.openSettings(compact: true)
            if let mappedTab {
                if wasInSettings {
                    router.settingsTab = mappedTab
                } else {
                    Task { @MainActor in
                        try? await Task.sleep(for: .milliseconds(350))
                        guard router.deepLinkRouteSeq == routeSeq, router.inSettings else { return }
                        router.settingsTab = mappedTab
                    }
                }
            }
        } else {
            router.openSettings(compact: false)
            if let mappedTab {
                router.settingsTab = mappedTab
            }
        }
    case .closeSettings:
        router.leaveSettings()
    case .createBot:
        router.desktop = nil
        router.detailOpen = false
        router.leaveSettings()
        router.sheet = .createBot
    case let .desktop(target, botId):
        router.openDesktop(target, botId: botId)
    }
}

struct SheetHost: View {
    @Environment(\.palette) private var p
    var route: SheetRoute

    private var frameSize: (CGFloat, CGFloat) {
        switch route {
        case .createBot: return (520, 620)
        case .botInfo: return (520, 640)
        case .connect: return (480, 540)
        }
    }

    var body: some View {
        Group {
            switch route {
            case let .connect(scan): ConnectView(startScan: scan)
            case .createBot: CreateBotView()
            case let .botInfo(botId): BotInfoSheet(botId: botId)
            }
        }
        .hubSheetFrame(width: frameSize.0, height: frameSize.1)
        .background(p.page)
    }
}
