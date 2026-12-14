import PlainpostCore
@_spi(DesignPreview) @testable import PlainpostUI
import XCTest

/// What the Mac drawer lists under All accounts and under one account.
final class MailDrawerModelTests: XCTestCase {
    private let a1 = AccountID("a1")
    private let a2 = AccountID("a2")

    private func account(_ id: AccountID, _ name: String) -> Account {
        Account(id: id, displayName: name, email: EmailAddress("\(id.rawValue)@example.com"),
                imapHost: "imap.example.com", smtpHost: "smtp.example.com")
    }

    /// Each account with the standard folders and one of its own, as MacSidebarAccountSectionsTests
    /// builds them.
    private func sections(_ accounts: [Account]) -> [MailboxAccountSection] {
        MailboxDirectoryModel.sections(
            accounts: accounts,
            mailboxes: accounts.flatMap { account in
                [("INBOX", "\\Inbox"), ("Drafts", "\\Drafts"), ("Sent", "\\Sent"), ("Archive", "\\Archive"),
                 ("Junk", "\\Junk"), ("Trash", "\\Trash"), ("Receipts", nil)]
                    .map { path, specialUse in
                        Mailbox(id: MailboxID("\(account.id.rawValue)-\(path)"), accountID: account.id,
                                name: path, path: path, specialUse: specialUse)
                    }
            },
            unreadCounts: [a1: ["INBOX": 3, "Receipts": 2]]
        )
    }

    private var twoAccounts: [MailboxAccountSection] { sections([account(a1, "Home"), account(a2, "Work")]) }

    private let counts = SidebarUnreadCounts(total: 9)

    private func drawer(
        _ scope: MailAccountScope, accounts: [MailboxAccountSection]? = nil, smartInbox: Bool = false,
        node: Bool = true
    ) -> [MailDrawerSection] {
        MailDrawerModel.sections(scope: scope, accounts: accounts ?? twoAccounts, unreadCounts: counts,
                                 showsSmartInbox: smartInbox, showsNodeMailboxes: node)
    }

    private func mailboxRows(_ sections: [MailDrawerSection]) -> [MailDrawerItem] {
        sections.first { $0.id == "mailboxes" }?.rows.map(\.item) ?? []
    }

    func testAllScopeListsUnifiedMailboxesAndOneGroupPerAccount() throws {
        let sections = drawer(.all)
        XCTAssertEqual(mailboxRows(sections), [
            .destination(.allInboxes), .starred(nil), .destination(.drafts), .destination(.sent),
            .done(nil), .destination(.reminders), .destination(.scheduled), .muted(nil),
            .destination(.trash),
        ])
        XCTAssertEqual(mailboxRows(drawer(.all, smartInbox: true)).first, .destination(.smartInbox))
        XCTAssertEqual(sections.map(\.id), ["mailboxes", "account.a1", "account.a2"],
                       "no labels, no section; Agent Approvals is on the rail")
        let home = try XCTUnwrap(sections.first { $0.id == "account.a1" })
        XCTAssertEqual(home.title, "Home")
        XCTAssertTrue(home.isCollapsible)
        XCTAssertEqual(home.accountID, a1)
        XCTAssertEqual(home.rows.map(\.title), ["Inbox", "Drafts", "Sent", "Archive", "Junk", "Trash", "Receipts"])
        XCTAssertFalse(sections.flatMap(\.rows).contains { $0.item == .destination(.approvalQueue) || $0.item == .destination(.aiIndexStatus) },
                       "Agent Approvals is on the rail; AI Index Status is in Settings › Advanced and ⌘K")
    }

    func testAllScopeWithOneAccountListsNoAccountGroup() {
        XCTAssertEqual(drawer(.all, accounts: sections([account(a1, "Home")])).map(\.id), ["mailboxes"])
    }

    func testAccountScopeMapsRolesToThatAccountsFolders() throws {
        let sections = drawer(.account(a1))
        let rows = try XCTUnwrap(sections.first { $0.id == "mailboxes" }).rows
        XCTAssertEqual(rows.map(\.title), ["Inbox", "Starred", "Drafts", "Sent", "Done", "Reminders", "Scheduled",
                                           "Muted", "Spam", "Trash"])
        XCTAssertEqual(rows.first?.item, .folder(MailFolderRef(accountID: a1, path: "INBOX", name: "Inbox", role: .inbox)))
        XCTAssertEqual(rows.first { $0.title == "Done" }?.systemImage, "checkmark.circle", "Done replaces Archive")
        XCTAssertEqual(rows.first { $0.title == "Spam" }?.item,
                       .folder(MailFolderRef(accountID: a1, path: "Junk", name: "Junk", role: .junk)))
        XCTAssertFalse(sections.flatMap(\.rows).contains { $0.item == .destination(.allInboxes) })
        XCTAssertFalse(drawer(.account(a1), smartInbox: true).flatMap(\.rows).contains { $0.item == .destination(.smartInbox) })
        // That account's own folders, not the other's.
        let folders = try XCTUnwrap(sections.first { $0.id == "folders" })
        XCTAssertEqual(folders.title, "Folders")
        XCTAssertTrue(folders.isCollapsible)
        XCTAssertEqual(folders.rows.map(\.item), [.folder(MailFolderRef(accountID: a1, path: "Receipts", name: "Receipts"))])
        XCTAssertEqual(sections.map(\.id), ["mailboxes", "folders"])
    }

    func testInboxFallsBackToINBOXPath() {
        let byPath = MailboxAccountSection(id: a1, title: "Home", folders: [
            MailboxFolder(id: "a1|Inbox", accountID: a1, name: "Inbox", path: "Inbox", role: .other, unread: 1),
        ])
        XCTAssertEqual(mailboxRows(drawer(.account(a1), accounts: [byPath])).first,
                       .folder(MailFolderRef(accountID: a1, path: "Inbox", name: "Inbox", role: .other)))

        let none = MailboxAccountSection(id: a1, title: "Home", folders: [
            MailboxFolder(id: "a1|Notes", accountID: a1, name: "Notes", path: "Notes", role: .other, unread: 0),
        ])
        let rows = drawer(.account(a1), accounts: [none]).first { $0.id == "mailboxes" }?.rows ?? []
        XCTAssertEqual(rows.first?.item, .unavailable(title: "Inbox", systemImage: "tray"),
                       "an account with no inbox shows the row disabled, not hidden")
        XCTAssertNil(MailDrawerModel.inbox(in: drawer(.account(a1), accounts: [none])))
    }

    func testRemindersAlwaysInDrawerInSpecOrder() throws {
        for scope in [MailAccountScope.all, .account(a1)] {
            let titles = drawer(scope, node: false).first { $0.id == "mailboxes" }?.rows.map(\.title) ?? []
            let done = try XCTUnwrap(titles.firstIndex(of: "Done"))
            XCTAssertEqual(titles[done + 1], "Reminders", "\(scope): on a Direct account too")
            XCTAssertEqual(titles[done + 2], "Muted", "\(scope)")
        }
    }

    func testNodeMailboxesOnlyWhenAvailable() {
        for scope in [MailAccountScope.all, .account(a1)] {
            let items = drawer(scope, node: false).flatMap(\.rows).map(\.item)
            XCTAssertFalse(items.contains(.destination(.scheduled)), "\(scope)")
        }
        // Scheduled when a Node account offers it, with the counts.
        let rows = MailDrawerModel.sections(
            scope: .all, accounts: twoAccounts, unreadCounts: counts, showsSmartInbox: false, showsNodeMailboxes: true,
            nodeMailboxes: [.scheduled], counts: [.scheduled: 2, .reminders: 0]
        ).flatMap(\.rows)
        XCTAssertEqual(rows.first { $0.item == .destination(.scheduled) }?.count, 2)
        XCTAssertNil(rows.first { $0.item == .destination(.reminders) }?.count, "no count shows for zero")
    }

    /// Done is the Done view, not a folder: every account's under All accounts, one account's
    /// under its scope. An account with no archive folder shows the row disabled.
    func testDoneRowMapsToDoneSource() throws {
        let all = try XCTUnwrap(drawer(.all).flatMap(\.rows).first { $0.item == .done(nil) })
        XCTAssertEqual(all.title, "Done")
        XCTAssertEqual(all.systemImage, "checkmark.circle")
        XCTAssertFalse(mailboxRows(drawer(.all)).contains(.destination(.archive)))

        let home = try XCTUnwrap(drawer(.account(a1)).flatMap(\.rows).first { $0.title == "Done" })
        XCTAssertEqual(home.item, .done(a1))
        XCTAssertEqual(home.systemImage, "checkmark.circle")
        XCTAssertFalse(mailboxRows(drawer(.account(a1))).contains(.done(nil)))

        let noArchive = MailboxAccountSection(id: a1, title: "Home", folders: [
            MailboxFolder(id: "a1|INBOX", accountID: a1, name: "Inbox", path: "INBOX", role: .inbox, unread: 0),
        ])
        let rows = drawer(.account(a1), accounts: [noArchive]).first { $0.id == "mailboxes" }?.rows ?? []
        XCTAssertEqual(rows.first { $0.title == "Done" }?.item, .unavailable(title: "Done", systemImage: "checkmark.circle"))

        XCTAssertEqual(MailDrawerModel.selection(destination: .allInboxes, rowsSource: .done(a1)), .done(a1))
        XCTAssertEqual(MailDrawerModel.scope(.account(a1), showing: .done(a1), in: drawer(.account(a1))), .account(a1))
        XCTAssertEqual(MailDrawerModel.scope(.account(a1), showing: .done(nil), in: drawer(.account(a1))), .all)
        #if os(macOS)
        XCTAssertTrue(MailShellTracking.isMail(.done(nil)), "the rail's Mail returns to Done")
        #endif
    }

    /// Muted follows Done, Reminders and Scheduled, in the All accounts drawer and under an
    /// account scope; it is the Muted view, which the list's rows source and the rail's Mail know.
    func testMutedRowFollowsRemindersAndScheduled() throws {
        let all = mailboxRows(drawer(.all))
        XCTAssertEqual(all.firstIndex(of: .muted(nil)), all.firstIndex(of: .destination(.scheduled)).map { $0 + 1 })
        let row = try XCTUnwrap(drawer(.all).flatMap(\.rows).first { $0.item == .muted(nil) })
        XCTAssertEqual(row.title, "Muted")
        XCTAssertEqual(row.systemImage, "bell.slash")
        XCTAssertNil(row.count)

        let home = mailboxRows(drawer(.account(a1)))
        XCTAssertEqual(home.firstIndex(of: .muted(a1)), home.firstIndex(of: .destination(.scheduled)).map { $0 + 1 })
        XCTAssertFalse(home.contains(.muted(nil)))

        XCTAssertEqual(MailDrawerModel.selection(destination: .allInboxes, rowsSource: .muted(a1)), .muted(a1))
        XCTAssertEqual(MailDrawerModel.scope(.account(a1), showing: .muted(a1), in: drawer(.account(a1))), .account(a1))
        XCTAssertEqual(MailDrawerModel.scope(.account(a1), showing: .muted(nil), in: drawer(.account(a1))), .all)
        #if os(macOS)
        XCTAssertTrue(MailShellTracking.isMail(.muted(nil)), "the rail's Mail returns to Muted")
        #endif
    }

    func testStarredScopedToAccount() {
        XCTAssertTrue(mailboxRows(drawer(.account(a1))).contains(.starred(a1)))
        XCTAssertFalse(mailboxRows(drawer(.account(a1))).contains(.starred(nil)))
        XCTAssertTrue(mailboxRows(drawer(.all)).contains(.starred(nil)))
    }

    func testCountsComeFromUnreadCountsAndFolders() {
        let all = drawer(.all).flatMap(\.rows)
        XCTAssertEqual(all.first { $0.item == .destination(.allInboxes) }?.count, 9)
        XCTAssertNil(all.first { $0.item == .destination(.drafts) }?.count)
        XCTAssertEqual(all.first { $0.title == "Receipts" && $0.item == .folder(MailFolderRef(accountID: a1, path: "Receipts", name: "Receipts")) }?.count, 2)
        let home = drawer(.account(a1)).flatMap(\.rows)
        XCTAssertEqual(home.first?.count, 3, "the account's Inbox shows its folder's unread")
    }

    /// An unknown account is All accounts, never an empty drawer.
    func testUnknownAccountScopeListsAllAccounts() {
        XCTAssertEqual(drawer(.account(AccountID("gone"))), drawer(.all))
    }

    func testInboxOfEachScope() {
        XCTAssertEqual(MailDrawerModel.inbox(in: drawer(.all)), .destination(.allInboxes))
        XCTAssertEqual(MailDrawerModel.inbox(in: drawer(.all, smartInbox: true)), .destination(.smartInbox))
        XCTAssertEqual(MailDrawerModel.inbox(in: drawer(.account(a2))),
                       .folder(MailFolderRef(accountID: a2, path: "INBOX", name: "Inbox", role: .inbox)))
    }

    /// The highlighted row follows the mail list: an open folder, Starred (for its account),
    /// else the destination.
    func testSelectionFollowsTheMailList() {
        let inbox = MailFolderRef(accountID: a1, path: "INBOX", name: "Inbox", role: .inbox)
        XCTAssertEqual(MailDrawerModel.selection(destination: .allInboxes, rowsSource: .folder(inbox)), .folder(inbox))
        XCTAssertEqual(MailDrawerModel.selection(destination: .allInboxes, rowsSource: .starred(a1)), .starred(a1))
        XCTAssertEqual(MailDrawerModel.selection(destination: .sent, rowsSource: nil), .destination(.sent))
    }

    /// Mail an account scope doesn't list (a unified mailbox, another account's folder) widens
    /// the scope to All accounts, so the drawer always highlights what the list shows.
    func testScopeWidensForMailItDoesNotList() {
        let home = MailAccountScope.account(a1)
        let homeInbox = MailFolderRef(accountID: a1, path: "INBOX", name: "Inbox", role: .inbox)
        let workInbox = MailFolderRef(accountID: a2, path: "INBOX", name: "Inbox", role: .inbox)
        let sections = drawer(home)
        XCTAssertEqual(MailDrawerModel.scope(home, showing: .folder(homeInbox), in: sections), home)
        XCTAssertEqual(MailDrawerModel.scope(home, showing: .destination(.scheduled), in: sections), home)
        XCTAssertEqual(MailDrawerModel.scope(home, showing: .destination(.approvalQueue), in: sections), home)
        XCTAssertEqual(MailDrawerModel.scope(home, showing: .destination(.settings), in: sections), home,
                       "Settings isn't mail")
        #if os(macOS)
        XCTAssertEqual(MailDrawerModel.scope(home, showing: .destination(.calendar), in: sections), home)
        #endif
        XCTAssertEqual(MailDrawerModel.scope(home, showing: .folder(workInbox), in: sections), .all)
        XCTAssertEqual(MailDrawerModel.scope(home, showing: .destination(.allInboxes), in: sections), .all)
        XCTAssertEqual(MailDrawerModel.scope(home, showing: .starred(nil), in: sections), .all)
        XCTAssertEqual(MailDrawerModel.scope(.all, showing: .folder(workInbox), in: drawer(.all)), .all)
    }

    func testSwitcherShowsTheShortcutForTheFirstNineAccounts() {
        XCTAssertEqual(MailDrawerModel.shortcutLabel(forAccountAt: 0), "⌃1")
        XCTAssertEqual(MailDrawerModel.shortcutLabel(forAccountAt: 8), "⌃9")
        XCTAssertNil(MailDrawerModel.shortcutLabel(forAccountAt: 9))
    }

    /// Choosing an account with no Inbox opens its first role folder, else its first folder,
    /// so the list always follows the scope.
    func testScopeWithoutInboxOpensItsFirstFolder() {
        let sent = MailboxFolder(id: "a1|Sent", accountID: a1, name: "Sent", path: "Sent", role: .sent, unread: 0)
        let notes = MailboxFolder(id: "a1|Notes", accountID: a1, name: "Notes", path: "Notes", role: .other, unread: 0)
        let withRole = MailboxAccountSection(id: a1, title: "Home", folders: [notes, sent])
        XCTAssertEqual(MailDrawerModel.inbox(for: .account(a1), accounts: [withRole], showsSmartInbox: false),
                       .folder(MailFolderRef(accountID: a1, path: "Sent", name: "Sent", role: .sent)))
        let onlyOwn = MailboxAccountSection(id: a1, title: "Home", folders: [notes])
        XCTAssertEqual(MailDrawerModel.inbox(for: .account(a1), accounts: [onlyOwn], showsSmartInbox: false),
                       .folder(MailFolderRef(accountID: a1, path: "Notes", name: "Notes")))
        let empty = MailboxAccountSection(id: a1, title: "Home", folders: [])
        XCTAssertNil(MailDrawerModel.inbox(for: .account(a1), accounts: [empty], showsSmartInbox: false))
    }

    /// The rail's Mail returns to the last mail the list showed while the scope lists it, else
    /// to the scope's inbox, so coming back from Calendar never widens an account scope.
    func testRailMailReturnKeepsTheScope() {
        let home = MailAccountScope.account(a1)
        let homeInbox = MailDrawerItem.folder(MailFolderRef(accountID: a1, path: "INBOX", name: "Inbox", role: .inbox))
        let homeSent = MailDrawerItem.folder(MailFolderRef(accountID: a1, path: "Sent", name: "Sent", role: .sent))
        func back(_ last: MailDrawerItem, _ scope: MailAccountScope, smartInbox: Bool = false) -> MailDrawerItem {
            MailDrawerModel.railMailReturn(last: last, scope: scope, accounts: twoAccounts, showsSmartInbox: smartInbox)
        }
        XCTAssertEqual(back(homeSent, home), homeSent)
        XCTAssertEqual(back(.starred(a1), home), .starred(a1))
        XCTAssertEqual(back(.destination(.scheduled), home), .destination(.scheduled))
        XCTAssertEqual(back(.destination(.allInboxes), home), homeInbox, "a unified mailbox gives way to the scope's inbox")
        XCTAssertEqual(MailDrawerModel.scope(home, showing: back(.destination(.allInboxes), home), accounts: twoAccounts), home)
        XCTAssertEqual(back(.destination(.sent), .all), .destination(.sent))
        XCTAssertEqual(back(homeSent, .all), homeSent)
        XCTAssertEqual(back(.destination(.smartInbox), .all, smartInbox: true), .destination(.smartInbox))
    }

    /// Smart Inbox and All Inboxes hold the same unread mail: the count shows once, on the first.
    func testSmartInboxAndAllInboxesShowTheUnreadCountOnce() throws {
        let rows = try XCTUnwrap(drawer(.all, smartInbox: true).first { $0.id == "mailboxes" }).rows
        XCTAssertEqual(rows.first { $0.item == .destination(.smartInbox) }?.count, 9)
        XCTAssertNil(rows.first { $0.item == .destination(.allInboxes) }?.count)
        let withoutSmart = try XCTUnwrap(drawer(.all).first { $0.id == "mailboxes" }).rows
        XCTAssertEqual(withoutSmart.first { $0.item == .destination(.allInboxes) }?.count, 9, "All Inboxes leads: it counts")
    }

    /// One glyph per mailbox kind: Drafts is a document in the unified rows and an account's.
    func testDraftsHasOneGlyphEverywhere() throws {
        let sections = drawer(.all)
        let unified = try XCTUnwrap(sections.first { $0.id == "mailboxes" }?.rows.first { $0.title == "Drafts" })
        let account = try XCTUnwrap(sections.first { $0.id == "account.a1" }?.rows.first { $0.title == "Drafts" })
        let scoped = try XCTUnwrap(drawer(.account(a1)).first { $0.id == "mailboxes" }?.rows.first { $0.title == "Drafts" })
        XCTAssertEqual(unified.systemImage, "doc")
        XCTAssertEqual(account.systemImage, unified.systemImage)
        XCTAssertEqual(scoped.systemImage, unified.systemImage)
    }

    /// Every section with a header collapses behind its chevron; the untitled ones (the mailboxes,
    /// the footer) don't. Auto Labels' rows wear a colour dot, not the same tag glyph each.
    func testEveryTitledSectionCollapsesAndLabelsWearADot() throws {
        let labels = try ["Clients", "Family"].map {
            try MailLabelDefinition.validated(title: $0, description: "d", isSmartInboxEnabled: true, scope: .allAccounts)
        }
        for scope in [MailAccountScope.all, .account(a1)] {
            let sections = MailDrawerModel.sections(
                scope: scope, accounts: twoAccounts, unreadCounts: SidebarUnreadCounts(rows: []),
                showsSmartInbox: true, showsNodeMailboxes: false, labels: labels
            )
            for section in sections {
                XCTAssertEqual(section.isCollapsible, section.title != nil, "\(scope) \(section.id)")
            }
            let autoLabels = try XCTUnwrap(sections.first { $0.id == MailDrawerModel.autoLabelsSectionID })
            XCTAssertEqual(autoLabels.rows.map(\.title), ["Clients", "Family"])
            XCTAssertTrue(autoLabels.rows.allSatisfy(\.showsLabelDot))
            XCTAssertFalse(sections.filter { $0.id != MailDrawerModel.autoLabelsSectionID }
                .flatMap(\.rows).contains(where: \.showsLabelDot))
        }
    }

    func testCollapsedDrawerSectionsRoundTrip() {
        var collapsed = CollapsedDrawerSections()
        collapsed.setCollapsed(true, for: "autoLabels")
        collapsed.setCollapsed(true, for: "folders")
        collapsed.setCollapsed(false, for: "folders")
        let restored = CollapsedDrawerSections(rawValue: collapsed.rawValue)
        XCTAssertTrue(restored.contains("autoLabels"))
        XCTAssertFalse(restored.contains("folders"))
        XCTAssertEqual(CollapsedDrawerSections(rawValue: "").ids, [])
    }

    /// A label's dot and its iPhone chip share one hue: up to eight labels never share one,
    /// handed out by sorted order, the Smart Inbox labels first.
    func testLabelTintsAreUniqueForUpToEightLabels() {
        let titles = ["Pitch", "Clients", "Family", "Marketing", "News", "Social", "Travel", "Receipts"]
        let indexes = MailLabelTint.indexes(primary: titles)
        XCTAssertEqual(Set(titles.compactMap { indexes[$0.lowercased()] }).count, 8)
        XCTAssertEqual(indexes["clients"], 0, "by sorted order, not by a hash of the title")
        XCTAssertEqual(MailLabelTint.tints.count, 8)
        // Marketing and Pitch shared orange by hash; by order they can't.
        let six = MailLabelTint.indexes(primary: ["Clients", "Family", "Marketing", "News", "Pitch", "Social"])
        XCTAssertNotEqual(six["marketing"], six["pitch"])
        // Smart Inbox labels come first, so the drawer's dots stay unique among themselves.
        let mixed = MailLabelTint.indexes(primary: ["Zeta"], others: ["Alpha", "Zeta"])
        XCTAssertEqual(mixed["zeta"], 0)
        XCTAssertEqual(mixed["alpha"], 1)
    }

    func testAssignedLabelTintsDriveEveryLookupAndIgnoreCase() {
        MailLabelTint.assign(primary: ["Marketing", "Pitch"])
        defer { MailLabelTint.assign(primary: []) }
        XCTAssertEqual(MailLabelTint.index(for: "Marketing"), 0)
        XCTAssertEqual(MailLabelTint.index(for: "pitch"), 1)
        // A title not assigned still gets a stable hue.
        XCTAssertEqual(MailLabelTint.index(for: "Unknown"), MailLabelTint.index(for: "unknown"))
    }

    /// The iPhone drawer's footer is Agent Approvals and Settings, under the mail; the Mac's
    /// sidebar has none (Agent Approvals is on the rail, under Calendar).
    func testAgentIsTheFooter() {
        for scope in [MailAccountScope.all, .account(a1)] {
            let phone = MailDrawerModel.sections(scope: scope, accounts: twoAccounts, unreadCounts: counts,
                                                 showsSmartInbox: false, showsNodeMailboxes: true, shell: .drawer)
            XCTAssertEqual(phone.filter(\.isFooter).map(\.id), ["agent"], "\(scope)")
            XCTAssertEqual(phone.last?.id, "agent", "\(scope)")
            XCTAssertEqual(drawer(scope).filter(\.isFooter).map(\.id), [], "\(scope)")
        }
    }

    /// One drawer model for both apps: a mailbox reads with one title, symbol and id wherever it
    /// shows, a zero never shows, and only the shell's structure differs.
    func testBothShellsShareTitlesSymbolsIdsAndCounts() throws {
        for shell in [MailDrawerShell.sidebar, .drawer] {
            for scope in [MailAccountScope.all, .account(a1)] {
                let sections = MailDrawerModel.sections(
                    scope: scope, accounts: twoAccounts, unreadCounts: SidebarUnreadCounts(total: 0),
                    showsSmartInbox: false, showsNodeMailboxes: true,
                    counts: [.reminders: 0, .scheduled: 2], starredCount: 0, notSentCount: 1, shell: shell
                )
                let rows = try XCTUnwrap(sections.first { $0.id == MailDrawerModel.mailboxesSectionID }).rows
                for row in rows {
                    let entry = try XCTUnwrap(MailDrawerEntry(rawValue: row.id), "\(shell) \(scope): \(row.id)")
                    XCTAssertEqual(row.systemImage, entry.systemImage, "\(shell) \(scope): \(row.id)")
                    XCTAssertEqual(row.accessibilityIdentifier, "mailboxes.row.\(entry.rawValue)")
                    XCTAssertEqual(row.isAlert, entry == .notSent)
                    XCTAssertNotEqual(row.count, 0, "a zero never shows")
                    if !(shell == .sidebar && scope == .all && entry == .inbox) {
                        XCTAssertEqual(row.title, entry.title, "\(shell) \(scope): \(row.id)")
                    }
                }
                XCTAssertEqual(rows.first { $0.id == "scheduled" }?.count, 2)
                XCTAssertEqual(rows.first { $0.id == "drafts" }?.systemImage ?? "doc", "doc", "Drafts is a document on both")
                let folder = sections.flatMap(\.rows).first { $0.title == "Receipts" }
                XCTAssertEqual(folder?.accessibilityIdentifier, "mailboxes.folder.a1|Receipts")
            }
        }
    }

    /// What stays per shell: the Mac's All accounts lists the unified mailboxes and Smart Inbox
    /// beside All Inboxes; the iPhone's one Inbox row follows the scope and its Sent, Spam and
    /// Trash need one account. The footers differ: Settings is a window on the Mac.
    func testTheShellsKeepOnlyTheirStructure() throws {
        func ids(_ shell: MailDrawerShell, _ scope: MailAccountScope, accounts: [MailboxAccountSection]? = nil) -> [String] {
            MailDrawerModel.sections(scope: scope, accounts: accounts ?? twoAccounts, unreadCounts: counts,
                                     showsSmartInbox: true, showsNodeMailboxes: false, shell: shell)
                .first { $0.id == MailDrawerModel.mailboxesSectionID }?.rows.map(\.id) ?? []
        }
        XCTAssertEqual(ids(.sidebar, .all), ["inbox", "allInboxes", "starred", "drafts", "sent", "done", "reminders", "muted", "trash"])
        XCTAssertEqual(ids(.drawer, .all), ["inbox", "starred", "done", "reminders", "muted"])
        XCTAssertEqual(ids(.drawer, .all, accounts: sections([account(a1, "Home")])),
                       ["inbox", "starred", "drafts", "sent", "done", "reminders", "muted", "spam", "trash"])
        XCTAssertEqual(ids(.sidebar, .account(a1)), ids(.drawer, .account(a1)))
        let mac = MailDrawerModel.sections(scope: .all, accounts: twoAccounts, unreadCounts: counts,
                                           showsSmartInbox: true, showsNodeMailboxes: false)
        XCTAssertEqual(mac.first?.rows.prefix(2).map(\.title), ["Smart Inbox", "All Inboxes"])
        XCTAssertEqual(mac.first?.rows.first?.systemImage, "tray", "the inbox reads as the iPhone's")
        let phone = MobileDrawerModel(.init(accounts: twoAccounts, showsSmartInbox: true))
        XCTAssertEqual(phone.mailboxes.first?.title, "Inbox")
        XCTAssertFalse(mac.contains(where: \.isFooter), "the Mac's Agent Approvals is on the rail; AI Index Status in Settings › Advanced and ⌘K")
        XCTAssertEqual(phone.footer.map(\.id), ["approvals", "settings"])
    }

    // MARK: Keyboard

    private func row(_ id: String, _ item: MailDrawerItem) -> MailDrawerRow {
        MailDrawerRow(id: id, item: item, title: id, systemImage: "tray", count: nil)
    }

    /// ↑↓ step through the shown rows: a collapsed section's rows and a disabled row are skipped.
    func testKeyboardRowsSkipCollapsedSectionsAndDisabledRows() {
        let sections = [
            MailDrawerSection(id: "mailboxes", title: nil, rows: [
                row("inbox", .destination(.smartInbox)), row("starred", .starred(nil)),
                row("none", .unavailable(title: "Inbox", systemImage: "tray")),
            ], isCollapsible: false),
            MailDrawerSection(id: "labels", title: "Auto Labels", rows: [row("l", .label(id: "l"))], isCollapsible: true),
            MailDrawerSection(id: "agent", title: nil, rows: [row("muted", .muted(nil))], isCollapsible: false, isFooter: true),
        ]
        XCTAssertEqual(MailDrawerModel.keyboardRows(sections, isCollapsed: { $0.id == "labels" }),
                       [.destination(.smartInbox), .starred(nil), .muted(nil)])
        XCTAssertEqual(MailDrawerModel.keyboardRows(sections, isCollapsed: { _ in false }).count, 4)
    }

    /// The first key moves from the row the list shows; the cursor stops at either end.
    func testKeyboardStepStartsAtTheShownRowAndStopsAtTheEnds() {
        let rows: [MailDrawerItem] = [.destination(.smartInbox), .starred(nil), .notSent]
        XCTAssertEqual(MailDrawerModel.step(from: nil, selection: .starred(nil), by: 1, in: rows), .notSent)
        XCTAssertEqual(MailDrawerModel.step(from: nil, selection: .starred(nil), by: -1, in: rows), .destination(.smartInbox))
        XCTAssertEqual(MailDrawerModel.step(from: .notSent, selection: .starred(nil), by: 1, in: rows), .notSent)
        XCTAssertEqual(MailDrawerModel.step(from: .destination(.smartInbox), selection: nil, by: -1, in: rows),
                       .destination(.smartInbox))
        // Nothing shown in the drawer: ↓ starts at the top, ↑ at the bottom.
        XCTAssertEqual(MailDrawerModel.step(from: nil, selection: .label(id: "x"), by: 1, in: rows), .destination(.smartInbox))
        XCTAssertEqual(MailDrawerModel.step(from: nil, selection: nil, by: -1, in: rows), .notSent)
        XCTAssertNil(MailDrawerModel.step(from: nil, selection: nil, by: 1, in: []))
    }

    func testListTitleNamesWhatTheListShows() {
        func title(folder: String? = nil, starred: Bool = false, done: Bool = false, muted: Bool = false, label: String? = nil) -> String {
            MailDrawerModel.listTitle(destination: .allInboxes, folderName: folder, showsStarred: starred,
                                      showsDone: done, showsMuted: muted, labelTitle: label)
        }
        XCTAssertEqual(title(), "All Inboxes")
        XCTAssertEqual(title(starred: true), "Starred", "Starred is All Inboxes narrowed, and says so")
        XCTAssertEqual(title(done: true), "Done")
        XCTAssertEqual(title(muted: true), "Muted")
        XCTAssertEqual(title(label: "Clients"), "Clients")
        XCTAssertEqual(title(folder: "Receipts", starred: true), "Receipts")
    }
}
