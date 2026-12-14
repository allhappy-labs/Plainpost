import SwiftUI

/// VoiceOver announcements for text that appears where focus isn't: toasts, "Copied", the
/// writing tools' progress and failures.
@MainActor
enum MailAnnouncement {
    static func post(_ text: String) {
        AccessibilityNotification.Announcement(text).post()
    }

    /// For timing outside a view (a view reads `accessibilityVoiceOverEnabled`).
    static var isVoiceOverRunning: Bool {
        #if os(iOS)
        UIAccessibility.isVoiceOverRunning
        #elseif os(macOS)
        NSWorkspace.shared.isVoiceOverEnabled
        #else
        false
        #endif
    }
}

/// How long a toast stays before it goes by itself.
enum ToastTiming {
    static let standard: Duration = .seconds(8)
    /// While VoiceOver runs, a toast with Undo stays long enough to find and reach Undo.
    static let voiceOverWithUndo: Duration = .seconds(30)

    static func dismissDelay(hasUndo: Bool, voiceOverRunning: Bool) -> Duration {
        hasUndo && voiceOverRunning ? voiceOverWithUndo : standard
    }
}
