import AVFoundation
import CoreMedia
import Foundation
import Observation
import SwiftUI
#if os(iOS)
import UIKit
#elseif os(macOS)
import AppKit
#endif

struct H264StreamMeta {
    var imageWidth: Double = 0
    var imageHeight: Double = 0
    var logicalX: Double = 0
    var logicalY: Double = 0
    var logicalWidth: Double = 1440
    var logicalHeight: Double = 900
    var fps: Int = 60
    var codec: String = "h264"
    var preset: String = ""
    var bitrateKbps: Int = 0
}

enum DesktopStreamOwner: Hashable, Sendable {
    case sidebar
    case stage
}

#if os(iOS)
final class SampleBufferCanvasView: UIView {
    override class var layerClass: AnyClass { AVSampleBufferDisplayLayer.self }
    var displayLayer: AVSampleBufferDisplayLayer { layer as! AVSampleBufferDisplayLayer }

    override init(frame: CGRect) {
        super.init(frame: frame)
        displayLayer.videoGravity = .resizeAspect
        backgroundColor = .black
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) has not been implemented") }
}

struct H264DisplayView: UIViewRepresentable {
    let controller: H264StreamController
    var owner: DesktopStreamOwner = .stage
    var cornerRadius: CGFloat = 0

    final class Coordinator {
        weak var controller: H264StreamController?
        var owner: DesktopStreamOwner = .stage
    }

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeUIView(context: Context) -> SampleBufferCanvasView {
        let v = SampleBufferCanvasView()
        v.layer.cornerRadius = cornerRadius
        v.clipsToBounds = cornerRadius > 0
        context.coordinator.controller = controller
        context.coordinator.owner = owner
        controller.attach(layer: v.displayLayer, owner: owner)
        return v
    }

    func updateUIView(_ uiView: SampleBufferCanvasView, context: Context) {
        if uiView.layer.cornerRadius != cornerRadius {
            uiView.layer.cornerRadius = cornerRadius
            uiView.clipsToBounds = cornerRadius > 0
        }
        context.coordinator.controller = controller
        context.coordinator.owner = owner
        controller.attach(layer: uiView.displayLayer, owner: owner)
    }

    static func dismantleUIView(_ uiView: SampleBufferCanvasView, coordinator: Coordinator) {
        coordinator.controller?.detach(layer: uiView.displayLayer, owner: coordinator.owner)
    }
}
#elseif os(macOS)
final class SampleBufferCanvasNSView: NSView {
    let displayLayer = AVSampleBufferDisplayLayer()
    var mapPoint: ((CGPoint, CGSize, Bool) -> CGPoint?)?
    var onInput: (([String: Any]) -> Void)? {
        didSet { syncTrackingArea() }
    }
    var isInputActive: Bool = true {
        didSet {
            guard oldValue != isInputActive else { return }
            if !isInputActive {
                releaseHeldButtons()
                if window?.firstResponder === self {
                    window?.makeFirstResponder(nil)
                }
            }
            syncTrackingArea()
        }
    }
    override var isHidden: Bool {
        didSet {
            guard oldValue != isHidden else { return }
            if isHidden {
                releaseHeldButtons()
                if window?.firstResponder === self {
                    window?.makeFirstResponder(nil)
                }
            }
            syncTrackingArea()
        }
    }
    private var trackingAreaRef: NSTrackingArea?
    private var lastMoveSent = Date.distantPast
    private var heldButtons: Set<String> = []
    private var lastMappedPoint: CGPoint?
    var cornerRadius: CGFloat = 0 {
        didSet {
            guard oldValue != cornerRadius else { return }
            applyCornerRadius()
        }
    }

    override init(frame frameRect: NSRect) {
        super.init(frame: frameRect)
        wantsLayer = true
        layer?.backgroundColor = NSColor.black.cgColor
        displayLayer.videoGravity = .resizeAspect
        layer?.addSublayer(displayLayer)
        setContentCompressionResistancePriority(.defaultLow, for: .horizontal)
        setContentCompressionResistancePriority(.defaultLow, for: .vertical)
    }

    required init?(coder: NSCoder) { fatalError("init(coder:) has not been implemented") }

    private func applyCornerRadius() {
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        layer?.cornerRadius = cornerRadius
        layer?.masksToBounds = cornerRadius > 0
        displayLayer.cornerRadius = cornerRadius
        displayLayer.masksToBounds = cornerRadius > 0
        CATransaction.commit()
    }

    override var isFlipped: Bool { true }
    override var acceptsFirstResponder: Bool { isInputActive && !isHidden && onInput != nil }

    override func layout() {
        super.layout()
        CATransaction.begin()
        CATransaction.setDisableActions(true)
        displayLayer.frame = bounds
        CATransaction.commit()
    }

    private func syncTrackingArea() {
        if let trackingAreaRef {
            removeTrackingArea(trackingAreaRef)
            self.trackingAreaRef = nil
        }
        guard isInputActive, !isHidden, onInput != nil else { return }
        let area = NSTrackingArea(
            rect: bounds,
            options: [.activeInKeyWindow, .mouseMoved, .inVisibleRect],
            owner: self,
            userInfo: nil
        )
        addTrackingArea(area)
        trackingAreaRef = area
    }

    override func updateTrackingAreas() {
        super.updateTrackingAreas()
        syncTrackingArea()
    }

    private func mapped(_ event: NSEvent, clamp: Bool = false) -> CGPoint? {
        let pt = convert(event.locationInWindow, from: nil)
        return mapPoint?(pt, bounds.size, clamp)
    }

    private func releaseHeldButtons() {
        guard !heldButtons.isEmpty else { return }
        let buttons = heldButtons
        heldButtons.removeAll()
        if let pt = lastMappedPoint {
            for btn in buttons {
                onInput?(["kind": "up", "x": pt.x, "y": pt.y, "button": btn])
            }
        }
    }

    override func resignFirstResponder() -> Bool {
        releaseHeldButtons()
        return super.resignFirstResponder()
    }

    override func mouseMoved(with event: NSEvent) {
        guard isInputActive, !isHidden else { return }
        guard Date().timeIntervalSince(lastMoveSent) >= 0.016, let pt = mapped(event, clamp: false) else { return }
        lastMoveSent = Date()
        lastMappedPoint = pt
        onInput?(["kind": "move", "x": pt.x, "y": pt.y])
    }

    override func mouseDown(with event: NSEvent) {
        guard isInputActive, !isHidden else { return }
        window?.makeFirstResponder(self)
        guard let pt = mapped(event, clamp: false) else { return }
        heldButtons.insert("left")
        lastMappedPoint = pt
        onInput?(["kind": "down", "x": pt.x, "y": pt.y, "button": "left"])
    }

    override func mouseDragged(with event: NSEvent) {
        guard isInputActive, !isHidden else { return }
        guard Date().timeIntervalSince(lastMoveSent) >= 0.016,
              let pt = mapped(event, clamp: heldButtons.contains("left")) else { return }
        lastMoveSent = Date()
        lastMappedPoint = pt
        onInput?(["kind": "move", "x": pt.x, "y": pt.y])
    }

    override func mouseUp(with event: NSEvent) {
        guard isInputActive, !isHidden else { return }
        let wasHeld = heldButtons.remove("left") != nil
        guard let pt = mapped(event, clamp: wasHeld) ?? (wasHeld ? lastMappedPoint : nil) else { return }
        lastMappedPoint = pt
        onInput?(["kind": "up", "x": pt.x, "y": pt.y, "button": "left"])
    }

    override func rightMouseDown(with event: NSEvent) {
        guard isInputActive, !isHidden else { return }
        window?.makeFirstResponder(self)
        guard let pt = mapped(event, clamp: false) else { return }
        heldButtons.insert("right")
        lastMappedPoint = pt
        onInput?(["kind": "down", "x": pt.x, "y": pt.y, "button": "right"])
    }

    override func rightMouseDragged(with event: NSEvent) {
        guard isInputActive, !isHidden else { return }
        guard Date().timeIntervalSince(lastMoveSent) >= 0.016,
              let pt = mapped(event, clamp: heldButtons.contains("right")) else { return }
        lastMoveSent = Date()
        lastMappedPoint = pt
        onInput?(["kind": "move", "x": pt.x, "y": pt.y])
    }

    override func rightMouseUp(with event: NSEvent) {
        guard isInputActive, !isHidden else { return }
        let wasHeld = heldButtons.remove("right") != nil
        guard let pt = mapped(event, clamp: wasHeld) ?? (wasHeld ? lastMappedPoint : nil) else { return }
        lastMappedPoint = pt
        onInput?(["kind": "up", "x": pt.x, "y": pt.y, "button": "right"])
    }

    override func scrollWheel(with event: NSEvent) {
        guard isInputActive, !isHidden else { return }
        let dy = Int(event.scrollingDeltaY.rounded())
        let dx = Int(event.scrollingDeltaX.rounded())
        guard dy != 0 || dx != 0 else { return }
        onInput?(["kind": "scroll", "deltaX": dx, "deltaY": dy])
    }

    override func keyDown(with event: NSEvent) {
        guard isInputActive, !isHidden else { return }
        let keyName: String? = switch event.keyCode {
        case 36, 76: "Return"
        case 51, 117: "Backspace"
        case 53: "Escape"
        case 48: "Tab"
        case 123: "Left"
        case 124: "Right"
        case 125: "Down"
        case 126: "Up"
        default: nil
        }
        if let keyName {
            onInput?(["kind": "key", "key": keyName])
            return
        }
        if let chars = event.characters, !chars.isEmpty, !event.modifierFlags.contains(.command) {
            onInput?(["kind": "type", "text": chars])
        }
    }
}

struct H264DisplayView: NSViewRepresentable {
    let controller: H264StreamController
    var owner: DesktopStreamOwner = .stage
    var cornerRadius: CGFloat = 0
    var isActive: Bool = true
    var mapPoint: ((CGPoint, CGSize, Bool) -> CGPoint?)? = nil
    var onInput: (([String: Any]) -> Void)? = nil

    final class Coordinator {
        weak var controller: H264StreamController?
        var owner: DesktopStreamOwner = .stage
    }

    func makeCoordinator() -> Coordinator { Coordinator() }

    func makeNSView(context: Context) -> SampleBufferCanvasNSView {
        let v = SampleBufferCanvasNSView()
        v.cornerRadius = cornerRadius
        v.mapPoint = mapPoint
        v.onInput = onInput
        v.isHidden = !isActive
        v.isInputActive = isActive && (onInput != nil)
        context.coordinator.controller = controller
        context.coordinator.owner = owner
        controller.attach(layer: v.displayLayer, owner: owner)
        return v
    }

    func updateNSView(_ nsView: SampleBufferCanvasNSView, context: Context) {
        nsView.cornerRadius = cornerRadius
        nsView.mapPoint = mapPoint
        nsView.onInput = onInput
        nsView.isHidden = !isActive
        nsView.isInputActive = isActive && (onInput != nil)
        context.coordinator.controller = controller
        context.coordinator.owner = owner
        controller.attach(layer: nsView.displayLayer, owner: owner)
    }

    static func dismantleNSView(_ nsView: SampleBufferCanvasNSView, coordinator: Coordinator) {
        nsView.isInputActive = false
        coordinator.controller?.detach(layer: nsView.displayLayer, owner: coordinator.owner)
    }

    func sizeThatFits(_ proposal: ProposedViewSize, nsView: SampleBufferCanvasNSView, context: Context) -> CGSize? {
        CGSize(width: proposal.width ?? 240, height: proposal.height ?? 150)
    }
}
#endif

@MainActor
@Observable
final class H264StreamController {
    var meta: H264StreamMeta?
    var fps: Int = 0
    var connected: Bool = false
    var error: String = ""
    var screenRecordingDenied: Bool = false
    var lastErrorCode: String = ""
    var preFirstFrameFailureSeq: Int = 0

    @ObservationIgnored private let decoder = H264DecoderWorker()
    @ObservationIgnored private var task: URLSessionWebSocketTask?
    @ObservationIgnored private var receiveLoop: Task<Void, Never>?
    @ObservationIgnored private var fpsTimer: Task<Void, Never>?
    @ObservationIgnored private var generation: Int = 0
    @ObservationIgnored private var hadFirstFrameInCurrentGen = false
    @ObservationIgnored private var hadMetaInCurrentGen = false
    @ObservationIgnored private var reportedFailureInCurrentGen = false

    var isRunning: Bool { task != nil }

    func attach(layer: AVSampleBufferDisplayLayer, owner: DesktopStreamOwner = .stage) {
        let gen = generation
        decoder.attach(layer: layer, owner: owner) { [weak self] in
            Task { @MainActor [weak self] in
                guard let self, self.generation == gen, self.task != nil else { return }
                self.requestKeyframe()
            }
        }
    }

    func detach(layer: AVSampleBufferDisplayLayer, owner: DesktopStreamOwner = .stage) {
        let gen = generation
        decoder.detach(layer: layer, owner: owner) { [weak self] in
            Task { @MainActor [weak self] in
                guard let self, self.generation == gen, self.task != nil else { return }
                self.requestKeyframe()
            }
        }
    }

    func setTrackFPS(_ enabled: Bool) {
        if !enabled {
            fpsTimer?.cancel()
            fpsTimer = nil
            if fps != 0 { fps = 0 }
            return
        }
        guard task != nil, fpsTimer == nil else { return }
        let gen = generation
        _ = decoder.drainFrameCount()
        fpsTimer = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 1_000_000_000)
                guard let self, !Task.isCancelled, self.generation == gen else { break }
                let nextFps = self.decoder.drainFrameCount()
                if self.fps != nextFps {
                    self.fps = nextFps
                }
            }
        }
    }

    func start(request: URLRequest, trackFPS: Bool = true) {
        stop()
        generation += 1
        let gen = generation
        error = ""
        screenRecordingDenied = false
        lastErrorCode = ""
        hadFirstFrameInCurrentGen = false
        hadMetaInCurrentGen = false
        reportedFailureInCurrentGen = false
        decoder.reset(generation: gen, fpsScale: 60)
        let ws = hubWebSocketSession.webSocketTask(with: request)
        task = ws
        ws.resume()

        setTrackFPS(trackFPS)

        receiveLoop = Task.detached { [weak self] in
            await self?.runReceive(ws: ws, gen: gen)
        }
    }

    func stop() {
        generation += 1
        receiveLoop?.cancel()
        receiveLoop = nil
        fpsTimer?.cancel()
        fpsTimer = nil
        task?.cancel(with: .goingAway, reason: nil)
        task = nil
        if connected { connected = false }
        if fps != 0 { fps = 0 }
        hadFirstFrameInCurrentGen = false
        hadMetaInCurrentGen = false
        reportedFailureInCurrentGen = false
        decoder.stopAndFlush(generation: generation)
    }

    private func recordPreFrameFailure(code: String) {
        if !code.isEmpty { lastErrorCode = code }
        guard !hadFirstFrameInCurrentGen,
              !screenRecordingDenied,
              lastErrorCode != "screen_recording_denied",
              !reportedFailureInCurrentGen else { return }
        reportedFailureInCurrentGen = true
        preFirstFrameFailureSeq += 1
    }

    func setPreset(_ preset: String) {
        guard let ws = task else { return }
        if let data = try? JSONSerialization.data(withJSONObject: ["type": "profile", "preset": preset]),
           let txt = String(data: data, encoding: .utf8) {
            ws.send(.string(txt)) { _ in }
        }
    }

    func requestKeyframe() {
        decoder.requestKeyframe()
        guard let ws = task else { return }
        ws.send(.string("{\"type\":\"keyframe\"}")) { _ in }
    }

    func sendInput(_ event: [String: Any]) {
        guard let ws = task else { return }
        if let data = try? JSONSerialization.data(withJSONObject: ["type": "input", "event": event]),
           let txt = String(data: data, encoding: .utf8) {
            ws.send(.string(txt)) { _ in }
        }
    }

    private nonisolated func runReceive(ws: URLSessionWebSocketTask, gen: Int) async {
        while !Task.isCancelled {
            do {
                let msg = try await ws.receive()
                if Task.isCancelled { break }
                switch msg {
                case let .string(text):
                    await handleText(text, gen: gen)
                case let .data(data):
                    decoder.enqueuePacket(
                        data,
                        generation: gen,
                        onFirstFrame: { [weak self] in
                            Task { @MainActor [weak self] in
                                guard let self, self.generation == gen else { return }
                                self.hadFirstFrameInCurrentGen = true
                                if !self.connected { self.connected = true }
                            }
                        },
                        onNeedKeyframe: { [weak self] in
                            Task { @MainActor [weak self] in
                                guard let self, self.generation == gen else { return }
                                self.requestKeyframe()
                            }
                        }
                    )
                @unknown default:
                    break
                }
            } catch {
                if !Task.isCancelled {
                    let msg = error.localizedDescription
                    await MainActor.run { [weak self] in
                        guard let self, self.generation == gen, self.task === ws else { return }
                        self.task = nil
                        self.fpsTimer?.cancel()
                        self.fpsTimer = nil
                        if self.fps != 0 { self.fps = 0 }
                        if self.connected { self.connected = false }
                        if self.error.isEmpty { self.error = msg }
                        self.recordPreFrameFailure(code: "")
                    }
                }
                break
            }
        }
        await MainActor.run { [weak self] in
            guard let self, self.generation == gen, self.task === ws else { return }
            self.task = nil
            self.fpsTimer?.cancel()
            self.fpsTimer = nil
            if self.fps != 0 { self.fps = 0 }
            if self.connected { self.connected = false }
        }
    }

    private func handleText(_ text: String, gen: Int) {
        guard gen == generation,
              let data = text.data(using: .utf8),
              let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let type = obj["type"] as? String else { return }
        if type == "meta" {
            let newMeta = H264StreamMeta(
                imageWidth: (obj["imageWidth"] as? NSNumber)?.doubleValue ?? 0,
                imageHeight: (obj["imageHeight"] as? NSNumber)?.doubleValue ?? 0,
                logicalX: (obj["logicalX"] as? NSNumber)?.doubleValue ?? 0,
                logicalY: (obj["logicalY"] as? NSNumber)?.doubleValue ?? 0,
                logicalWidth: (obj["logicalWidth"] as? NSNumber)?.doubleValue ?? 1440,
                logicalHeight: (obj["logicalHeight"] as? NSNumber)?.doubleValue ?? 900,
                fps: max(1, (obj["fps"] as? NSNumber)?.intValue ?? 60),
                codec: obj["codec"] as? String ?? "h264",
                preset: obj["preset"] as? String ?? "",
                bitrateKbps: (obj["bitrateKbps"] as? NSNumber)?.intValue ?? 0
            )
            let isMidStream = hadMetaInCurrentGen || hadFirstFrameInCurrentGen
            hadMetaInCurrentGen = true
            meta = newMeta
            decoder.updateFPSScale(Int32(newMeta.fps))
            if isMidStream {
                requestKeyframe()
            } else {
                decoder.requestKeyframe()
            }
            if !error.isEmpty { error = "" }
        } else if type == "error" {
            let code = obj["code"] as? String ?? ""
            let msg = obj["error"] as? String ?? ""
            if code == "screen_recording_denied" && !screenRecordingDenied {
                screenRecordingDenied = true
            }
            if error != msg { error = msg }
            if connected { connected = false }
            recordPreFrameFailure(code: code)
        }
    }
}

private final class H264DecoderWorker: @unchecked Sendable {
    private let queue = DispatchQueue(label: "pebble.h264.decode", qos: .userInteractive)
    private let counterLock = NSLock()
    private var frameCounter = 0

    private weak var sidebarLayer: AVSampleBufferDisplayLayer?
    private weak var stageLayer: AVSampleBufferDisplayLayer?
    private var activeGeneration = 0
    private var formatDesc: CMVideoFormatDescription?
    private var vpsData: Data?
    private var spsData: Data?
    private var ppsData: Data?
    private var lastKeyPacket: Data?
    private var needKeyframe = true
    private var reportedConnected = false
    private var ptsCounter: Int64 = 0
    private var fpsScale: Int32 = 60

    private var activeLayer: AVSampleBufferDisplayLayer? {
        stageLayer ?? sidebarLayer
    }

    func attach(layer: AVSampleBufferDisplayLayer, owner: DesktopStreamOwner, onNeedKeyframe: @escaping @Sendable () -> Void) {
        queue.async { [weak self] in
            guard let self else { return }
            let prev = self.activeLayer
            switch owner {
            case .stage: self.stageLayer = layer
            case .sidebar: self.sidebarLayer = layer
            }
            let next = self.activeLayer
            if let next, next !== prev, self.reportedConnected {
                self.replayLastKeyframe(onto: next, onNeedKeyframe: onNeedKeyframe)
            }
        }
    }

    func detach(layer: AVSampleBufferDisplayLayer, owner: DesktopStreamOwner, onNeedKeyframe: @escaping @Sendable () -> Void) {
        queue.async { [weak self] in
            guard let self else { return }
            let prev = self.activeLayer
            switch owner {
            case .stage:
                if self.stageLayer === layer { self.stageLayer = nil }
            case .sidebar:
                if self.sidebarLayer === layer { self.sidebarLayer = nil }
            }
            let next = self.activeLayer
            if let next, next !== prev, self.reportedConnected {
                self.replayLastKeyframe(onto: next, onNeedKeyframe: onNeedKeyframe)
            }
        }
    }

    private func replayLastKeyframe(onto layer: AVSampleBufferDisplayLayer, onNeedKeyframe: @escaping @Sendable () -> Void) {
        if let pkt = lastKeyPacket {
            _ = decodeAndEnqueue(pkt, onto: layer, trackStats: false, onFirstFrame: nil, onNeedKeyframe: onNeedKeyframe)
        }
        needKeyframe = true
        onNeedKeyframe()
    }

    func reset(generation: Int, fpsScale: Int32) {
        counterLock.lock()
        frameCounter = 0
        counterLock.unlock()
        queue.async { [weak self] in
            guard let self else { return }
            self.activeGeneration = generation
            self.fpsScale = max(1, fpsScale)
            self.formatDesc = nil
            self.vpsData = nil
            self.spsData = nil
            self.ppsData = nil
            self.lastKeyPacket = nil
            self.needKeyframe = true
            self.reportedConnected = false
            self.ptsCounter = 0
        }
    }

    func stopAndFlush(generation: Int) {
        counterLock.lock()
        frameCounter = 0
        counterLock.unlock()
        queue.async { [weak self] in
            guard let self else { return }
            self.activeGeneration = generation
            self.formatDesc = nil
            self.vpsData = nil
            self.spsData = nil
            self.ppsData = nil
            self.lastKeyPacket = nil
            self.needKeyframe = true
            self.reportedConnected = false
            self.stageLayer?.sampleBufferRenderer.flush(removingDisplayedImage: true, completionHandler: nil)
            self.sidebarLayer?.sampleBufferRenderer.flush(removingDisplayedImage: true, completionHandler: nil)
        }
    }

    func updateFPSScale(_ fps: Int32) {
        queue.async { [weak self] in
            self?.fpsScale = max(1, fps)
        }
    }

    func requestKeyframe() {
        queue.async { [weak self] in
            self?.needKeyframe = true
        }
    }

    func drainFrameCount() -> Int {
        counterLock.lock()
        let c = frameCounter
        frameCounter = 0
        counterLock.unlock()
        return c
    }

    func enqueuePacket(
        _ packet: Data,
        generation: Int,
        onFirstFrame: @escaping @Sendable () -> Void,
        onNeedKeyframe: @escaping @Sendable () -> Void
    ) {
        queue.async { [weak self] in
            guard let self, self.activeGeneration == generation else { return }
            self.handleBinary(packet, onFirstFrame: onFirstFrame, onNeedKeyframe: onNeedKeyframe)
        }
    }

    private func handleBinary(
        _ packet: Data,
        onFirstFrame: @escaping @Sendable () -> Void,
        onNeedKeyframe: @escaping @Sendable () -> Void
    ) {
        guard let layer = activeLayer else { return }
        _ = decodeAndEnqueue(packet, onto: layer, trackStats: true, onFirstFrame: onFirstFrame, onNeedKeyframe: onNeedKeyframe)
    }

    @discardableResult
    private func decodeAndEnqueue(
        _ packet: Data,
        onto layer: AVSampleBufferDisplayLayer,
        trackStats: Bool,
        onFirstFrame: (@Sendable () -> Void)?,
        onNeedKeyframe: @escaping @Sendable () -> Void
    ) -> Bool {
        guard packet.count > 2 else { return false }
        let kind = packet[packet.startIndex]
        guard kind == 0x02 || kind == 0x03 || kind == 0x04 || kind == 0x05 else { return false }
        let isKey = (kind == 0x02 || kind == 0x04)
        let isHEVC = (kind == 0x04 || kind == 0x05)
        if trackStats && needKeyframe && !isKey { return false }

        let payload = packet.dropFirst()
        let naluRanges = parseAnnexBNALURanges(payload)
        if naluRanges.isEmpty { return false }

        var sliceRanges: [Range<Data.Index>] = []
        sliceRanges.reserveCapacity(naluRanges.count)
        var vpsChanged = false
        var spsChanged = false
        var ppsChanged = false

        for range in naluRanges {
            guard !range.isEmpty else { continue }
            let first = payload[range.lowerBound]
            if isHEVC {
                let nalType = (first >> 1) & 0x3F
                switch nalType {
                case 32:
                    let nalu = payload[range]
                    if vpsData != nalu { vpsData = Data(nalu); vpsChanged = true }
                case 33:
                    let nalu = payload[range]
                    if spsData != nalu { spsData = Data(nalu); spsChanged = true }
                case 34:
                    let nalu = payload[range]
                    if ppsData != nalu { ppsData = Data(nalu); ppsChanged = true }
                case 0...9, 16...21:
                    sliceRanges.append(range)
                default:
                    break
                }
            } else {
                let nalType = first & 0x1F
                switch nalType {
                case 7:
                    let nalu = payload[range]
                    if spsData != nalu { spsData = Data(nalu); spsChanged = true }
                case 8:
                    let nalu = payload[range]
                    if ppsData != nalu { ppsData = Data(nalu); ppsChanged = true }
                case 5, 1:
                    sliceRanges.append(range)
                default:
                    break
                }
            }
        }

        if isHEVC {
            if isKey, (formatDesc == nil || vpsChanged || spsChanged || ppsChanged),
               let vps = vpsData, let sps = spsData, let pps = ppsData {
                if formatDesc != nil {
                    layer.sampleBufferRenderer.flush()
                }
                rebuildHEVCFormatDesc(vps: vps, sps: sps, pps: pps)
            }
        } else {
            if isKey, (formatDesc == nil || spsChanged || ppsChanged),
               let sps = spsData, let pps = ppsData {
                if formatDesc != nil {
                    layer.sampleBufferRenderer.flush()
                }
                rebuildFormatDesc(sps: sps, pps: pps)
            }
        }

        guard !sliceRanges.isEmpty, let fmt = formatDesc else { return false }
        if enqueueAVCC(payload: payload, ranges: sliceRanges, formatDesc: fmt, isKey: isKey, onto: layer, onNeedKeyframe: onNeedKeyframe) {
            if isKey {
                lastKeyPacket = packet
            }
            if trackStats {
                needKeyframe = false
                counterLock.lock()
                frameCounter += 1
                counterLock.unlock()
                if !reportedConnected {
                    reportedConnected = true
                    onFirstFrame?()
                }
            }
            return true
        }
        return false
    }

    private func rebuildHEVCFormatDesc(vps: Data, sps: Data, pps: Data) {
        var newDesc: CMVideoFormatDescription?
        let status: OSStatus = vps.withUnsafeBytes { vBuf in
            sps.withUnsafeBytes { sBuf in
                pps.withUnsafeBytes { pBuf in
                    guard let vPtr = vBuf.bindMemory(to: UInt8.self).baseAddress,
                          let sPtr = sBuf.bindMemory(to: UInt8.self).baseAddress,
                          let pPtr = pBuf.bindMemory(to: UInt8.self).baseAddress else {
                        return -1
                    }
                    let ptrs = [vPtr, sPtr, pPtr]
                    let sizes = [vps.count, sps.count, pps.count]
                    return ptrs.withUnsafeBufferPointer { ptrBuf in
                        sizes.withUnsafeBufferPointer { sizeBuf in
                            CMVideoFormatDescriptionCreateFromHEVCParameterSets(
                                allocator: kCFAllocatorDefault,
                                parameterSetCount: 3,
                                parameterSetPointers: ptrBuf.baseAddress!,
                                parameterSetSizes: sizeBuf.baseAddress!,
                                nalUnitHeaderLength: 4,
                                extensions: nil,
                                formatDescriptionOut: &newDesc
                            )
                        }
                    }
                }
            }
        }
        if status == noErr, let newDesc {
            formatDesc = newDesc
        }
    }

    private func rebuildFormatDesc(sps: Data, pps: Data) {
        var newDesc: CMVideoFormatDescription?
        let status: OSStatus = sps.withUnsafeBytes { spsBuf in
            pps.withUnsafeBytes { ppsBuf in
                guard let spsPtr = spsBuf.bindMemory(to: UInt8.self).baseAddress,
                      let ppsPtr = ppsBuf.bindMemory(to: UInt8.self).baseAddress else {
                    return -1
                }
                let ptrs = [spsPtr, ppsPtr]
                let sizes = [sps.count, pps.count]
                return ptrs.withUnsafeBufferPointer { ptrBuf in
                    sizes.withUnsafeBufferPointer { sizeBuf in
                        CMVideoFormatDescriptionCreateFromH264ParameterSets(
                            allocator: kCFAllocatorDefault,
                            parameterSetCount: 2,
                            parameterSetPointers: ptrBuf.baseAddress!,
                            parameterSetSizes: sizeBuf.baseAddress!,
                            nalUnitHeaderLength: 4,
                            formatDescriptionOut: &newDesc
                        )
                    }
                }
            }
        }
        if status == noErr, let newDesc {
            formatDesc = newDesc
        }
    }

    private func enqueueAVCC(
        payload: Data,
        ranges: [Range<Data.Index>],
        formatDesc: CMVideoFormatDescription,
        isKey: Bool,
        onto layer: AVSampleBufferDisplayLayer,
        onNeedKeyframe: @escaping @Sendable () -> Void
    ) -> Bool {
        var totalLen = 0
        for r in ranges { totalLen += 4 + r.count }

        var avcc = Data(capacity: totalLen)
        for r in ranges {
            var lenBE = UInt32(r.count).bigEndian
            withUnsafeBytes(of: &lenBE) { avcc.append(contentsOf: $0) }
            avcc.append(payload[r])
        }

        var blockBuf: CMBlockBuffer?
        let bStatus = avcc.withUnsafeMutableBytes { raw -> OSStatus in
            var buf: CMBlockBuffer?
            let s1 = CMBlockBufferCreateWithMemoryBlock(
                allocator: kCFAllocatorDefault,
                memoryBlock: nil,
                blockLength: totalLen,
                blockAllocator: kCFAllocatorDefault,
                customBlockSource: nil,
                offsetToData: 0,
                dataLength: totalLen,
                flags: 0,
                blockBufferOut: &buf
            )
            guard s1 == noErr, let buf else { return s1 }
            let s2 = CMBlockBufferReplaceDataBytes(
                with: raw.baseAddress!,
                blockBuffer: buf,
                offsetIntoDestination: 0,
                dataLength: totalLen
            )
            blockBuf = buf
            return s2
        }
        guard bStatus == noErr, let blockBuf else { return false }

        ptsCounter += 1
        var timing = CMSampleTimingInfo(
            duration: CMTime(value: 1, timescale: fpsScale),
            presentationTimeStamp: CMTime(value: ptsCounter, timescale: fpsScale),
            decodeTimeStamp: .invalid
        )
        var sampleSize = totalLen
        var sampleBuf: CMSampleBuffer?
        let sStatus = CMSampleBufferCreateReady(
            allocator: kCFAllocatorDefault,
            dataBuffer: blockBuf,
            formatDescription: formatDesc,
            sampleCount: 1,
            sampleTimingEntryCount: 1,
            sampleTimingArray: &timing,
            sampleSizeEntryCount: 1,
            sampleSizeArray: &sampleSize,
            sampleBufferOut: &sampleBuf
        )
        guard sStatus == noErr, let sampleBuf else { return false }

        if let attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuf, createIfNecessary: true) {
            let dict = unsafeBitCast(CFArrayGetValueAtIndex(attachments, 0), to: CFMutableDictionary.self)
            CFDictionarySetValue(
                dict,
                Unmanaged.passUnretained(kCMSampleAttachmentKey_DisplayImmediately).toOpaque(),
                Unmanaged.passUnretained(kCFBooleanTrue).toOpaque()
            )
            if !isKey {
                CFDictionarySetValue(
                    dict,
                    Unmanaged.passUnretained(kCMSampleAttachmentKey_NotSync).toOpaque(),
                    Unmanaged.passUnretained(kCFBooleanTrue).toOpaque()
                )
            }
        }

        let renderer = layer.sampleBufferRenderer
        if renderer.requiresFlushToResumeDecoding || renderer.status == .failed {
            renderer.flush()
            if !isKey {
                needKeyframe = true
                onNeedKeyframe()
                return false
            }
        }
        renderer.enqueue(sampleBuf)
        return true
    }
}

@MainActor
@Observable
final class DesktopStreamHub {
    let controller = H264StreamController()
    var cachedFallbackTarget = ""
    var cachedFallbackImage: PlatformImage?
    var cachedFallbackMeta: H264StreamMeta?

    private struct Lease: Equatable {
        var target: String
        var codec: String
        var preset: String
        var trackFPS: Bool
        var reconnectGen: Int = 0
    }

    @ObservationIgnored private var leases: [DesktopStreamOwner: Lease] = [:]
    @ObservationIgnored private var activeTarget = ""
    @ObservationIgnored private var activeCodec = ""
    @ObservationIgnored private var activePreset = ""
    @ObservationIgnored private var activeBaseURL = ""
    @ObservationIgnored private var activeAuthToken = ""
    @ObservationIgnored private var activeReconnectGen = 0
    @ObservationIgnored private var stopGraceTask: Task<Void, Never>?

    func acquire(
        owner: DesktopStreamOwner,
        hub: HubStore,
        target: String,
        codec: String,
        preset: String,
        trackFPS: Bool,
        reconnectGen: Int = 0
    ) {
        stopGraceTask?.cancel()
        stopGraceTask = nil
        leases[owner] = Lease(target: target, codec: codec, preset: preset, trackFPS: trackFPS, reconnectGen: reconnectGen)
        reconcile(hub: hub)
    }

    func release(owner: DesktopStreamOwner, hub: HubStore? = nil, immediate: Bool = false) {
        leases.removeValue(forKey: owner)
        if !leases.isEmpty {
            if let hub {
                reconcile(hub: hub)
            }
            return
        }
        if immediate {
            stopNow()
            return
        }
        stopGraceTask?.cancel()
        stopGraceTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: 500_000_000)
            guard let self, !Task.isCancelled, self.leases.isEmpty else { return }
            self.stopNow()
        }
    }

    func stopNow() {
        stopGraceTask?.cancel()
        stopGraceTask = nil
        leases.removeAll()
        activeTarget = ""
        activeCodec = ""
        activePreset = ""
        activeBaseURL = ""
        activeAuthToken = ""
        activeReconnectGen = 0
        controller.stop()
    }

    func cacheFallbackFrame(target: String, image: PlatformImage, meta: H264StreamMeta?) {
        cachedFallbackTarget = target
        cachedFallbackImage = image
        if let meta {
            cachedFallbackMeta = meta
        }
    }

    func cachedFallback(for target: String) -> (image: PlatformImage, meta: H264StreamMeta?)? {
        guard cachedFallbackTarget == target, let img = cachedFallbackImage else { return nil }
        return (img, cachedFallbackMeta)
    }

    func clearFallbackCache() {
        cachedFallbackTarget = ""
        cachedFallbackImage = nil
        cachedFallbackMeta = nil
    }

    private func reconcile(hub: HubStore) {
        guard let win = leases[.stage] ?? leases[.sidebar] else {
            stopNow()
            return
        }
        let canReuse = controller.isRunning
            && activeTarget == win.target
            && activeCodec == win.codec
            && activeBaseURL == hub.baseURL
            && activeAuthToken == hub.authToken
            && activeReconnectGen == win.reconnectGen
            && controller.error.isEmpty
            && !controller.screenRecordingDenied

        if canReuse {
            controller.setTrackFPS(win.trackFPS)
            if activePreset != win.preset {
                activePreset = win.preset
                controller.setPreset(win.preset)
            }
            return
        }

        let reqPreset = win.preset == "auto" ? nil : win.preset
        guard let req = hub.makeDesktopWSRequest(target: win.target, preset: reqPreset, codec: win.codec) else {
            stopNow()
            return
        }
        activeTarget = win.target
        activeCodec = win.codec
        activePreset = win.preset
        activeBaseURL = hub.baseURL
        activeAuthToken = hub.authToken
        activeReconnectGen = win.reconnectGen
        controller.start(request: req, trackFPS: win.trackFPS)
    }
}

private func parseAnnexBNALURanges(_ data: Data) -> [Range<Data.Index>] {
    var out: [Range<Data.Index>] = []
    let base = data.startIndex
    data.withUnsafeBytes { raw in
        guard let ptr = raw.bindMemory(to: UInt8.self).baseAddress else { return }
        let n = raw.count
        var i = 0
        var naluStart = -1
        while i < n {
            var scLen = 0
            if i + 3 < n && ptr[i] == 0 && ptr[i + 1] == 0 && ptr[i + 2] == 0 && ptr[i + 3] == 1 {
                scLen = 4
            } else if i + 2 < n && ptr[i] == 0 && ptr[i + 1] == 0 && ptr[i + 2] == 1 {
                scLen = 3
            }
            if scLen > 0 {
                if naluStart >= 0 && i > naluStart {
                    out.append((base + naluStart)..<(base + i))
                }
                i += scLen
                naluStart = i
            } else {
                i += 1
            }
        }
        if naluStart >= 0 && n > naluStart {
            out.append((base + naluStart)..<(base + n))
        }
    }
    return out
}

struct HubDesktopStageSurface: View {
    let controller: H264StreamController
    var isActive: Bool = true
    let isFramePolling: Bool
    let fallbackImage: PlatformImage?
    let boxSize: CGSize
    let mapPoint: (CGPoint, CGSize, Bool) -> CGPoint?
    let onInput: ([String: Any]) -> Void

    @State private var pressStart = Date()
    @State private var isDragging = false
    @State private var lastDragSent = Date.distantPast
    @State private var lastDragPoint: CGPoint?

    var body: some View {
        ZStack {
            #if os(macOS)
            H264DisplayView(
                controller: controller,
                isActive: isActive,
                mapPoint: mapPoint,
                onInput: onInput
            )
            #else
            H264DisplayView(controller: controller)
            #endif
            if isFramePolling, let img = fallbackImage {
                Image(platform: img)
                    .resizable()
                    .aspectRatio(contentMode: .fit)
                    .allowsHitTesting(false)
            }
        }
        .contentShape(Rectangle())
        #if os(iOS)
        .gesture(
            DragGesture(minimumDistance: 0)
                .onChanged { v in
                    if v.translation == .zero {
                        pressStart = Date()
                        isDragging = false
                        lastDragPoint = nil
                    } else if !isDragging, hypot(v.translation.width, v.translation.height) >= 10 {
                        if let startPt = mapPoint(v.startLocation, boxSize, false) {
                            isDragging = true
                            lastDragPoint = startPt
                            onInput(["kind": "down", "x": startPt.x, "y": startPt.y, "button": "left"])
                        }
                    } else if isDragging, Date().timeIntervalSince(lastDragSent) >= 0.016 {
                        lastDragSent = Date()
                        if let pt = mapPoint(v.location, boxSize, true) {
                            lastDragPoint = pt
                            onInput(["kind": "move", "x": pt.x, "y": pt.y])
                        }
                    }
                }
                .onEnded { v in
                    if isDragging {
                        isDragging = false
                        let endPt = mapPoint(v.location, boxSize, true) ?? lastDragPoint
                        lastDragPoint = nil
                        if let pt = endPt {
                            onInput(["kind": "up", "x": pt.x, "y": pt.y, "button": "left"])
                        }
                        return
                    }
                    lastDragPoint = nil
                    let kind = Date().timeIntervalSince(pressStart) > 0.5 ? "right_click" : "click"
                    if let pt = mapPoint(v.startLocation, boxSize, false) {
                        onInput(["kind": kind, "x": pt.x, "y": pt.y])
                    }
                }
        )
        .onChange(of: isActive) { _, active in
            if !active, isDragging {
                isDragging = false
                if let pt = lastDragPoint {
                    onInput(["kind": "up", "x": pt.x, "y": pt.y, "button": "left"])
                }
                lastDragPoint = nil
            }
        }
        .onDisappear {
            if isDragging {
                isDragging = false
                if let pt = lastDragPoint {
                    onInput(["kind": "up", "x": pt.x, "y": pt.y, "button": "left"])
                }
                lastDragPoint = nil
            }
        }
        #endif
    }
}
