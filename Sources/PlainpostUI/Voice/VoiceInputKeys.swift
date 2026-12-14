#if os(macOS)
import AppKit
import SwiftUI

/// Dictation's keys on the Mac, for every place that takes voice input (compose, Ask Mail):
/// while it runs, ↩ stops (or dismisses a failure) and Esc cancels, as the voice bar's tooltips
/// say. In compose typing goes nowhere; Ask Mail leaves every other key alone.

/// What a key does while dictating.
enum ComposeVoiceKey: Equatable {
    case stop, cancel, ignore, pass

    /// `swallowsTyping`: other keys go nowhere (compose, whose body keeps the keyboard while it
    /// dictates); false leaves them to whoever has the keyboard (Ask Mail, a panel in the window).
    static func action(keyCode: UInt16, modifiers: NSEvent.ModifierFlags, swallowsTyping: Bool = true) -> ComposeVoiceKey {
        let flags = modifiers.intersection(.deviceIndependentFlagsMask).subtracting([.numericPad, .function, .capsLock])
        if flags.contains(.command) { return .pass }
        switch keyCode {
        case 36, 76: return .stop
        case 53: return .cancel
        default: return swallowsTyping ? .ignore : .pass
        }
    }
}

/// Whether a panel's dictation (Ask Mail) takes ↩ and Esc: only while it's on screen and no text
/// input outside it has the keyboard, so ↩ in search or an inline reply stays theirs.
enum PanelVoiceKeyGate {
    static func takes(panelFrame: CGRect, panelVisible: Bool, editingFrame: CGRect?) -> Bool {
        guard panelVisible, !panelFrame.isEmpty else { return false }
        guard let editingFrame else { return true }
        return panelFrame.intersects(editingFrame)
    }
}

/// Offers `handle` every key pressed in this view's window; true means it was used.
struct WindowKeyMonitor: NSViewRepresentable {
    /// Only while this view is on screen and no text input outside it is being typed in.
    var onlyWhenFocusedHere = false
    let handle: (NSEvent) -> Bool

    func makeNSView(context _: Context) -> MonitorView { MonitorView() }

    func updateNSView(_ view: MonitorView, context _: Context) {
        view.onlyWhenFocusedHere = onlyWhenFocusedHere
        view.handle = handle
    }

    static func dismantleNSView(_ view: MonitorView, coordinator _: ()) {
        view.stop()
    }

    final class MonitorView: NSView {
        var handle: (NSEvent) -> Bool = { _ in false }
        var onlyWhenFocusedHere = false
        private var monitor: Any?

        /// Whether this view's area has the keyboard (see `PanelVoiceKeyGate`).
        private var isFocusedHere: Bool {
            guard let window else { return false }
            let editing: CGRect? = (window.firstResponder as? NSText).map { text in
                // A field's editor stands in for the field it edits.
                let view = (text.delegate as? NSView) ?? text
                return view.convert(view.bounds, to: nil)
            }
            return PanelVoiceKeyGate.takes(
                panelFrame: convert(bounds, to: nil),
                panelVisible: window.isVisible && !isHiddenOrHasHiddenAncestor,
                editingFrame: editing
            )
        }

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            stop()
            guard window != nil else { return }
            monitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { [weak self] event in
                guard let self, let window, (event.window ?? NSApp.keyWindow) === window,
                      !onlyWhenFocusedHere || isFocusedHere, handle(event) else { return event }
                return nil
            }
        }

        func stop() {
            if let monitor { NSEvent.removeMonitor(monitor) }
            monitor = nil
        }
    }
}

extension VoiceDraftModel {
    /// A key pressed while dictating; true when dictation took it. Nothing while idle.
    func handleKey(_ event: NSEvent, swallowsTyping: Bool = true) -> Bool {
        guard isActive else { return false }
        return handle(ComposeVoiceKey.action(keyCode: event.keyCode, modifiers: event.modifierFlags,
                                             swallowsTyping: swallowsTyping))
    }

    /// What `key` does to the dictation under way; false only for a key it leaves alone (⌘…).
    func handle(_ key: ComposeVoiceKey) -> Bool {
        switch key {
        case .stop: confirm()
        case .cancel: cancel()
        case .ignore: break
        case .pass: return false
        }
        return true
    }
}

extension View {
    /// ↩ and Esc for `voice` while it dictates in this panel (Ask Mail): only while the panel is
    /// on screen and no text input elsewhere has the keyboard; every other key goes on as usual.
    func voiceInputKeys(_ voice: VoiceDraftModel) -> some View {
        background {
            WindowKeyMonitor(onlyWhenFocusedHere: true) { [voice] event in voice.handleKey(event, swallowsTyping: false) }
        }
    }
}
#endif
