import Foundation

enum DeepLinkBotPanel: String, CaseIterable, Equatable, Hashable, Sendable {
    case chat
    case detail
    case info
    case files
    case stage

    static func parse(_ raw: String?) -> DeepLinkBotPanel {
        guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !trimmed.isEmpty,
              let parsed = DeepLinkBotPanel(rawValue: trimmed) else {
            return .chat
        }
        return parsed
    }
}

enum DeepLinkSettingsTab: String, CaseIterable, Equatable, Hashable, Sendable {
    case general
    case models
    case context
    case memory
    case desktop
    case remote

    static func parse(_ raw: String?) -> DeepLinkSettingsTab? {
        guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !trimmed.isEmpty else {
            return nil
        }
        return DeepLinkSettingsTab(rawValue: trimmed)
    }
}

enum DeepLinkAction: Equatable, Sendable {
    case connect(link: String, token: String?, botId: String? = nil, ephemeral: Bool = false)
    case bot(
        id: String,
        panel: DeepLinkBotPanel,
        stageKind: String? = nil,
        taskId: String? = nil,
        rippleId: String? = nil,
        path: String? = nil,
        scroll: String? = nil
    )
    case settings(tab: DeepLinkSettingsTab?)
    case closeSettings
    case createBot
    case desktop(target: String, botId: String?)
    case interrupt(botId: String)
    case appearance
}

struct DeepLinkRoute: Equatable, Sendable {
    static let supportedSchemes: Set<String> = ["pebble", "bothub"]

    let action: DeepLinkAction
    let theme: String?
    let lang: String?

    static func normalizeTheme(_ raw: String?) -> String? {
        guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !trimmed.isEmpty else {
            return nil
        }
        switch trimmed {
        case "dark", "light", "system":
            return trimmed
        default:
            return nil
        }
    }

    static func normalizeLang(_ raw: String?) -> String? {
        guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !trimmed.isEmpty else {
            return nil
        }
        switch trimmed {
        case "zh-cn", "zh_cn", "zh-hans", "zh":
            return "zh-CN"
        case "en":
            return "en"
        case "system":
            return "system"
        default:
            return nil
        }
    }

    static func parseBoolFlag(_ raw: String?) -> Bool {
        guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !trimmed.isEmpty else {
            return false
        }
        return trimmed == "1" || trimmed == "true"
    }

    static func normalizeStageKind(_ raw: String?) -> String? {
        guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !trimmed.isEmpty else {
            return nil
        }
        switch trimmed {
        case "task", "ripple", "file", "files", "desktop", "new":
            return trimmed
        default:
            return nil
        }
    }

    static func normalizeScroll(_ raw: String?) -> String? {
        guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
              !trimmed.isEmpty else {
            return nil
        }
        switch trimmed {
        case "top", "bottom":
            return trimmed
        default:
            return nil
        }
    }

    static func parse(_ raw: String) -> DeepLinkRoute? {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, let url = URL(string: trimmed) else { return nil }
        return parse(url)
    }

    static func parse(_ url: URL) -> DeepLinkRoute? {
        guard let scheme = url.scheme?.lowercased(),
              supportedSchemes.contains(scheme) else {
            return nil
        }

        var host = (url.host ?? "").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        var parts = url.pathComponents.filter { $0 != "/" }
        if host.isEmpty, let first = parts.first {
            host = first.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            parts = Array(parts.dropFirst())
        }
        guard !host.isEmpty else { return nil }

        let queryItems = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems ?? []
        func queryValue(_ name: String) -> String? {
            for item in queryItems where item.name.caseInsensitiveCompare(name) == .orderedSame {
                guard let value = item.value?.trimmingCharacters(in: .whitespacesAndNewlines),
                      !value.isEmpty else {
                    continue
                }
                return value
            }
            return nil
        }

        let theme = normalizeTheme(queryValue("theme"))
        let lang = normalizeLang(queryValue("lang"))

        let action: DeepLinkAction
        switch host {
        case "connect":
            guard let link = queryValue("link") else { return nil }
            let token = queryValue("token")
            let botId = queryValue("bot")
            let ephemeral = parseBoolFlag(queryValue("ephemeral"))
            action = .connect(link: link, token: token, botId: botId, ephemeral: ephemeral)
        case "bot":
            guard let botId = parts.first?.trimmingCharacters(in: .whitespacesAndNewlines),
                  !botId.isEmpty else {
                return nil
            }
            let rawPanel = queryValue("panel")
            let taskId = queryValue("taskId")
            let rippleId = queryValue("rippleId")
            let path = queryValue("path")
            let explicitStageKind = normalizeStageKind(queryValue("kind"))
            let stageKind: String? = {
                if let explicitStageKind { return explicitStageKind }
                if taskId != nil { return "task" }
                if rippleId != nil { return "ripple" }
                if path != nil { return "file" }
                return nil
            }()
            let panel: DeepLinkBotPanel = {
                if rawPanel == nil, stageKind != nil {
                    return .stage
                }
                return DeepLinkBotPanel.parse(rawPanel)
            }()
            let scroll = normalizeScroll(queryValue("scroll"))
            action = .bot(
                id: botId,
                panel: panel,
                stageKind: stageKind,
                taskId: taskId,
                rippleId: rippleId,
                path: path,
                scroll: scroll
            )
        case "settings":
            let tab = DeepLinkSettingsTab.parse(parts.first ?? queryValue("tab"))
            action = .settings(tab: tab)
        case "close-settings":
            action = .closeSettings
        case "create-bot":
            action = .createBot
        case "desktop":
            let target = queryValue("target") ?? "local"
            let botId = queryValue("bot")
            action = .desktop(target: target, botId: botId)
        case "interrupt":
            guard let botId = parts.first?.trimmingCharacters(in: .whitespacesAndNewlines),
                  !botId.isEmpty else {
                return nil
            }
            action = .interrupt(botId: botId)
        case "appearance":
            action = .appearance
        default:
            return nil
        }

        return DeepLinkRoute(action: action, theme: theme, lang: lang)
    }
}

struct RegressionLaunchConfig: Equatable, Sendable {
    let url: String
    let token: String
    let theme: String?
    let lang: String?
    let initialRoute: DeepLinkRoute?
    let cmdFile: String?
    let ackFile: String?

    init(
        url: String,
        token: String,
        theme: String?,
        lang: String?,
        initialRoute: DeepLinkRoute?,
        cmdFile: String? = nil,
        ackFile: String? = nil
    ) {
        self.url = url
        self.token = token
        self.theme = theme
        self.lang = lang
        self.initialRoute = initialRoute
        self.cmdFile = cmdFile
        self.ackFile = ackFile
    }

    /// Validates that a URL string is strictly an HTTP loopback origin with an explicit port:
    /// `http://127.0.0.1:<port>`, `http://localhost:<port>`, or `http://[::1]:<port>`.
    /// Rejects non-HTTP schemes, non-loopback hosts, userinfo, paths, queries, fragments, or missing/invalid ports.
    static func validateLoopbackURL(_ raw: String?) -> String? {
        guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines),
              !trimmed.isEmpty else {
            return nil
        }
        guard trimmed.rangeOfCharacter(from: .whitespacesAndNewlines) == nil,
              let components = URLComponents(string: trimmed),
              components.scheme?.lowercased() == "http",
              components.user == nil,
              components.password == nil,
              components.query == nil,
              components.fragment == nil,
              components.path.isEmpty || components.path == "/",
              let port = components.port,
              (1...65535).contains(port),
              let rawHost = components.host?.lowercased(),
              !rawHost.isEmpty else {
            return nil
        }

        switch rawHost {
        case "127.0.0.1":
            return "http://127.0.0.1:\(port)"
        case "localhost":
            return "http://localhost:\(port)"
        case "::1", "[::1]":
            return "http://[::1]:\(port)"
        default:
            return nil
        }
    }

    /// Validates a regression command/ack control file path.
    /// Requires a clean absolute file path with no control characters or `..` traversal components.
    /// `from(environment:)` already requires `PEBBLE_REGRESSION_URL` to be a valid loopback origin.
    static func validateControlFilePath(_ raw: String?) -> String? {
        guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines),
              !trimmed.isEmpty else {
            return nil
        }
        guard trimmed.hasPrefix("/"),
              !trimmed.hasSuffix("/"),
              !trimmed.contains("\0"),
              !trimmed.contains("\n"),
              !trimmed.contains("\r") else {
            return nil
        }
        let segments = trimmed.split(separator: "/", omittingEmptySubsequences: false)
        if segments.contains("..") || segments.last == "." || segments.last == ".." {
            return nil
        }
        let standardized = (trimmed as NSString).standardizingPath
        guard standardized.hasPrefix("/"),
              standardized != "/",
              !standardized.hasSuffix("/") else {
            return nil
        }
        return standardized
    }

    static func from(environment: [String: String]) -> RegressionLaunchConfig? {
        guard let validURL = validateLoopbackURL(environment["PEBBLE_REGRESSION_URL"]) else {
            return nil
        }
        let token = (environment["PEBBLE_REGRESSION_TOKEN"] ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let theme = DeepLinkRoute.normalizeTheme(environment["PEBBLE_REGRESSION_THEME"])
        let lang = DeepLinkRoute.normalizeLang(environment["PEBBLE_REGRESSION_LANG"])
        let initialRoute = environment["PEBBLE_REGRESSION_ROUTE"].flatMap { DeepLinkRoute.parse($0) }
        let cmdFile = validateControlFilePath(environment["PEBBLE_REGRESSION_CMD_FILE"])
        let rawAckFile = validateControlFilePath(environment["PEBBLE_REGRESSION_ACK_FILE"])
        let ackFile = (rawAckFile != nil && rawAckFile != cmdFile) ? rawAckFile : nil
        return RegressionLaunchConfig(
            url: validURL,
            token: token,
            theme: theme,
            lang: lang,
            initialRoute: initialRoute,
            cmdFile: cmdFile,
            ackFile: ackFile
        )
    }

    static func fromProcessEnvironment() -> RegressionLaunchConfig? {
        from(environment: ProcessInfo.processInfo.environment)
    }
}

struct RegressionCommandPayload: Codable, Equatable, Sendable {
    let seq: Int
    let url: String
}

struct RegressionAckPayload: Codable, Equatable, Sendable {
    let seq: Int
    let ok: Bool
    let url: String
}

enum RegressionCommandChannel {
    static func readCommand(from path: String) -> RegressionCommandPayload? {
        guard let data = try? Data(contentsOf: URL(fileURLWithPath: path)),
              !data.isEmpty,
              let payload = try? JSONDecoder().decode(RegressionCommandPayload.self, from: data) else {
            return nil
        }
        return payload
    }

    @discardableResult
    static func writeAck(_ ack: RegressionAckPayload, to path: String) -> Bool {
        let destURL = URL(fileURLWithPath: path)
        let tmpURL = URL(fileURLWithPath: "\(path).tmp.\(ProcessInfo.processInfo.processIdentifier)")
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        guard let data = try? encoder.encode(ack) else { return false }
        do {
            let parent = destURL.deletingLastPathComponent()
            try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true)
            try data.write(to: tmpURL)
            if rename(tmpURL.path, destURL.path) != 0 {
                try? FileManager.default.removeItem(at: tmpURL)
                return false
            }
            return true
        } catch {
            try? FileManager.default.removeItem(at: tmpURL)
            return false
        }
    }
}
