import Foundation
import PlainpostAccountProtocol

/// A Node refused scheduling because the account is paused or suspended: the words alone send people nowhere,
/// so the presenting window's banner comes back with its actions.
enum PlainpostSyncPausedRefusal {
    static let notification = Notification.Name("PlainpostSyncPausedRefusal")

    static func note() {
        NotificationCenter.default.post(name: notification, object: nil)
    }
}

/// A tap on a service notice (`PlainpostNotificationKind.serviceNotice`, the erase warnings) opens
/// Settings › Plainpost Sync. The tap that launches the app waits here for the first window.
@MainActor
public enum PlainpostSyncServiceNoticeTap {
    static let notification = Notification.Name("PlainpostSyncServiceNoticeTapped")
    private(set) static var pending = false

    /// Called with a tapped notification's category; true when it was a service notice, which has
    /// no message to open.
    @discardableResult
    public static func handle(categoryIdentifier: String) -> Bool {
        guard categoryIdentifier == PlainpostNotificationKind.serviceNotice.categoryIdentifier else { return false }
        pending = true
        NotificationCenter.default.post(name: notification, object: nil)
        return true
    }

    static func consume() -> Bool {
        defer { pending = false }
        return pending
    }
}
