import PlainpostCore
import Foundation

/// What a row of the Mac drawer opens.
enum MailDrawerItem: Hashable, Sendable {
    /// A unified mailbox or a view: All Inboxes, Labels, Agent Approvals.
    case destination(PlainpostDestination)
    /// One account's folder: a role folder under an account, or a folder of its own.
    case folder(MailFolderRef)
    /// Starred, across accounts (nil) or for one account.
    case starred(AccountID?)
    /// The Done view (`DoneMailbox`), across accounts (nil) or for one account.
    case done(AccountID?)
    /// Not Sent: the saved drafts whose Send didn't go out (Drafts filtered), in red.
    case notSent
    /// The Muted view: muted conversations and senders, across accounts (nil) or one account's
    /// conversations (a sender mute covers every account).
    case muted(AccountID?)
    /// One Smart Inbox label's conversations ("Auto Labels ✦").
    case label(id: String)
    /// A mailbox the account doesn't have, such as an Inbox with no folder. It shows disabled.
    case unavailable(title: String, systemImage: String)
}

struct MailDrawerRow: Identifiable, Equatable, Sendable {
    let id: String
    let item: MailDrawerItem
    let title: String
    let systemImage: String
    /// The count, right-aligned in grey; nil for none (a zero never shows).
    let count: Int?
    /// An Auto Label: an 8 pt dot in the label's tint (`MailLabelTint`) instead of the glyph,
    /// so labels are told apart and match their chips.
    var showsLabelDot = false
    /// The row is an alert (`MailDrawerEntry.isAlert`): Not Sent, its glyph and count in red.
    var isAlert = false
    /// One id scheme on both apps: `mailboxes.row.<id>` for the mailboxes, labels and footer,
    /// `mailboxes.folder.<folder id>` for an account's own folders.
    var accessibilityIdentifier: String {
        if id.hasPrefix(MailDrawerModel.folderRowPrefix) {
            return "mailboxes.folder.\(id.dropFirst(MailDrawerModel.folderRowPrefix.count))"
        }
        return "mailboxes.row.\(id)"
    }
}

struct MailDrawerSection: Identifiable, Equatable, Sendable {
    let id: String
    let title: String?
    let rows: [MailDrawerRow]
    /// Every titled section collapses behind its header's chevron: one account's folders as
    /// `CollapsedMailboxAccounts` keeps, the others (Auto Labels, Folders) as
    /// `CollapsedDrawerSections` does. An untitled one (the mailboxes, the footer) doesn't.
    let isCollapsible: Bool
    /// The account the section lists: a collapsible account group, or the iPhone's one account.
    var accountID: AccountID?
    /// Tooling, not mail (Agent approvals): pinned at the drawer's foot under a hairline, in
    /// secondary grey.
    var isFooter = false
    /// An SF Symbol after the title (Auto Labels' sparkle, the AI's glyph in the rail and the
    /// composer), drawn as an icon rather than a text glyph on the baseline.
    var titleSymbol: String?
}

/// The drawer's collapsed sections other than accounts' (`CollapsedMailboxAccounts`), by
/// section id.
struct CollapsedDrawerSections: RawRepresentable, Equatable {
    static let storageKey = "mailboxes.collapsedDrawerSections"

    private(set) var ids: Set<String>

    init() { ids = [] }

    init(rawValue: String) {
        ids = Set(rawValue.split(separator: "\n").map(String.init))
    }

    var rawValue: String { ids.sorted().joined(separator: "\n") }

    func contains(_ id: String) -> Bool { ids.contains(id) }

    mutating func setCollapsed(_ collapsed: Bool, for id: String) {
        if collapsed { ids.insert(id) } else { ids.remove(id) }
    }
}

/// Which app's drawer the model lays out. Only what is truly the shell's differs:
/// - `.sidebar` (Mac): All accounts lists the unified mailboxes (Smart Inbox and All Inboxes,
///   Drafts, Sent, Trash) because the Mac's window lists them across accounts; under an account
///   the Inbox and role rows open that account's folders, and a folder it lacks shows disabled.
///   It has no footer: Agent Approvals is on the rail under Calendar (AI Index Status is
///   diagnostics, in Settings › Advanced and ⌘K; Settings is its own window).
/// - `.drawer` (iPhone): every list is filtered by the account scope, so Inbox is one row (Smart
///   Inbox or All Inboxes); Sent, Spam and Trash need one account's folder, so they show only
///   where one account shows and are in each account's group otherwise; Drafts falls back to the
///   drafts saved on the device. Its footer is Agent Approvals and Settings.
enum MailDrawerShell: Sendable {
    case sidebar
    case drawer
}

/// The drawer's sections for an account scope, for both apps: the mailboxes in `MailDrawerEntry`
/// order with its titles and symbols, Auto Labels, the folders, and the footer (pinned at the
/// drawer's foot, `isFooter`).
enum MailDrawerModel {
    /// The Node rows, in drawer order. They stay cross-account under an account scope.
    private static let nodeDestinations: [PlainpostDestination] = [.scheduled]

    static let folderRowPrefix = "folder."
    static let mailboxesSectionID = "mailboxes"
    static let footerSectionID = "agent"

    /// `nodeMailboxes` names the Node rows a Node account offers (nil: all) and `counts` the
    /// counts that aren't unread mail (Reminders', the Node rows', Agent Approvals', AI Index's).
    /// Reminders shows on every account, cross-account like the Node rows. `starredCount` is how
    /// many conversations Starred lists in the scope (nil: no count).
    /// `notSentCount` is how many saved drafts in the scope didn't go out: Not Sent shows while
    /// there are any. `savedDraftCount` is the drafts saved on the device (the iPhone's Drafts
    /// without a folder).
    static func sections(
        scope: MailAccountScope,
        accounts: [MailboxAccountSection],
        unreadCounts: SidebarUnreadCounts,
        showsSmartInbox: Bool,
        showsNodeMailboxes: Bool,
        nodeMailboxes: [PlainpostDestination]? = nil,
        counts: [PlainpostDestination: Int] = [:],
        starredCount: Int? = nil,
        notSentCount: Int = 0,
        savedDraftCount: Int = 0,
        labels: [MailLabelDefinition] = [],
        shell: MailDrawerShell = .sidebar
    ) -> [MailDrawerSection] {
        func entryRow(_ entry: MailDrawerEntry, _ item: MailDrawerItem, count: Int? = nil, id: String? = nil) -> MailDrawerRow {
            MailDrawerRow(id: id ?? entry.rawValue, item: item, title: entry.title, systemImage: entry.systemImage,
                          count: shown(count), isAlert: entry.isAlert)
        }
        func row(_ destination: PlainpostDestination) -> MailDrawerRow {
            MailDrawerRow(id: destination.rawValue, item: .destination(destination),
                          title: destination.title, systemImage: destination.systemImage, count: shown(counts[destination]))
        }
        let node = showsNodeMailboxes
            ? nodeDestinations.filter { nodeMailboxes?.contains($0) ?? true }.map { _ in
                entryRow(.scheduled, .destination(.scheduled), count: counts[.scheduled])
            }
            : []

        let scopedAccount = scope.accountID.flatMap { id in accounts.first { $0.id == id } }
        let shownAccounts = scope.accountID == nil ? accounts : scopedAccount.map { [$0] } ?? []
        // The iPhone's one account: its role folders are rows, whether scoped to it or the only one.
        let single = shell == .drawer && shownAccounts.count == 1 ? shownAccounts.first : nil
        let entries = MailDrawerEntry.entries(notSentCount: notSentCount, showsScheduled: !node.isEmpty)
        let inbox = entryRow(.inbox, .destination(showsSmartInbox ? .smartInbox : .allInboxes), count: unreadCounts.total)
        let starred = entryRow(.starred, .starred(scopedAccount?.id), count: starredCount)
        let notSent = entryRow(.notSent, .notSent, count: notSentCount)
        let reminders = entryRow(.reminders, .destination(.reminders), count: counts[.reminders])
        let muted = entryRow(.muted, .muted(scopedAccount?.id))
        var sections: [MailDrawerSection] = []

        let mailboxes: [MailDrawerRow]
        switch shell {
        case .drawer:
            /// One account's role folder, else nothing: the iPhone lists no disabled rows.
            func folderRow(_ entry: MailDrawerEntry) -> [MailDrawerRow] {
                guard let role = entry.folderRole, let folder = single?.folders.first(where: { $0.role == role }) else { return [] }
                return [entryRow(entry, .folder(ref(folder)), count: folder.unread)]
            }
            mailboxes = entries.flatMap { entry -> [MailDrawerRow] in
                switch entry {
                case .inbox: [inbox]
                case .starred: [starred]
                // Drafts saved on this iPhone show with the folder's list; without one, on their own screen.
                case .drafts:
                    folderRow(.drafts).isEmpty
                        ? (savedDraftCount > 0 ? [entryRow(.drafts, .destination(.drafts), count: savedDraftCount)] : [])
                        : folderRow(.drafts)
                case .notSent: [notSent]
                case .sent, .spam, .trash: folderRow(entry)
                case .done: [entryRow(.done, .done(scopedAccount?.id))]
                case .reminders: [reminders]
                case .scheduled: node
                case .muted: [muted]
                }
            }
        case .sidebar:
            if let account = scopedAccount {
                mailboxes = entries.flatMap { entry -> [MailDrawerRow] in
                    switch entry {
                    case .inbox, .drafts, .sent, .spam, .trash: [roleRow(entry, in: account)]
                    case .starred: [starred]
                    case .notSent: [notSent]
                    case .done: [doneRow(account)]
                    case .reminders: [reminders]
                    case .scheduled: node
                    case .muted: [muted]
                    }
                }
            } else {
                // Under All accounts Spam needs an account: it's in each account's group.
                mailboxes = entries.flatMap { entry -> [MailDrawerRow] in
                    switch entry {
                    case .inbox:
                        // The Mac lists both: the Smart Inbox is the inbox, All Inboxes beside it.
                        // They hold the same unread mail: the count shows once, on the first of
                        // them, rather than the same number twice in a row.
                        showsSmartInbox
                            ? [inbox, MailDrawerRow(id: PlainpostDestination.allInboxes.rawValue, item: .destination(.allInboxes),
                                                    title: PlainpostDestination.allInboxes.title,
                                                    systemImage: PlainpostDestination.allInboxes.systemImage,
                                                    count: nil)]
                            : [inbox]
                    case .starred: [starred]
                    case .drafts: [entryRow(.drafts, .destination(.drafts))]
                    case .notSent: [notSent]
                    case .sent: [entryRow(.sent, .destination(.sent))]
                    case .done: [entryRow(.done, .done(nil))]
                    case .reminders: [reminders]
                    case .scheduled: node
                    case .muted: [muted]
                    case .spam: []
                    case .trash: [entryRow(.trash, .destination(.trash))]
                    }
                }
            }
        }
        // The Mac titles the unified inbox by what it is; the iPhone's one Inbox row is "Inbox".
        let titledMailboxes = mailboxes.map { row -> MailDrawerRow in
            guard shell == .sidebar, scopedAccount == nil, row.id == MailDrawerEntry.inbox.rawValue,
                  case .destination(let destination) = row.item else { return row }
            return MailDrawerRow(id: row.id, item: row.item, title: destination.title, systemImage: row.systemImage,
                                 count: row.count, isAlert: row.isAlert)
        }
        sections.append(MailDrawerSection(id: mailboxesSectionID, title: nil, rows: titledMailboxes, isCollapsible: false))
        if let autoLabels = autoLabelsSection(labels, scope: scope) { sections.append(autoLabels) }

        switch shell {
        case .drawer:
            if let single {
                // The role folders are rows above; its Inbox is the list itself.
                let rows = single.folders.filter { $0.role == .other }.map(folderRow)
                // An account that can't sync says so here even with no folders to list.
                if !rows.isEmpty || single.status.message != nil {
                    sections.append(MailDrawerSection(id: "account.\(single.id.rawValue)", title: nil, rows: rows,
                                                      isCollapsible: false, accountID: single.id))
                }
            } else {
                appendAccountGroups(shownAccounts, to: &sections)
            }
        case .sidebar:
            if let account = scopedAccount {
                let inbox = inboxFolder(of: account)
                let folders = account.folders.filter { $0.role == .other && $0 != inbox }.map(folderRow)
                if !folders.isEmpty {
                    sections.append(MailDrawerSection(id: "folders", title: "Folders", rows: folders, isCollapsible: true))
                }
            } else if accounts.count > 1 {
                // One account's mail is All Inboxes already, so it gets no group.
                appendAccountGroups(accounts, to: &sections)
            }
        }

        let approvals = MailDrawerRow(id: "approvals", item: .destination(.approvalQueue), title: ApprovalsCopy.title,
                                      systemImage: ApprovalsCopy.systemImage, count: shown(counts[.approvalQueue]))
        // The Mac's Agent Approvals is on the rail, under Calendar.
        if shell == .drawer {
            sections.append(MailDrawerSection(
                id: footerSectionID, title: nil, rows: [approvals, row(.settings)], isCollapsible: false, isFooter: true
            ))
        }
        return sections
    }

    /// Each account's folders under All accounts, titled by the account; they collapse.
    private static func appendAccountGroups(_ accounts: [MailboxAccountSection], to sections: inout [MailDrawerSection]) {
        for account in accounts {
            sections.append(MailDrawerSection(
                id: "account.\(account.id.rawValue)", title: account.title,
                rows: account.folders.map(folderRow), isCollapsible: true, accountID: account.id
            ))
        }
    }

    /// What choosing `scope` opens: Smart Inbox or All Inboxes for All accounts, else the
    /// account's Inbox folder. An account with no Inbox opens its first role folder, else its
    /// first folder, so the list follows the scope; nil only for an account with no folders.
    static func inbox(for scope: MailAccountScope, accounts: [MailboxAccountSection], showsSmartInbox: Bool) -> MailDrawerItem? {
        let sections = sections(scope: scope, accounts: accounts, unreadCounts: SidebarUnreadCounts(rows: []),
                                showsSmartInbox: showsSmartInbox, showsNodeMailboxes: false)
        if let inbox = inbox(in: sections) { return inbox }
        let roleFolder = sections.first { $0.id == mailboxesSectionID }?.rows.lazy.map(\.item).first { item in
            if case .folder = item { true } else { false }
        }
        if let roleFolder { return roleFolder }
        let account = scope.accountID.flatMap { id in accounts.first { $0.id == id } }
        return account?.folders.first.map { .folder(ref($0)) }
    }

    /// Where the rail's Mail returns from Calendar or Settings: the last mail the list showed
    /// while the scope still lists it, else the scope's inbox. An account scope survives.
    static func railMailReturn(
        last: MailDrawerItem, scope: MailAccountScope, accounts: [MailboxAccountSection], showsSmartInbox: Bool
    ) -> MailDrawerItem {
        guard self.scope(scope, showing: last, accounts: accounts) != scope else { return last }
        return inbox(for: scope, accounts: accounts, showsSmartInbox: showsSmartInbox) ?? last
    }

    /// The scope to keep while the list shows `item`, as `scope(_:showing:in:)`, from the
    /// accounts alone. The Node rows count as listed: they show under every scope.
    static func scope(_ scope: MailAccountScope, showing item: MailDrawerItem, accounts: [MailboxAccountSection]) -> MailAccountScope {
        self.scope(scope, showing: item, in: sections(
            scope: scope, accounts: accounts, unreadCounts: SidebarUnreadCounts(rows: []),
            showsSmartInbox: true, showsNodeMailboxes: true
        ))
    }

    /// The sections' inbox: the first mailbox, unless the account has none.
    static func inbox(in sections: [MailDrawerSection]) -> MailDrawerItem? {
        guard let item = sections.first(where: { $0.id == mailboxesSectionID })?.rows.first?.item else { return nil }
        if case .unavailable = item { return nil }
        return item
    }

    /// The row the mail list shows: its folder, Starred, Done or Muted, else the destination.
    static func selection(destination: PlainpostDestination, rowsSource: FolderRowsModel.Source?) -> MailDrawerItem {
        switch rowsSource {
        case .folder(let folder)?: .folder(folder)
        case .starred(let accountID)?: .starred(accountID)
        case .done(let accountID)?: .done(accountID)
        case .muted(let accountID)?: .muted(accountID)
        case .label(let id, _)?: .label(id: id)
        case nil: .destination(destination)
        }
    }

    /// The mail list's title: the folder, Starred, Done, Muted or label it shows, else the
    /// destination. One rule for the list header and the window title.
    static func listTitle(
        destination: PlainpostDestination,
        folderName: String?,
        showsStarred: Bool,
        showsDone: Bool,
        showsMuted: Bool,
        labelTitle: String?
    ) -> String {
        if let folderName { return folderName }
        if showsStarred { return MailDrawerEntry.starred.title }
        if showsDone { return PlainpostDestination.archive.title }
        if showsMuted { return MailDrawerEntry.muted.title }
        return labelTitle ?? destination.title
    }

    /// The scope to keep while the list shows `item`: an account scope widens to All accounts
    /// when its `sections` don't list it (a unified mailbox, another account's folder), so the
    /// drawer always highlights what the list shows. Calendar and Settings aren't mail.
    static func scope(_ scope: MailAccountScope, showing item: MailDrawerItem, in sections: [MailDrawerSection]) -> MailAccountScope {
        guard scope != .all else { return scope }
        // Not Sent lists the scope's drafts, also while its count (and so its row) is gone.
        if item == .notSent { return scope }
        // Calendar, Settings and Agent Approvals aren't one account's mail (the Mac's Approvals is
        // on the rail, not a drawer row).
        if case .destination(let destination) = item,
           destination == .approvalQueue || [.calendar, .settings].contains(destination.workAreaKind) {
            return scope
        }
        return sections.contains { $0.rows.contains { $0.item == item } } ? scope : .all
    }

    /// The ⌃ shortcut beside the switcher's account at `index`: ⌃1 to ⌃9, none after.
    static func shortcutLabel(forAccountAt index: Int) -> String? {
        index < 9 ? "⌃\(index + 1)" : nil
    }

    /// "Auto Labels" with its sparkle: the Smart Inbox labels in `scope`, by title. None, no section.
    private static func autoLabelsSection(_ labels: [MailLabelDefinition], scope: MailAccountScope) -> MailDrawerSection? {
        let rows = labels
            .filter { $0.isSmartInboxEnabled && (scope.accountID.map($0.scope.includes) ?? true) }
            .sorted { lhs, rhs in
                let order = lhs.title.localizedCaseInsensitiveCompare(rhs.title)
                return order == .orderedSame ? lhs.id < rhs.id : order == .orderedAscending
            }
            .map {
                MailDrawerRow(id: "label.\($0.id)", item: .label(id: $0.id), title: $0.title, systemImage: "tag",
                              count: nil, showsLabelDot: true)
            }
        guard !rows.isEmpty else { return nil }
        return MailDrawerSection(
            id: autoLabelsSectionID, title: "Auto Labels", rows: rows, isCollapsible: true, titleSymbol: "sparkles"
        )
    }

    static let autoLabelsSectionID = "autoLabels"

    /// Done, under Done's checkmark, for one account while it has an archive folder. Without
    /// one the row shows disabled. Done shows no count.
    private static func doneRow(_ account: MailboxAccountSection) -> MailDrawerRow {
        let entry = MailDrawerEntry.done
        guard account.folders.contains(where: { $0.role == .archive }) else { return unavailableRow(entry) }
        return MailDrawerRow(id: entry.rawValue, item: .done(account.id), title: entry.title, systemImage: entry.systemImage, count: nil)
    }

    /// An account's role folder under its drawer entry; a missing folder shows disabled.
    private static func roleRow(_ entry: MailDrawerEntry, in account: MailboxAccountSection) -> MailDrawerRow {
        let folder = entry == .inbox ? inboxFolder(of: account) : account.folders.first { $0.role == entry.folderRole }
        guard let folder else { return unavailableRow(entry) }
        return MailDrawerRow(id: entry.rawValue, item: .folder(ref(folder)), title: entry.title,
                             systemImage: entry.systemImage, count: shown(folder.unread))
    }

    private static func unavailableRow(_ entry: MailDrawerEntry) -> MailDrawerRow {
        MailDrawerRow(id: entry.rawValue, item: .unavailable(title: entry.title, systemImage: entry.systemImage),
                      title: entry.title, systemImage: entry.systemImage, count: nil)
    }

    /// The account's Inbox: its inbox-role folder, else the folder whose path is INBOX (any case).
    private static func inboxFolder(of account: MailboxAccountSection) -> MailboxFolder? {
        account.folders.first { $0.role == .inbox }
            ?? account.folders.first { $0.path.caseInsensitiveCompare("INBOX") == .orderedSame }
    }

    private static func folderRow(_ folder: MailboxFolder) -> MailDrawerRow {
        MailDrawerRow(id: folderRowPrefix + folder.id, item: .folder(ref(folder)), title: folder.name,
                      systemImage: MailboxFolder.systemImage(for: folder.role), count: shown(folder.unread))
    }

    private static func ref(_ folder: MailboxFolder) -> MailFolderRef {
        MailFolderRef(accountID: folder.accountID, path: folder.path, name: folder.name, role: folder.role)
    }

    /// No count shows for none.
    private static func shown(_ count: Int?) -> Int? {
        guard let count, count > 0 else { return nil }
        return count
    }

    // MARK: Keyboard

    /// The rows ↑ and ↓ step through, top to bottom: every row of a shown (not collapsed)
    /// section that opens something; a disabled (`unavailable`) row is skipped.
    static func keyboardRows(_ sections: [MailDrawerSection], isCollapsed: (MailDrawerSection) -> Bool) -> [MailDrawerItem] {
        sections.filter { !isCollapsed($0) }.flatMap(\.rows).compactMap { row in
            if case .unavailable = row.item { return nil }
            return row.item
        }
    }

    /// The row the keyboard's cursor moves to, `delta` rows from `cursor` (or, before the first
    /// key, from the row the list shows), held at the first and last rows. With neither in
    /// `rows`, ↓ starts at the top and ↑ at the bottom.
    static func step(from cursor: MailDrawerItem?, selection: MailDrawerItem?, by delta: Int,
                     in rows: [MailDrawerItem]) -> MailDrawerItem? {
        guard !rows.isEmpty else { return nil }
        guard let index = (cursor ?? selection).flatMap({ rows.firstIndex(of: $0) }) else {
            return delta >= 0 ? rows.first : rows.last
        }
        return rows[min(max(index + delta, 0), rows.count - 1)]
    }
}
