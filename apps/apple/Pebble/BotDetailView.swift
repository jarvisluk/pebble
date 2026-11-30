import SwiftUI

/// 右侧工作面板 Inspector：仅保留无外框电脑屏幕实时预览、定时任务（Routines）与任务记录。
struct BotDetailView: View {
    @Environment(HubStore.self) private var hub
    @Environment(Router.self) private var router
    @Environment(\.palette) private var p
    @Environment(\.hubCompact) private var compact
    @Environment(\.hubWindowVisible) private var windowVisible
    var botId: String
    @Binding var isPresented: Bool

    @State private var previewUseFrame = false
    @State private var previewFrameImage: PlatformImage?
    @State private var previewFrameError = ""
    @State private var selectedPreviewTarget: String? = nil
    @State private var viewerClientId = "apple-side-\(UUID().uuidString.prefix(8))"

    private var previewStream: H264StreamController {
        hub.desktopStream.controller
    }

    private var effectiveTarget: String {
        if let manual = selectedPreviewTarget, !manual.isEmpty {
            return manual
        }
        if let to = hub.takeovers.first(where: { $0.botId == botId }), let t = to.target, !t.isEmpty {
            return t
        }
        if let bound = hub.bots.first(where: { $0.id == botId })?.desktopTarget, !bound.isEmpty {
            return bound
        }
        let active = hub.activeDesktopTarget.target
        return active.isEmpty ? "local" : active
    }

    private var shouldUsePreviewFrame: Bool {
        !HubStore.isLocalDesktopTarget(effectiveTarget) || !hub.supports("desktop.ws_h264") || previewUseFrame
    }

    private var targetBadgeLabel: String {
        if let matched = hub.desktopTargets.first(where: { $0.id == effectiveTarget }), let name = matched.name, !name.isEmpty {
            return name
        }
        return effectiveTarget
    }

    private var previewAspectRatio: CGFloat {
        let raw: CGFloat
        if shouldUsePreviewFrame, let img = previewFrameImage, img.size.width > 0, img.size.height > 0 {
            raw = img.size.width / img.size.height
        } else if let m = previewStream.meta, m.imageWidth > 0, m.imageHeight > 0 {
            raw = CGFloat(m.imageWidth / m.imageHeight)
        } else {
            raw = 16.0 / 10.0
        }
        return min(max(raw, 1.25), 2.2)
    }

    private var currentBot: BotStatus? {
        hub.bots.first { $0.id == botId }
    }

    @ViewBuilder
    private var botContextSummaryCard: some View {
        if let session = currentBot?.session,
           let fillState = computeContextFillState(
               session: session,
               fallbackWindowTokens: hub.effectiveContextWindowTokens(for: botId)
           ) {
            VStack(alignment: .leading, spacing: 8) {
                HStack(alignment: .center, spacing: 8) {
                    Text(hub.t("ctxCurrentContext"))
                        .font(.system(size: AppFont.secondary, weight: .semibold))
                        .foregroundStyle(p.text)
                    Spacer(minLength: 8)
                    ContextFillBadgeView(
                        session: session,
                        botId: botId,
                        compactMode: false,
                        showThermalDot: false
                    )
                }
                ContextFillBarView(state: fillState)
                if hub.showContextStatsInChat(for: botId) {
                    ContextThermalStatusRow(session: session, botId: botId)
                }
            }
            .padding(.horizontal, 14)
            .padding(.vertical, 10)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(p.card, in: RoundedRectangle(cornerRadius: 16, style: .continuous))
        }
    }

    private var panelScrollBody: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 18) {
                botContextSummaryCard
                desktopPreviewCard
                RoutinesSection(botId: botId)
                BotTasksSection(
                    botId: botId,
                    onSelectTask: { task in
                        router.openTask(botId: botId, task: task)
                    }
                )
            }
            .padding(.horizontal, 16)
            .padding(.top, platformInspectorUsesWindowToolbarTitle ? 10 : 6)
            .padding(.bottom, 24)
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .scrollDismissesKeyboard(.interactively)
        .background(p.page.ignoresSafeArea())
    }

    var body: some View {
        Group {
            if platformInspectorUsesWindowToolbarTitle {
                panelScrollBody
                    .hubInspectorToolbarTitle(hub.t("rightPanelTitle"))
            } else {
                HubSheetScaffold(
                    title: hub.t("rightPanelTitle"),
                    onClose: compact ? { isPresented = false } : nil,
                    enableCancelShortcut: false
                ) {
                    panelScrollBody
                }
            }
        }
        .task(id: botId) {
            selectedPreviewTarget = nil
            if hub.isConnected {
                _ = try? await hub.refreshDesktopTargets()
            }
            try? await hub.fetchRoutines(botId)
        }
        .task(id: "\(botId)-\(hub.isConnected)-\(windowVisible)-\(effectiveTarget)-viewer") {
            guard windowVisible, hub.isConnected else { return }
            while !Task.isCancelled {
                await hub.reportViewerFocus(
                    clientId: viewerClientId,
                    botId: botId,
                    mode: "single",
                    target: effectiveTarget,
                    name: targetBadgeLabel
                )
                try? await Task.sleep(nanoseconds: 45_000_000_000)
            }
        }
        .onChange(of: effectiveTarget) { _, nextTarget in
            previewUseFrame = false
            previewFrameImage = hub.desktopStream.cachedFallback(for: nextTarget)?.image
            previewFrameError = ""
        }
        .onChange(of: previewStream.preFirstFrameFailureSeq) { _, _ in
            if windowVisible && hub.isConnected && !shouldUsePreviewFrame {
                previewUseFrame = true
            }
        }
        .task(id: "\(botId)-\(hub.isConnected)-\(windowVisible)-\(effectiveTarget)-\(shouldUsePreviewFrame)") {
            guard windowVisible, hub.isConnected else {
                hub.desktopStream.release(owner: .sidebar, hub: hub, immediate: true)
                return
            }
            if shouldUsePreviewFrame {
                hub.desktopStream.release(owner: .sidebar, hub: hub, immediate: true)
                if previewFrameImage == nil, let cached = hub.desktopStream.cachedFallback(for: effectiveTarget) {
                    previewFrameImage = cached.image
                }
                await pollPreviewFrames()
                return
            }
            previewFrameImage = nil
            previewFrameError = ""
            let codec = hub.supports("desktop.ws_hevc") ? "hevc" : "h264"
            hub.desktopStream.acquire(
                owner: .sidebar,
                hub: hub,
                target: effectiveTarget,
                codec: codec,
                preset: "preview",
                trackFPS: false
            )
        }
        .onDisappear {
            hub.desktopStream.release(owner: .sidebar, hub: hub, immediate: false)
            let cid = viewerClientId
            Task { await hub.reportViewerFocus(clientId: cid, clear: true) }
        }
    }

    private func pollPreviewFrames() async {
        while !Task.isCancelled && windowVisible && hub.isConnected && shouldUsePreviewFrame {
            do {
                let fr = try await hub.fetchDesktopFrame(effectiveTarget)
                if Task.isCancelled || !windowVisible { break }
                let img: PlatformImage? = await Task.detached(priority: .utility) {
                    guard !fr.jpegBase64.isEmpty, let data = Data(base64Encoded: fr.jpegBase64) else { return nil }
                    return PlatformImage(data: data)
                }.value
                if Task.isCancelled || !windowVisible { break }
                if let img {
                    previewFrameImage = img
                    let iw = (fr.imageWidth ?? 0) > 0 ? fr.imageWidth! : Double(img.size.width)
                    let ih = (fr.imageHeight ?? 0) > 0 ? fr.imageHeight! : Double(img.size.height)
                    let meta = H264StreamMeta(
                        imageWidth: iw,
                        imageHeight: ih,
                        logicalX: fr.logicalX ?? 0,
                        logicalY: fr.logicalY ?? 0,
                        logicalWidth: (fr.logicalWidth ?? 0) > 0 ? fr.logicalWidth! : 1440,
                        logicalHeight: (fr.logicalHeight ?? 0) > 0 ? fr.logicalHeight! : 900,
                        fps: 1,
                        codec: "jpeg",
                        preset: "frame",
                        bitrateKbps: 0
                    )
                    hub.desktopStream.cacheFallbackFrame(target: effectiveTarget, image: img, meta: meta)
                    if !previewFrameError.isEmpty { previewFrameError = "" }
                }
            } catch {
                if Task.isCancelled { break }
                if let he = error as? HubError, he.code == "screen_recording_denied" {
                    previewFrameError = hub.t("deskScreenRecordingDenied")
                    break
                }
                if previewFrameImage == nil {
                    previewFrameError = errText(error, hub.t("connFailed"))
                }
            }
            try? await Task.sleep(nanoseconds: 2_500_000_000)
        }
    }

    private var desktopPreviewCard: some View {
        let hasFrame = shouldUsePreviewFrame && previewFrameImage != nil
        let isStreamReady = !shouldUsePreviewFrame && previewStream.connected
        let isReady = hasFrame || isStreamReady
        let displayErr = shouldUsePreviewFrame ? previewFrameError : previewStream.error
        let cardSurface = p.dark ? Color(hex: "#1c1c1e") : p.s1
        let shape = RoundedRectangle(cornerRadius: 16, style: .continuous)

        return Button {
            router.openDesktop(effectiveTarget)
        } label: {
            ZStack {
                cardSurface
                if !shouldUsePreviewFrame {
                    H264DisplayView(controller: previewStream, owner: .sidebar, cornerRadius: 16)
                        .opacity(isStreamReady ? 1 : 0)
                }
                if let img = previewFrameImage, shouldUsePreviewFrame {
                    Image(platform: img)
                        .resizable()
                        .aspectRatio(contentMode: .fit)
                }
                if !isReady {
                    VStack(spacing: 6) {
                        if !displayErr.isEmpty {
                            Image(systemName: "display")
                                .font(.system(size: AppFont.hero))
                                .foregroundStyle(.secondary)
                            Text(displayErr)
                                .font(.system(size: AppFont.caption))
                                .foregroundStyle(.secondary)
                                .multilineTextAlignment(.center)
                                .lineLimit(2)
                                .padding(.horizontal, 12)
                        } else {
                            ProgressView()
                                .tint(p.dark ? .white : .primary)
                        }
                    }
                }
            }
            .frame(minWidth: 0, maxWidth: .infinity)
            .aspectRatio(previewAspectRatio, contentMode: .fit)
            .clipShape(shape)
            .overlay(alignment: .bottomLeading) {
                if hub.desktopTargets.count > 1 {
                    Menu {
                        ForEach(hub.desktopTargets, id: \.id) { tr in
                            let lbl = (tr.name?.isEmpty == false ? tr.name! : tr.id)
                            Button {
                                selectedPreviewTarget = tr.id
                            } label: {
                                if effectiveTarget == tr.id {
                                    Label(lbl, systemImage: "checkmark")
                                } else {
                                    Text(lbl)
                                }
                            }
                        }
                        Divider()
                        Button {
                            let tab = StageStateOps.desktopGridTab(title: hub.t("stageAllScreens"))
                            router.openStage(botId: botId, tab: tab, replaceNew: false)
                        } label: {
                            Label(hub.t("stageAllScreens"), systemImage: "square.grid.2x2")
                        }
                    } label: {
                        HStack(spacing: 4) {
                            Text(targetBadgeLabel)
                                .lineLimit(1)
                            Image(systemName: "chevron.up.chevron.down")
                                .font(.system(size: AppFont.caption - 2, weight: .semibold))
                        }
                        .font(.system(size: AppFont.caption, weight: .medium))
                        .foregroundStyle(.white)
                        .padding(.horizontal, 9)
                        .padding(.vertical, 4)
                        .background(.black.opacity(0.60), in: Capsule())
                    }
                    .buttonStyle(.plain)
                    .padding(8)
                } else if effectiveTarget != "local" {
                    Text(targetBadgeLabel)
                        .font(.system(size: AppFont.caption, weight: .medium))
                        .foregroundStyle(.white)
                        .lineLimit(1)
                        .padding(.horizontal, 9)
                        .padding(.vertical, 4)
                        .background(.black.opacity(0.60), in: Capsule())
                        .padding(8)
                }
            }
            .overlay(alignment: .topTrailing) {
                Image(systemName: "arrow.up.left.and.arrow.down.right")
                    .font(.system(size: AppFont.caption, weight: .semibold))
                    .foregroundStyle(.white)
                    .frame(width: 28, height: 28)
                    .background(.black.opacity(0.55), in: Circle())
                    .overlay(Circle().stroke(.white.opacity(0.22), lineWidth: 0.75))
                    .padding(8)
            }
            .overlay(
                shape.stroke(Color.primary.opacity(p.dark ? 0.12 : 0.08), lineWidth: 0.5)
            )
            .contentShape(shape)
        }
        .buttonStyle(.plain)
    }
}
