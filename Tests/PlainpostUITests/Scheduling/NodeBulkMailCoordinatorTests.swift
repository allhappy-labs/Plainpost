import Foundation
import XCTest
import GRDB
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI

/// Get Me To Zero on Node accounts without a store-first route: one bulk_mail job carrying the
/// settings, rows hidden at once and until the Node finished (spec 2026-11-03 Node bulk mail
/// jobs). A selection's bulk job is the core's bulk intent since #46.
@MainActor
final class NodeBulkMailCoordinatorTests: XCTestCase {
    private var store: SQLiteMailStore!
    private var scheduling: FakeNodeSchedulingClient!
    private var coordinator: NodeBulkMailCoordinator!
    private var failures: [String] = []
    private var changes = 0
    private var clock = Date(timeIntervalSince1970: 1_800_000_000)
    private var nextJob = 0
    private var uid = 0
    private let node = AccountID("node")
    private let direct = AccountID("direct")

    private func ready() throws {
        let url = SQLiteTestFiles.databaseURL("bulk-coordinator")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccounts([("node", "N", "me@n.test"), ("direct", "D", "me@d.test")])
        scheduling = FakeNodeSchedulingClient()
        nodeAccountSet = [node]
        coordinator = makeCoordinator()
    }

    private func makeCoordinator() -> NodeBulkMailCoordinator {
        let coordinator = NodeBulkMailCoordinator(
            store: store, writer: store, scheduling: scheduling, nodeAccounts: { [unowned self] in nodeAccountSet },
            now: { [unowned self] in clock },
            makeJobID: { [unowned self] in nextJob += 1; return "bm-test-\(nextJob)" },
            polls: false
        )
        coordinator.reportFailure = { [unowned self] in failures.append($0) }
        coordinator.didChange = { [unowned self] in changes += 1 }
        return coordinator
    }

    private var nodeAccountSet: Set<AccountID>!

    private func insert(_ id: String, account: String = "node", path: String = "INBOX", linked: Bool = true) throws {
        uid += 1
        try store.databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                        is_seen, is_flagged, is_deleted, sent_at, mailbox_path)
                    VALUES (?, ?, ?, 'x@example.com', ?, '', 'personal', 1, 0, 0, 0, ?)
                    """,
                arguments: [id, account, id, id, path]
            )
            try database.execute(
                sql: "INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES (?, ?, 1, ?, ?, '')",
                arguments: [account, path, uid, id]
            )
            if linked {
                try database.execute(
                    sql: "INSERT INTO node_mirror_message_links (account_id, node_message_id, message_id, hydration_state) VALUES (?, ?, ?, 'complete')",
                    arguments: [account, "N-\(id)", id]
                )
            }
        }
    }

    private func archiveRemotely(_ id: String) throws {
        try store.databasePool.write { database in
            try database.execute(sql: "UPDATE mailbox_messages SET mailbox_path = 'Archive' WHERE message_id = ?", arguments: [id])
            try database.execute(sql: "UPDATE messages SET mailbox_path = 'Archive' WHERE id = ?", arguments: [id])
        }
    }

    private var sweep: NodeBulkMailPayload.Sweep {
        NodeBulkMailPayload.Sweep(cutoff: clock.addingTimeInterval(-7 * 86_400), keepUnread: true, keepStarred: true)
    }

    private func take(_ ids: [String], conversationKeys: [String: String] = [:]) async -> [String: Bool] {
        await coordinator.take(messageIDs: ids, shownIn: "INBOX", sweep: sweep, conversationKeys: conversationKeys)
    }

    private func inbox() throws -> [String] {
        try store.mailboxListMessageIDs(inMailboxPath: "INBOX").map(\.rawValue).sorted()
    }

    func testGetMeToZeroSchedulesOneSweepPerNodeAccountAndLeavesOthers() async throws {
        try ready()
        try insert("n1"); try insert("n2"); try insert("d1", account: "direct")
        let taken = await take(["n1", "n2", "d1"], conversationKeys: ["n1": "c", "n2": "c", "d1": "d"])
        XCTAssertEqual(taken, ["n1": true, "n2": true])
        let jobs = await scheduling.stored
        XCTAssertEqual(jobs.count, 1)
        let job = try XCTUnwrap(jobs["bm-test-1"])
        XCTAssertEqual(job.accountID, node)
        XCTAssertEqual(job.job.kind, .bulkMail)
        XCTAssertEqual(job.job.payload, try NodeBulkMailPayload(sweep: sweep).encoded())
        XCTAssertEqual(try inbox(), ["d1"])
        XCTAssertEqual(try store.pendingNodeBulkJobs().map(\.scheduled), [true])
    }

    func testARefusedScheduleShowsTheRowsAgain() async throws {
        try ready()
        try insert("n1")
        await scheduling.pauseSchedules()
        let taken = await take(["n1"])
        XCTAssertEqual(taken, ["n1": false])
        XCTAssertEqual(try inbox(), ["n1"])
        XCTAssertEqual(try store.pendingNodeBulkJobs(), [])
    }

    func testAnUnreachableNodeKeepsTheRowsHiddenAndSchedulesLater() async throws {
        try ready()
        try insert("n1")
        await scheduling.setUnreachable(true)
        let taken = await take(["n1"])
        XCTAssertEqual(taken, ["n1": true])
        XCTAssertEqual(try inbox(), [])
        XCTAssertEqual(try store.pendingNodeBulkJobs().map(\.scheduled), [false])
        await scheduling.setUnreachable(false)
        // A relaunch: a new coordinator finds the job and schedules it under its own ID.
        coordinator = makeCoordinator()
        await coordinator.reconcile()
        let stored = await scheduling.stored
        XCTAssertNotNil(stored["bm-test-1"])
        XCTAssertEqual(try store.pendingNodeBulkJobs().map(\.scheduled), [true])
    }

    func testAScheduleWhoseAnswerWasLostIsFoundListed() async throws {
        try ready()
        try insert("n1")
        await scheduling.loseTheNextScheduleAnswer()
        _ = await take(["n1"])
        await scheduling.refuseReplays()
        await coordinator.reconcile()
        XCTAssertEqual(try store.pendingNodeBulkJobs().map(\.scheduled), [true])
        XCTAssertEqual(failures, [])
    }

    func testADoneJobSettlesOnceTheMovesShow() async throws {
        try ready()
        try insert("n1"); try insert("n2")
        _ = await take(["n1", "n2"])
        await coordinator.reconcile()
        XCTAssertEqual(try store.pendingNodeBulkJobs().count, 1, "still running")
        await scheduling.setState("bm-test-1", "done")
        await coordinator.reconcile()
        XCTAssertEqual(try store.pendingNodeBulkJobs().count, 1, "the moves haven't reached the mirror yet")
        try archiveRemotely("n1"); try archiveRemotely("n2")
        await coordinator.reconcile()
        XCTAssertEqual(try store.pendingNodeBulkJobs(), [])
        XCTAssertEqual(failures, [])
        XCTAssertGreaterThan(changes, 0)
    }

    func testWhatTheNodeDidNotMoveComesBackWithAToastCountingConversations() async throws {
        try ready()
        try insert("n1"); try insert("n2"); try insert("n3")
        _ = await take(["n1", "n2", "n3"], conversationKeys: ["n1": "a", "n2": "b", "n3": "b"])
        await scheduling.setState("bm-test-1", "failed", lastError: "Some mail couldn't be moved.")
        try archiveRemotely("n1")
        await coordinator.reconcile()
        XCTAssertEqual(try store.pendingNodeBulkJobs().count, 1, "waits a moment for the mirror")
        clock = clock.addingTimeInterval(NodeBulkMailCoordinator.settleGrace + 1)
        await coordinator.reconcile()
        XCTAssertEqual(try store.pendingNodeBulkJobs(), [])
        XCTAssertEqual(try inbox(), ["n2", "n3"])
        XCTAssertEqual(failures, ["1 couldn't be marked Done"])
    }

    func testADoneJobWhoseRowsStayedSaysNothing() async throws {
        try ready()
        try insert("n1")
        _ = await take(["n1"])
        await scheduling.setState("bm-test-1", "done")
        await coordinator.reconcile()
        clock = clock.addingTimeInterval(NodeBulkMailCoordinator.settleGrace + 1)
        await coordinator.reconcile()
        XCTAssertEqual(try inbox(), ["n1"], "a sweep kept it (a new reply) or the mirror is late")
        XCTAssertEqual(failures, [])
    }

    func testTheGraceGrowsWithTheJob() {
        XCTAssertEqual(NodeBulkMailCoordinator.settleGrace(rows: 0), 20)
        XCTAssertEqual(NodeBulkMailCoordinator.settleGrace(rows: 3_000), 50)
        XCTAssertEqual(NodeBulkMailCoordinator.settleGrace(rows: 100_000), 300)
    }

    /// A sweep takes the account's messages whatever their links: the Node selects by the settings.
    func testASweepTakesUnlinkedMessagesToo() async throws {
        try ready()
        try insert("n1"); try insert("loose", linked: false)
        let taken = await take(["n1", "loose"])
        XCTAssertEqual(taken, ["n1": true, "loose": true])
        XCTAssertEqual(try inbox(), [])
    }

    func testAnAccountNoLongerOnTheNodeShowsItsRowsAgain() async throws {
        try ready()
        try insert("n1")
        _ = await take(["n1"])
        nodeAccountSet = []
        await coordinator.reconcile()
        XCTAssertEqual(try inbox(), ["n1"])
        XCTAssertEqual(try store.pendingNodeBulkJobs(), [])
        XCTAssertEqual(failures, [])
    }

    func testAJobHiddenTooLongShowsItsRowsAgain() async throws {
        try ready()
        try insert("n1")
        await scheduling.setListingUnreachable(true)
        _ = await take(["n1"])
        await coordinator.reconcile()
        XCTAssertEqual(try inbox(), [])
        clock = clock.addingTimeInterval(NodeBulkMailCoordinator.hideLimit + 1)
        await coordinator.reconcile()
        XCTAssertEqual(try inbox(), ["n1"])
    }
}
