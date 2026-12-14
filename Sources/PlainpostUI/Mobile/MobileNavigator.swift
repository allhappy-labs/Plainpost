import Foundation
import PlainpostCore
import SwiftUI

/// A mailbox the iPhone can show as a list.
enum MobileMailbox: Hashable, Sendable {
    case smartInbox
    case allInboxes
    /// Starred conversations across every account, wherever they are filed (`StarredMailbox`).
    case starred
    /// Conversations marked Done, in the account scope (`DoneMailbox`).
    case done
    /// Muted conversations, in the account scope.
    case muted
    /// One Smart Inbox label's conversations ("Auto Labels ✦").
    case label(id: String, title: String)
    case folder(MailFolderRef)

    var title: String {
        switch self {
        case .smartInbox, .allInboxes: "Inbox"
        case .starred: "Starred"
        case .done: "Done"
        case .muted: "Muted"
        case let .label(_, title): title
        case let .folder(ref): ref.name
        }
    }

    /// The shared destination whose thread a conversation opened from here reads.
    var destination: PlainpostDestination {
        self == .smartInbox ? .smartInbox : .allInboxes
    }

    /// The mailbox an external open (a notification, Ask Mail) lands in when none is shown.
    static func forDestination(_ destination: PlainpostDestination) -> MobileMailbox {
        destination == .smartInbox ? .smartInbox : .allInboxes
    }
}

extension MobileMailbox {
    /// Smart Inbox or All Inboxes: the lists both titled Inbox.
    var isInbox: Bool { self == .smartInbox || self == .allInboxes }

    /// The list a conversation's Done and Delete belong to: the list under the
    /// conversation only when that list shows the message. A conversation opened
    /// from Ask Mail, a notification or Search can sit on an unrelated list; it
    /// then gets nil, so the action uses the message's own copy (INBOX first)
    /// and its removal actions and titles ignore that list.
    static func actionList(under list: MobileMailbox?, messageID: String, listMessageIDs: [String]) -> MobileMailbox? {
        guard let list, listMessageIDs.contains(messageID) else { return nil }
        return list
    }

    /// The mailbox whose copy of a message an action here touches: the folder
    /// itself, or INBOX for the inbox lists (they list Inbox copies). Starred lists messages
    /// wherever they are filed, so an action there touches the message's own copy (nil).
    var shownMailboxPath: String? {
        switch self {
        case let .folder(ref): ref.path
        case .starred, .done, .muted, .label: nil
        case .smartInbox, .allInboxes: "INBOX"
        }
    }

    /// A folder lists each message; the others list conversations.
    var actionScope: MailActionScope {
        if case .folder = self { return .message }
        return .threadedList
    }

    /// The lists whose rows `FolderRowsModel` loads, rather than the inbox projection.
    var loadsOwnRows: Bool {
        switch self {
        case .folder, .starred, .done, .muted, .label: true
        case .smartInbox, .allInboxes: false
        }
    }

    /// The removal actions a row or conversation opened from here offers, primary first.
    /// Inside an archive folder Done would only copy the message onto itself, so Delete
    /// is the one action left.
    /// `offersPermanentDelete` is false where nothing can erase (a Sync Node
    /// runtime); Delete is then left out of Trash, where it would do nothing.
    func removalActions(primary: InboxMailAction, offersPermanentDelete: Bool = true) -> [InboxMailAction] {
        let actions = [primary, MailRemovalPolicy.secondaryAction(for: primary)]
        // Done lists what's already archived.
        if self == .done { return actions.filter { $0 != .archive } }
        guard case let .folder(ref) = self else { return actions }
        switch ref.role {
        case .archive:
            return actions.filter { $0 != .archive }
        case .trash:
            // Only here, in a folder the shared Trash rules recognize, is Delete
            // the explicit "Delete Permanently" that erases.
            guard offersPermanentDelete else { return actions.filter { $0 != .delete } }
            return actions.map { $0 == .delete ? .deletePermanently : $0 }
        default:
            return actions
        }
    }

    /// A removal action's title here.
    func removalTitle(for action: InboxMailAction) -> String {
        MailRemovalPolicy.title(for: action)
    }

    /// What the list says when it has no rows: a chip, the unread filter, or the folder's own
    /// wording ("No Sent Mail", "Messages you send appear here.").
    func emptyState(unreadOnly: Bool, splitTitle: String?) -> (title: String, detail: String) {
        let unread = unreadOnly
        let caughtUp = "You're all caught up."
        if let splitTitle {
            return (MailListEmptyState.title, MailListEmptyState.detail(splitTitle: splitTitle))
        }
        if unread { return ("No Unread Mail", caughtUp) }
        if self == .starred { return ("No Starred Mail", "Conversations you star appear here.") }
        if self == .done { return ("Nothing Done Yet", "Conversations you mark Done appear here.") }
        if self == .muted { return ("Nothing Muted", "Conversations and senders you mute appear here.") }
        if case let .label(_, title) = self { return ("Nothing in \(title)", "Mail with this label shows here.") }
        guard case let .folder(ref) = self else { return ("No Mail", "New messages appear here.") }
        switch ref.role {
        case .inbox: return ("No Mail", "New messages appear here.")
        case .drafts: return ("No Drafts", "Drafts you save appear here.")
        case .sent: return ("No Sent Mail", "Messages you send appear here.")
        case .archive: return ("Nothing Done Yet", "Conversations you mark Done appear here.")
        case .junk: return ("No Junk Mail", "Messages in \(ref.name) appear here.")
        case .trash: return ("Trash Is Empty", "Messages in \(ref.name) appear here.")
        case .other: return ("No Mail", "Messages in \(ref.name) appear here.")
        }
    }

    /// The empty list's glyph and tint, matching `emptyState`'s wording: a caught-up list
    /// reads as done, a folder as its own icon.
    func emptyStateGlyph(unreadOnly: Bool, splitTitle: String?) -> (systemImage: String, tint: Color) {
        if splitTitle != nil || unreadOnly { return ("checkmark.circle", MailEmptyStateTint.done) }
        switch self {
        case .starred: return ("star", MailEmptyStateTint.starred)
        case .done: return ("checkmark.circle", MailEmptyStateTint.done)
        case .muted: return ("bell.slash", MailEmptyStateTint.muted)
        case .label: return ("tag", MailEmptyStateTint.mail)
        case .smartInbox, .allInboxes: return ("tray", MailEmptyStateTint.mail)
        case let .folder(ref):
            switch ref.role {
            case .inbox: return ("tray", MailEmptyStateTint.mail)
            case .drafts: return ("doc.text", MailEmptyStateTint.drafts)
            case .sent: return ("paperplane", MailEmptyStateTint.mail)
            case .archive: return ("checkmark.circle", MailEmptyStateTint.done)
            case .junk: return ("xmark.bin", MailEmptyStateTint.junk)
            case .trash: return ("trash", MailEmptyStateTint.trash)
            case .other: return ("folder", MailEmptyStateTint.mail)
            }
        }
    }

    /// Unread mail in the mailbox, as the Mailboxes list counts it: every account's inbox
    /// (unread conversations) for the inbox lists, or the folder's own. Nil until the directory lists it. A
    /// list's rows can't say: they are only the pages loaded so far.
    func unreadCount(in sections: [MailboxAccountSection]) -> Int? {
        let folders = sections.flatMap(\.folders)
        // These have no stored count; the list counts the rows it has.
        switch self {
        case .starred, .done, .muted, .label: return nil
        case .smartInbox, .allInboxes, .folder: break
        }
        guard case let .folder(ref) = self else {
            return sections.isEmpty ? nil : folders.filter { $0.role == .inbox }.reduce(0) { $0 + $1.unread }
        }
        return folders.first {
            $0.accountID == ref.accountID && $0.path.caseInsensitiveCompare(ref.path) == .orderedSame
        }?.unread
    }

    /// The list's navigation subtitle: "reader@example.test · 3 unread", "All accounts". A list
    /// spanning every account (Starred) says "All accounts" even when only one is set up.
    static func subtitle(accountTitles: [String], spansAllAccounts: Bool = false, unread: Int) -> String {
        let scope = accountTitles.count == 1 && !spansAllAccounts ? accountTitles[0] : "All accounts"
        return unread > 0 ? "\(scope) · \(unread) unread" : scope
    }
}

/// The bottom nav's tabs. Search is a screen on the Mail stack; Calendar a sibling stack.
enum MobileShellTab: Hashable, Sendable {
    case mail, calendar, search
}

/// One screen above the list at the root of the iPhone's Mail stack.
enum MobileRoute: Hashable, Sendable {
    case conversation(messageID: String)
    case search
    case approvals
    case approval(requestID: String)
    case settings
    case settingsDestination(PlainpostSettingsDestination)
    case scheduled
    case reminders
    /// Drafts saved on this iPhone, across accounts; `notSent`: only those whose Send didn't go out.
    case savedDrafts(notSentOnly: Bool)
}

/// A shared-state change the shell makes after the system pops screens.
enum MobileNavigationEffect: Equatable, Sendable {
    case returnFromConversation
    case closeSearch
    /// Search moved the shared destination; point it back at the mailbox under it.
    case showMailbox(MobileMailbox)
}

/// The iPhone back stack, the only one. `root` is the list at the bottom, which can't be popped;
/// the drawer changes it. The conversation part of `path` follows the shared
/// `MailboxController`; search and utilities stack above; system pops come back through
/// `applySystemPath`, which reports what the shared state must undo.
struct MobileNavigator: Equatable, Sendable {
    private(set) var root: MobileMailbox
    private(set) var path: [MobileRoute]
    /// The root fell back to All Inboxes when AI sorting went off; it goes back when it's on.
    private var fellBackFromSmartInbox = false
    private var rootToRestore: MobileMailbox?
    private var isNotificationOpen = false
    private var notificationConversationShown = false

    init(root: MobileMailbox = .smartInbox, path: [MobileRoute] = []) {
        self.root = root
        self.path = path
    }

    /// Off: the hidden list gives way to All Inboxes, and a conversation on it closes; utility
    /// screens stay, so turning AI sorting off in Settings stays in Settings. On: back to it,
    /// unless another list was chosen in between.
    mutating func applySmartInboxEnabled(_ enabled: Bool) {
        if enabled {
            if fellBackFromSmartInbox, root == .allInboxes { root = .smartInbox }
            fellBackFromSmartInbox = false
        } else if root == .smartInbox {
            root = .allInboxes
            fellBackFromSmartInbox = true
            path.removeAll { if case .conversation = $0 { true } else { false } }
        }
    }

    /// Rebuilds the conversation level from the shared route. A list route under a utility
    /// screen changes nothing, so a refresh never undoes a pop.
    mutating func reconcile(destination: PlainpostDestination, route: MailboxWorkspaceRoute) {
        guard destination.workAreaKind == .mailbox else { return }
        let readerID: String?
        if case let .reader(messageID, _) = route { readerID = messageID } else { readerID = nil }
        if readerID != nil, isNotificationOpen { notificationConversationShown = true }

        // A conversation opened from Search or Reminders stacks above it, so Back returns there.
        if let searchIndex = path.firstIndex(where: { $0 == .search || $0 == .reminders }) {
            var kept = Array(path[...searchIndex])
            if let readerID { kept.append(.conversation(messageID: readerID)) }
            path = kept
            return
        }
        if let readerID {
            path = [.conversation(messageID: readerID)]
        } else if case .conversation? = path.first {
            path = []
        }
    }

    /// Makes `mailbox` the list at the root, with nothing above it.
    mutating func openMailbox(_ mailbox: MobileMailbox) {
        root = mailbox
        path = []
        fellBackFromSmartInbox = false
        rootToRestore = nil
        isNotificationOpen = false
        notificationConversationShown = false
    }

    /// A screen the drawer opens: directly over the list.
    mutating func openFromDrawer(_ route: MobileRoute) {
        path = [route]
    }

    mutating func openSearch() {
        if let index = path.firstIndex(of: .search) {
            path = Array(path[...index])
        } else {
            path.append(.search)
        }
    }

    /// Settings always opens on its list, never on the section last shown.
    mutating func openSettings() {
        if let index = path.firstIndex(of: .settings) {
            path = Array(path[...index])
        } else {
            path.append(.settings)
        }
    }

    /// One Settings page over the Settings list, as Ask Mail's Open AI settings shows it.
    mutating func openSettings(at destination: PlainpostSettingsDestination) {
        openSettings()
        path.append(.settingsDestination(destination))
    }

    /// A shell built for a notification that opened an account's inbox starts in All Inboxes.
    /// Only the untouched launch state follows the destination.
    /// `opensConversation`: a shell built to open a notification's message, whose Back returns
    /// to the list a launch shows.
    mutating func adoptLaunchDestination(_ destination: PlainpostDestination, opensConversation: Bool = false) {
        guard root == .smartInbox, path.isEmpty, destination.workAreaKind == .mailbox else { return }
        root = .forDestination(destination)
        if opensConversation {
            isNotificationOpen = true
            if root != .smartInbox { rootToRestore = .smartInbox }
        }
    }

    /// Accepts the path SwiftUI wrote after Back, an edge swipe or a push, and returns, top
    /// first, the state changes that undo each popped screen.
    mutating func applySystemPath(_ newPath: [MobileRoute]) -> [MobileNavigationEffect] {
        let common = zip(path, newPath).prefix { $0 == $1 }.count
        var effects: [MobileNavigationEffect] = []
        for route in path[common...].reversed() {
            switch route {
            case .conversation: effects.append(.returnFromConversation)
            case .search: effects.append(.closeSearch)
            case .approvals, .approval, .settings, .settingsDestination, .scheduled, .reminders, .savedDrafts: break
            }
        }
        path = newPath
        if effects.contains(.closeSearch) { effects.append(.showMailbox(root)) }
        return effects
    }

    /// A notification opens on All Inboxes; Back from its conversation returns to the list the
    /// user was on.
    mutating func openForNotification() {
        let previous = rootToRestore ?? root
        openMailbox(.allInboxes)
        rootToRestore = previous == .allInboxes ? nil : previous
        isNotificationOpen = true
    }

    /// A notification's conversation was shown and has been left.
    var leftNotificationConversation: Bool { path.isEmpty && notificationConversationShown }

    /// The list to go back to, once a notification's conversation has been left; once.
    mutating func takeRootToRestore() -> MobileMailbox? {
        guard leftNotificationConversation else { return nil }
        let restored = rootToRestore
        rootToRestore = nil
        notificationConversationShown = false
        isNotificationOpen = false
        return restored
    }

    /// The tab the Mail stack stands for: Search while it's the screen on top of the list.
    var mailStackTab: MobileShellTab { path.first == .search ? .search : .mail }

    /// The nav shows on the list and on Search, and on Calendar's root; not on anything pushed.
    func showsBottomNav(tab: MobileShellTab) -> Bool {
        tab == .calendar || path.isEmpty || path == [.search]
    }
}

/// When a folder list reloads: on open, on every mailbox change (the refresh bus), when
/// the snapshot refresh that change started has landed, and when Unread only turns on or off (another query for the
/// core, `FolderRowsModel`). A Direct folder reads the store, already current at the bump; a Sync Node folder reads
/// the snapshot page, replaced only once that refresh finishes.
struct MobileFolderLoadKey: Equatable {
    let kind: MobileMailbox
    let scope: MailAccountScope
    /// The split a scoped Inbox reads; nil elsewhere.
    var split: InboxSplitID?
    let refreshRevision: Int
    let completedSnapshotRefreshes: Int
    var unreadOnly = false
}
