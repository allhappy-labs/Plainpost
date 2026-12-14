import Combine
import Foundation
import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

/// The replay's `MailChangeSet` (client-runtime design §3.2 items 3 and 4; slice B2): the change log's entries reduced
/// to the IDs they name, posted once per replay with the scope signals unchanged, forwarded by the Mac app's follower,
/// and coalesced by the monitor to at most one publish per frame. One test covers both apps: the replayer, the
/// follower and the monitor are shared, and the iPhone's engine posts through the replayer's default.
final class MailChangeSetTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    private func makeStore() throws -> SQLiteMailStore {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("change-set-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("app.sqlite").path)
        try store.migrate()
        return store
    }

    private final class Log: CoreChangeLog, @unchecked Sendable {
        private let lock = NSLock()
        private var entries: [CoreChangeEntry] = []
        private var last: Int64 = 0
        private var epoch = "epoch-a"

        func append(_ kind: String, _ ids: [String], created: Date = Date(), move: CoreChangeMove? = nil, source: CoreSourceChange? = nil) {
            lock.withLock {
                last += 1
                entries.append(CoreChangeEntry(seq: last, kind: kind, ids: ids, created: created, move: move, source: source))
            }
        }

        func startOver(epoch: String) { lock.withLock { entries = []; last = 0; self.epoch = epoch } }

        func changes(since seq: Int64, limit: Int) throws -> [CoreChangeEntry] { try changePage(since: seq, limit: limit).entries }

        func changePage(since seq: Int64, limit: Int) throws -> CoreChangePage {
            lock.withLock { CoreChangePage(entries: Array(entries.filter { $0.seq > seq }.prefix(limit)), epoch: epoch) }
        }

        func trimChanges(below seq: Int64) throws { lock.withLock { entries.removeAll { $0.seq < seq } } }
    }

    private final class Recorder: @unchecked Sendable {
        private let lock = NSLock()
        private var _sets: [MailChangeSet] = []
        var sets: [MailChangeSet] { lock.withLock { _sets } }
        func record(_ set: MailChangeSet) { lock.withLock { _sets.append(set) } }
    }

    private final class ScopeRecorder: @unchecked Sendable {
        private let lock = NSLock()
        private var values: [MailStoreChangeScope] = []
        var all: [MailStoreChangeScope] { lock.withLock { values } }
        func record(_ scope: MailStoreChangeScope) { lock.withLock { values.append(scope) } }
    }

    // MARK: Reduction

    func testEntriesReduceToTheIDsTheyName() {
        let early = Date(timeIntervalSince1970: 1_000)
        let late = Date(timeIntervalSince1970: 2_000)
        let account = AccountID("acct-1")
        let set = MailChangeSet.replaying([
            CoreChangeEntry(seq: 4, kind: CoreChangeKind.mailboxChanged, ids: ["m1", "m2"], created: late),
            CoreChangeEntry(seq: 5, kind: CoreChangeKind.removed, ids: ["m3"], created: early),
            CoreChangeEntry(seq: 6, kind: CoreChangeKind.softDeleted, ids: ["m4"], created: early),
            CoreChangeEntry(seq: 7, kind: CoreChangeKind.rethreaded, ids: ["m5"], created: early,
                            move: CoreChangeMove(message: MessageID("m5"), from: "t-old", to: "t-new")),
            CoreChangeEntry(seq: 8, kind: CoreChangeKind.draftSaved, ids: ["d1"], created: early),
            CoreChangeEntry(seq: 9, kind: CoreChangeKind.labelDeleted, ids: ["Label/x"], created: early),
            CoreChangeEntry(seq: 10, kind: CoreChangeKind.sourceChanged, ids: [], created: early,
                            source: CoreSourceChange(account: account, from: "direct", to: "node", generation: 2, endDirectWork: true)),
            CoreChangeEntry(seq: 11, kind: "operations", ids: ["op-1"], created: early),
            CoreChangeEntry(seq: 12, kind: CoreChangeKind.userRecordsChanged, ids: ["signature"], created: early),
            // B1's IDs on any kind.
            CoreChangeEntry(seq: 13, kind: CoreChangeKind.newMail, ids: ["m6"], created: early,
                            accountIDs: ["acct-2"], threadIDs: ["t-6"]),
        ])

        XCTAssertEqual(set.throughSeq, 13)
        XCTAssertEqual(set.scopes, [.mailbox, .accounts, .operations])
        XCTAssertEqual(set.unnamedScopes, [], "every entry named what it changed")
        XCTAssertEqual(set.messageIDs, Set(["m1", "m2", "m3", "m4", "m5", "m6"].map { MessageID($0) }))
        XCTAssertEqual(set.removedMessageIDs, Set(["m3", "m4"].map { MessageID($0) }))
        XCTAssertEqual(set.threadIDs, ["t-old", "t-new", "t-6"])
        XCTAssertEqual(set.accountIDs, [account, AccountID("acct-2")])
        XCTAssertEqual(set.draftIDs, [DraftID("d1")])
        XCTAssertEqual(set.labelIDs, ["Label/x"])
        XCTAssertEqual(set.operationIDs, ["op-1"])
        XCTAssertTrue(set.kinds.contains(CoreChangeKind.userRecordsChanged))
        XCTAssertEqual(set.oldestCommit, early)
        XCTAssertEqual(set.newestCommit, late)
        XCTAssertFalse(set.reloadsEverything)
        XCTAssertFalse(set.reloads(.mailbox))
    }

    /// An entry without IDs (a Node op logged bare, or one over B1's bound) and a kind this app doesn't know name
    /// nothing: their scopes reload in full, as the scope signal always made every reader do.
    func testUnnamedAndUnknownEntriesReloadTheirScopes() {
        let bare = MailChangeSet.replaying([CoreChangeEntry(seq: 1, kind: "mailbox", ids: [], created: Date())])
        XCTAssertEqual(bare.scopes, [.mailbox])
        XCTAssertTrue(bare.reloads(.mailbox))
        XCTAssertFalse(bare.reloads(.accounts))
        XCTAssertFalse(bare.reloadsEverything)

        let unknown = MailChangeSet.replaying([CoreChangeEntry(seq: 2, kind: "assignmentChanged", ids: ["a"], created: Date())])
        XCTAssertEqual(unknown.signalScopes, [.all])
        XCTAssertTrue(unknown.reloadsEverything)
        XCTAssertTrue(unknown.touches(.operations))
    }

    /// B1's `intentChanged` (operation IDs, logged beside a journal write's mailbox entry) names operations: it
    /// doesn't reload everything as an unknown kind would.
    func testIntentChangedNamesItsOperations() {
        let set = MailChangeSet.replaying([
            CoreChangeEntry(seq: 1, kind: CoreChangeKind.intentChanged, ids: ["op-1", "op-2"], created: Date(),
                            accountIDs: ["acct-1"], threadIDs: ["t-1"]),
        ])
        XCTAssertEqual(CoreChangeReplayer.scope(of: CoreChangeKind.intentChanged), .operations)
        XCTAssertEqual(set.scopes, [.operations])
        XCTAssertEqual(set.unnamedScopes, [])
        XCTAssertEqual(set.operationIDs, ["op-1", "op-2"])
        XCTAssertEqual(set.threadIDs, ["t-1"])
        XCTAssertFalse(set.reloadsEverything)

        let bare = MailChangeSet.replaying([CoreChangeEntry(seq: 2, kind: CoreChangeKind.intentChanged, ids: [], created: Date())])
        XCTAssertTrue(bare.reloads(.operations))
        XCTAssertFalse(bare.reloadsEverything)
    }

    /// The core's entries carry their accounts and threads (B1) through `CoreReadMapping`; absent is none.
    func testTheCoreEntrysAccountsAndThreadsAreMapped() {
        let mapped = CoreReadMapping.change(CoreAPIV1.CoreChange(
            seq: 3, change: "mailboxChanged", ids: ["m1"], created: 10, accountIDs: ["acct-1"], threadIDs: ["t-1"], overflow: nil))
        XCTAssertEqual(mapped.accountIDs, ["acct-1"])
        XCTAssertEqual(mapped.threadIDs, ["t-1"])
        let bare = CoreReadMapping.change(CoreAPIV1.CoreChange(seq: 4, change: "mailboxChanged", ids: [], created: 10, overflow: true))
        XCTAssertEqual(bare.accountIDs, [])
        XCTAssertEqual(bare.threadIDs, [])
    }

    func testUnionKeepsTheNewestSeqAndTheWidestCommitSpan() {
        var set = MailChangeSet.replaying([CoreChangeEntry(seq: 3, kind: CoreChangeKind.newMail, ids: ["a"], created: Date(timeIntervalSince1970: 5))])
        set.formUnion(.replaying([CoreChangeEntry(seq: 9, kind: CoreChangeKind.removed, ids: ["b"], created: Date(timeIntervalSince1970: 1))]))
        set.formUnion(.unnamed(.accounts))
        XCTAssertEqual(set.throughSeq, 9)
        XCTAssertEqual(set.oldestCommit, Date(timeIntervalSince1970: 1))
        XCTAssertEqual(set.newestCommit, Date(timeIntervalSince1970: 5))
        XCTAssertEqual(set.messageIDs, [MessageID("a"), MessageID("b")])
        XCTAssertEqual(set.unnamedScopes, [.accounts])
        XCTAssertEqual(set.signalScopes, [.accounts, .mailbox])
    }

    // MARK: Replayer

    /// One set per replay, across its batches, through the seq it acknowledged; nothing for a replay with nothing.
    func testTheReplayPostsOneSetAcrossItsBatches() throws {
        let store = try makeStore()
        let log = Log()
        for index in 1...5 { log.append(CoreChangeKind.threadsGainedMessage, ["m\(index)"]) }
        log.append(CoreChangeKind.removed, ["m1"])
        let recorder = Recorder()
        let replayer = CoreChangeReplayer(store: store, log: log, consumer: "ios", trimsLog: false, runsFollowUps: false,
                                          batchSize: 2, postChanges: recorder.record)

        let replay = try replayer.replay()
        XCTAssertEqual(replay.replayed, 6)
        XCTAssertEqual(replay.scopes, [.mailbox], "the scopes are the set's")
        XCTAssertEqual(recorder.sets.count, 1)
        let set = try XCTUnwrap(recorder.sets.first)
        XCTAssertEqual(set, replay.changes)
        XCTAssertEqual(set.throughSeq, 6)
        XCTAssertEqual(set.messageIDs, Set((1...5).map { MessageID("m\($0)") }))
        XCTAssertEqual(set.removedMessageIDs, [MessageID("m1")])

        try replayer.replay()
        XCTAssertEqual(recorder.sets.count, 1, "nothing new: nothing posted")
    }

    /// Given only `postSignal`, a replay still posts its scope signals as before change sets (`.all` alone).
    func testScopeSignalsStayForUnconvertedReaders() throws {
        let store = try makeStore()
        let log = Log()
        log.append(CoreChangeKind.newMail, ["m1"])
        log.append(CoreChangeKind.sourceChanged, [], source: CoreSourceChange(account: AccountID("a"), from: nil, to: "direct", generation: 1, endDirectWork: false))
        let scopes = ScopeRecorder()
        let replayer = CoreChangeReplayer(store: store, log: log, consumer: "ios", trimsLog: false, runsFollowUps: false,
                                          postSignal: scopes.record)
        try replayer.replay()
        XCTAssertEqual(scopes.all, [.accounts, .mailbox])

        log.append("somethingNew", ["x"])
        try replayer.replay()
        XCTAssertEqual(scopes.all, [.accounts, .mailbox, .all])
    }

    func testAStoreResetAndANewEpochChangeEverything() throws {
        let store = try makeStore()
        let log = Log()
        log.append(CoreChangeKind.newMail, ["m1"])
        let recorder = Recorder()
        let replayer = CoreChangeReplayer(store: store, log: log, consumer: "ios", trimsLog: false, runsFollowUps: false,
                                          postChanges: recorder.record)
        try replayer.replay()

        log.startOver(epoch: "epoch-b")
        log.append(CoreChangeKind.newMail, ["m2"])
        try replayer.replay()
        let restarted = try XCTUnwrap(recorder.sets.last)
        XCTAssertTrue(restarted.reloadsEverything)
        XCTAssertEqual(restarted.messageIDs, [MessageID("m2")], "the new file's entries are still named")
        XCTAssertEqual(restarted.throughSeq, 1)

        try replayer.storeReset()
        XCTAssertEqual(recorder.sets.last, .everything(throughSeq: 0))
    }

    // MARK: Signal

    func testTheSetRidesOnEachInProcessScopeSignal() {
        let set = MailChangeSet.replaying([
            CoreChangeEntry(seq: 7, kind: CoreChangeKind.newMail, ids: ["m1"], created: Date()),
            CoreChangeEntry(seq: 8, kind: "operations", ids: ["op"], created: Date()),
        ])
        var received: [(MailStoreChangeScope, MailChangeSet?, Int64?)] = []
        let token = NotificationCenter.default.addObserver(forName: MailStoreChangeSignal.notificationName, object: nil, queue: nil) { note in
            received.append((MailStoreChangeSignal.scope(from: note), MailStoreChangeSignal.changes(from: note), MailStoreChangeSignal.seq(from: note)))
        }
        defer { NotificationCenter.default.removeObserver(token) }

        MailStoreChangeSignal.postInProcess(set)

        XCTAssertEqual(received.map(\.0), [.mailbox, .operations])
        XCTAssertEqual(received.map(\.1), [set, set])
        XCTAssertEqual(received.map(\.2), [8, 8])
    }

    // MARK: Mac follower

    func testTheMacFollowerForwardsTheSet() throws {
        let store = try makeStore()
        let log = Log()
        log.append(CoreChangeKind.mailboxChanged, ["m1", "m2"])
        let recorder = Recorder()
        let center = NotificationCenter()
        let follower = MacCoreChangeFollower(store: store, log: log, center: center, postChanges: recorder.record, newMailLogged: {})
        follower.start()
        XCTAssertTrue(MacCoreChangeFollower.isFollowing)
        follower.settle()
        XCTAssertEqual(recorder.sets.map(\.messageIDs), [[MessageID("m1"), MessageID("m2")]])

        log.append(CoreChangeKind.removed, ["m2"])
        follower.handle(.mailboxChanged(seq: 2))
        XCTAssertEqual(recorder.sets.last?.removedMessageIDs, [MessageID("m2")])
        XCTAssertEqual(recorder.sets.last?.throughSeq, 2)

        follower.handle(.storeReset)
        XCTAssertEqual(recorder.sets.last, .everything(throughSeq: 0), "the reset changes everything; nothing new after it")
        follower.stop()
    }

    // MARK: Monitor

    private func post(_ scope: MailStoreChangeScope, changes: MailChangeSet? = nil, seq: Int64? = nil, to center: NotificationCenter) {
        var userInfo: [String: Any] = [MailStoreChangeSignal.scopeUserInfoKey: scope.rawValue]
        if let changes { userInfo[MailStoreChangeSignal.changesUserInfoKey] = changes }
        if let seq { userInfo[MailStoreChangeSignal.seqUserInfoKey] = NSNumber(value: seq) }
        center.post(name: MailStoreChangeSignal.notificationName, object: nil, userInfo: userInfo)
    }

    @MainActor
    private func waitUntil(timeout: Duration = .seconds(20), _ condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + timeout
        while !condition() {
            guard ContinuousClock.now < deadline else { return XCTFail("condition did not become true") }
            try await Task.sleep(for: .milliseconds(2))
        }
    }

    /// Changes posted together publish once, with their union, on a following main-actor turn: no 200 ms window.
    @MainActor
    func testTheMonitorPublishesTheUnionOncePerFrame() async throws {
        let center = NotificationCenter()
        let monitor = MailStoreChangeMonitor(notificationCenter: center, observeDistributedNotifications: false,
                                             frameInterval: .milliseconds(200))
        var published: [MailChangeSet] = []
        let subscription = monitor.changes.sink { published.append($0) }
        defer { subscription.cancel() }
        let first = MailChangeSet.replaying([CoreChangeEntry(seq: 1, kind: CoreChangeKind.newMail, ids: ["a"], created: Date())])
        let second = MailChangeSet.replaying([CoreChangeEntry(seq: 2, kind: CoreChangeKind.removed, ids: ["b"], created: Date())])

        let start = ContinuousClock.now
        post(.mailbox, changes: first, to: center)
        post(.mailbox, changes: first, to: center)
        post(.mailbox, changes: second, to: center)
        try await waitUntil { monitor.mailboxRevision == 1 }
        XCTAssertLessThan(ContinuousClock.now - start, .milliseconds(200), "the first change doesn't wait for a window")
        XCTAssertEqual(published, [first.union(second)])
        XCTAssertEqual(monitor.lastChanges, first.union(second))
        XCTAssertEqual(monitor.accountRevision, 0)

        // The next change waits out the frame (here 200 ms) since the last publish.
        let third = MailChangeSet.replaying([CoreChangeEntry(seq: 3, kind: CoreChangeKind.newMail, ids: ["c"], created: Date())])
        post(.mailbox, changes: third, to: center)
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(monitor.mailboxRevision, 1, "at most one publish per frame")
        try await waitUntil { monitor.mailboxRevision == 2 }
        XCTAssertEqual(published.last, third)
    }

    /// A scope signal without a set names nothing in its scope; another process's replay hint brings no set when this
    /// process follows the log itself (its follower posts the set), and is unnamed when it doesn't.
    @MainActor
    func testSignalsWithoutASetAreUnnamedUnlessTheFollowerBringsIt() async throws {
        let local = NotificationCenter()
        let distributed = NotificationCenter()
        var follows = true
        let monitor = MailStoreChangeMonitor(notificationCenter: local, distributedNotificationCenter: distributed,
                                             followsChangeLog: { follows })
        var published: [MailChangeSet] = []
        let subscription = monitor.changes.sink { published.append($0) }
        defer { subscription.cancel() }

        post(.accounts, to: local)
        try await waitUntil { monitor.accountRevision == 1 }
        XCTAssertEqual(published, [.unnamed(.accounts)])

        post(.mailbox, seq: 12, to: distributed)
        try await waitUntil { monitor.mailboxRevision == 1 }
        XCTAssertEqual(published.count, 1, "the hint moves the revision only")

        follows = false
        post(.mailbox, seq: 13, to: distributed)
        try await waitUntil { monitor.mailboxRevision == 2 }
        XCTAssertEqual(published.last, .unnamed(.mailbox))

        // A set never travels across processes: one posted there anyway is ignored.
        follows = true
        let set = MailChangeSet.replaying([CoreChangeEntry(seq: 14, kind: CoreChangeKind.newMail, ids: ["x"], created: Date())])
        post(.mailbox, changes: set, seq: 14, to: distributed)
        try await waitUntil { monitor.mailboxRevision == 3 }
        XCTAssertEqual(published.count, 2)
    }
}
