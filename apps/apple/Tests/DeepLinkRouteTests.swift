import Foundation

@main
enum DeepLinkRouteTests {
    private static var passed = 0
    private static var failed = 0

    private static func expectEqual<T: Equatable>(
        _ actual: T,
        _ expected: T,
        _ label: String,
        file: StaticString = #file,
        line: UInt = #line
    ) {
        if actual == expected {
            passed += 1
        } else {
            failed += 1
            fputs("FAIL [\(label)] (\(file):\(line))\n  expected: \(expected)\n  actual:   \(actual)\n", stderr)
        }
    }

    private static func expectNil<T>(
        _ actual: T?,
        _ label: String,
        file: StaticString = #file,
        line: UInt = #line
    ) {
        if actual == nil {
            passed += 1
        } else {
            failed += 1
            fputs("FAIL [\(label)] (\(file):\(line))\n  expected: nil\n  actual:   \(String(describing: actual))\n", stderr)
        }
    }

    static func main() {
        // MARK: - Scheme & Invalid URL Tests

        expectNil(DeepLinkRoute.parse("https://example.com/bot/assistant"), "reject https scheme")
        expectNil(DeepLinkRoute.parse("http://127.0.0.1:3789/settings"), "reject http scheme")
        expectNil(DeepLinkRoute.parse("pebble://"), "reject empty host")
        expectNil(DeepLinkRoute.parse("pebble:///"), "reject empty triple slash")
        expectNil(DeepLinkRoute.parse("pebble://unknown/foo"), "reject unknown route")
        expectNil(DeepLinkRoute.parse("   "), "reject blank string")

        // Legacy bothub:// scheme & case-insensitive scheme
        expectEqual(
            DeepLinkRoute.parse("bothub://bot/assistant"),
            DeepLinkRoute(action: .bot(id: "assistant", panel: .chat), theme: nil, lang: nil),
            "legacy bothub scheme"
        )
        expectEqual(
            DeepLinkRoute.parse("PEBBLE://CREATE-BOT?THEME=DARK&LANG=EN"),
            DeepLinkRoute(action: .createBot, theme: "dark", lang: "en"),
            "case-insensitive scheme host and params"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble:///settings/models"),
            DeepLinkRoute(action: .settings(tab: .models), theme: nil, lang: nil),
            "triple slash fallback"
        )

        // MARK: - Connect Route Tests

        expectEqual(
            DeepLinkRoute.parse("pebble://connect?link=http%3A%2F%2F127.0.0.1%3A45678"),
            DeepLinkRoute(action: .connect(link: "http://127.0.0.1:45678", token: nil), theme: nil, lang: nil),
            "connect without token"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://connect?link=http%3A%2F%2F127.0.0.1%3A45678&token=secret-123&theme=dark&lang=zh-CN"),
            DeepLinkRoute(action: .connect(link: "http://127.0.0.1:45678", token: "secret-123"), theme: "dark", lang: "zh-CN"),
            "connect with token theme and lang"
        )
        expectEqual(
            DeepLinkRoute.parse("bothub://connect?link=tailcat%3A%2F%2Fnode.ts.net%3Ftoken%3Dabc&token="),
            DeepLinkRoute(action: .connect(link: "tailcat://node.ts.net?token=abc", token: nil), theme: nil, lang: nil),
            "connect blank token becomes nil"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://connect?link=tailcat%3A%2F%2Fconnect%2Ftc123%3Fport%3D3789%23token%3Dabc%252B1&bot=e2e-reg-01"),
            DeepLinkRoute(action: .connect(link: "tailcat://connect/tc123?port=3789#token=abc%2B1", token: nil, botId: "e2e-reg-01"), theme: nil, lang: nil),
            "connect with bot query param"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://connect?link=http%3A%2F%2F127.0.0.1%3A45678&token=tok&bot=%20&theme=light"),
            DeepLinkRoute(action: .connect(link: "http://127.0.0.1:45678", token: "tok", botId: nil), theme: "light", lang: nil),
            "connect blank bot becomes nil"
        )
        expectNil(DeepLinkRoute.parse("pebble://connect"), "connect missing link")
        expectNil(DeepLinkRoute.parse("pebble://connect?link=&token=abc"), "connect empty link")

        // MARK: - Bot Route Tests

        expectEqual(
            DeepLinkRoute.parse("pebble://bot/assistant"),
            DeepLinkRoute(action: .bot(id: "assistant", panel: .chat), theme: nil, lang: nil),
            "bot default chat panel"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://bot/assistant?panel=chat"),
            DeepLinkRoute(action: .bot(id: "assistant", panel: .chat), theme: nil, lang: nil),
            "bot explicit chat panel"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://bot/coder?panel=detail&theme=light&lang=en"),
            DeepLinkRoute(action: .bot(id: "coder", panel: .detail), theme: "light", lang: "en"),
            "bot detail panel"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://bot/coder?panel=info"),
            DeepLinkRoute(action: .bot(id: "coder", panel: .info), theme: nil, lang: nil),
            "bot info panel"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://bot/coder?panel=files"),
            DeepLinkRoute(action: .bot(id: "coder", panel: .files), theme: nil, lang: nil),
            "bot files panel"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://bot/coder?panel=stage"),
            DeepLinkRoute(action: .bot(id: "coder", panel: .stage), theme: nil, lang: nil),
            "bot stage panel"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://bot/coder?panel=unknown"),
            DeepLinkRoute(action: .bot(id: "coder", panel: .chat), theme: nil, lang: nil),
            "bot unknown panel falls back to chat"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://bot/my%20bot?panel=DETAIL"),
            DeepLinkRoute(action: .bot(id: "my bot", panel: .detail), theme: nil, lang: nil),
            "bot percent-encoded id and uppercase panel"
        )
        expectNil(DeepLinkRoute.parse("pebble://bot"), "bot missing id")
        expectNil(DeepLinkRoute.parse("pebble://bot/"), "bot empty id")

        // MARK: - Settings & Close Settings Tests

        expectEqual(
            DeepLinkRoute.parse("pebble://settings"),
            DeepLinkRoute(action: .settings(tab: nil), theme: nil, lang: nil),
            "settings without tab"
        )
        for tab in DeepLinkSettingsTab.allCases {
            expectEqual(
                DeepLinkRoute.parse("pebble://settings/\(tab.rawValue)?theme=dark"),
                DeepLinkRoute(action: .settings(tab: tab), theme: "dark", lang: nil),
                "settings tab \(tab.rawValue)"
            )
        }
        expectEqual(
            DeepLinkRoute.parse("pebble://settings/MEMORY/?lang=zh-cn"),
            DeepLinkRoute(action: .settings(tab: .memory), theme: nil, lang: "zh-CN"),
            "settings uppercase tab with trailing slash and lowercase lang"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://settings/nonexistent"),
            DeepLinkRoute(action: .settings(tab: nil), theme: nil, lang: nil),
            "settings unknown tab falls back to nil"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://close-settings?theme=system&lang=system"),
            DeepLinkRoute(action: .closeSettings, theme: "system", lang: "system"),
            "close-settings with system theme and lang"
        )

        // MARK: - Create Bot, Desktop, Interrupt, Appearance Tests

        expectEqual(
            DeepLinkRoute.parse("pebble://create-bot?theme=light"),
            DeepLinkRoute(action: .createBot, theme: "light", lang: nil),
            "create-bot"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://desktop"),
            DeepLinkRoute(action: .desktop(target: "local", botId: nil), theme: nil, lang: nil),
            "desktop defaults to local target"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://desktop?target=virtual%3A1&bot=coder&theme=dark"),
            DeepLinkRoute(action: .desktop(target: "virtual:1", botId: "coder"), theme: "dark", lang: nil),
            "desktop with target and bot"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://interrupt/assistant"),
            DeepLinkRoute(action: .interrupt(botId: "assistant"), theme: nil, lang: nil),
            "interrupt bot"
        )
        expectNil(DeepLinkRoute.parse("pebble://interrupt"), "interrupt missing bot id")
        expectEqual(
            DeepLinkRoute.parse("pebble://appearance?theme=dark&lang=zh-CN"),
            DeepLinkRoute(action: .appearance, theme: "dark", lang: "zh-CN"),
            "appearance route"
        )
        expectEqual(
            DeepLinkRoute.parse("pebble://appearance?theme=invalid&lang=fr"),
            DeepLinkRoute(action: .appearance, theme: nil, lang: nil),
            "appearance ignores invalid theme and lang"
        )

        // MARK: - Loopback URL Validator & Regression Launch Config Tests

        expectEqual(
            RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.1:45678"),
            "http://127.0.0.1:45678",
            "valid ipv4 loopback"
        )
        expectEqual(
            RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.1:45678/"),
            "http://127.0.0.1:45678",
            "valid ipv4 loopback trims trailing slash"
        )
        expectEqual(
            RegressionLaunchConfig.validateLoopbackURL("HTTP://LOCALHOST:8080"),
            "http://localhost:8080",
            "valid localhost case-insensitive"
        )
        expectEqual(
            RegressionLaunchConfig.validateLoopbackURL("http://[::1]:9000"),
            "http://[::1]:9000",
            "valid ipv6 loopback"
        )
        expectEqual(
            RegressionLaunchConfig.validateLoopbackURL("  http://[::1]:9000/  "),
            "http://[::1]:9000",
            "valid ipv6 loopback trimmed"
        )

        // Security rejection cases
        expectNil(RegressionLaunchConfig.validateLoopbackURL(nil), "reject nil url")
        expectNil(RegressionLaunchConfig.validateLoopbackURL(""), "reject empty url")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("https://127.0.0.1:45678"), "reject https loopback")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.1"), "reject missing port")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://localhost"), "reject localhost missing port")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://[::1]"), "reject ipv6 missing port")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.1:0"), "reject port 0")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.1:70000"), "reject port > 65535")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.2:8080"), "reject 127.0.0.2")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://0.0.0.0:8080"), "reject 0.0.0.0")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://192.168.1.10:8080"), "reject LAN IP")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://example.com:8080"), "reject remote domain")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://localhost.evil.com:8080"), "reject localhost subdomain spoof")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.1@evil.com:8080"), "reject userinfo spoof")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://user:pass@127.0.0.1:8080"), "reject userinfo on loopback")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.1:8080/api"), "reject non-root path")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.1:8080?x=1"), "reject query string")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://127.0.0.1:8080#frag"), "reject fragment")
        expectNil(RegressionLaunchConfig.validateLoopbackURL("http://[::2]:8080"), "reject non-loopback ipv6")

        // RegressionLaunchConfig.from(environment:)
        expectNil(RegressionLaunchConfig.from(environment: [:]), "empty env disables regression mode")
        expectNil(
            RegressionLaunchConfig.from(environment: [
                "PEBBLE_REGRESSION_URL": "http://evil.com:8080",
                "PEBBLE_REGRESSION_THEME": "dark",
            ]),
            "non-loopback url disables regression mode"
        )
        expectEqual(
            RegressionLaunchConfig.from(environment: [
                "PEBBLE_REGRESSION_URL": "http://127.0.0.1:41234/",
                "PEBBLE_REGRESSION_TOKEN": " reg-token ",
                "PEBBLE_REGRESSION_THEME": "DARK",
                "PEBBLE_REGRESSION_LANG": "zh-CN",
                "PEBBLE_REGRESSION_ROUTE": "pebble://bot/assistant?panel=detail",
            ]),
            RegressionLaunchConfig(
                url: "http://127.0.0.1:41234",
                token: "reg-token",
                theme: "dark",
                lang: "zh-CN",
                initialRoute: DeepLinkRoute(action: .bot(id: "assistant", panel: .detail), theme: nil, lang: nil)
            ),
            "valid regression launch config"
        )
        expectEqual(
            RegressionLaunchConfig.from(environment: [
                "PEBBLE_REGRESSION_URL": "http://localhost:41234",
                "PEBBLE_REGRESSION_THEME": "bogus",
                "PEBBLE_REGRESSION_LANG": "bogus",
                "PEBBLE_REGRESSION_ROUTE": "https://not-pebble.example",
            ]),
            RegressionLaunchConfig(
                url: "http://localhost:41234",
                token: "",
                theme: nil,
                lang: nil,
                initialRoute: nil
            ),
            "regression config ignores invalid optional fields"
        )

        if failed > 0 {
            fputs("DeepLinkRouteTests: \(passed) passed, \(failed) failed\n", stderr)
            exit(1)
        }
        print("DeepLinkRouteTests: \(passed) passed, 0 failed")
    }
}
