import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

@MainActor
final class AskMailActionCoordinatorTests: XCTestCase {
    private func markReadSection(_ ids: [String] = ["a"]) -> [(id: String, noun: String, messageIDs: [MessageID], total: Int)] {
        [(id: "n", noun: "notifications", messageIDs: ids.map { MessageID($0) }, total: ids.count)]
    }

    func testWithoutUndoTheGraceWindowEndsInPerform() async {
        let grace = ReleasableSleep()
        let recorder = Recorder()
        let coordinator = AskMailActionCoordinator(
            sleep: { _ in try await grace.sleep() },
            perform: perEach { _, id in await recorder.append(id); return true })
        coordinator.apply(.markRead, blockID: "b", sections: markReadSection())
        await bounded("grace.entered") { await grace.entered.wait() }
        grace.release()
        await bounded("the coordinator goes idle") { await coordinator.waitForIdle() }
        let performed = await recorder.ids
        XCTAssertEqual(performed, [MessageID("a")], "control: the same setup performs when nobody taps Undo")
        XCTAssertEqual(grace.outcome, .released)
    }

    func testUndoInsideGraceWindowPerformsNothing() async {
        let grace = ReleasableSleep()
        let recorder = Recorder()
        let coordinator = AskMailActionCoordinator(
            sleep: { _ in try await grace.sleep() },
            perform: perEach { _, id in await recorder.append(id); return true })
        coordinator.apply(.markRead, blockID: "b", sections: markReadSection())
        XCTAssertEqual(coordinator.receipts["b/n"]?.text, "Marked 1 notification read")
        XCTAssertEqual(coordinator.receipts["b/n"]?.canUndo, true)
        await bounded("grace.entered") { await grace.entered.wait() }

        coordinator.undo(blockID: "b", sectionID: "n")
        await bounded("grace.exited") { await grace.exited.wait() }
        grace.release()

        // Undo cancelled the grace sleep itself, so the commit task ended on its cancellation path.
        XCTAssertEqual(grace.outcome, .cancelled)
        let performed = await recorder.ids
        XCTAssertEqual(performed, [])
        XCTAssertNil(coordinator.receipts["b/n"])
    }

    func testBatchSettledFiresOncePerCommittedSectionAndNotForUndone() async {
        // Every grace sleep waits for the test to open the gate or for its task's cancellation (Undo): which task
        // reaches its sleep first is up to the scheduler, so nothing here depends on that order.
        let sleeps = GraceGate()
        let recorder = Recorder()
        let coordinator = AskMailActionCoordinator(
            sleep: { _ in try await sleeps.sleep() },
            perform: perEach { _, id in await recorder.append(id); return id != MessageID("gone") })
        coordinator.apply(.markRead, blockID: "b", sections: [(id: "u", noun: "notifications",
            messageIDs: [MessageID("undone")], total: 1)])
        coordinator.undo(blockID: "b", sectionID: "u")
        coordinator.apply(.archive, blockID: "b", sections: [(id: "l", noun: "newsletters",
            messageIDs: [MessageID("a"), MessageID("gone"), MessageID("c")], total: 3)])
        // The undone action's sleep ends on its cancellation, before the gate opens.
        await bounded("the undone action's grace sleep ends cancelled") { await sleeps.cancelled(1) }
        sleeps.open()
        await bounded("the committed action finishes") { await coordinator.waitForIdle() }

        let ids = await recorder.ids
        XCTAssertEqual(ids, [MessageID("a"), MessageID("gone"), MessageID("c")])
        XCTAssertEqual(coordinator.receipts["b/l"]?.text, "Marked 2 of 3 newsletters Done · 1 failed")
        XCTAssertNil(coordinator.receipts["b/u"])
    }

    func testCommitSkipsFailedMessagesAndReportsAppliedCount() async {
        let coordinator = AskMailActionCoordinator(
            sleep: { _ in },
            perform: perEach { _, id in id != MessageID("gone") })
        coordinator.apply(.archive, blockID: "b", sections: [(id: "l", noun: "newsletters",
            messageIDs: [MessageID("a"), MessageID("gone"), MessageID("c")], total: 3)])
        await bounded("the coordinator goes idle") { await coordinator.waitForIdle() }
        XCTAssertEqual(coordinator.receipts["b/l"]?.phase, .done(applied: 2))
        XCTAssertEqual(coordinator.receipts["b/l"]?.text, "Marked 2 of 3 newsletters Done · 1 failed")
        XCTAssertEqual(coordinator.receipts["b/l"]?.canUndo, false)
    }

    func testPendingActionSurvivesReset() async {
        let counter = Counter()
        let coordinator = AskMailActionCoordinator(sleep: { _ in }, perform: perEach { _, _ in await counter.increment(); return true })
        coordinator.apply(.markRead, blockID: "b", sections: [(id: "n", noun: "notifications", messageIDs: [MessageID("a")], total: 1)])
        coordinator.reset()
        await bounded("the coordinator goes idle") { await coordinator.waitForIdle() }
        let performed = await counter.value
        XCTAssertEqual(performed, 1)
    }

    func testResetDropsFinishedReceipts() async {
        let coordinator = AskMailActionCoordinator(sleep: { _ in }, perform: perEach { _, _ in true })
        coordinator.apply(.markRead, blockID: "b", sections: [(id: "n", noun: "notifications", messageIDs: [MessageID("a")], total: 1)])
        await bounded("the coordinator goes idle") { await coordinator.waitForIdle() }
        XCTAssertEqual(coordinator.receipts["b/n"]?.phase, .done(applied: 1))
        coordinator.reset()
        XCTAssertNil(coordinator.receipts["b/n"])
    }

    func testMarkUnreadText() {
        let coordinator = AskMailActionCoordinator(sleep: { _ in try await Task.sleep(for: .seconds(60)) }, perform: perEach { _, _ in true })
        coordinator.apply(.markUnread, blockID: "b", sections: [(id: "n", noun: "notifications", messageIDs: [MessageID("a")], total: 1)])
        XCTAssertEqual(coordinator.receipts["b/n"]?.text, "Marked 1 notification unread")
        coordinator.undo(blockID: "b", sectionID: "n")
    }

    func testSingularNounOnlyForExactlyOne() {
        XCTAssertEqual(AskMailActionCoordinator.noun("notifications", count: 1), "notification")
        XCTAssertEqual(AskMailActionCoordinator.noun("newsletters", count: 1), "newsletter")
        XCTAssertEqual(AskMailActionCoordinator.noun("receipts", count: 1), "receipt")
        XCTAssertEqual(AskMailActionCoordinator.noun("messages", count: 1), "message")
        XCTAssertEqual(AskMailActionCoordinator.noun("invitations", count: 1), "invitation")
        XCTAssertEqual(AskMailActionCoordinator.noun("from people", count: 1), "from people")
        XCTAssertEqual(AskMailActionCoordinator.noun("notifications", count: 2), "notifications")
        XCTAssertEqual(AskMailActionCoordinator.noun("notifications", count: 0), "notifications")
    }

    func testPartialSelectionText() {
        let coordinator = AskMailActionCoordinator(sleep: { _ in try await Task.sleep(for: .seconds(60)) }, perform: perEach { _, _ in true })
        coordinator.apply(.markRead, blockID: "b", sections: [(id: "n", noun: "notifications",
            messageIDs: (0..<20).map { MessageID("m\($0)") }, total: 21)])
        XCTAssertEqual(coordinator.receipts["b/n"]?.text, "Marked 20 of 21 notifications read")
        // Stop the still-pending 60s sleep from leaking past the test: cancel via undo.
        coordinator.undo(blockID: "b", sectionID: "n")
    }

    func testReapplyWhilePendingReplacesPriorAction() async {
        let recorder = Recorder()
        let coordinator = AskMailActionCoordinator(
            sleep: { _ in },
            perform: perEach { _, id in await recorder.append(id); return true })
        coordinator.apply(.markRead, blockID: "b", sections: [(id: "n", noun: "notifications", messageIDs: [MessageID("a")], total: 1)])
        let succeeded = coordinator.apply(.archive, blockID: "b", sections: [(id: "n", noun: "newsletters", messageIDs: [MessageID("z")], total: 1)])
        XCTAssertTrue(succeeded)
        await bounded("the coordinator goes idle") { await coordinator.waitForIdle() }
        let ids = await recorder.ids
        XCTAssertEqual(ids, [MessageID("z")])
        XCTAssertEqual(coordinator.receipts["b/n"]?.phase, .done(applied: 1))
        XCTAssertEqual(coordinator.receipts["b/n"]?.text, "Marked 1 newsletter Done")
    }

    func testReapplyWhileApplyingIsRefused() async {
        let gate = PerformGate()
        let recorder = Recorder()
        let coordinator = AskMailActionCoordinator(
            sleep: { _ in },
            perform: perEach { _, id in
                if id == MessageID("a") { await gate.pass() }
                await recorder.append(id)
                return true
            })
        coordinator.apply(.markRead, blockID: "b", sections: [(id: "n", noun: "notifications",
            messageIDs: [MessageID("a"), MessageID("b")], total: 2)])
        await bounded("gate.entered") { await gate.entered.wait() }
        XCTAssertEqual(coordinator.receipts["b/n"]?.phase, .applying)

        let succeeded = coordinator.apply(.archive, blockID: "b", sections: [(id: "n", noun: "notifications", messageIDs: [MessageID("z")], total: 1)])
        XCTAssertFalse(succeeded)

        gate.release()
        await bounded("the coordinator goes idle") { await coordinator.waitForIdle() }
        let ids = await recorder.ids
        XCTAssertEqual(ids, [MessageID("a"), MessageID("b")])
        XCTAssertEqual(coordinator.receipts["b/n"]?.phase, .done(applied: 2))
        XCTAssertEqual(coordinator.receipts["b/n"]?.text, "Marked 2 notifications read")
    }

    func testUndoIsNoOpOnceApplying() async {
        let gate = PerformGate()
        let recorder = Recorder()
        let coordinator = AskMailActionCoordinator(
            sleep: { _ in },
            perform: perEach { _, id in
                await gate.pass()
                await recorder.append(id)
                return true
            })
        coordinator.apply(.markRead, blockID: "b", sections: [(id: "n", noun: "notifications", messageIDs: [MessageID("a")], total: 1)])
        await bounded("gate.entered") { await gate.entered.wait() }
        XCTAssertEqual(coordinator.receipts["b/n"]?.phase, .applying)
        XCTAssertEqual(coordinator.receipts["b/n"]?.canUndo, false)

        coordinator.undo(blockID: "b", sectionID: "n")
        XCTAssertEqual(coordinator.receipts["b/n"]?.phase, .applying)

        gate.release()
        await bounded("the coordinator goes idle") { await coordinator.waitForIdle() }
        let ids = await recorder.ids
        XCTAssertEqual(ids, [MessageID("a")])
        XCTAssertEqual(coordinator.receipts["b/n"]?.phase, .done(applied: 1))
    }

    /// Waits for `operation` for at most `timeout` seconds: a lost wake-up fails the test instead of hanging the run
    /// (this class once hung an iOS run for 27 to 67 minutes).
    private func bounded(
        _ what: String, timeout: TimeInterval = 10, _ operation: @escaping @MainActor () async -> Void
    ) async {
        let done = expectation(description: what)
        Task { @MainActor in
            await operation()
            done.fulfill()
        }
        await fulfillment(of: [done], timeout: timeout)
    }
}

/// Swift 6 strict concurrency: a `var` local captured by an `@Sendable` closure across
/// suspension points is not permitted, so tests use a small actor instead of a mutable local.
private actor Recorder {
    var ids: [MessageID] = []
    func append(_ id: MessageID) { ids.append(id) }
}

/// Grace sleeps that last until `open()` or until their task is cancelled (Undo), whichever comes first: one
/// already cancelled when it starts ends at once. `cancelled(_:)` waits until that many have ended cancelled.
private final class GraceGate: @unchecked Sendable {
    private let lock = NSLock()
    private var isOpen = false
    private var sleeping: [UUID: CheckedContinuation<Void, Error>] = [:]
    private var cancelledBeforeWaiting: Set<UUID> = []
    private var cancelledCount = 0
    private var cancelledWaiters: [(count: Int, continuation: CheckedContinuation<Void, Never>)] = []

    func sleep() async throws {
        let id = UUID()
        do {
            try await withTaskCancellationHandler {
                try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                    let outcome: Result<Void, Error>? = lock.withLock {
                        if cancelledBeforeWaiting.remove(id) != nil { return .failure(CancellationError()) }
                        if isOpen { return .success(()) }
                        sleeping[id] = continuation
                        return nil
                    }
                    if let outcome { continuation.resume(with: outcome) }
                }
            } onCancel: {
                // Cancelled before the sleep stored its continuation (the handler runs at once for a task that is
                // already cancelled): the sleep sees the mark and ends cancelled instead of waiting.
                let waiting: CheckedContinuation<Void, Error>? = lock.withLock {
                    if let waiting = sleeping.removeValue(forKey: id) { return waiting }
                    cancelledBeforeWaiting.insert(id)
                    return nil
                }
                waiting?.resume(throwing: CancellationError())
            }
        } catch {
            noteCancelled()
            throw error
        }
    }

    func open() {
        let toResume: [CheckedContinuation<Void, Error>] = lock.withLock {
            isOpen = true
            defer { sleeping = [:] }
            return Array(sleeping.values)
        }
        toResume.forEach { $0.resume() }
    }

    func cancelled(_ count: Int) async {
        await withCheckedContinuation { continuation in
            let reached = lock.withLock {
                if cancelledCount < count { cancelledWaiters.append((count, continuation)) }
                return cancelledCount >= count
            }
            if reached { continuation.resume() }
        }
    }

    private func noteCancelled() {
        let ready: [CheckedContinuation<Void, Never>] = lock.withLock {
            cancelledCount += 1
            let ready = cancelledWaiters.filter { $0.count <= cancelledCount }.map(\.continuation)
            cancelledWaiters.removeAll { $0.count <= cancelledCount }
            return ready
        }
        ready.forEach { $0.resume() }
    }
}

private actor Counter {
    var value = 0
    func increment() { value += 1 }
}

/// A one-shot signal: `wait()` suspends until `open()`; once open, waiting returns at once.
private final class Latch: @unchecked Sendable {
    private let lock = NSLock()
    private var isOpen = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func open() {
        let toResume: [CheckedContinuation<Void, Never>] = lock.withLock {
            isOpen = true
            defer { waiters = [] }
            return waiters
        }
        toResume.forEach { $0.resume() }
    }

    func wait() async {
        await withCheckedContinuation { continuation in
            let openAlready = lock.withLock {
                if !isOpen { waiters.append(continuation) }
                return isOpen
            }
            if openAlready { continuation.resume() }
        }
    }
}

/// A grace-window sleep the test ends explicitly. It signals `entered` when the coordinator starts
/// waiting, honours task cancellation (Undo), and signals `exited` however it ends.
private final class ReleasableSleep: @unchecked Sendable {
    enum Outcome: Equatable { case pending, released, cancelled }
    let entered = Latch()
    let exited = Latch()
    private let lock = NSLock()
    private var continuation: CheckedContinuation<Void, Error>?
    private var finished: Outcome = .pending
    var outcome: Outcome { lock.withLock { finished } }

    func sleep() async throws {
        defer { exited.open() }
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                let early: Outcome = lock.withLock {
                    if finished == .pending { self.continuation = continuation }
                    return finished
                }
                switch early {
                case .pending: entered.open()
                case .released: continuation.resume()
                case .cancelled: continuation.resume(throwing: CancellationError())
                }
            }
        } onCancel: {
            finish(.cancelled)
        }
    }

    func release() { finish(.released) }

    private func finish(_ outcome: Outcome) {
        let waiting: CheckedContinuation<Void, Error>? = lock.withLock {
            guard finished == .pending else { return nil }
            finished = outcome
            defer { continuation = nil }
            return continuation
        }
        guard let waiting else { return }
        if outcome == .cancelled { waiting.resume(throwing: CancellationError()) } else { waiting.resume() }
    }
}

/// Holds `perform` for one message: `entered` opens once it is running (so the section is
/// `.applying`), and `release()` lets it finish.
private final class PerformGate: @unchecked Sendable {
    let entered = Latch()
    private let released = Latch()
    func pass() async {
        entered.open()
        await released.wait()
    }
    func release() { released.open() }
}


/// A section's action as each of its messages answers it: the coordinator sends a section as one call (one
/// `PerformAction`, agent-actions slice 9) and counts what changed.
@MainActor
private func perEach(
    _ body: @escaping @MainActor (InboxMailAction, MessageID) async -> Bool
) -> @MainActor (InboxMailAction, [MessageID]) async -> Int {
    { action, ids in
        var applied = 0
        for id in ids where await body(action, id) { applied += 1 }
        return applied
    }
}
