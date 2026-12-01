import Foundation
import Observation

@MainActor
@Observable
final class DesktopGridClient {
    var images: [String: PlatformImage] = [:]
    var states: [String: String] = [:]

    private var task: URLSessionWebSocketTask?
    private var receiveLoop: Task<Void, Never>?
    private var subscribedTargets: [String] = []
    private var isPaused = false

    func connect(request: URLRequest, targets: [String], maxDim: Int = 640, maxFps: Double = 2.0) {
        disconnect()
        guard !targets.isEmpty else { return }
        subscribedTargets = targets
        isPaused = false

        let ws = hubWebSocketSession.webSocketTask(with: request)
        task = ws
        ws.resume()
        sendSubscribe(targets: targets, maxDim: maxDim, maxFps: maxFps)

        receiveLoop = Task { [weak self, ws] in
            await self?.readLoop(ws: ws)
        }
    }

    func setPaused(_ paused: Bool) {
        guard isPaused != paused else { return }
        isPaused = paused
        sendJSON(["type": paused ? "pause" : "resume"])
    }

    func disconnect() {
        receiveLoop?.cancel()
        receiveLoop = nil
        task?.cancel(with: .goingAway, reason: nil)
        task = nil
    }

    private func sendSubscribe(targets: [String], maxDim: Int, maxFps: Double) {
        sendJSON([
            "type": "subscribe",
            "targets": targets,
            "maxDim": maxDim,
            "maxFps": maxFps,
        ])
    }

    private func sendJSON(_ obj: [String: Any]) {
        guard let ws = task,
              let data = try? JSONSerialization.data(withJSONObject: obj),
              let text = String(data: data, encoding: .utf8)
        else { return }
        ws.send(.string(text)) { _ in }
    }

    private func readLoop(ws: URLSessionWebSocketTask) async {
        while !Task.isCancelled {
            do {
                let message = try await ws.receive()
                switch message {
                case .string(let text):
                    handleText(text)
                case .data(let data):
                    handleBinary(data)
                @unknown default:
                    break
                }
            } catch {
                break
            }
        }
    }

    private func handleText(_ text: String) {
        guard let data = text.data(using: .utf8),
              let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let type = json["type"] as? String
        else { return }
        if type == "subscribed", let list = json["targets"] as? [String] {
            subscribedTargets = list
        } else if type == "target_state",
                  let target = json["target"] as? String,
                  let st = json["state"] as? String
        {
            states[target] = st
        }
    }

    private func handleBinary(_ data: Data) {
        guard data.count > 7, data[0] == 0x10 else { return }
        let idx = Int(data[1])
        guard idx >= 0, idx < subscribedTargets.count else { return }
        let target = subscribedTargets[idx]
        let payload = data.subdata(in: 7..<data.count)
        guard let img = PlatformImage(data: payload) else { return }
        states[target] = "live"
        images[target] = img
    }
}
