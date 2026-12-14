#if os(macOS)
import AppKit
import SwiftUI

/// Where the mailbox window's traffic lights sit: `MailHeaderMetrics.trafficLightsLeadingInset`
/// in, centred in the `MailHeaderMetrics.titleBarHeight` band, on the headers' controls row and
/// above the rail (Superhuman places its own the same way). The system buttons stay the system
/// buttons (hover glyphs, full screen, the inactive grey, accessibility); only their place moves.
enum MailWindowTrafficLightLayout {
    static let buttonTypes: [NSWindow.ButtonType] = [.closeButton, .miniaturizeButton, .zoomButton]
    /// The gap AppKit leaves between the buttons, read once from a window whose buttons are
    /// still where AppKit put them (9 pt between 14 pt frames on macOS 27); never read back
    /// later, since mid-relayout the buttons can be half ours and half AppKit's.
    @MainActor private static var buttonSpacing: CGFloat?

    /// The buttons' origins in their title bar view, for buttons `buttonSize` big, `spacing`
    /// apart, in a band `bandHeight` tall. AppKit's title bar view isn't flipped: y runs up.
    static func origins(count: Int, buttonSize: CGSize, spacing: CGFloat,
                        bandHeight: CGFloat = MailHeaderMetrics.titleBarHeight,
                        leadingInset: CGFloat = MailHeaderMetrics.trafficLightsLeadingInset) -> [CGPoint] {
        let y = ((bandHeight - buttonSize.height) / 2).rounded(.down)
        return (0..<count).map { CGPoint(x: leadingInset + CGFloat($0) * (buttonSize.width + spacing), y: y) }
    }

    /// Moves `window`'s traffic lights into the band: the title bar container grows to the band's
    /// height (so the buttons aren't clipped), then the buttons centre in it. Not in full screen,
    /// where the system shows them in the menu bar's strip. Cheap to repeat: nothing changes once
    /// everything is in place, and AppKit resets them on its own layouts.
    @MainActor static func apply(to window: NSWindow) {
        guard !window.styleMask.contains(.fullScreen) else { return }
        let buttons = buttonTypes.compactMap(window.standardWindowButton)
        guard buttons.count == buttonTypes.count, let titlebar = buttons[0].superview,
              let container = titlebar.superview else { return }
        let height = MailHeaderMetrics.titleBarHeight
        var frame = container.frame
        let top = window.frame.height - height
        if frame.height != height || frame.minY != top {
            frame.size.height = height
            frame.origin.y = top
            container.frame = frame
        }
        if titlebar.frame.height != height {
            titlebar.frame = container.bounds
        }
        let spacing = buttonSpacing ?? max(0, buttons[1].frame.minX - buttons[0].frame.maxX)
        buttonSpacing = spacing
        let origins = origins(count: buttons.count, buttonSize: buttons[0].frame.size, spacing: spacing,
                              bandHeight: height)
        for (button, origin) in zip(buttons, origins) where button.frame.origin != origin {
            button.setFrameOrigin(origin)
        }
    }
}

/// Keeps the window's traffic lights in the band (`MailWindowTrafficLightLayout`) for as long as
/// this view is in the window: whenever AppKit moves them back (it lays its title bar out again
/// on a title change, a resize, leaving full screen, a key change), and after each layout.
private struct MailWindowTrafficLights: NSViewRepresentable {
    func makeNSView(context: Context) -> PositionerView { PositionerView() }
    func updateNSView(_ view: PositionerView, context: Context) { view.applySoon() }

    final class PositionerView: NSView {
        private var observers: [NSObjectProtocol] = []

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            observers.forEach(NotificationCenter.default.removeObserver)
            observers = []
            guard let window else { return }
            let names: [Notification.Name] = [
                NSWindow.didResizeNotification, NSWindow.didEndLiveResizeNotification,
                NSWindow.didExitFullScreenNotification, NSWindow.didBecomeKeyNotification,
                NSWindow.didResignKeyNotification, NSWindow.didChangeScreenNotification
            ]
            observers = names.map { observe($0, of: window) }
            // AppKit's own title bar layouts (a new window title, as switching to Calendar sets)
            // put the buttons back where it keeps them: watch the buttons and their container.
            let buttons = MailWindowTrafficLightLayout.buttonTypes.compactMap(window.standardWindowButton)
            for view in buttons + [buttons.first?.superview, buttons.first?.superview?.superview].compactMap({ $0 }) {
                view.postsFrameChangedNotifications = true
                observers.append(observe(NSView.frameDidChangeNotification, of: view))
            }
            applySoon()
        }

        private func observe(_ name: Notification.Name, of object: AnyObject) -> NSObjectProtocol {
            NotificationCenter.default.addObserver(forName: name, object: object, queue: .main) { [weak self] _ in
                MainActor.assumeIsolated { self?.applySoon() }
            }
        }

        override func layout() {
            super.layout()
            applySoon()
        }

        /// While `apply` moves the buttons: their own frame changes come back here and are let go.
        private var isApplying = false
        /// A pass after this one is already on its way.
        private var isPending = false

        /// Now and once more after this pass, since AppKit may lay its title bar out after us.
        /// The later pass is shared by everything that asks before it runs.
        func applySoon() {
            guard !isApplying else { return }
            apply()
            guard !isPending else { return }
            isPending = true
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                self.isPending = false
                self.apply()
            }
        }

        private func apply() {
            guard let window, !isApplying else { return }
            isApplying = true
            defer { isApplying = false }
            MailWindowTrafficLightLayout.apply(to: window)
        }
    }
}

extension View {
    /// Puts the window's traffic lights in the mailbox window's title bar band
    /// (`MailWindowTrafficLightLayout`).
    func mailWindowTrafficLights() -> some View {
        background(MailWindowTrafficLights().frame(width: 0, height: 0).accessibilityHidden(true))
    }
}
#endif
