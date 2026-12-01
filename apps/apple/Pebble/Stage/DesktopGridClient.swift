import Foundation
import Observation

private final class GridSubscribedTargetsBox: @unchecked Sendable {
    private let lock = NSLock()
    private var targets: [String] = []

    func set(_ next: [String]) {
        lock.lock()
        targets = next
        lock.unlock()
    }

    func target(at index: Int) -> String? {
        lock.lock()
        defer { lock.unlock() }
        guard index >= 0, index < targets.count else { return nil }
        return targets[index]
    }
}

@MainActor
@Observable
final class DesktopGridClient {
    var images: [String: PlatformImage] = [:]
    var states: [String: String] = [:]

    @ObservationIgnored private var task: URLSessionWebSocketTask?
    @ObservationIgnored private var receiveLoop: Task<Void, Never>?
    @ObservationIgnored private var reconnectTask: Task<Void, Never>?
    @ObservationIgnored private var connGen: Int = 0
    @ObservationIgnored private var reconnectAttempt: Int = 0
    @ObservationIgnored private var activeRequest: URLRequest?
    @ObservationIgnored private var wantedTargets: [String] = []
    @ObservationIgnored private var wantedMaxDim: Int = 640
    @ObservationIgnored private var wantedMaxFps: Double = 2.0
    @ObservationIgnored private var subscribedTargets: [String] = []
    @ObservationIgnored private let targetsBox = GridSubscribedTargetsBox()
    @ObservationIgnored private var isPaused = false

    func connect(request: URLRequest, targets: [String], maxDim: Int = 640, maxFps: Double = 2.0) {
        disconnect()
        guard !targets.isEmpty else { return }
        activeRequest = request
        wantedTargets = targets
        wantedMaxDim = maxDim
        wantedMaxFps = maxFps
        subscribedTargets = targets
        targetsBox.set(targets)
        isPaused = false
        reconnectAttempt = 0

        openSocket(request: request, targets: targets, maxDim: maxDim, maxFps: maxFps)
    }

    func setPaused(_ paused: Bool) {
        guard isPaused != paused else { return }
        isPaused = paused
        if paused {
            reconnectTask?.cancel()
            reconnectTask = nil
            sendJSON(["type": "pause"])
        } else if task != nil {
            sendJSON(["type": "resume"])
        } else if let req = activeRequest, !wantedTargets.isEmpty {
            reconnectAttempt = 0
            openSocket(request: req, targets: wantedTargets, maxDim: wantedMaxDim, maxFps: wantedMaxFps)
        }
    }

    func disconnect() {
        connGen += 1
        reconnectAttempt = 0
        reconnectTask?.cancel()
        reconnectTask = nil
        receiveLoop?.cancel()
        receiveLoop = nil
        task?.cancel(with: .goingAway, reason: nil)
        task = nil
        activeRequest = nil
        wantedTargets = []
        subscribedTargets = []
        targetsBox.set([])
    }

    private func openSocket(request: URLRequest, targets: [String], maxDim: Int, maxFps: Double) {
        reconnectTask?.cancel()
        reconnectTask = nil
        receiveLoop?.cancel()
        receiveLoop = nil
        task?.cancel(with: .goingAway, reason: nil)
        task = nil

        connGen += 1
        let gen = connGen
        subscribedTargets = targets
        targetsBox.set(targets)

        let ws = hubWebSocketSession.webSocketTask(with: request)
        task = ws
        ws.resume()
        if isPaused {
            sendJSON(["type": "pause"], over: ws)
        } else {
            sendSubscribe(targets: targets, maxDim: maxDim, maxFps: maxFps, over: ws)
        }

        receiveLoop = Task.detached(priority: .userInitiated) { [weak self, ws, targetsBox] in
            await self?.readLoop(ws: ws, gen: gen, targetsBox: targetsBox)
        }
    }

    private func sendSubscribe(
        targets: [String],
        maxDim: Int,
        maxFps: Double,
        over wsOverride: URLSessionWebSocketTask? = nil
    ) {
        sendJSON(
            [
                "type": "subscribe",
                "targets": targets,
                "maxDim": maxDim,
                "maxFps": maxFps,
            ],
            over: wsOverride
        )
    }

    private func sendJSON(_ obj: [String: Any], over wsOverride: URLSessionWebSocketTask? = nil) {
        guard let ws = wsOverride ?? task,
              let data = try? JSONSerialization.data(withJSONObject: obj),
              let text = String(data: data, encoding: .utf8)
        else { return }
        ws.send(.string(text)) { _ in }
    }

    private nonisolated func readLoop(
        ws: URLSessionWebSocketTask,
        gen: Int,
        targetsBox: GridSubscribedTargetsBox
    ) async {
        while !Task.isCancelled {
            do {
                let message = try await ws.receive()
                if Task.isCancelled { break }
                switch message {
                case .string(let text):
                    await MainActor.run { [weak self] in
                        guard let self, self.connGen == gen, self.task === ws else { return }
                        self.reconnectAttempt = 0
                        self.handleText(text)
                    }
                case .data(let data):
                    guard data.count > 7, data[0] == 0x10 else { continue }
                    let idx = Int(data[1])
                    guard let target = targetsBox.target(at: idx) else { continue }
                    let payload = data.subdata(in: 7..<data.count)
                    guard let img = PlatformImage(data: payload) else { continue }
                    if Task.isCancelled { break }
                    await MainActor.run { [weak self] in
                        guard let self, self.connGen == gen, self.task === ws else { return }
                        self.reconnectAttempt = 0
                        self.states[target] = "live"
                        self.images[target] = img
                    }
                @unknown default:
                    break
                }
            } catch {
                break
            }
        }
        guard !Task.isCancelled else { return }
        await MainActor.run { [weak self] in
            guard let self, self.connGen == gen, self.task === ws else { return }
            self.task = nil
            self.scheduleReconnect(expectedGen: gen)
        }
    }

    private func scheduleReconnect(expectedGen: Int) {
        guard connGen == expectedGen,
              !isPaused,
              activeRequest != nil,
              !wantedTargets.isEmpty
        else { return }
        reconnectTask?.cancel()
        let exp = min(reconnectAttempt, 4)
        let delaySec = min(15.0, 1.5 * pow(2.0, Double(exp)))
        reconnectAttempt += 1
        let delayNs = UInt64(delaySec * 1_000_000_000)
        reconnectTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: delayNs)
            guard let self,
                  !Task.isCancelled,
                  self.connGen == expectedGen,
                  !self.isPaused,
                  let req = self.activeRequest,
                  !self.wantedTargets.isEmpty
            else { return }
            self.openSocket(
                request: req,
                targets: self.wantedTargets,
                maxDim: self.wantedMaxDim,
                maxFps: self.wantedMaxFps
            )
        }
    }

    private func handleText(_ text: String) {
        guard let data = text.data(using: .utf8),
              let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let type = json["type"] as? String
        else { return }
        if type == "subscribed", let list = json["targets"] as? [String] {
            subscribedTargets = list
            targetsBox.set(list)
        } else if type == "target_state",
                  let target = json["target"] as? String,
                  let st = json["state"] as? String
        {
            states[target] = st
        }
    }
}
