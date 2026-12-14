import Foundation

#if canImport(UserNotifications)
@preconcurrency import UserNotifications
#endif

/// Where `PlainpostLockedVaultAnnouncer` puts its alert: the system's notification center, or a fake in tests.
@MainActor
public protocol PlainpostLockedVaultNoticing: AnyObject {
    /// Shows the alert (the same one replaces itself).
    func post()
    /// Takes the alert back, shown or not.
    func remove()
}

/// The words and identifiers of the Mac's "Plainpost is locked" alert.
public enum PlainpostLockedVaultNotice {
    public static let title = "Plainpost is locked"
    public static let body = "Mail is not syncing on this Mac. Unlock Plainpost to sync it."
    public static let unlockActionTitle = "Unlock"
    public static let categoryIdentifier = "PLAINPOST_VAULT_LOCKED"
    public static let unlockActionIdentifier = "PLAINPOST_VAULT_UNLOCK"
    public static let identifier = "plainpost-vault-locked"
}

/// Says that the Mac is locked when nobody is looking at it (issue #53).
///
/// The vault key needs the person (Touch ID or the password), so a service that just started is always locked:
/// after every install, update or crash of the service, mail stops syncing until someone unlocks. With no window
/// open the only hint was a line in the menu bar's menu, and a Mac went two days without syncing.
///
/// One alert per locked stretch, and only for a lock the person didn't ask for and isn't already looking at:
///
/// - Not after Lock Vault, and not when an unlock the person started ends locked (they cancelled the prompt).
/// - Not while the app is active: its window shows the unlock screen.
/// - Taken back once the vault is open.
///
/// A locked vault has a key, so the Mac was set up before: a first launch has no key and shows onboarding instead.
@MainActor
public final class PlainpostLockedVaultAnnouncer {
    private let notice: any PlainpostLockedVaultNoticing
    private let isApplicationActive: () -> Bool
    private var announced = false

    public init(notice: any PlainpostLockedVaultNoticing, isApplicationActive: @escaping () -> Bool) {
        self.notice = notice
        self.isApplicationActive = isApplicationActive
    }

    /// The app found the vault locked. `askedFor`: the person locked it, or their own unlock ended locked.
    public func foundLocked(askedFor: Bool) {
        guard !askedFor, !announced, !isApplicationActive() else { return }
        announced = true
        notice.post()
    }

    /// The vault is open: the alert goes, and the next locked stretch gets its own.
    public func foundOpen() {
        announced = false
        notice.remove()
    }
}

/// A tap on the alert, or on its Unlock action, unlocks: the Touch ID or password prompt follows at once.
@MainActor
public enum PlainpostLockedVaultNoticeTap {
    /// Set by the app to the application model's `unlockVault`.
    public static var unlock: (() -> Void)?

    /// Called with a tapped notification's category; true when it was the locked-vault alert.
    @discardableResult
    public static func handle(categoryIdentifier: String) -> Bool {
        guard categoryIdentifier == PlainpostLockedVaultNotice.categoryIdentifier else { return false }
        unlock?()
        return true
    }
}

#if canImport(UserNotifications)
/// The alert in the system's notification center.
@MainActor
public final class PlainpostSystemLockedVaultNotice: PlainpostLockedVaultNoticing {
    public init() {}

    /// The alert's category, with its Unlock action. The app registers it at launch.
    public static var category: UNNotificationCategory {
        UNNotificationCategory(
            identifier: PlainpostLockedVaultNotice.categoryIdentifier,
            actions: [
                UNNotificationAction(
                    identifier: PlainpostLockedVaultNotice.unlockActionIdentifier,
                    title: PlainpostLockedVaultNotice.unlockActionTitle,
                    options: [.foreground]
                )
            ],
            intentIdentifiers: []
        )
    }

    public func post() {
        guard Bundle.main.bundleURL.pathExtension == "app" else { return }
        let content = UNMutableNotificationContent()
        content.title = PlainpostLockedVaultNotice.title
        content.body = PlainpostLockedVaultNotice.body
        content.categoryIdentifier = PlainpostLockedVaultNotice.categoryIdentifier
        UNUserNotificationCenter.current().add(
            UNNotificationRequest(identifier: PlainpostLockedVaultNotice.identifier, content: content, trigger: nil)
        )
    }

    public func remove() {
        guard Bundle.main.bundleURL.pathExtension == "app" else { return }
        let center = UNUserNotificationCenter.current()
        center.removePendingNotificationRequests(withIdentifiers: [PlainpostLockedVaultNotice.identifier])
        center.removeDeliveredNotifications(withIdentifiers: [PlainpostLockedVaultNotice.identifier])
    }
}
#endif
