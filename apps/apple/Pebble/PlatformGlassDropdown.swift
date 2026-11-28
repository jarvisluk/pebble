import SwiftUI

#if os(macOS)
import AppKit
#endif

enum HubDropdownKeyAction {
    case moveUp
    case moveDown
    case confirm
}

/// Cross-platform toolbar dropdown trigger.
/// - iOS / iPadOS: uses native `Menu` (system Liquid Glass dropdown on iOS 26+).
/// - macOS: uses a toolbar `Button` anchored to a borderless Liquid Glass `NSPanel`
///   (`.glassEffect(.regular, in: RoundedRectangle(...))` on macOS 26+, `.ultraThinMaterial` fallback),
///   preserving full-color avatars in both the toolbar button and the floating glass list.
struct HubToolbarGlassDropdown<TriggerLabel: View, DropdownContent: View, NativeMenuContent: View>: View {
    @Binding var isPresented: Bool
    let helpText: String
    let accessibilityValue: String
    var onKeyNav: ((HubDropdownKeyAction) -> Void)?
    @ViewBuilder var triggerLabel: () -> TriggerLabel
    @ViewBuilder var dropdownContent: () -> DropdownContent
    @ViewBuilder var nativeMenuContent: () -> NativeMenuContent

    var body: some View {
        #if os(macOS)
        Button {
            isPresented.toggle()
        } label: {
            triggerLabel()
        }
        .help(helpText)
        .accessibilityLabel(helpText)
        .accessibilityValue(accessibilityValue)
        .background(
            MacGlassDropdownAnchor(
                isPresented: $isPresented,
                onKeyNav: onKeyNav,
                content: dropdownContent
            )
            .allowsHitTesting(false)
        )
        #else
        Menu {
            nativeMenuContent()
        } label: {
            triggerLabel()
        }
        .accessibilityLabel(helpText)
        .accessibilityValue(accessibilityValue)
        #endif
    }
}

#if os(macOS)
private struct MacGlassDropdownSurface<Content: View>: View {
    let palette: Palette
    let colorScheme: ColorScheme
    let content: Content

    private let outerPad: CGFloat = 24
    private let cornerRadius: CGFloat = 16

    var body: some View {
        let shape = RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
        let card = content
            .padding(6)
            .frame(minWidth: 188, maxWidth: 264, alignment: .leading)

        Group {
            if #available(macOS 26.0, *) {
                card
                    .glassEffect(.regular, in: shape)
                    .shadow(
                        color: .black.opacity(colorScheme == .dark ? 0.38 : 0.14),
                        radius: 18,
                        x: 0,
                        y: 8
                    )
            } else {
                card
                    .background(.ultraThinMaterial, in: shape)
                    .overlay(shape.stroke(palette.s2, lineWidth: 0.75))
                    .shadow(
                        color: .black.opacity(colorScheme == .dark ? 0.38 : 0.14),
                        radius: 18,
                        x: 0,
                        y: 8
                    )
            }
        }
        .padding(outerPad)
        .environment(\.palette, palette)
        .environment(\.colorScheme, colorScheme)
    }
}

private final class MacGlassDropdownPanel: NSPanel {
    override var canBecomeKey: Bool { false }
    override var canBecomeMain: Bool { false }
}

private struct MacGlassDropdownAnchor<DropdownContent: View>: NSViewRepresentable {
    @Environment(\.palette) private var palette
    @Environment(\.colorScheme) private var colorScheme

    @Binding var isPresented: Bool
    var onKeyNav: ((HubDropdownKeyAction) -> Void)?
    @ViewBuilder var content: () -> DropdownContent

    func makeCoordinator() -> Coordinator {
        Coordinator(parent: self)
    }

    func makeNSView(context: Context) -> NSView {
        let view = NSView(frame: .zero)
        view.translatesAutoresizingMaskIntoConstraints = false
        context.coordinator.anchorView = view
        return view
    }

    func updateNSView(_ nsView: NSView, context: Context) {
        context.coordinator.parent = self
        context.coordinator.anchorView = nsView
        if isPresented {
            context.coordinator.presentOrUpdate()
        } else {
            context.coordinator.dismiss()
        }
    }

    static func dismantleNSView(_ nsView: NSView, coordinator: Coordinator) {
        coordinator.dismiss()
    }

    @MainActor
    final class Coordinator: NSObject {
        var parent: MacGlassDropdownAnchor
        weak var anchorView: NSView?

        private var panel: MacGlassDropdownPanel?
        private var hostingView: NSHostingView<MacGlassDropdownSurface<DropdownContent>>?
        private var localMonitor: Any?
        private var windowObservers: [NSObjectProtocol] = []
        private let outerPad: CGFloat = 24
        private let anchorGap: CGFloat = 6

        init(parent: MacGlassDropdownAnchor) {
            self.parent = parent
        }

        private func makeSurface() -> MacGlassDropdownSurface<DropdownContent> {
            MacGlassDropdownSurface(
                palette: parent.palette,
                colorScheme: parent.colorScheme,
                content: parent.content()
            )
        }

        private func anchorScreenRect() -> NSRect? {
            guard let anchorView, let window = anchorView.window else { return nil }
            let rectInWindow = anchorView.convert(anchorView.bounds, to: nil)
            return window.convertToScreen(rectInWindow)
        }

        func presentOrUpdate() {
            guard let anchorView, let parentWindow = anchorView.window else { return }
            let surface = makeSurface()

            if let panel, let hostingView {
                hostingView.rootView = surface
                panel.appearance = parentWindow.effectiveAppearance
                resizeAndPosition(panel: panel, hostingView: hostingView, parentWindow: parentWindow)
                return
            }

            let hosting = NSHostingView(rootView: surface)
            hosting.translatesAutoresizingMaskIntoConstraints = false

            let panel = MacGlassDropdownPanel(
                contentRect: .zero,
                styleMask: [.borderless, .nonactivatingPanel],
                backing: .buffered,
                defer: false
            )
            panel.isOpaque = false
            panel.backgroundColor = .clear
            panel.hasShadow = false
            panel.level = .popUpMenu
            panel.hidesOnDeactivate = true
            panel.isReleasedWhenClosed = false
            panel.collectionBehavior = [.transient, .ignoresCycle, .fullScreenAuxiliary]
            panel.appearance = parentWindow.effectiveAppearance
            panel.contentView = hosting

            self.panel = panel
            self.hostingView = hosting

            resizeAndPosition(panel: panel, hostingView: hosting, parentWindow: parentWindow)
            parentWindow.addChildWindow(panel, ordered: .above)
            panel.orderFront(nil)

            installMonitors(for: parentWindow)
        }

        private func resizeAndPosition(
            panel: NSPanel,
            hostingView: NSHostingView<MacGlassDropdownSurface<DropdownContent>>,
            parentWindow: NSWindow
        ) {
            hostingView.layoutSubtreeIfNeeded()
            let fit = hostingView.fittingSize
            let width = max(fit.width, 188 + outerPad * 2)
            let height = max(fit.height, 44 + outerPad * 2)

            guard let anchorRect = anchorScreenRect() else {
                panel.setContentSize(NSSize(width: width, height: height))
                return
            }

            // Align the visible glass card's top-left corner directly below the toolbar trigger pill.
            var originX = anchorRect.minX - outerPad - 4
            var originY = anchorRect.minY - anchorGap - (height - outerPad)

            if let visible = (parentWindow.screen ?? NSScreen.main)?.visibleFrame {
                let minVisibleX = visible.minX + 8 - outerPad
                let maxVisibleX = visible.maxX - 8 - width + outerPad
                if maxVisibleX >= minVisibleX {
                    originX = min(max(originX, minVisibleX), maxVisibleX)
                }
                let minVisibleY = visible.minY + 8 - outerPad
                if originY < minVisibleY {
                    originY = minVisibleY
                }
            }

            panel.setFrame(
                NSRect(x: round(originX), y: round(originY), width: ceil(width), height: ceil(height)),
                display: true
            )
        }

        private func installMonitors(for parentWindow: NSWindow) {
            removeMonitors()

            localMonitor = NSEvent.addLocalMonitorForEvents(
                matching: [.leftMouseDown, .rightMouseDown, .keyDown]
            ) { [weak self] event in
                guard let self, let panel = self.panel else { return event }

                if event.type == .keyDown {
                    switch event.keyCode {
                    case 53: // Escape
                        self.closeFromEvent()
                        return nil
                    case 125: // Down arrow
                        self.parent.onKeyNav?(.moveDown)
                        return nil
                    case 126: // Up arrow
                        self.parent.onKeyNav?(.moveUp)
                        return nil
                    case 36, 76: // Return / Enter
                        self.parent.onKeyNav?(.confirm)
                        return nil
                    default:
                        return event
                    }
                }

                // Mouse click: check if inside the visible glass card or on the anchor button.
                let clickScreen: NSPoint
                if let eventWindow = event.window {
                    clickScreen = eventWindow.convertPoint(toScreen: event.locationInWindow)
                } else {
                    clickScreen = NSEvent.mouseLocation
                }

                let visibleCardFrame = panel.frame.insetBy(dx: self.outerPad - 2, dy: self.outerPad - 2)
                if visibleCardFrame.contains(clickScreen) {
                    return event
                }
                if let anchorRect = self.anchorScreenRect()?.insetBy(dx: -8, dy: -6),
                   anchorRect.contains(clickScreen) {
                    // Let the toolbar Button toggle isPresented closed without double-toggling.
                    return event
                }

                self.closeFromEvent()
                return event
            }

            let nc = NotificationCenter.default
            let names: [NSNotification.Name] = [
                NSWindow.didResignKeyNotification,
                NSWindow.willCloseNotification,
                NSWindow.didMoveNotification,
                NSWindow.didResizeNotification,
            ]
            windowObservers = names.map { name in
                nc.addObserver(forName: name, object: parentWindow, queue: .main) { [weak self] _ in
                    Task { @MainActor [weak self] in
                        self?.closeFromEvent()
                    }
                }
            }
        }

        private func closeFromEvent() {
            dismiss()
            if parent.isPresented {
                parent.isPresented = false
            }
        }

        private func removeMonitors() {
            if let localMonitor {
                NSEvent.removeMonitor(localMonitor)
                self.localMonitor = nil
            }
            let nc = NotificationCenter.default
            for token in windowObservers {
                nc.removeObserver(token)
            }
            windowObservers.removeAll()
        }

        func dismiss() {
            removeMonitors()
            if let panel {
                panel.parent?.removeChildWindow(panel)
                panel.orderOut(nil)
                panel.close()
                self.panel = nil
            }
            self.hostingView = nil
        }
    }
}
#endif
