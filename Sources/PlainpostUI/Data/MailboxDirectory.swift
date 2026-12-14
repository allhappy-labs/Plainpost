import Combine
import Foundation
import PlainpostCore

/// One of an account's folders, as a Mailboxes list shows it.
struct MailboxFolder: Equatable, Identifiable, Sendable {
    enum Role: Equatable, Sendable { case inbox, drafts, sent, archive, trash, junk, other }

    let id: String
    let accountID: AccountID
    /// The last component of the folder's name ("Sent Mail" for `[Gmail]/Sent Mail`).
    let name: String
    let path: String
    let role: Role
    let unread: Int

    /// The folder's symbol in a Mailboxes list or the Mac sidebar.
    static func systemImage(for role: Role) -> String {
        switch role {
        case .inbox: "tray"
        case .drafts: "doc"
        case .sent: "paperplane"
        case .archive: "archivebox"
        case .junk: "xmark.bin"
        case .trash: "trash"
        case .other: "folder"
        }
    }
}

/// Whether an account is syncing, as its Mailboxes section says it.
enum AccountSyncStatus: Equatable, Sendable {
    case ok
    /// The last sync of the account failed; the others go on.
    case failed
    case needsSignIn
    case syncNodeUnreachable
    /// The Sync Node no longer serves the account; its mail here stays until it's removed.
    case noLongerOnSyncNode
    /// The Sync Node can't sign in to the account, so it isn't syncing it.
    case syncNodeNeedsSignIn
    /// The Sync Node reports a problem with the account that this app doesn't know.
    case syncNodeProblem

    /// A Sync Node account's status from the Node's own report of it, the health the Sync
    /// Node page lists; nil while the Node syncs it (still catching up included).
    init?(syncNode health: SyncNodeAccountHealth) {
        switch health {
        case .needsSignIn: self = .syncNodeNeedsSignIn
        case .cantSync, .problem: self = .syncNodeProblem
        case .ready, .stillSyncing: return nil
        }
    }

    /// Each Node-backed account the Node's account list (`SyncNodeAccountsModel`) reports a
    /// problem for, matched by address as the Sync Node page matches them.
    static func syncNodeStatuses(
        rows: [SyncNodeAccountsModel.Row], sources: [AccountMailSource]
    ) -> [AccountID: AccountSyncStatus] {
        func key(_ address: String) -> String { address.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() }
        let health = Dictionary(rows.map { (key($0.identity), $0.health) }, uniquingKeysWith: { first, _ in first })
        var statuses: [AccountID: AccountSyncStatus] = [:]
        for source in sources where source.kind == .nodeBacked {
            guard let identity = source.providerIdentity, let reported = health[key(identity)],
                  let status = AccountSyncStatus(syncNode: reported) else { continue }
            statuses[source.accountID] = status
        }
        return statuses
    }

    /// The section's status line; nil while the account syncs.
    var message: String? {
        switch self {
        case .ok: nil
        case .failed: "Couldn't sync"
        case .needsSignIn: "Sign in again to sync"
        case .syncNodeUnreachable: "\(NodeWording.current.productName) unreachable"
        case .noLongerOnSyncNode: "No longer on \(NodeWording.current.yourName)"
        // The Sync Node page's words for the same state.
        case .syncNodeNeedsSignIn: SyncNodeAccountHealth.needsSignIn.title
        case .syncNodeProblem: "Problem on \(NodeWording.current.yourName)"
        }
    }

    /// The account settings row under the section's status, where what fixes it lives: the
    /// account's sign-in, or for a Sync Node account the Node's state and its Sign In Again.
    /// Nil while nothing there helps.
    var settingsTitle: String? {
        switch self {
        case .ok, .failed: nil
        case .needsSignIn, .syncNodeNeedsSignIn: "Sign In Again"
        case .syncNodeUnreachable, .noLongerOnSyncNode, .syncNodeProblem: "Account Settings"
        }
    }
}

/// One account's folders, system folders first.
struct MailboxAccountSection: Equatable, Identifiable, Sendable {
    let id: AccountID
    let title: String
    let folders: [MailboxFolder]
    var status: AccountSyncStatus = .ok

    /// The row under an account that can't sync, in the iPhone drawer and the Mac's: it opens
    /// the account's settings page, where its sign-in or, for a Sync Node account, the Node's
    /// state and its Sign In Again live. Nil while nothing there helps.
    var settingsLink: AccountSyncSettingsLink? {
        status.settingsTitle.map { AccountSyncSettingsLink(title: $0, destination: .account(id)) }
    }
}

/// A drawer's row to an account's settings (`MailboxAccountSection.settingsLink`).
struct AccountSyncSettingsLink: Equatable, Sendable {
    let title: String
    let destination: PlainpostSettingsDestination
    let systemImage = "person.crop.circle.badge.exclamationmark"
}

/// Each account's folders with their unread counts, for a Mailboxes list. The model loads
/// only when asked: host visibility marks it dirty, and the session's attached activity
/// worker owns the initial load and subsequent snapshot refreshes.
/// A UI that never shows the list never pays for the query.
@MainActor
final class MailboxDirectoryModel: ObservableObject {
    /// How many mailbox rows the directory reads, across every account.
    nonisolated static let mailboxLimit = 500

    @Published private(set) var sections: [MailboxAccountSection] = []

    private let load: () async -> [MailboxAccountSection]
    private var latestRefresh = 0

    /// A screen that shows the directory: the Mailboxes list, a mail list for its unread count,
    /// or a conversation for its message menu's Junk folder.
    enum Host: Hashable, Sendable { case mailboxes, mailList, conversation }

    /// The screens showing the directory. A pushed screen appears before the one under it
    /// disappears, so each host is tracked on its own.
    private var visibleHosts: Set<Host> = []
    /// True while a screen shows the directory. Snapshot refreshes keep it current
    /// only then, so a hidden directory costs nothing and never delays other work.
    var isVisible: Bool { !visibleHosts.isEmpty }
    var didBecomeVisible: @MainActor () -> Void = {}

    init(load: @escaping () async -> [MailboxAccountSection]) {
        self.load = load
    }

    func setVisible(_ visible: Bool, host: Host = .mailboxes) {
        let wasVisible = isVisible
        if visible { visibleHosts.insert(host) } else { visibleHosts.remove(host) }
        guard isVisible != wasVisible else { return }
        if visible { didBecomeVisible() }
        else { invalidate() }
    }

    /// Keep cached sections, but reject a load admitted for an older source or visibility.
    func invalidate() {
        latestRefresh &+= 1
    }

    /// Unread conversations across every account's inbox (the server's for a windowed account): the
    /// Mailboxes count for Smart Inbox, All Inboxes and Unread, the All tab's number and the
    /// badge's (an Inbox counts conversations, as its list shows them; other folders count
    /// messages; `InboxProjectionSource.mailboxDirectory`).
    var inboxUnreadCount: Int { Self.inboxUnreadCount(in: sections) }

    /// The same, from sections built elsewhere; the app icon's badge counts this too.
    nonisolated static func inboxUnreadCount(in sections: [MailboxAccountSection]) -> Int {
        sections.flatMap(\.folders).filter { $0.role == .inbox }.reduce(0) { $0 + $1.unread }
    }

    /// The role of `path` among the account's folders; nil when the directory doesn't list it.
    func role(ofPath path: String, forAccount accountID: AccountID) -> MailboxFolder.Role? {
        sections.first { $0.id == accountID }?
            .folders.first { $0.path.caseInsensitiveCompare(path) == .orderedSame }?
            .role
    }

    /// Where Mark as Spam moves the account's mail: its one Junk-role folder. Nil when it has
    /// none, when the directory hasn't loaded, or when two folders claim the role. Never a guess.
    func junkMailboxPath(forAccount accountID: AccountID) -> String? {
        Self.junkMailboxPath(in: sections, forAccount: accountID)
    }

    /// How many folders claim the account's Junk role: 1 for its Junk folder, more when folders
    /// tie for it (`JunkMailbox.tiedPaths`, so it has none), 0 when none does. Mark as Spam names
    /// the cause when there are two.
    func junkMailboxCount(forAccount accountID: AccountID) -> Int {
        guard let folders = sections.first(where: { $0.id == accountID })?.folders else { return 0 }
        if folders.contains(where: { $0.role == .junk }) { return 1 }
        // A folder with any other role never ties; a tie is only ever between unflagged folders.
        let others = folders.filter { $0.role == .other }.map {
            Mailbox(id: MailboxID($0.id), accountID: accountID, name: $0.name, path: $0.path, specialUse: nil)
        }
        return JunkMailbox.tiedPaths(in: others).count
    }

    /// The same, from sections built elsewhere (`sections(accounts:mailboxes:unreadCounts:)`).
    nonisolated static func junkMailboxPath(
        in sections: [MailboxAccountSection], forAccount accountID: AccountID
    ) -> String? {
        let junk = sections.first { $0.id == accountID }?.folders.filter { $0.role == .junk } ?? []
        return junk.count == 1 ? junk[0].path : nil
    }

    /// The account's archive: its Archive-role folder (`ArchiveMailbox`: `\\Archive`, or Gmail's
    /// All Mail). Nil when it has none or the directory hasn't loaded.
    func archiveMailboxPath(forAccount accountID: AccountID) -> String? {
        Self.archiveMailboxPath(in: sections, forAccount: accountID)
    }

    /// The same, from sections built elsewhere (`sections(accounts:mailboxes:unreadCounts:)`).
    nonisolated static func archiveMailboxPath(
        in sections: [MailboxAccountSection], forAccount accountID: AccountID
    ) -> String? {
        sections.first { $0.id == accountID }?.folders.first { $0.role == .archive }?.path
    }

    /// Where Not Spam moves the account's mail: its Inbox-role folder, else IMAP's `INBOX`,
    /// which every server has.
    func inboxMailboxPath(forAccount accountID: AccountID) -> String {
        sections.first { $0.id == accountID }?.folders.first { $0.role == .inbox }?.path ?? "INBOX"
    }

    /// Loads the directory. When refreshes overlap, the newest one's result wins.
    func refresh() async {
        guard !Task.isCancelled else { return }
        latestRefresh += 1
        let refresh = latestRefresh
        let loaded = await load()
        guard !Task.isCancelled, refresh == latestRefresh, loaded != sections else { return }
        sections = loaded
    }

    /// Loads only while a host is showing the directory, including its first load.
    /// Hidden source changes remain dirty until the host next becomes visible.
    func refreshIfLoaded() async {
        guard isVisible else { return }
        await refresh()
    }

    // MARK: - Building the directory

    /// The folder's role: its IMAP special-use flag if it has one that names a role, or else
    /// a common name for its last path component. Only the top-level `INBOX` is the inbox.
    nonisolated static func role(
        path: String, specialUse: String?, accountMailboxes: [Mailbox] = []
    ) -> MailboxFolder.Role {
        // Sent is decided in one place, the same one a reply to the user's own message uses.
        if SentMailbox.isSent(path: path, specialUse: specialUse) {
            return .sent
        }
        if let specialUse, let role = specialUseRoles[specialUse.lowercased()] {
            return role
        }
        if path.caseInsensitiveCompare("INBOX") == .orderedSame {
            return .inbox
        }
        // Trash is decided in one place, the same one Delete uses.
        if TrashMailbox.isTrash(path: path, specialUse: specialUse, accountMailboxes: accountMailboxes) {
            return .trash
        }
        // So is Archive: the folder Archive moves to (Gmail's All Mail), and no other.
        if ArchiveMailbox.isArchive(path: path, specialUse: specialUse, accountMailboxes: accountMailboxes) {
            return .archive
        }
        // Junk is decided in one place too, the same one the rule engine's Junk move uses.
        if JunkMailbox.isJunk(path: path, specialUse: specialUse, accountMailboxes: accountMailboxes) {
            return .junk
        }
        return nameRoles[lastPathComponent(of: path).lowercased()] ?? .other
    }

    /// Inbox, drafts, sent, archive, junk and trash, then the other folders by name.
    nonisolated static func ordered(_ folders: [MailboxFolder]) -> [MailboxFolder] {
        folders.sorted { lhs, rhs in
            let lhsRank = rank(of: lhs.role)
            let rhsRank = rank(of: rhs.role)
            if lhsRank != rhsRank { return lhsRank < rhsRank }
            switch lhs.name.localizedStandardCompare(rhs.name) {
            case .orderedAscending: return true
            case .orderedDescending: return false
            case .orderedSame: return lhs.path < rhs.path
            }
        }
    }

    /// One section per account, in `accounts` order. An account's folders are its
    /// `mailboxes` rows plus every path its `unreadCounts` names without a row (a Node
    /// mirror account has memberships but no rows); paths match ignoring case, and a
    /// folder missing from the counts has no unread mail.
    ///
    /// `hidingSnoozeFolderFor` names the Sync Node accounts whose `Plainpost/Snoozed` folder
    /// the Snoozed mailbox replaces (snooze isn't definitely hidden there): that folder is
    /// left out, so it isn't listed, counted or offered as a move destination.
    nonisolated static func sections(
        accounts: [Account],
        mailboxes: [Mailbox],
        unreadCounts: [AccountID: [String: Int]],
        hidingSnoozeFolderFor snoozeAccounts: Set<AccountID> = []
    ) -> [MailboxAccountSection] {
        hidingSnoozeFolders(in: unhiddenSections(accounts: accounts, mailboxes: mailboxes, unreadCounts: unreadCounts),
                            for: snoozeAccounts)
    }

    /// `sections` with each listed account's snooze folder left out. A Direct account is never
    /// listed: a folder of that name there is the user's own.
    nonisolated static func hidingSnoozeFolders(
        in sections: [MailboxAccountSection], for snoozeAccounts: Set<AccountID>
    ) -> [MailboxAccountSection] {
        guard !snoozeAccounts.isEmpty else { return sections }
        return sections.map { section in
            guard snoozeAccounts.contains(section.id) else { return section }
            // Clients aren't told the server's delimiter: only the one its other folders show.
            guard let delimiter = SnoozeFolder.delimiter(seenIn: section.folders.map(\.path)) else { return section }
            return MailboxAccountSection(
                id: section.id, title: section.title,
                folders: section.folders.filter { !SnoozeFolder.isSnoozeFolder($0.path, delimiter: delimiter) },
                status: section.status
            )
        }
    }

    /// `mailboxes` without those accounts' snooze folder (search, the Ask Mail agent).
    nonisolated static func hidingSnoozeFolders(in mailboxes: [Mailbox], for snoozeAccounts: Set<AccountID>) -> [Mailbox] {
        guard !snoozeAccounts.isEmpty else { return mailboxes }
        let delimiters = Dictionary(grouping: mailboxes.filter { snoozeAccounts.contains($0.accountID) }, by: \.accountID)
            .compactMapValues { SnoozeFolder.delimiter(seenIn: $0.map(\.path)) }
        return mailboxes.filter { mailbox in
            guard let delimiter = delimiters[mailbox.accountID] else { return true }
            return !SnoozeFolder.isSnoozeFolder(mailbox.path, delimiter: delimiter)
        }
    }

    private nonisolated static func unhiddenSections(
        accounts: [Account],
        mailboxes: [Mailbox],
        unreadCounts: [AccountID: [String: Int]]
    ) -> [MailboxAccountSection] {
        accounts.map { account in
            let counts = Dictionary(
                (unreadCounts[account.id] ?? [:]).map { ($0.key.lowercased(), $0.value) },
                uniquingKeysWith: +
            )
            var seenPaths = Set<String>()
            var folders: [MailboxFolder] = []
            let accountMailboxes = mailboxes.filter { $0.accountID == account.id }
            func add(path: String, name: String, specialUse: String?) {
                guard seenPaths.insert(path.lowercased()).inserted else { return }
                let role = role(path: path, specialUse: specialUse, accountMailboxes: accountMailboxes)
                folders.append(MailboxFolder(
                    id: "\(account.id.rawValue)|\(path)",
                    accountID: account.id,
                    name: role == .inbox && path.caseInsensitiveCompare("INBOX") == .orderedSame
                        ? "Inbox" : lastPathComponent(of: name.isEmpty ? path : name),
                    path: path,
                    role: role,
                    unread: counts[path.lowercased()] ?? 0
                ))
            }
            for mailbox in mailboxes where mailbox.accountID == account.id {
                add(path: mailbox.path, name: mailbox.name, specialUse: mailbox.specialUse)
            }
            for path in (unreadCounts[account.id] ?? [:]).keys.sorted() {
                add(path: path, name: path, specialUse: nil)
            }
            return MailboxAccountSection(
                id: account.id,
                title: account.displayName.isEmpty ? account.email.rawValue : account.displayName,
                folders: ordered(folders)
            )
        }
    }

    /// Unread, non-deleted messages per mailbox path, from messages already in hand (a Sync
    /// Node's snapshot page). Every path is a key; paths group ignoring case.
    nonisolated static func unreadCounts(messages: [MessageSummary]) -> [String: Int] {
        var keys: [String: String] = [:]
        var counts: [String: Int] = [:]
        for message in messages {
            let key = keys[message.mailboxPath.lowercased(), default: message.mailboxPath]
            keys[message.mailboxPath.lowercased()] = key
            counts[key, default: 0] += message.isSeen || message.isDeleted ? 0 : 1
        }
        return counts
    }

    private nonisolated static let specialUseRoles: [String: MailboxFolder.Role] = [
        "\\inbox": .inbox,
        "\\drafts": .drafts,
        "\\trash": .trash,
    ]

    private nonisolated static let nameRoles: [String: MailboxFolder.Role] = [
        "drafts": .drafts,
    ]

    private nonisolated static func rank(of role: MailboxFolder.Role) -> Int {
        switch role {
        case .inbox: 0
        case .drafts: 1
        case .sent: 2
        case .archive: 3
        case .junk: 4
        case .trash: 5
        case .other: 6
        }
    }

    /// The folder's own name: after the last "/", or after the last "." for servers (Courier,
    /// Dovecot's default) that nest folders as `INBOX.Sent`.
    private nonisolated static func lastPathComponent(of path: String) -> String {
        SentMailbox.lastPathComponent(of: path)
    }
}
