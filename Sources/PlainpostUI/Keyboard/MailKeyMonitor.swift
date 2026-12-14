#if os(macOS)
import AppKit
import WebKit

/// The mailbox window's single keys: an `NSEvent` local monitor that resolves each key press
/// with `MailKeyMap` and swallows the ones that are commands. Installed per mailbox window.
@MainActor
final class MailKeyMonitor {
    private var monitor: Any?
    private var map = MailKeyMap()
    private let window: () -> NSWindow?
    private let focus: () -> MailKeyFocus
    private let isSendPending: () -> Bool
    private let paletteOpen: () -> Bool
    private let hasSelection: () -> Bool
    private let showsSplitTabs: () -> Bool
    private let canUndoReminder: () -> Bool
    private let perform: (MailKeyCommand) -> Void
    private let voiceOverRunning: () -> Bool
    private let keyWindow: () -> NSWindow?

    init(
        window: @escaping () -> NSWindow?, focus: @escaping () -> MailKeyFocus,
        isSendPending: @escaping () -> Bool, paletteOpen: @escaping () -> Bool,
        hasSelection: @escaping () -> Bool = { false },
        showsSplitTabs: @escaping () -> Bool = { false },
        canUndoReminder: @escaping () -> Bool = { false },
        perform: @escaping (MailKeyCommand) -> Void,
        voiceOverRunning: @escaping () -> Bool = { MailAnnouncement.isVoiceOverRunning },
        keyWindow: @escaping () -> NSWindow? = { NSApp.keyWindow }
    ) {
        self.window = window
        self.focus = focus
        self.isSendPending = isSendPending
        self.paletteOpen = paletteOpen
        self.hasSelection = hasSelection
        self.showsSplitTabs = showsSplitTabs
        self.canUndoReminder = canUndoReminder
        self.perform = perform
        self.voiceOverRunning = voiceOverRunning
        self.keyWindow = keyWindow
    }

    var isActive: Bool { monitor != nil }

    func start() {
        guard monitor == nil else { return }
        monitor = NSEvent.addLocalMonitorForEvents(matching: .keyDown) { [weak self] event in
            let keyEvent = Self.keyEvent(from: event)
            let swallowed = MainActor.assumeIsolated { () -> Bool in
                guard let self else { return false }
                return self.handle(keyEvent)
            }
            return swallowed ? nil : event
        }
    }

    func stop() {
        if let monitor { NSEvent.removeMonitor(monitor) }
        monitor = nil
        map = MailKeyMap()
    }

    /// Whether the key was consumed.
    func handle(_ event: MailKeyEvent, now: Date = Date()) -> Bool {
        let key = keyWindow()
        let responder = key?.firstResponder
        let guards = MailKeyGuards(
            keyWindowIsMailWindow: key != nil && key === window(),
            firstResponderIsText: responder is NSText,
            firstResponderInWebView: Self.isInWebView(responder),
            hasSheet: key?.attachedSheet != nil,
            paletteOpen: paletteOpen(),
            voiceOverRunning: voiceOverRunning(),
            hasPopover: Self.hasPopover(over: key))
        let outcome = map.resolve(
            event, focus: focus(), guards: guards, isSendPending: isSendPending(), hasSelection: hasSelection(),
            showsSplitTabs: showsSplitTabs(), canUndoReminder: canUndoReminder(), now: now)
        switch outcome {
        case .command(let command):
            perform(command)
            return true
        case .swallow: return true
        case .pass: return false
        }
    }

    /// AppKit shows a popover in a private child window class.
    static func hasPopover(over window: NSWindow?) -> Bool {
        window?.childWindows?.contains { $0.isVisible && String(describing: type(of: $0)).contains("Popover") } ?? false
    }

    /// Whether the responder is a `WKWebView` or sits inside one (the reader's message body).
    static func isInWebView(_ responder: NSResponder?) -> Bool {
        var view = responder as? NSView
        while let current = view {
            if current is WKWebView { return true }
            view = current.superview
        }
        return false
    }

    static func keyEvent(from event: NSEvent) -> MailKeyEvent {
        var special: MailSpecialKey?
        switch event.keyCode {
        case 36, 76: special = .return
        case 53: special = .escape
        case 126: special = .upArrow
        case 125: special = .downArrow
        case 48: special = .tab
        case 51, 117: special = .delete
        default: break
        }
        let flags = event.modifierFlags
        var modifiers: Set<MailKeyModifier> = []
        if flags.contains(.shift) { modifiers.insert(.shift) }
        if flags.contains(.command) { modifiers.insert(.command) }
        if flags.contains(.option) { modifiers.insert(.option) }
        if flags.contains(.control) { modifiers.insert(.control) }
        // Arrow keys carry fn (and numericPad) on their own.
        if flags.contains(.function), special != .upArrow, special != .downArrow { modifiers.insert(.function) }
        return MailKeyEvent(
            characters: characters(of: event, shifted: modifiers.contains(.shift)), modifiers: modifiers,
            isRepeat: event.isARepeat, specialKey: special)
    }

    /// The key's characters; on a non-Latin layout (Ukrainian, Russian, Greek) a letter key
    /// reads as its letter on the ANSI layout, so J, E and the G chord work there too.
    private static func characters(of event: NSEvent, shifted: Bool) -> String {
        let typed = event.charactersIgnoringModifiers ?? ""
        guard !typed.isEmpty, !typed.unicodeScalars.allSatisfy(\.isASCII),
              let letter = ansiLetters[event.keyCode] else { return typed }
        return shifted ? letter.uppercased() : letter
    }

    /// The ANSI letter keys by key code (`kVK_ANSI_A` …).
    private static let ansiLetters: [UInt16: String] = [
        0: "a", 1: "s", 2: "d", 3: "f", 4: "h", 5: "g", 6: "z", 7: "x", 8: "c", 9: "v", 11: "b",
        12: "q", 13: "w", 14: "e", 15: "r", 16: "y", 17: "t", 31: "o", 32: "u", 34: "i", 35: "p",
        37: "l", 38: "j", 40: "k", 45: "n", 46: "m",
    ]
}
#endif
