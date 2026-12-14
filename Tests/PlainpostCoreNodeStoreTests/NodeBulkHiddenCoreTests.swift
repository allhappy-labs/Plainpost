import XCTest
import GRDB
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostNodeSeeding

/// A Node bulk mail job's rows stay out of every list from the moment the device hands the job
/// to the Node until the job is settled, across relaunches (spec 2026-11-03).
/// NodeBulkHiddenTests (Tests/PlainpostDBTests) with every bulk-job write through the core's store
/// commands (`CoreNodeMirrorStore`, P4-e2).
final class NodeBulkHiddenCoreTests: XCTestCase {
    private var transplant: CoreTransplant!
    private var writer: CoreNodeMirrorStore { transplant.writer }
    private var url: URL!
    private var store: SQLiteMailStore!
    private var uid = 0

    override func setUpWithError() throws {
        url = SQLiteTestFiles.databaseURL("bulk-hidden")
        let url = url!
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try SQLiteMailStore(path: url.path, coreStore: .none)
        try store.migrate()
        try store.databasePool.write { database in
            try database.execute(sql: "INSERT INTO accounts(id, display_name, email, imap_host, smtp_host) VALUES ('a', 'A', 'me@a.test', 'imap', 'smtp')")
        }
        transplant = try CoreTransplant(store: store)
    }

    private func insert(_ id: String, path: String = "INBOX", daysAgo: Double = 30, seen: Bool = true, flagged: Bool = false) throws {
        uid += 1
        try store.databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                        is_seen, is_flagged, is_deleted, sent_at, mailbox_path)
                    VALUES (?, 'a', ?, 'x@example.com', ?, '', 'personal', ?, ?, 0, ?, ?)
                    """,
                arguments: [id, id, id, seen, flagged, Date().timeIntervalSince1970 - daysAgo * 86_400, path]
            )
            try database.execute(
                sql: "INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES ('a', ?, 1, ?, ?, ?)",
                arguments: [path, uid, id, flagged ? "\\Flagged" : ""]
            )
        }
    }

    private func move(_ id: String, to path: String) throws {
        uid += 1
        try store.databasePool.write { database in
            try database.execute(sql: "DELETE FROM mailbox_messages WHERE message_id = ?", arguments: [id])
            try database.execute(sql: "UPDATE messages SET mailbox_path = ? WHERE id = ?", arguments: [path, id])
            try database.execute(
                sql: "INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES ('a', ?, 1, ?, ?, '')",
                arguments: [path, uid, id]
            )
        }
    }

    private func job(_ id: String, rows: [String]) -> NodeBulkHiddenJob {
        NodeBulkHiddenJob(
            jobID: id, accountID: AccountID("a"), mailboxPath: "INBOX", payload: Data("{}".utf8), dueAt: Date(timeIntervalSince1970: 1_800_000_000), scheduled: false,
            rows: rows.map { NodeBulkHiddenRow(messageID: MessageID($0), conversationKey: "c-\($0)") }
        )
    }

    /// The lists through the core's own reads (`CoreTransplant.reads`): an unsplit store has no reader (P5-r2).
    private func ids(_ path: String) throws -> [String] {
        try transplant.reads.mailboxMessageIDs(path: path, accountID: nil).map(\.rawValue).sorted()
    }

    private func inbox() throws -> [String] { try ids("INBOX") }

    func testHiddenRowsLeaveTheListsAndSurviveAReopen() throws {
        try insert("keep")
        try insert("gone")
        try writer.hideForNodeBulkJob(job("bm-1", rows: ["gone"]))
        XCTAssertEqual(try inbox(), ["keep"])
        XCTAssertEqual(try transplant.reads.mailboxList(path: "INBOX", accounts: .all, query: "", limit: 100).map(\.id.rawValue), ["keep"])
        let selection = try transplant.reads.inboxOlderThan(cutoff: Date(), keepUnread: false, keepStarred: false, accounts: .all)
        XCTAssertEqual(selection.map(\.id.rawValue), ["keep"])

        store = try SQLiteMailStore(path: url.path, coreStore: .none)
        try store.migrate()
        XCTAssertEqual(try inbox(), ["keep"])
        XCTAssertEqual(try store.pendingNodeBulkJobs(), [job("bm-1", rows: ["gone"])])
    }

    func testScheduledIsRecorded() throws {
        try writer.hideForNodeBulkJob(job("bm-1", rows: ["x"]))
        try writer.markNodeBulkJobScheduled(jobID: "bm-1")
        XCTAssertEqual(try store.pendingNodeBulkJobs().map(\.scheduled), [true])
    }

    func testReleaseReturnsWhatTheNodeDidNotMove() throws {
        try insert("moved")
        try insert("stayed")
        try writer.hideForNodeBulkJob(job("bm-1", rows: ["moved", "stayed"]))
        try move("moved", to: "Archive")
        let left = try writer.releaseNodeBulkJob(jobID: "bm-1")
        XCTAssertEqual(left, [NodeBulkHiddenRow(messageID: MessageID("stayed"), conversationKey: "c-stayed")])
        XCTAssertEqual(try inbox(), ["stayed"])
        XCTAssertEqual(try ids("Archive"), ["moved"])
        XCTAssertEqual(try store.pendingNodeBulkJobs(), [])
        // Hiding and releasing logged both rows as mailbox changes.
        XCTAssertEqual(try transplant.coreChanges().map(\.kind), ["mailbox", "mailbox"])
        XCTAssertEqual(try transplant.coreChanges().last?.ids, ["moved", "stayed"])
    }

    /// The badges follow the lists: a hidden unread row leaves the folder counts (and the
    /// app icon badge they add up to), a hidden starred row leaves Starred and its count.
    func testHiddenRowsLeaveTheUnreadCountsAndStarred() throws {
        try insert("unread", seen: false)
        try insert("starred", flagged: true)
        try insert("kept", seen: false, flagged: true)
        XCTAssertEqual(try transplant.reads.folderUnreadCounts(accountID: AccountID("a"))["INBOX"], 2)
        XCTAssertEqual(Set(try transplant.reads.flaggedList(accounts: .all, limit: 50).map(\.id.rawValue)), ["starred", "kept"])
        try writer.hideForNodeBulkJob(job("bm-1", rows: ["unread", "starred"]))
        XCTAssertEqual(try transplant.reads.folderUnreadCounts(accountID: AccountID("a"))["INBOX"], 1)
        XCTAssertEqual(try transplant.reads.flaggedList(accounts: .all, limit: 50).map(\.id.rawValue), ["kept"])
        try writer.releaseNodeBulkJob(jobID: "bm-1")
        XCTAssertEqual(try transplant.reads.folderUnreadCounts(accountID: AccountID("a"))["INBOX"], 2)
    }
}
