import Foundation
import GRDB
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest

/// The Mac app as a follower of its service's change log (P4-f2): no Swift follow-ups (the service runs them),
/// no pin on the service's trim, in-process signals, the alert delivery woken on new mail, a store reset
/// reattached, and a launch caught up from the app's seq.
final class MacCoreChangeFollowerTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func makeStore() throws -> SQLiteMailStore {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("mac-follower-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("app.sqlite").path)
        try store.migrate()
        return store
    }

    /// The service's core's log, scripted: `TrimChanges` deletes as the core does.
    private final class ScriptedLog: CoreChangeLog, @unchecked Sendable {
        private let lock = NSLock()
        private var entries: [CoreChangeEntry] = []
        private var last: Int64 = 0
        private var _trims: [Int64] = []
        var trims: [Int64] { lock.withLock { _trims } }
        var count: Int { lock.withLock { entries.count } }

        func append(_ kind: String, _ ids: [String]) {
            lock.withLock {
                last += 1
                entries.append(CoreChangeEntry(seq: last, kind: kind, ids: ids, created: Date()))
            }
        }

        /// A writer that started over: its seqs begin again at 1.
        func reset() { lock.withLock { entries = []; last = 0 } }

        func changes(since seq: Int64, limit: Int) throws -> [CoreChangeEntry] {
            lock.withLock { Array(entries.filter { $0.seq > seq }.prefix(limit)) }
        }

        func trimChanges(below seq: Int64) throws {
            lock.withLock {
                _trims.append(seq)
                entries.removeAll { $0.seq < seq }
            }
        }
    }

    private final class Recorder: @unchecked Sendable {
        private let lock = NSLock()
        private var _signals: [MailStoreChangeScope] = []
        private var _wakes = 0
        var signals: [MailStoreChangeScope] { lock.withLock { _signals } }
        var wakes: Int { lock.withLock { _wakes } }
        func signal(_ scope: MailStoreChangeScope) { lock.withLock { _signals.append(scope) } }
        func wake() { lock.withLock { _wakes += 1 } }
    }

    private func follower(
        _ store: SQLiteMailStore, _ log: ScriptedLog, _ recorder: Recorder, center: NotificationCenter = NotificationCenter()
    ) -> MacCoreChangeFollower {
        MacCoreChangeFollower(
            store: store, log: log, center: center, postSignal: recorder.signal, newMailLogged: { recorder.wake() }
        )
    }

    private func waitForWakes(_ recorder: Recorder, atLeast count: Int) async throws {
        let deadline = ContinuousClock.now + .seconds(5)
        while recorder.wakes < count, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertGreaterThanOrEqual(recorder.wakes, count)
    }

    private static func seedAutoDraft(_ store: SQLiteMailStore) throws {
        try store.databasePool.write {
            try $0.execute(sql: """
                INSERT INTO auto_drafts (message_id, account_id, thread_key, replies_json, provider_id, model_id, created_at)
                VALUES ('msg_gone', 'acc', 'thr', '[]', 'p', 'm', 0)
                """)
        }
    }

    private static func autoDrafts(_ store: SQLiteMailStore) throws -> Int {
        try store.databasePool.read { try Int.fetchOne($0, sql: "SELECT count(*) FROM auto_drafts") ?? 0 }
    }

    func testAForwardedChangeReplaysWithoutFollowUpsPostsInProcessAndWakesTheAlerts() async throws {
        let store = try makeStore()
        try Self.seedAutoDraft(store)
        let log = ScriptedLog()
        log.append(CoreChangeKind.softDeleted, ["msg_gone"])
        log.append(CoreChangeKind.newMail, ["msg_new"])
        let recorder = Recorder()
        let follower = follower(store, log, recorder)

        follower.handle(.mailboxChanged(seq: 2))
        try await waitForWakes(recorder, atLeast: 1)
        XCTAssertEqual(recorder.signals, [.mailbox])
        XCTAssertEqual(try store.coreChangeAck(consumer: MacCoreChangeFollower.consumer), 2)
        XCTAssertEqual(try Self.autoDrafts(store), 1, "the service runs the follow-ups, not the app")
        XCTAssertEqual(log.trims, [], "the app never trims")

        // A seq it already has, or one the log doesn't name, replays nothing.
        follower.handle(.mailboxChanged(seq: 2))
        follower.handle(.mailboxChanged(seq: 0))
        XCTAssertEqual(recorder.signals, [.mailbox])

        // A change with no new mail reloads without waking the alerts.
        log.append(CoreChangeKind.rethreaded, ["msg_new"])
        follower.handle(.mailboxChanged(seq: 3))
        XCTAssertEqual(recorder.signals, [.mailbox, .mailbox])
        XCTAssertEqual(recorder.wakes, 1)

        // NewMail itself wakes them.
        follower.handle(.newMail)
        try await waitForWakes(recorder, atLeast: 2)
    }

    func testTheAppsSeqNeverHoldsTheServicesTrimBack() throws {
        let store = try makeStore()
        let log = ScriptedLog()
        for index in 0 ..< 2 { log.append(CoreChangeKind.threadsGainedMessage, ["msg_\(index)"]) }
        let recorder = Recorder()
        // The app replayed the first two, then quit.
        let app = follower(store, log, recorder)
        app.handle(.mailboxChanged(seq: 2))
        XCTAssertEqual(try store.coreChangeAck(consumer: MacCoreChangeFollower.consumer), 2)
        for index in 2 ..< 5 { log.append(CoreChangeKind.threadsGainedMessage, ["msg_\(index)"]) }

        let service = CoreChangeReplayer(
            store: store, log: log, consumer: "mac-service", trimsLog: true, postSignal: { _ in }
        )
        XCTAssertEqual(try service.replay().replayed, 5)
        XCTAssertEqual(try store.lowestCoreChangeAck(), 5, "only pinning consumers count")
        XCTAssertEqual(log.trims, [6])
        XCTAssertEqual(log.count, 0)

        // The app launches again past the trimmed gap: nothing left to replay, nothing fails.
        log.append(CoreChangeKind.newMail, ["msg_late"])
        app.catchUp()
        XCTAssertEqual(try store.coreChangeAck(consumer: MacCoreChangeFollower.consumer), 6)
    }

    func testAStoreResetReattachesAndReplaysFromZero() throws {
        let store = try makeStore()
        let log = ScriptedLog()
        for index in 0 ..< 3 { log.append(CoreChangeKind.threadsGainedMessage, ["msg_\(index)"]) }
        let recorder = Recorder()
        let follower = follower(store, log, recorder)
        follower.handle(.mailboxChanged(seq: 3))
        XCTAssertEqual(try store.coreChangeAck(consumer: MacCoreChangeFollower.consumer), 3)

        // The service started the core's file over and set every consumer back to 0 before forwarding it.
        log.reset()
        log.append(CoreChangeKind.threadsGainedMessage, ["msg_after"])
        try store.resetCoreChangeAcks()
        follower.handle(.storeReset)
        XCTAssertEqual(recorder.signals, [.mailbox, .all, .mailbox])
        XCTAssertEqual(try store.coreChangeAck(consumer: MacCoreChangeFollower.consumer), 1)
        XCTAssertEqual(try store.databasePool.read { try Int.fetchOne($0, sql: "SELECT count(*) FROM core.sqlite_master") ?? 0 } > 0, true,
                       "the core's file is attached again")
    }

    func testItCatchesUpOnStartAndFollowsTheServicesSignals() async throws {
        let store = try makeStore()
        let log = ScriptedLog()
        log.append(CoreChangeKind.newMail, ["msg_while_closed"])
        let recorder = Recorder()
        let center = NotificationCenter()
        let follower = follower(store, log, recorder, center: center)
        // Mail that came while the app was closed: the launch replays from the app's seq and wakes the alerts.
        follower.start()
        follower.settle()
        try await waitForWakes(recorder, atLeast: 1)
        XCTAssertEqual(try store.coreChangeAck(consumer: MacCoreChangeFollower.consumer), 1)

        log.append(CoreChangeKind.threadsGainedMessage, ["msg_next"])
        CoreChangeSignal.post(.mailboxChanged(seq: 2), to: center)
        follower.settle()
        XCTAssertEqual(try store.coreChangeAck(consumer: MacCoreChangeFollower.consumer), 2)

        follower.stop()
        log.append(CoreChangeKind.threadsGainedMessage, ["msg_after_stop"])
        CoreChangeSignal.post(.mailboxChanged(seq: 3), to: center)
        follower.settle()
        XCTAssertEqual(try store.coreChangeAck(consumer: MacCoreChangeFollower.consumer), 2)
    }

    func testTheSignalCarriesEachEvent() {
        for event: CoreChangeSignal.Event in [.mailboxChanged(seq: 42), .storeReset, .newMail] {
            let notification = Notification(
                name: CoreChangeSignal.notificationName, object: nil, userInfo: CoreChangeSignal.userInfo(for: event))
            XCTAssertEqual(CoreChangeSignal.event(from: notification), event)
        }
        XCTAssertNil(CoreChangeSignal.event(from: Notification(name: CoreChangeSignal.notificationName)))
    }
}
