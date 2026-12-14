import SwiftUI
#if os(macOS)
import AppKit
#endif

/// A key a floating palette (⌘K, the label and move palettes) acts on.
enum PaletteKey: Equatable, Sendable {
    case up, down, submit, close

    #if os(macOS)
    /// ↑, ↓, ↩ and Esc with no modifier; nil for anything else, and while an input method is
    /// composing (its ↩ and Esc finish or cancel the composition).
    static func resolve(keyCode: UInt16, modifiers: NSEvent.ModifierFlags, isComposing: Bool) -> PaletteKey? {
        guard !isComposing, modifiers.isDisjoint(with: [.command, .option, .control, .shift]) else { return nil }
        switch keyCode {
        case 126: return .up
        case 125: return .down
        case 36, 76: return .submit
        case 53: return .close
        default: return nil
        }
    }
    #endif
}

extension View {
    /// The palette's ↑/↓/↩/Esc, whichever view of its window has the keyboard. SwiftUI's own
    /// move and exit commands reach a palette only while focus is inside it, and its search
    /// field's editor keeps ↑/↓ for the caret, so the palette's highlight never moved and a
    /// click outside the field left Esc dead. `handle` returns whether it used the key.
    func paletteKeys(_ handle: @escaping (PaletteKey) -> Bool) -> some View {
        #if os(macOS)
        modifier(PaletteKeysModifier(handle: handle))
        #else
        self
        #endif
    }
}

#if os(macOS)
private struct PaletteKeysModifier: ViewModifier {
    let handle: (PaletteKey) -> Bool
    @State private var monitor = PaletteKeyMonitor()

    func body(content: Content) -> some View {
        // The newest closure, so it reads the palette's current state.
        monitor.handle = handle
        return content
            .background(PaletteWindowReader { monitor.window = $0 })
            .onAppear { monitor.start() }
            .onDisappear { monitor.stop() }
    }
}

@MainActor
final class PaletteKeyMonitor {
    var handle: (PaletteKey) -> Bool = { _ in false }
    weak var window: NSWindow?
    private var token: Any?

    func start() {
        guard token == nil else { return }
        token = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { [weak self] event in
            let used = MainActor.assumeIsolated { self?.consume(event) ?? false }
            return used ? nil : event
        }
    }

    func stop() {
        if let token { NSEvent.removeMonitor(token) }
        token = nil
    }

    private func consume(_ event: NSEvent) -> Bool {
        // Only the palette's own window, and not while a sheet covers it.
        guard let window, event.window === window, window.attachedSheet == nil else { return false }
        // Tab and ⇧Tab would take the keyboard to the list behind the palette, out of its reach.
        if event.keyCode == 48, event.modifierFlags.isDisjoint(with: [.command, .option, .control]) { return true }
        let composing = (window.firstResponder as? NSTextView)?.hasMarkedText() ?? false
        guard let key = PaletteKey.resolve(keyCode: event.keyCode, modifiers: event.modifierFlags, isComposing: composing)
        else { return false }
        return handle(key)
    }
}

/// Hands back the window a view is in, once it is in one.
private struct PaletteWindowReader: NSViewRepresentable {
    let found: (NSWindow?) -> Void

    func makeNSView(context: Context) -> NSView { WindowView(found: found) }
    func updateNSView(_ nsView: NSView, context: Context) {}

    private final class WindowView: NSView {
        let found: (NSWindow?) -> Void
        init(found: @escaping (NSWindow?) -> Void) {
            self.found = found
            super.init(frame: .zero)
        }
        required init?(coder: NSCoder) { nil }
        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            found(window)
        }
    }
}
#endif
