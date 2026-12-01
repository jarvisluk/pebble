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
    case connect(link: String, token: String?, botId: String? = nil)
    case bot(id: String, panel: DeepLinkBotPanel)
    case settings(tab: DeepLinkSettingsTab?)
    case closeSettings
    case createBot
    case desktop(target: String, botId: String?)
    case interrupt(botId: String)
    case appearance
}

struct PendingDeepLinkConnect: Identifiable, Equatable, Sendable {
    let link: String
    let token: String
    let botId: String?
    let displayTarget: String
    let theme: String?
    let lang: String?

    var id: String { "\(displayTarget)|\(botId ?? "")" }

    init(link: String, token: String?, botId: String?, theme: String?, lang: String?) {
        self.link = link
        self.token = token ?? ""
        self.botId = botId
        self.displayTarget = DeepLinkRoute.sanitizedConnectDisplayTarget(link)
        self.theme = theme
        self.lang = lang
    }
}

struct PendingDeepLinkInterrupt: Identifiable, Equatable, Sendable {
    let botId: String
    let theme: String?
    let lang: String?

    var id: String { botId }
}

struct DeepLinkBuffer {
    private(set) var pendingURL: URL?
    private var handler: ((URL) -> Void)?

    mutating func deliver(_ url: URL) {
        if let handler {
            handler(url)
        } else {
            pendingURL = url
        }
    }

    mutating func registerHandler(_ newHandler: ((URL) -> Void)?) {
        handler = newHandler
        if let newHandler, let pending = pendingURL {
            pendingURL = nil
            newHandler(pending)
        }
    }
}

enum DeepLinkDecision: Equatable, Sendable {
    case reject
    case confirmConnect(PendingDeepLinkConnect)
    case confirmInterrupt(PendingDeepLinkInterrupt)
    case apply(DeepLinkRoute)
}

func isAllowedExternalWebURL(_ url: URL) -> Bool {
    guard let scheme = url.scheme?.lowercased(),
          scheme == "http" || scheme == "https",
          let host = url.host,
          !host.isEmpty else {
        return false
    }
    return true
}

func validatedExternalWebURL(_ raw: String?) -> URL? {
    guard let trimmed = raw?.trimmingCharacters(in: .whitespacesAndNewlines),
          !trimmed.isEmpty,
          trimmed.unicodeScalars.allSatisfy({ !CharacterSet.controlCharacters.contains($0) }),
          let url = URL(string: trimmed),
          isAllowedExternalWebURL(url) else {
        return nil
    }
    return url
}

struct ResolvedAPIRequestTarget: Equatable, Sendable {
    let url: URL
    let attachAuth: Bool
}

enum APIRequestTargetError: Error, Equatable, Sendable {
    case invalidAddress
    case crossOriginRejected
}

private func effectiveHTTPPort(scheme: String, port: Int?) -> Int? {
    if let port {
        return (1...65535).contains(port) ? port : nil
    }
    switch scheme.lowercased() {
    case "http": return 80
    case "https": return 443
    default: return nil
    }
}

private func isSameHTTPOrigin(_ a: URLComponents, _ b: URLComponents) -> Bool {
    guard let sA = a.scheme?.lowercased(), (sA == "http" || sA == "https"),
          let sB = b.scheme?.lowercased(), sA == sB,
          let hA = a.host?.lowercased(), !hA.isEmpty,
          let hB = b.host?.lowercased(), hA == hB,
          a.user == nil, a.password == nil,
          b.user == nil, b.password == nil,
          let pA = effectiveHTTPPort(scheme: sA, port: a.port),
          let pB = effectiveHTTPPort(scheme: sB, port: b.port),
          pA == pB else {
        return false
    }
    return true
}

/// Resolves an API request path against `base` while preventing authority/userinfo
/// injection (`@attacker.example/x`, `.attacker.example/x`, `//attacker.example/x`)
/// and enforcing identical scheme/host/effective-port with empty userinfo before
/// attaching `Authorization: Bearer`.
func resolveAPIRequestTarget(
    base: String,
    path: String,
    requireSameOrigin: Bool = false
) -> Result<ResolvedAPIRequestTarget, APIRequestTargetError> {
    var trimmedBase = base.trimmingCharacters(in: .whitespacesAndNewlines)
    while trimmedBase.hasSuffix("/") { trimmedBase.removeLast() }
    guard !trimmedBase.isEmpty,
          trimmedBase.unicodeScalars.allSatisfy({ !CharacterSet.controlCharacters.contains($0) }),
          let baseComps = URLComponents(string: trimmedBase),
          let baseScheme = baseComps.scheme?.lowercased(),
          (baseScheme == "http" || baseScheme == "https"),
          let baseHost = baseComps.host, !baseHost.isEmpty,
          baseComps.user == nil, baseComps.password == nil else {
        return .failure(.invalidAddress)
    }

    let trimmedPath = path.trimmingCharacters(in: .whitespacesAndNewlines)
    guard !trimmedPath.isEmpty,
          trimmedPath.unicodeScalars.allSatisfy({ !CharacterSet.controlCharacters.contains($0) }) else {
        return .failure(.invalidAddress)
    }

    let lower = trimmedPath.lowercased()
    if lower.hasPrefix("http://") || lower.hasPrefix("https://") {
        guard let targetComps = URLComponents(string: trimmedPath),
              let targetScheme = targetComps.scheme?.lowercased(),
              (targetScheme == "http" || targetScheme == "https"),
              let targetHost = targetComps.host, !targetHost.isEmpty,
              let targetURL = targetComps.url else {
            return .failure(.invalidAddress)
        }
        let sameOrigin = isSameHTTPOrigin(baseComps, targetComps)
        if requireSameOrigin && !sameOrigin {
            return .failure(.crossOriginRejected)
        }
        return .success(ResolvedAPIRequestTarget(url: targetURL, attachAuth: sameOrigin))
    }

    guard trimmedPath.hasPrefix("/"),
          !trimmedPath.hasPrefix("//"),
          !trimmedPath.hasPrefix("/\\"),
          !trimmedPath.contains("://") else {
        return .failure(.invalidAddress)
    }

    let full = trimmedBase + trimmedPath
    guard let targetComps = URLComponents(string: full),
          let targetURL = targetComps.url else {
        return .failure(.invalidAddress)
    }
    guard isSameHTTPOrigin(baseComps, targetComps) else {
        return .failure(.crossOriginRejected)
    }
    return .success(ResolvedAPIRequestTarget(url: targetURL, attachAuth: true))
}

func sanitizeTempFileName(_ raw: String, fallback: String = "file") -> String {
    func cleanSingleComponent(_ input: String) -> String {
        let stripped = input
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .unicodeScalars
            .filter { !CharacterSet.controlCharacters.contains($0) }
            .map(String.init)
            .joined()
            .replacingOccurrences(of: "\\", with: "/")
        let base = (stripped as NSString).lastPathComponent
            .replacingOccurrences(of: "/", with: "")
            .replacingOccurrences(of: "\\", with: "")
            .trimmingCharacters(in: .whitespacesAndNewlines)
        if base.isEmpty || base == "." || base == ".." {
            return ""
        }
        return base
    }
    let primary = cleanSingleComponent(raw)
    if !primary.isEmpty {
        return primary
    }
    let fb = cleanSingleComponent(fallback)
    return fb.isEmpty ? "file" : fb
}

struct DeepLinkRoute: Equatable, Sendable {
    static let supportedSchemes: Set<String> = ["pebble", "bothub"]
    static let allowedConnectSchemes: Set<String> = ["http", "https", "tailcat", "tailscale"]

    let action: DeepLinkAction
    let theme: String?
    let lang: String?

    static func isAllowedConnectLink(_ raw: String, allowBareHost: Bool = false) -> Bool {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty,
              trimmed.unicodeScalars.allSatisfy({ !CharacterSet.controlCharacters.contains($0) }),
              trimmed.rangeOfCharacter(from: .whitespacesAndNewlines) == nil else {
            return false
        }
        let base: String
        if let hash = trimmed.firstIndex(of: "#") {
            base = String(trimmed[..<hash]).trimmingCharacters(in: .whitespacesAndNewlines)
        } else {
            base = trimmed
        }
        guard !base.isEmpty else { return false }

        if let sep = base.range(of: "://") {
            let scheme = String(base[..<sep.lowerBound]).lowercased()
            guard allowedConnectSchemes.contains(scheme) else { return false }
            let rest = String(base[sep.upperBound...])
            guard !rest.isEmpty else { return false }
            guard let comps = URLComponents(string: base),
                  comps.user == nil,
                  comps.password == nil else {
                return false
            }
            if scheme == "http" || scheme == "https" {
                guard let host = comps.host, !host.isEmpty else { return false }
            }
            return true
        }

        guard allowBareHost else { return false }
        guard let comps = URLComponents(string: "http://\(base)"),
              comps.user == nil,
              comps.password == nil,
              let host = comps.host,
              !host.isEmpty else {
            return false
        }
        // Reject scheme-like prefixes such as `javascript:alert(1)` or `tel:123` where `:` is not a valid host:port.
        if base.contains(":"), !base.hasPrefix("[") {
            let blockedPrefixes: Set<String> = ["javascript", "data", "file", "mailto", "tel", "sms", "smb", "ssh", "about", "vbscript"]
            if blockedPrefixes.contains(host.lowercased()) {
                return false
            }
            guard let port = comps.port, (1...65535).contains(port) else { return false }
        }
        return true
    }

    static func sanitizedConnectDisplayTarget(_ raw: String) -> String {
        let cleaned = raw
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .unicodeScalars
            .filter { !CharacterSet.controlCharacters.contains($0) }
            .map(String.init)
            .joined()
        let withoutFragment: String
        if let hash = cleaned.firstIndex(of: "#") {
            withoutFragment = String(cleaned[..<hash]).trimmingCharacters(in: .whitespacesAndNewlines)
        } else {
            withoutFragment = cleaned
        }
        guard var comps = URLComponents(string: withoutFragment) else {
            return withoutFragment
        }
        comps.fragment = nil
        if let items = comps.queryItems {
            let filtered = items.filter { $0.name.caseInsensitiveCompare("token") != .orderedSame }
            comps.queryItems = filtered.isEmpty ? nil : filtered
        }
        return comps.string ?? withoutFragment
    }

    static func decide(_ route: DeepLinkRoute, regressionConfig: RegressionLaunchConfig? = nil) -> DeepLinkDecision {
        switch route.action {
        case let .connect(link, token, botId):
            guard isAllowedConnectLink(link) else {
                return .reject
            }
            if regressionConfig != nil, let validLoopback = RegressionLaunchConfig.validateLoopbackURL(link) {
                return .apply(DeepLinkRoute(
                    action: .connect(link: validLoopback, token: token, botId: botId),
                    theme: route.theme,
                    lang: route.lang
                ))
            }
            return .confirmConnect(PendingDeepLinkConnect(
                link: link,
                token: token,
                botId: botId,
                theme: route.theme,
                lang: route.lang
            ))
        case let .interrupt(botId):
            let trimmed = botId.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty else { return .reject }
            return .confirmInterrupt(PendingDeepLinkInterrupt(
                botId: trimmed,
                theme: route.theme,
                lang: route.lang
            ))
        default:
            return .apply(route)
        }
    }

    /// Converts a buffered cold-launch `.interrupt` route into a confirmation payload
    /// without mutating theme/lang prior to explicit user confirmation.
    static func pendingInterrupt(from route: DeepLinkRoute) -> PendingDeepLinkInterrupt? {
        guard case let .interrupt(botId) = route.action else { return nil }
        let trimmed = botId.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }
        return PendingDeepLinkInterrupt(botId: trimmed, theme: route.theme, lang: route.lang)
    }

    /// On macOS, Stage (`router.desktop`) renders inline in the window while sheets present
    /// above it, so SheetHost must host confirmation alerts even when Stage is open.
    /// On iOS, `router.desktop` is presented as a `.fullScreenCover` which hosts alerts itself.
    static func shouldPresentConfirmationOnSheet(macStage: Bool, hasDesktop: Bool) -> Bool {
        macStage || !hasDesktop
    }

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
            action = .connect(link: link, token: token, botId: botId)
        case "bot":
            guard let botId = parts.first?.trimmingCharacters(in: .whitespacesAndNewlines),
                  !botId.isEmpty else {
                return nil
            }
            let panel = DeepLinkBotPanel.parse(queryValue("panel"))
            action = .bot(id: botId, panel: panel)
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

    static func from(environment: [String: String]) -> RegressionLaunchConfig? {
        guard let validURL = validateLoopbackURL(environment["PEBBLE_REGRESSION_URL"]) else {
            return nil
        }
        let token = (environment["PEBBLE_REGRESSION_TOKEN"] ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let theme = DeepLinkRoute.normalizeTheme(environment["PEBBLE_REGRESSION_THEME"])
        let lang = DeepLinkRoute.normalizeLang(environment["PEBBLE_REGRESSION_LANG"])
        let initialRoute = environment["PEBBLE_REGRESSION_ROUTE"].flatMap { DeepLinkRoute.parse($0) }
        return RegressionLaunchConfig(
            url: validURL,
            token: token,
            theme: theme,
            lang: lang,
            initialRoute: initialRoute
        )
    }

    static func fromProcessEnvironment() -> RegressionLaunchConfig? {
        from(environment: ProcessInfo.processInfo.environment)
    }
}
