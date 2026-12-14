import Foundation

public enum PlainpostAppCommand: String, Sendable {
    case compose
    case commandCenter
    case focusSearch
    case smartInbox
    case approvalQueue
    case settings
    /// Shows or hides the folder drawer in the key mailbox window.
    case toggleDrawer
    /// Opens or closes the key mailbox window's right panel.
    case toggleRightPanel
    /// Opens the key mailbox window's right panel on Ask, in a new chat (⌘⇧J).
    case newAskChat
    /// Syncs the key mailbox window's mail now (⌘R): Sync Now, as in Settings › Advanced.
    case refreshMail
    /// Scope the key mailbox window to all accounts, or to one account in drawer order.
    case allAccounts, account1, account2, account3, account4, account5, account6, account7, account8, account9

    /// The account shortcuts in order: All accounts (⌃0), then Account 1 to 9 (⌃1 to ⌃9).
    public static let accountShortcuts: [PlainpostAppCommand] = [
        .allAccounts, .account1, .account2, .account3, .account4,
        .account5, .account6, .account7, .account8, .account9
    ]

    /// The account shortcut's number: 0 for All accounts, N for Account N, nil for other commands.
    public var accountShortcutIndex: Int? {
        Self.accountShortcuts.firstIndex(of: self)
    }

    /// Commands that act on one mailbox window: only the key one handles them.
    var isWindowScoped: Bool {
        switch self {
        case .toggleDrawer, .toggleRightPanel, .newAskChat, .refreshMail: true
        default: accountShortcutIndex != nil
        }
    }

    public func post(center: NotificationCenter = .default) {
        center.post(name: .plainpostAppCommand, object: rawValue)
    }
}

public extension Notification.Name {
    static let plainpostAppCommand = Notification.Name("PlainpostAppCommand")
}

extension Notification {
    var plainpostAppCommand: PlainpostAppCommand? {
        guard let rawValue = object as? String else {
            return nil
        }
        return PlainpostAppCommand(rawValue: rawValue)
    }
}
