import Foundation
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest

/// The replay's store epoch (R4 go-core 6 / data-safety M3): an acknowledged seq belongs to one core file. When
/// the core started its file over and this consumer missed `StoreReset` (it wasn't running, or the file went
/// missing and the writer made a new one), the next replay notices the new epoch and starts over from 0, so new
/// entries below the stale seq aren't skipped. One test covers both apps: the replayer is shared.
final class CoreChangeReplayerEpochTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func makeStore() throws -> SQLiteMailStore {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("replay-epoch-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("app.sqlite").path)
        try store.migrate()
        return store
    }

    /// A core's log with its file's epoch; `startOver` is a new file.
    private final class EpochLog: CoreChangeLog, @unchecked Sendable {
        private let lock = NSLock()
        private var entries: [CoreChangeEntry] = []
        private var last: Int64 = 0
        private var _epoch = "epoch-a"

        func append(_ count: Int) {
            lock.withLock {
                for _ in 0..<count {
                    last += 1
                    entries.append(CoreChangeEntry(seq: last, kind: CoreChangeKind.mailboxChanged, ids: ["m\(last)"], created: Date()))
                }
            }
        }

        func startOver(epoch: String) { lock.withLock { entries = []; last = 0; _epoch = epoch } }

        func changes(since seq: Int64, limit: Int) throws -> [CoreChangeEntry] { try changePage(since: seq, limit: limit).entries }

        func changePage(since seq: Int64, limit: Int) throws -> CoreChangePage {
            lock.withLock { CoreChangePage(entries: Array(entries.filter { $0.seq > seq }.prefix(limit)), epoch: _epoch) }
        }

        func trimChanges(below seq: Int64) throws { lock.withLock { entries.removeAll { $0.seq < seq } } }
    }

    private final class Signals: @unchecked Sendable {
        private let lock = NSLock()
        private var _scopes: [MailStoreChangeScope] = []
        var scopes: [MailStoreChangeScope] { lock.withLock { _scopes } }
        func post(_ scope: MailStoreChangeScope) { lock.withLock { _scopes.append(scope) } }
    }

    func testANewEpochReplaysFromZeroWithoutStoreReset() throws {
        let store = try makeStore()
        let log = EpochLog()
        let signals = Signals()
        let replayer = CoreChangeReplayer(store: store, log: log, consumer: "ios", trimsLog: false, postSignal: signals.post)
        log.append(50)
        XCTAssertEqual(try replayer.replay().acknowledgedSeq, 50)
        XCTAssertEqual(try store.coreChangeAckEpoch(consumer: "ios"), "epoch-a")
        // A second pinning consumer at the old file's seq.
        try store.acknowledgeCoreChanges(consumer: "other", through: 50, epoch: "epoch-a")

        // The core's file was replaced while nobody listened: its new log starts at 1.
        log.startOver(epoch: "epoch-b")
        log.append(3)
        // MailboxChanged{3} is below the stale 50, but the epoch moved: it replays the new file's log.
        let replay = try replayer.mailboxChanged(seq: 3)
        XCTAssertEqual(replay.replayed, 3)
        XCTAssertEqual(replay.acknowledgedSeq, 3)
        XCTAssertTrue(replay.scopes.contains(.all), "a new store reloads everything, as StoreReset does")
        XCTAssertEqual(signals.scopes.last, .all)
        XCTAssertEqual(try store.coreChangeAckEpoch(consumer: "ios"), "epoch-b")
        // The other consumer's old seq is dropped too, so it doesn't skip the new log (and holds the trim).
        XCTAssertEqual(try store.coreChangeAck(consumer: "other"), 0)
        XCTAssertEqual(try store.coreChangeAckEpoch(consumer: "other"), "epoch-a", "it notices the move on its own replay")

        // Same epoch, nothing new: nothing replays.
        XCTAssertEqual(try replayer.mailboxChanged(seq: 2).replayed, 0)
        XCTAssertEqual(try replayer.replay().replayed, 0)
    }

    func testStoreResetThenReplayAdoptsTheNewEpochOnce() throws {
        let store = try makeStore()
        let log = EpochLog()
        let signals = Signals()
        let replayer = CoreChangeReplayer(store: store, log: log, consumer: "svc", trimsLog: false, postSignal: signals.post)
        log.append(5)
        try replayer.replay()
        log.startOver(epoch: "epoch-b")
        log.append(2)
        try replayer.storeReset()
        XCTAssertEqual(signals.scopes.filter { $0 == .all }.count, 1)
        let replay = try replayer.replay()
        XCTAssertEqual(replay.replayed, 2)
        XCTAssertFalse(replay.scopes.contains(.all), "StoreReset already reloaded: the new epoch is adopted, not a second reset")
        XCTAssertEqual(try store.coreChangeAckEpoch(consumer: "svc"), "epoch-b")
    }

    func testALogWithoutEpochsReplaysAsBefore() throws {
        let store = try makeStore()
        final class Plain: CoreChangeLog, @unchecked Sendable {
            func changes(since seq: Int64, limit: Int) throws -> [CoreChangeEntry] {
                seq < 2 ? [CoreChangeEntry(seq: 2, kind: CoreChangeKind.mailboxChanged, ids: [], created: Date())] : []
            }
            func trimChanges(below seq: Int64) throws {}
        }
        let replayer = CoreChangeReplayer(store: store, log: Plain(), consumer: "x", trimsLog: false, postSignal: { _ in })
        XCTAssertEqual(try replayer.replay().acknowledgedSeq, 2)
        XCTAssertNil(try store.coreChangeAckEpoch(consumer: "x"))
        XCTAssertEqual(try replayer.mailboxChanged(seq: 1).replayed, 0)
    }
}
