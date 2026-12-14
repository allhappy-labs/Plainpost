import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import PlainpostNodeSeeding

/// The hand-check corpus both apps' debug seeds add (`PLAINPOST_SEEDED_HAND_CHECKS=1`): every list the cutover
/// pages past 200, a long conversation, and a second Sync Node with accounts of its own.
final class DebugHandCheckCorpusTests: XCTestCase {
    func testTheCorpusFillsEveryListPastAPageAndAddsASecondNode() throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-hand-check-corpus")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(id: AccountID("reader"), displayName: "Reader", email: EmailAddress("reader@example.test"),
                              imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("reader-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        try store.cacheMailboxes([
            Mailbox(id: MailboxID("reader-sent"), accountID: account.id, name: "Sent", path: "Sent", specialUse: "\\Sent"),
            Mailbox(id: MailboxID("reader-archive"), accountID: account.id, name: "Archive", path: "Archive", specialUse: "\\Archive"),
            Mailbox(id: MailboxID("reader-trash"), accountID: account.id, name: "Trash", path: "Trash", specialUse: "\\Trash"),
        ])
        let now = Date(timeIntervalSince1970: 1_793_000_000)

        // A store an earlier launch seeded without the corpus takes it when a later launch asks (the key used to apply only to a
        // fresh store).
        XCTAssertFalse(DebugHandCheckCorpus.isSeeded(in: store))
        try DebugHandCheckCorpus.seedIfNeeded(store: store, account: account, now: now)

        let page = 200
        XCTAssertGreaterThan(try store.mailboxListMessages(inMailboxPath: "Sent", accountID: account.id, limit: 500, query: "").count, page)
        XCTAssertGreaterThan(try store.flaggedListMessages(accountFilter: .accounts([account.id]), limit: 500).count, page)
        XCTAssertGreaterThan(try store.labelListMessages(labelID: DebugHandCheckCorpus.labelID, accountIDs: [account.id], limit: 500).count, page)
        XCTAssertGreaterThan(try store.doneListMessages(paths: [DoneMailboxPaths(
            accountID: account.id, archive: "Archive", excluded: ["INBOX", "Trash"], sent: "Sent")], limit: 1_000).count, page)

        // The label opens from the drawer on both apps: it is an Auto Label (issue 109), which the drawer lists.
        let labels = try store.mailLabels(effectiveFor: nil)
        for scope in [MailAccountScope.all, .account(account.id)] {
            let sections = MailDrawerModel.sections(
                scope: scope, accounts: [], unreadCounts: SidebarUnreadCounts(rows: []),
                showsSmartInbox: true, showsNodeMailboxes: false, labels: labels
            )
            let autoLabels = try XCTUnwrap(sections.first { $0.id == MailDrawerModel.autoLabelsSectionID })
            XCTAssertEqual(autoLabels.rows.filter { $0.item == .label(id: DebugHandCheckCorpus.labelID) }.map(\.title),
                           [DebugHandCheckCorpus.labelTitle], "\(scope)")
        }

        // A launch over a seeded store takes the corpus once: a second ask adds nothing.
        XCTAssertTrue(DebugHandCheckCorpus.isSeeded(in: store))
        let before = try store.mailboxListMessages(inMailboxPath: "Sent", accountID: account.id, limit: 1_000, query: "").count
        try DebugHandCheckCorpus.seedIfNeeded(store: store, account: account, now: now)
        XCTAssertEqual(try store.mailboxListMessages(inMailboxPath: "Sent", accountID: account.id, limit: 1_000, query: "").count, before)

        // The long conversation: every message but the newest read, so the older ones start folded.
        let long = store.messagesWithoutBodies.filter { $0.threadID == ThreadID("hand-check-reader-thread-long") }
        XCTAssertEqual(long.count, DebugHandCheckCorpus.longConversationMessages)
        XCTAssertGreaterThanOrEqual(long.count, 12)
        XCTAssertEqual(long.filter { !$0.isSeen }.count, 1)

        // The second Sync Node serves two accounts of its own, with mail.
        for entry in DebugHandCheckCorpus.secondNodeAccounts {
            let source = try store.mailSource(accountID: entry.id)
            XCTAssertEqual(source.kind, .nodeBacked)
            XCTAssertEqual(source.nodeID, DebugHandCheckCorpus.secondNodeID)
            XCTAssertFalse(try store.mailboxListMessages(inMailboxPath: "INBOX", accountID: entry.id, limit: 10, query: "").isEmpty)
        }
    }
}
