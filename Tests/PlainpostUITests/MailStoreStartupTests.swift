import Foundation
import GRDB
@testable import PlainpostDB
import PlainpostRuntimeTestSupport
@testable import PlainpostUI
import XCTest

/// The mail store's startup states (P4-f0; R4 B1, M1, M4, M5), one model for both apps: the notices over the mail,
/// the blocking screen in place of it, and the gate that keeps the mail from starting.
final class MailStoreStartupTests: XCTestCase {

    /// The app's own core, opened before its mail (R5; the iPhone's writer, the Mac app's reader): nil once open,
    /// else "Mail can't start" with the core's fault and Reset Mail Storage; each call opens it again, which is
    /// how Try Again opens it.
    func testAnOwnCoreThatDidntOpenIsMailCantStartAndEachCallOpensItAgain() throws {
        final class Attempts: @unchecked Sendable {
            let lock = NSLock()
            var failures: [MailCoreOpenFailure?]
            var count = 0
            init(_ failures: [MailCoreOpenFailure?]) { self.failures = failures }
            func next() -> MailCoreOpenFailure? {
                lock.withLock {
                    count += 1
                    return failures.isEmpty ? nil : failures.removeFirst()
                }
            }
        }
        let attempts = Attempts([
            MailCoreOpenFailure(description: "core: open failed (-3)"),
            MailCoreOpenFailure(description: "core: open failed (-7)", storeUnusable: true),
            nil,
        ])
        let launch = MailCoreLaunch { attempts.next() }

        let first = try XCTUnwrap(launch.notice())
        XCTAssertEqual(first.kind, .cantStart)
        XCTAssertEqual(first.displayTitle, "Mail can't start")
        XCTAssertEqual(first.screenIdentifier, MailCantStartNotice.identifier)
        XCTAssertFalse(first.isServiceSide)
        XCTAssertTrue(first.offersStorageReset)
        XCTAssertEqual(first.fault, "core: open failed (-3)")

        XCTAssertThrowsError(try launch.requireOpen()) { error in
            XCTAssertEqual(
                (error as? MailCantStartNotice)?.fault,
                MailCantStartFault.text("core: open failed (-7)", storeUnusable: true),
                "a store the core can't use, said in words"
            )
        }
        XCTAssertNil(launch.notice(), "open on the third try")
        XCTAssertNoThrow(try launch.requireOpen())
        XCTAssertEqual(attempts.count, 4)
    }
    private var directory: URL!

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("mail-store-startup-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    override func tearDown() {
        try? FileManager.default.removeItem(at: directory)
    }

    private func path(_ name: String = "app.sqlite") -> String { directory.appendingPathComponent(name).path }

    /// An app DB as every release before the split left it, with a message, a draft and a send under way.
    private func unsplitDatabase(_ name: String = "app.sqlite", sendsUnderWay: Bool = false) throws -> String {
        let path = path(name)
        let store = try SQLiteMailStore(path: path, coreStore: .none)
        try store.migrate()
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO accounts (id, display_name, email, imap_host, smtp_host) VALUES ('acc', 'A', 'a@example.com', 'imap', 'smtp');
                INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, sent_at)
                    VALUES ('m1', 'acc', 'thr_1', 'b@example.com', 'Hello', 'p', 'primary', 100);
                INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('drf_1', '{"id":"drf_1"}', 'acc', 'account');
                INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at, source_generation)
                    VALUES ('drf_1', 'h1', 'acc', '\(sendsUnderWay ? "submitting" : "reserved")', 0, 0, 1);
                """)
        }
        return path
    }

    // MARK: The gate

    func testABlockedSplitStopsTheMailOnBothApps() throws {
        let path = try unsplitDatabase()
        struct Stop: Error {}
        let writer = try SQLiteMailStore(path: path, storeSplitFailpoint: { throw Stop() })
        try writer.migrate(splitsStore: true)
        // The iPhone: its own split.
        XCTAssertThrowsError(try MailStoreStartupGate.check(writer, writerIsThisProcess: true)) { error in
            let notice = error as? MailCantStartNotice
            XCTAssertEqual(notice?.kind, .storageUpdateBlocked)
            XCTAssertEqual(notice?.isServiceSide, false)
            XCTAssertEqual(notice?.displayTitle, "Finishing the mail storage update")
        }
        // The Mac app: its service's, from the report.
        let app = try SQLiteMailStore(path: path)
        try app.migrate(splitsStore: false)
        XCTAssertEqual(app.storeSplitOutcome, .notAttempted)
        XCTAssertThrowsError(try MailStoreStartupGate.check(app, writerIsThisProcess: false)) { error in
            let notice = error as? MailCantStartNotice
            XCTAssertEqual(notice?.kind, .storageUpdateBlocked)
            XCTAssertEqual(notice?.isServiceSide, true, "Try Again restarts the service, which splits")
            XCTAssertEqual(MailCantStartNotice.from(error), notice, "the window shows it")
        }
        // Once the split ran, the old block no longer counts.
        let later = try SQLiteMailStore(path: path)
        try later.migrate(splitsStore: true)
        XCTAssertNoThrow(try MailStoreStartupGate.check(later, writerIsThisProcess: true))
        XCTAssertNoThrow(try MailStoreStartupGate.check(app, writerIsThisProcess: false))
    }

    /// A live core the split refuses to overwrite says so, distinctly.
    func testACoreThatAlreadyRanIsNamedOnTheBlockingScreen() {
        let notice = MailCantStartNotice.storageUpdateBlocked(.coreAlreadyLive(table: "core_changes"))
        XCTAssertTrue(notice.message.contains("won't copy the older mail over it"), notice.message)
        XCTAssertNotEqual(notice, MailCantStartNotice.storageUpdateBlocked(.changedDuringImport(table: "messages")))
        XCTAssertFalse(notice.message.contains("works as before"))
    }

    /// R4 M4: the Mac service's core didn't open; the app shows "Mail can't start" with the fault. The iPhone's own
    /// core never reaches a store (its failure stops the launch first), so its report is ignored there.
    func testTheServicesCoreFaultIsMailCantStartOnTheMac() throws {
        let store = try SQLiteMailStore(path: path())
        try store.migrate()
        try store.recordWriterCoreStart(fault: "database disk image is malformed")
        XCTAssertThrowsError(try MailStoreStartupGate.check(store, writerIsThisProcess: false)) { error in
            let notice = error as? MailCantStartNotice
            XCTAssertEqual(notice?.kind, .cantStart)
            XCTAssertEqual(notice?.displayTitle, "Mail can't start")
            XCTAssertEqual(notice?.isServiceSide, true)
            XCTAssertTrue(notice?.message.contains("database disk image is malformed") ?? false)
        }
        XCTAssertNoThrow(try MailStoreStartupGate.check(store, writerIsThisProcess: true))
        try store.recordWriterCoreStart(fault: nil)
        XCTAssertNoThrow(try MailStoreStartupGate.check(store, writerIsThisProcess: false))
    }

    /// The runtime itself: built over a store whose writer reported a problem, it throws before anything starts.
    @MainActor
    func testTheRuntimeDoesNotStartOverAReportedProblem() throws {
        let databaseURL = directory.appendingPathComponent("Plainpost.sqlite")
        let seed = try SQLiteMailStore(path: databaseURL.path)
        try seed.migrate()
        try seed.recordWriterCoreStart(fault: "disk full")
        let isolation = RuntimeKeychainIsolation(
            testCase: self, databaseURL: databaseURL, keychainService: "MailStoreStartupTests.\(UUID().uuidString)"
        )
        #if os(macOS)
        XCTAssertThrowsError(try PlainpostAppRuntime(configuration: isolation.configuration)) { error in
            XCTAssertEqual(MailCantStartNotice.from(error), MailCantStartNotice.coreDidNotOpen(fault: "disk full", isServiceSide: true))
        }
        #else
        // The iPhone is its own writer: a Mac service's report doesn't apply.
        XCTAssertNoThrow(try PlainpostAppRuntime(configuration: isolation.configuration))
        #endif
    }

    // MARK: The notices

    func testSendsTheSplitSettledShowUntilClosedOnBothApps() throws {
        let store = try SQLiteMailStore(path: try unsplitDatabase(sendsUnderWay: true))
        try store.migrate(splitsStore: true)
        XCTAssertEqual(try store.mailStoreStartupReport()?.settledSends, 1)
        let notice = try XCTUnwrap(MailStoreUpdateNotice.current(for: store))
        XCTAssertEqual(notice, .sendsMayHaveBeenSent(1))
        XCTAssertEqual(notice.title, "1 message may have been sent")
        XCTAssertTrue(notice.isDismissable)
        XCTAssertEqual(MailStoreUpdateNotice.sendsMayHaveBeenSent(3).title, "3 messages may have been sent")
        try store.acknowledgeSettledSends()
        XCTAssertNil(MailStoreUpdateNotice.current(for: store))
    }

    /// R4 M3: a writer found the core file gone; both apps say the storage was rebuilt until the strip is closed.
    @MainActor
    func testALostCoreFileShowsRebuiltUntilClosed() throws {
        let store = try SQLiteMailStore(path: path())
        try store.migrate()
        try store.databasePool.write { database in
            try SQLiteMailStore.ensureStartupReportTable(database)
            try database.execute(sql: "UPDATE mail_store_startup SET core_store_lost = 1, settled_sends = 2")
        }
        XCTAssertEqual(MailStoreUpdateNotice.current(for: store), .coreStoreRebuilt)
        MailStoreUpdateNotice.acknowledge(.coreStoreRebuilt, in: store)
        XCTAssertEqual(MailStoreUpdateNotice.current(for: store), .sendsMayHaveBeenSent(2), "the next notice shows")
        MailStoreUpdateNotice.acknowledge(.sendsMayHaveBeenSent(2), in: store)
        XCTAssertNil(MailStoreUpdateNotice.current(for: store))
    }

    func testASplitStoreShowsNothingAndAPendingCarryOverShowsItsNotice() throws {
        let store = try SQLiteMailStore(path: path())
        try store.migrate()
        XCTAssertNil(MailStoreUpdateNotice.current(for: store))
        // The writer core kept an old file aside (core/store/sqlite/carryover.go).
        let aside = try XCTUnwrap(store.coreStorePath) + ".reset-1700000000000000000"
        FileManager.default.createFile(atPath: aside, contents: Data())
        XCTAssertTrue(store.coreStoreCarryOverPending)
        XCTAssertEqual(MailStoreUpdateNotice.current(for: store), MailStoreUpdateNotice.carryOverPending)
        XCTAssertFalse(MailStoreUpdateNotice.carryOverPending.isDismissable)
    }

    /// STO-1: a file the core gave up carrying over is renamed `.failed-<ts>` and no longer counts as pending, so
    /// both apps say what didn't come back, and that the file is kept for support, until the strip is closed; a
    /// newer file given up on shows it again.
    func testACarryOverGivenUpSaysWhatDidntComeBackUntilClosed() throws {
        let store = try SQLiteMailStore(path: path())
        try store.migrate()
        let core = try XCTUnwrap(store.coreStorePath)
        FileManager.default.createFile(atPath: core + ".failed-1700000000000000000", contents: Data())
        FileManager.default.createFile(atPath: core + ".failed-1700000000000000000-wal", contents: Data())
        XCTAssertFalse(store.coreStoreCarryOverPending, "a file given up on waits for nothing")
        XCTAssertEqual(store.coreStoreCarryOverGivenUp.map(\.lastPathComponent), ["core-mail.sqlite.failed-1700000000000000000"])

        let notice = try XCTUnwrap(MailStoreUpdateNotice.current(for: store))
        XCTAssertEqual(notice.title, "Some mail couldn't be restored")
        XCTAssertTrue(notice.message.hasPrefix(
            "Plainpost couldn't bring some drafts, unsent mail or queued changes back into its mail storage. The old storage file is kept "))
        XCTAssertTrue(notice.message.contains("core-mail.sqlite.failed-1700000000000000000 for support, and isn't deleted."))
        XCTAssertTrue(notice.isDismissable)

        // A pending carry-over waits behind it, and shows once it is closed.
        FileManager.default.createFile(atPath: core + ".reset-1700000000000000001", contents: Data())
        XCTAssertEqual(MailStoreUpdateNotice.current(for: store), notice)
        MailStoreUpdateNotice.acknowledge(notice, in: store)
        XCTAssertEqual(try store.mailStoreStartupReport()?.carryOverGivenUpSeen, "core-mail.sqlite.failed-1700000000000000000")
        XCTAssertEqual(MailStoreUpdateNotice.current(for: store), .carryOverPending)
        try FileManager.default.removeItem(atPath: core + ".reset-1700000000000000001")
        XCTAssertNil(MailStoreUpdateNotice.current(for: store))

        FileManager.default.createFile(atPath: core + ".failed-1700000000000000002", contents: Data())
        XCTAssertEqual(MailStoreUpdateNotice.current(for: store)?.title, "Some mail couldn't be restored", "a newer file shows it again")
    }

    func testCantStartNamesTheMissingCoreFile() throws {
        let path = path("split.sqlite")
        try SQLiteMailStore(path: path).migrate()
        do {
            _ = try SQLiteMailStore(path: path, coreStore: .none)
            XCTFail("a split store opened without its core file")
        } catch {
            let notice = try XCTUnwrap(MailCantStartNotice.from(error))
            XCTAssertTrue(notice.message.contains("Core/core-mail.sqlite"))
            XCTAssertFalse(notice.isServiceSide)
        }
        XCTAssertNil(MailCantStartNotice.from(CocoaError(.fileNoSuchFile)))
    }
}
