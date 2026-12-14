import Foundation
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest
#if os(macOS)
import AppKit
#endif

/// Move to Important / Move to Split (⌘K, "…", the contact pane): the sender's pin is written
/// through `InboxSplitsModel`, and their mail moves tabs at once.
@MainActor
final class SenderOverrideFlowTests: XCTestCase {
    private let account = AccountID("acc")
    private let newsletters = InboxSplitID("newsletters")

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("sender-override")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([Account(
            id: account, displayName: "Me", email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )])
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID("weekly"), threadID: ThreadID("thr_weekly"), from: EmailAddress("news@shop.com"),
                           subject: "This week", preview: "", smartCategory: .newsletter),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        return store
    }

    private func ids(_ store: SQLiteMailStore, _ split: InboxSplitID) throws -> [String] {
        try store.inboxSplitListMessages(accountFilter: .all, limit: 10, query: "", split: split).map(\.id.rawValue)
    }

    func testMoveToImportantSetsOverrideAndRowLeavesNewsletters() async throws {
        let store = try makeStore()
        var writes = 0
        let model = InboxSplitsModel(store: store, didWrite: { writes += 1 })
        await model.load(accountFilter: .all)
        XCTAssertEqual(try ids(store, newsletters), ["weekly"])
        XCTAssertEqual(model.tabs.first { $0.id == newsletters }?.unreadCount, 1)

        let toast = try model.moveSender("News@Shop.com", to: .important)
        await model.settled()

        XCTAssertEqual(toast, "Always Important: news@shop.com")
        XCTAssertEqual(writes, 1, "the write syncs and reloads the lists")
        XCTAssertEqual(model.override(for: "news@shop.com"), .important)
        XCTAssertEqual(try ids(store, newsletters), [])
        XCTAssertEqual(try ids(store, .important), ["weekly"])
        XCTAssertEqual(model.tabs.first { $0.id == .important }?.unreadCount, 1)
        XCTAssertEqual(model.tabs.first { $0.id == newsletters }?.unreadCount, 0)

        let back = try model.moveSender("news@shop.com", to: .split(newsletters))
        await model.settled()
        XCTAssertEqual(back, "news@shop.com → Newsletters")
        XCTAssertEqual(try ids(store, newsletters), ["weekly"])

        let cleared = try model.moveSender("news@shop.com", to: nil)
        await model.settled()
        XCTAssertEqual(cleared, "news@shop.com: Automatic")
        XCTAssertNil(model.override(for: "news@shop.com"))
    }

    /// The move's Undo is a host kind on the ledger (A6), with its toast: Undo puts the previous pin back through
    /// the same write path (so it syncs). Each move is its own entry, so Z undoes the newest first.
    func testUndoMoveRestoresThePreviousOverride() async throws {
        let store = try makeStore()
        var writes = 0
        let model = InboxSplitsModel(store: store, didWrite: { writes += 1 })
        let ledger = UndoLedger(transport: nil)
        model.undoLedger = ledger
        await model.load(accountFilter: .all)
        _ = try model.moveSender("news@shop.com", to: .split(newsletters))
        await model.settled()
        ledger.dismissToast()
        XCTAssertNil(ledger.toast)

        _ = try model.moveSender("news@shop.com", to: .important)
        await model.settled()
        let toast = try XCTUnwrap(ledger.toast)
        XCTAssertEqual(toast.model.title, "Always Important: news@shop.com")
        XCTAssertEqual(ledger.newestOpen()?.hostKind, .splitMove)
        XCTAssertEqual(writes, 2)

        ledger.undo(toast.id)
        for _ in 0..<40 { await Task.yield() }
        await model.settled()
        XCTAssertNil(ledger.toast)
        XCTAssertEqual(writes, 3, "the Undo syncs like any write")
        XCTAssertEqual(model.override(for: "news@shop.com"), .split(newsletters))
        XCTAssertEqual(try store.senderSplitOverride(address: "news@shop.com")?.target, .split(newsletters))

        XCTAssertTrue(ledger.undoNewest(), "the first move is still on the stack")
        for _ in 0..<40 { await Task.yield() }
        await model.settled()
        XCTAssertNil(model.override(for: "news@shop.com"), "undoing the first move goes back to no pin")
        XCTAssertFalse(ledger.canUndo)
    }

    #if os(macOS)
    /// ⌘K › Go to <split>: the scope's inbox, then that tab; a tab that's gone is Important.
    func testGoToSplitLandsOnThatTab() {
        let sections = MailDrawerModel.sections(
            scope: .all, accounts: [], unreadCounts: SidebarUnreadCounts(rows: []),
            showsSmartInbox: true, showsNodeMailboxes: false
        )
        let tabs: [InboxSplitID] = [.important, newsletters]
        let target = MailKeyDispatch.splitTarget(newsletters, tabs: tabs, scope: .all, sections: sections)
        XCTAssertEqual(target.item, .destination(.smartInbox))
        XCTAssertEqual(target.split, newsletters)
        XCTAssertEqual(MailKeyDispatch.splitTarget(InboxSplitID("gone"), tabs: tabs, scope: .all, sections: sections).split,
                       .important)

        let mailbox = MailboxController(
            destination: .drafts, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .drafts))
        )
        mailbox.supportsSplits = true
        mailbox.setDestination(.smartInbox)
        mailbox.selectedSplitID = target.split
        XCTAssertTrue(mailbox.showsSplitTabs)
        XCTAssertEqual(mailbox.inboxSplit, newsletters, "the list reads that tab")
    }

    /// The move toast shares Unsubscribe's toast, under a generic id.
    func testStatusToastHasAGenericID() async {
        let presenter = PlainpostToastPresenter()
        presenter.show(MailToasts.unsubscribe(
            UnsubscribeToast(title: "Always Important: news@shop.com", openURL: nil), controller: UnsubscribeController()
        ))
        let hosted = AcceptanceHost(PlainpostToastSlot(presenter: presenter), size: NSSize(width: 360, height: 80))
        defer { hosted.close() }
        let shown = await hosted.waitFor(seconds: 4) { elements in
            elements.contains { HostedAX.identifier($0) == "mail.statusToast" }
        }
        XCTAssertTrue(shown, hosted.axDump().joined(separator: "\n"))
    }
    #endif
}
