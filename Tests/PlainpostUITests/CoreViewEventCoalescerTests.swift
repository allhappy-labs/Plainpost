import Foundation
import PlainpostDB
import PlainpostProtocolTypes
import Synchronization
import XCTest

/// Both apps' views hear a sync's per-page `SyncState`s thinned out (`CoreViewEventCoalescer`): a phase change or an
/// ended pass at once, the rest at most once a second per account, and the last state always (a trailing hint).
final class CoreViewEventCoalescerTests: XCTestCase {
    /// A manual clock and timer: `advance(to:)` runs the work that has come due.
    private final class ManualTime: Sendable {
        private struct State { var now: TimeInterval = 0; var due: [(at: TimeInterval, work: @Sendable () -> Void)] = [] }
        private let state = Mutex(State())
        var now: TimeInterval { state.withLock { $0.now } }

        func schedule(_ after: TimeInterval, _ work: @escaping @Sendable () -> Void) {
            state.withLock { $0.due.append((at: $0.now + after, work: work)) }
        }

        func set(_ time: TimeInterval) { state.withLock { $0.now = time } }

        func advance(to time: TimeInterval) {
            let ready = state.withLock { state -> [@Sendable () -> Void] in
                state.now = time
                let ready = state.due.filter { $0.at <= time }.map(\.work)
                state.due.removeAll { $0.at <= time }
                return ready
            }
            ready.forEach { $0() }
        }

        var pending: Int { state.withLock { $0.due.count } }
    }

    private final class Posted: Sendable {
        private let events = Mutex<[CoreChangeSignal.Event]>([])
        func append(_ event: CoreChangeSignal.Event) { events.withLock { $0.append(event) } }
        var all: [CoreChangeSignal.Event] { events.withLock { $0 } }
    }

    private func coalescer(_ time: ManualTime, _ posted: Posted) -> CoreViewEventCoalescer {
        CoreViewEventCoalescer(now: { time.now }, schedule: { time.schedule($0, $1) }, post: { posted.append($0) })
    }

    private func sync(_ account: String, _ phase: CoreAPIV1.SyncStatePhase, _ completed: Int = 0) -> CoreAPIV1.CoreEvent {
        .syncState(.init(accountID: account, phase: phase, completed: completed, total: 10_000))
    }

    func testAHundredPagesInASecondWakeTheViewsAtMostTwice() {
        let time = ManualTime(), posted = Posted()
        let views = coalescer(time, posted)
        for page in 0..<100 {
            time.set(Double(page) / 100)
            views.handle(sync("acc", .syncing, page))
        }
        XCTAssertEqual(posted.all, [.syncStateChanged(accountID: "acc")], "the first state of the phase goes at once")
        // The last state is never dropped: one trailing hint, a second after the first.
        time.advance(to: 1)
        XCTAssertEqual(posted.all, Array(repeating: .syncStateChanged(accountID: "acc"), count: 2))
        XCTAssertEqual(time.pending, 0)
        time.advance(to: 5)
        XCTAssertEqual(posted.all.count, 2, "nothing more without a new state")
    }

    func testAPhaseChangeOrAnEndedPassGoesAtOnce() {
        let time = ManualTime(), posted = Posted()
        let views = coalescer(time, posted)
        views.handle(sync("acc", .connecting))
        time.set(0.1)
        views.handle(sync("acc", .syncing))
        XCTAssertEqual(posted.all.count, 2, "connecting, then syncing")
        time.set(0.2)
        views.handle(sync("acc", .syncing, 1))
        XCTAssertEqual(posted.all.count, 2, "the same phase within the second waits")
        time.set(0.3)
        views.handle(sync("acc", .done))
        XCTAssertEqual(posted.all.count, 3, "the pass ended: at once")
        // The ended pass's hint covers the page before it: no trailing hint after it.
        time.advance(to: 2)
        XCTAssertEqual(posted.all.count, 3)
        // A failure repeats at once, even in the same phase.
        views.handle(.syncState(.init(accountID: "acc", phase: .failed, error: "x")))
        time.set(2.1)
        views.handle(.syncState(.init(accountID: "acc", phase: .failed, error: "y")))
        XCTAssertEqual(posted.all.count, 5)
    }

    func testAccountsAreThinnedApartAndOtherEventsGoStraightThrough() {
        let time = ManualTime(), posted = Posted()
        let views = coalescer(time, posted)
        views.handle(sync("a", .syncing))
        views.handle(sync("b", .syncing))
        time.set(0.5)
        views.handle(sync("a", .syncing, 1))
        views.handle(sync("b", .syncing, 1))
        views.handle(.nodeClientState(.init(nodeAccountID: "member-1", nodeID: "40000000-0000-4000-8000-000000000917", running: true, status: .reconnectRequired, mirrorUnreachable: false)))
        views.handle(.storeReset(.init()))
        views.handle(.mailboxChanged(.init(accountID: "a", seq: 3)))
        XCTAssertEqual(posted.all, [.syncStateChanged(accountID: "a"), .syncStateChanged(accountID: "b"),
                                    .nodeStatusChanged, .storeReset])
        time.advance(to: 1)
        // Each account's trailing hint (the change log's `MailboxChanged` is not a view event).
        XCTAssertEqual(posted.all.count, 6)
        XCTAssertTrue(posted.all.suffix(2).contains(.syncStateChanged(accountID: "a")))
        XCTAssertTrue(posted.all.suffix(2).contains(.syncStateChanged(accountID: "b")))
    }

    /// #48: every store-first change's end reaches "Waiting to sync", none folded, in order, even in a burst between
    /// a sync's pages.
    func testEveryMailIntentEndIsPostedNoneFolded() {
        let time = ManualTime(), posted = Posted()
        let views = coalescer(time, posted)
        for index in 0..<50 {
            views.handle(.mailIntentEnded(.init(accountID: "acc", dispatch: .init(
                operationID: "op-\(index)", state: .confirmed, outcome: .confirmed))))
            views.handle(sync("acc", .syncing, index))
        }
        let ended = posted.all.compactMap { event -> String? in
            if case .mailIntentEnded(let ended) = event { return ended.operationID }
            return nil
        }
        XCTAssertEqual(ended, (0..<50).map { "op-\($0)" })
        XCTAssertEqual(posted.all.last, .mailIntentEnded(.init(accountID: "acc", operationID: "op-49", state: "confirmed", outcome: "confirmed")))
    }

    /// A state a second after the last hint goes at once; the real timer delivers the trailing one.
    func testTheDefaultTimerDeliversTheTrailingHint() {
        let posted = Posted()
        let delivered = expectation(description: "trailing")
        let views = CoreViewEventCoalescer(interval: 0.05) { event in
            posted.append(event)
            if posted.all.count == 2 { delivered.fulfill() }
        }
        views.handle(sync("acc", .syncing))
        views.handle(sync("acc", .syncing, 1))
        wait(for: [delivered], timeout: 2)
        XCTAssertEqual(posted.all, Array(repeating: .syncStateChanged(accountID: "acc"), count: 2))
    }
}
