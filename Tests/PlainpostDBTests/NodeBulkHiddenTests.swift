import XCTest
import GRDB
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostNodeSeeding

/// A Node bulk mail job's rows stay out of every list from the moment the device hands the job
/// to the Node until the job is settled, across relaunches (spec 2026-11-03).
final class NodeBulkHiddenTests: XCTestCase {
    private var url: URL!
    private var store: SQLiteMailStore!
    private var uid = 0

    override func setUpWithError() throws {
        url = SQLiteTestFiles.databaseURL("bulk-hidden")
        let url = url!
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccount("a", displayName: "A", email: "me@a.test")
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

    private func inbox() throws -> [String] {
        try store.mailboxListMessageIDs(inMailboxPath: "INBOX").map(\.rawValue).sorted()
    }

    func testHiddenRowsLeaveTheListsAndSurviveAReopen() throws {
        try insert("keep")
        try insert("gone")
        try store.hideForNodeBulkJob(job("bm-1", rows: ["gone"]))
        XCTAssertEqual(try inbox(), ["keep"])
        XCTAssertEqual(try store.mailboxListMessages(inMailboxPath: "INBOX").map(\.id.rawValue), ["keep"])
        let selection = try store.inboxMessageIDs(olderThan: Date(), keepUnread: false, keepStarred: false, accountFilter: .all)
        XCTAssertEqual(selection.messageIDs.map(\.rawValue), ["keep"])

        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        XCTAssertEqual(try inbox(), ["keep"])
        XCTAssertEqual(try store.pendingNodeBulkJobs(), [job("bm-1", rows: ["gone"])])
    }

    func testScheduledIsRecorded() throws {
        try store.hideForNodeBulkJob(job("bm-1", rows: ["x"]))
        try store.markNodeBulkJobScheduled(jobID: "bm-1")
        XCTAssertEqual(try store.pendingNodeBulkJobs().map(\.scheduled), [true])
    }

    func testReleaseReturnsWhatTheNodeDidNotMove() throws {
        try insert("moved")
        try insert("stayed")
        try store.hideForNodeBulkJob(job("bm-1", rows: ["moved", "stayed"]))
        try move("moved", to: "Archive")
        let left = try store.releaseNodeBulkJob(jobID: "bm-1")
        XCTAssertEqual(left, [NodeBulkHiddenRow(messageID: MessageID("stayed"), conversationKey: "c-stayed")])
        XCTAssertEqual(try inbox(), ["stayed"])
        XCTAssertEqual(try store.mailboxListMessageIDs(inMailboxPath: "Archive").map(\.rawValue), ["moved"])
        XCTAssertEqual(try store.pendingNodeBulkJobs(), [])
    }

    /// The badges follow the lists: a hidden unread row leaves the folder counts (and the
    /// app icon badge they add up to), a hidden starred row leaves Starred and its count.
    func testHiddenRowsLeaveTheUnreadCountsAndStarred() throws {
        try insert("unread", seen: false)
        try insert("starred", flagged: true)
        try insert("kept", seen: false, flagged: true)
        XCTAssertEqual(try store.folderUnreadCounts(accountID: AccountID("a"))["INBOX"], 2)
        XCTAssertEqual(Set(try store.flaggedListMessages(accountFilter: .all, limit: 50).map(\.id.rawValue)), ["starred", "kept"])
        try store.hideForNodeBulkJob(job("bm-1", rows: ["unread", "starred"]))
        XCTAssertEqual(try store.folderUnreadCounts(accountID: AccountID("a"))["INBOX"], 1)
        XCTAssertEqual(try store.flaggedListMessages(accountFilter: .all, limit: 50).map(\.id.rawValue), ["kept"])
        try store.releaseNodeBulkJob(jobID: "bm-1")
        XCTAssertEqual(try store.folderUnreadCounts(accountID: AccountID("a"))["INBOX"], 2)
    }
}
