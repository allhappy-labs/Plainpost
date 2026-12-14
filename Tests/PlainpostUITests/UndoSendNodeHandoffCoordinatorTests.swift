import Foundation
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// Undo Send for a draft whose account follows a reachable Sync Node: Send hands the message
/// to the Node at once, due when the Undo window ends, so it goes out even if the app closes.
@MainActor
final class UndoSendNodeHandoffCoordinatorTests: XCTestCase {
    private let start = Date(timeIntervalSince1970: 1_792_400_000)

    private func coordinator(
        _ handoff: FakeUndoSendNodeHandoff, sender: NodeTestSender = NodeTestSender(), sleeper: NodeTestSleeper,
        clock: NodeTestClock? = nil, polls: Int = 3
    ) -> UndoSendCoordinator {
        let clock = clock ?? NodeTestClock(start)
        let coordinator = UndoSendCoordinator(
            sender: sender, now: { clock.now }, sleep: { try await sleeper.sleep($0) },
            nodeOutcomePolls: polls, nodeOutcomeInterval: .seconds(2))
        coordinator.nodeHandoff = handoff
        return coordinator
    }

    func testSendIsHandedToTheNodeAtOnceDueWhenTheUndoWindowEnds() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        var delivered: [DraftID] = []
        var sentFrom: [AccountID] = []
        let clock = NodeTestClock(start)
        let subject = UndoSendCoordinator(
            sender: sender, now: { clock.now }, sleep: { try await sleeper.sleep($0) },
            didSend: { sentFrom.append($0.accountID) }, nodeOutcomePolls: 3, nodeOutcomeInterval: .seconds(2))
        subject.nodeHandoff = handoff
        subject.onDelivered = { delivered.append($0.id) }
        let snapshot = ComposerRestoreSnapshot.nodeFixture()

        XCTAssertTrue(subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot))
        await waitUntil { handoff.handedOff.count == 1 }
        XCTAssertEqual(handoff.handedOff.first?.dueAt, start.addingTimeInterval(7),
                       "due a moment after the Undo window ends, so an Undo inside it reaches the Node in time")
        XCTAssertEqual(subject.snackbarState, .pending(snapshot: snapshot, deadline: start.addingTimeInterval(5)))
        XCTAssertTrue(subject.isSendPending)

        await waitUntilSleepIsPending(in: sleeper)
        clock.advance(by: 5)
        await sleeper.resumeAll()
        await waitUntil { subject.snackbarState == .sent }
        XCTAssertTrue(sender.drafts.isEmpty, "the Node sends it; the app never does")
        XCTAssertEqual(sentFrom, [AccountID("acc_node")])
        XCTAssertEqual(delivered, [DraftID("drf_node_send")], "no reminder went with the job, so the session sets it")
    }

    /// The Node keeps whole seconds: the due time is rounded up, never down into the window.
    func testTheNodeDueTimeIsRoundedUpPastTheWindow() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper, clock: NodeTestClock(start.addingTimeInterval(0.4)))
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await waitUntil { handoff.handedOff.count == 1 }
        XCTAssertEqual(handoff.handedOff.first?.dueAt, start.addingTimeInterval(8))
    }

    /// The From account was removed or changed source during the window: as before, it isn't
    /// sent. The Node's job is cancelled and the draft comes back.
    func testAnAccountThatChangedDuringTheWindowCancelsTheNodeJob() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        let sleeper = NodeTestSleeper()
        let subject = UndoSendCoordinator(
            sender: NodeTestSender(), sleep: { try await sleeper.sleep($0) },
            validateBeforeSend: { _, _ in throw PlainpostError.permissionDenied("account changed") },
            nodeOutcomePolls: 3, nodeOutcomeInterval: .seconds(2))
        subject.nodeHandoff = handoff
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.hasFailedSend }
        XCTAssertEqual(handoff.cancelled, ["job-undo"])
        XCTAssertEqual(subject.restoreFailedSend(), snapshot)
    }

    func testAnAccountThatChangedAfterTheNodeBeganSendingShowsTheOutcome() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.cancelResult = .alreadySending
        handoff.states = [.sent]
        let sleeper = NodeTestSleeper()
        let subject = UndoSendCoordinator(
            sender: NodeTestSender(), sleep: { try await sleeper.sleep($0) },
            validateBeforeSend: { _, _ in throw PlainpostError.permissionDenied("account changed") },
            nodeOutcomePolls: 3, nodeOutcomeInterval: .seconds(2))
        subject.nodeHandoff = handoff
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.snackbarState == .sent }
        XCTAssertEqual(handoff.cancelled, ["job-undo"])
    }

    /// Undo of a job that failed in a way that may have sent it: uncertain, not undone.
    func testUndoOfAJobThatMayHaveBeenSentIsUncertain() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.cancelResult = .mayHaveBeenSent
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        let restored = await subject.undo()
        XCTAssertNil(restored)
        XCTAssertEqual(subject.snackbarState, .uncertain)
        XCTAssertFalse(subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot))
    }

    func testAReminderScheduledWithTheJobIsNotSetAgain() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.result = .handedOff(.fixture(setsReminder: true))
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper)
        var delivered: [DraftID] = []
        subject.onDelivered = { delivered.append($0.id) }
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await waitUntilSleepIsPending(in: sleeper)
        await sleeper.resumeAll()
        await waitUntil { subject.snackbarState == .sent }
        XCTAssertTrue(delivered.isEmpty)
    }

    func testUndoCancelsTheJobOnTheNodeAndRestoresTheComposer() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sender: sender, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)

        let restored = await subject.undo()
        XCTAssertEqual(restored, snapshot)
        XCTAssertEqual(handoff.cancelled, ["job-undo"])
        XCTAssertNil(subject.snackbarState)
        await sleeper.resumeAll()
        await Task.yield()
        XCTAssertTrue(sender.drafts.isEmpty)
        XCTAssertTrue(handoff.stateReads == 0, "an undone send is not followed")
    }

    /// Undo tapped while the hand-off is still on its way waits for it, then cancels the job
    /// it made: a cancel can never arrive before the schedule and leave the job behind.
    func testUndoDuringTheHandoffWaitsForItThenCancelsTheJob() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.holdsHandoff = true
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await waitUntil { handoff.handedOff.count == 1 }

        let undo = Task { await subject.undo() }
        for _ in 0..<20 { await Task.yield() }
        XCTAssertTrue(handoff.cancelled.isEmpty, "nothing to cancel until the schedule answers")
        handoff.releaseHandoff()
        let restored = await undo.value
        XCTAssertEqual(restored, snapshot)
        XCTAssertEqual(handoff.cancelled, ["job-undo"])
        XCTAssertNil(subject.snackbarState)
    }

    /// The Node began sending before the cancel landed: exactly one outcome, sent, and the
    /// snackbar says the Undo came too late.
    func testUndoThatLosesTheRaceSaysItWasTooLate() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.cancelResult = .alreadySending
        handoff.states = [.waiting, .sent]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)

        let undo = Task { await subject.undo() }
        await waitUntil { subject.snackbarState == .sending }
        await drive(sleeper) { subject.snackbarState != .sending }
        let restored = await undo.value
        XCTAssertNil(restored, "the composer doesn't reopen on a sent message")
        XCTAssertEqual(subject.snackbarState, .undoTooLate)
        XCTAssertFalse(subject.isSendPending)
    }

    /// The cancel lost the race but the send then failed: the message wasn't sent, so the
    /// Undo stands.
    func testUndoThatLostTheRaceToASendThatFailedStillRestores() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.cancelResult = .alreadySending
        handoff.states = [.notSent]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        let restored = await subject.undo()
        XCTAssertEqual(restored, snapshot)
        XCTAssertNil(subject.snackbarState)
    }

    func testUndoTheNodeCouldNotConfirmSaysSo() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.cancelResult = .unknown
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        let restored = await subject.undo()
        XCTAssertNil(restored)
        XCTAssertEqual(subject.snackbarState, .undoUnconfirmed)
        XCTAssertFalse(subject.isSendPending)
        await sleeper.resumeAll()
        for _ in 0..<20 { await Task.yield() }
        XCTAssertEqual(handoff.stateReads, 0, "the window's end doesn't follow an Undo it no longer owns")
    }

    func testUndoAfterTheWindowEndedDoesNothing() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        let sleeper = NodeTestSleeper()
        let clock = NodeTestClock(start)
        let subject = coordinator(handoff, sleeper: sleeper, clock: clock)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        clock.advance(by: 10)
        let restored = await subject.undo()
        XCTAssertNil(restored)
        XCTAssertTrue(handoff.cancelled.isEmpty)
    }

    /// Nothing reached the Node's scheduler (unreachable after all, refused): the app sends
    /// it itself when the window ends, as before.
    func testAHandoffTheNodeDidNotTakeIsSentByTheAppAsBefore() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.result = .notTaken
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sender: sender, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await waitUntilSleepIsPending(in: sleeper)
        await sleeper.resumeAll()
        await waitUntil { subject.snackbarState == .sent }
        XCTAssertEqual(sender.drafts.map(\.id), [DraftID("drf_node_send")])
        XCTAssertEqual(handoff.stateReads, 0)
    }

    func testUndoOfAHandoffTheNodeDidNotTakeNeedsNoCancel() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.result = .notTaken
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sender: sender, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        let restored = await subject.undo()
        XCTAssertEqual(restored, snapshot)
        XCTAssertTrue(handoff.cancelled.isEmpty)
        await sleeper.resumeAll()
        for _ in 0..<20 { await Task.yield() }
        XCTAssertTrue(sender.drafts.isEmpty)
    }

    /// A schedule whose answer was lost may have made the job: the app never sends it too.
    func testAnUncertainHandoffIsNeverSentByTheApp() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.result = .uncertain(.fixture())
        handoff.states = [.unknown]
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sender: sender, sleeper: sleeper, polls: 2)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.snackbarState == .uncertain }
        XCTAssertTrue(sender.drafts.isEmpty)
        XCTAssertFalse(subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot),
                       "the same message can't be sent again without checking")
    }

    func testAnUncertainHandoffTheNodeThenSendsIsReportedSent() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.result = .uncertain(.fixture())
        handoff.states = [.sent]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await waitUntilSleepIsPending(in: sleeper)
        await sleeper.resumeAll()
        await waitUntil { subject.snackbarState == .sent }
    }

    /// The Node still holds the job when following it stops (a slow provider, a retry): it
    /// is queued there, never reported sent, and no longer blocks another send.
    func testAJobStillWaitingIsQueuedForTheSyncNode() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.states = [.waiting]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper, polls: 2)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        var delivered: [DraftID] = []
        subject.onDelivered = { delivered.append($0.id) }
        await drive(sleeper) { subject.snackbarState == .queuedForSyncNode }
        XCTAssertEqual(handoff.stateReads, 2)
        XCTAssertTrue(delivered.isEmpty, "not sent yet: its reminder is set once the Node finishes it")
        XCTAssertFalse(subject.isSendPending)
    }

    func testAJobTheNodeFailedReopensTheDraft() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.states = [.notSent]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await waitUntilSleepIsPending(in: sleeper)
        await sleeper.resumeAll()
        await waitUntil { subject.hasFailedSend }
        XCTAssertEqual(subject.restoreFailedSend(), snapshot)
    }

    func testAJobThatMayHaveBeenSentIsUncertain() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.states = [.uncertain]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await waitUntilSleepIsPending(in: sleeper)
        await sleeper.resumeAll()
        await waitUntil { subject.snackbarState == .uncertain }
    }

    func testAnAccountTheNodeDoesNotTakeSendsInTheApp() async throws {
        let handoff = FakeUndoSendNodeHandoff()
        handoff.takes = false
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(handoff, sender: sender, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.nodeFixture()
        subject.schedule(draft: snapshot.nodeFixtureDraft, restoring: snapshot)
        await waitUntilSleepIsPending(in: sleeper)
        XCTAssertTrue(handoff.handedOff.isEmpty)
        XCTAssertEqual(subject.undoLatestSend(), snapshot, "Undo stays immediate in the app")
    }

    // MARK: Helpers

    private func waitUntil(
        _ condition: @escaping @MainActor () -> Bool, file: StaticString = #filePath, line: UInt = #line
    ) async {
        for _ in 0..<200 {
            if condition() { return }
            await Task.yield()
        }
        XCTFail("Condition was not met.", file: file, line: line)
    }

    /// Ends every sleep as it starts (the window's, then each poll's) until `condition` holds.
    private func drive(
        _ sleeper: NodeTestSleeper, file: StaticString = #filePath, line: UInt = #line,
        until condition: @escaping @MainActor () -> Bool
    ) async {
        for _ in 0..<500 {
            if condition() { return }
            await sleeper.resumeAll()
            await Task.yield()
        }
        XCTFail("Condition was not met.", file: file, line: line)
    }

    private func waitUntilSleepIsPending(
        in sleeper: NodeTestSleeper, file: StaticString = #filePath, line: UInt = #line
    ) async {
        for _ in 0..<200 {
            if await sleeper.hasPendingSleep { return }
            await Task.yield()
        }
        XCTFail("Expected a pending sleep.", file: file, line: line)
    }
}

@MainActor
private final class FakeUndoSendNodeHandoff: UndoSendNodeHandoff {
    var takes = true
    var result: UndoSendNodeHandoffResult = .handedOff(.fixture())
    var cancelResult: UndoSendNodeCancel = .cancelled
    /// Answered in order; the last repeats.
    var states: [UndoSendNodeState] = [.sent]
    var holdsHandoff = false
    private(set) var handedOff: [(draftID: DraftID, dueAt: Date)] = []
    private(set) var cancelled: [String] = []
    private(set) var stateReads = 0
    private var held: CheckedContinuation<Void, Never>?

    func takesSend(of draft: Draft) -> Bool { takes }

    func handOff(_ draft: Draft, dueAt: Date) async -> UndoSendNodeHandoffResult {
        handedOff.append((draft.id, dueAt))
        if holdsHandoff { await withCheckedContinuation { held = $0 } }
        return result
    }

    func releaseHandoff() {
        held?.resume()
        held = nil
    }

    func cancel(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel {
        cancelled.append(job.jobID)
        return cancelResult
    }

    func state(of job: UndoSendNodeJob) async -> UndoSendNodeState {
        stateReads += 1
        let state = states.first ?? .unknown
        if states.count > 1 { states.removeFirst() }
        return state
    }
}

final class NodeTestSender: DirectComposerSending, @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [Draft] = []
    var drafts: [Draft] { lock.withLock { stored } }

    func send(draft: Draft) async throws -> DirectComposerSendResult {
        lock.withLock { stored.append(draft) }
        return DirectComposerSendResult(messageID: "msg_sent", remoteSentCopyAppended: true)
    }
}

actor NodeTestSleeper {
    private var continuations: [CheckedContinuation<Void, Never>] = []

    func sleep(_ duration: Duration) async throws {
        await withCheckedContinuation { continuations.append($0) }
        try Task.checkCancellation()
    }

    func resumeAll() {
        let pending = continuations
        continuations.removeAll()
        pending.forEach { $0.resume() }
    }

    var hasPendingSleep: Bool { !continuations.isEmpty }
}

final class NodeTestClock: @unchecked Sendable {
    private let lock = NSLock()
    private var current: Date
    init(_ start: Date) { current = start }
    var now: Date { lock.withLock { current } }
    func advance(by interval: TimeInterval) { lock.withLock { current = current.addingTimeInterval(interval) } }
}

private extension UndoSendNodeJob {
    static func fixture(setsReminder: Bool = false) -> UndoSendNodeJob {
        UndoSendNodeJob(accountID: AccountID("acc_node"), jobID: "job-undo", draftID: DraftID("drf_node_send"),
                        setsReminder: setsReminder)
    }
}

private extension ComposerRestoreSnapshot {
    static func nodeFixture() -> Self {
        Self(to: "ada@example.com", cc: "", bcc: "", subject: "Node send", bodyMarkdown: "Body",
             presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true)
    }

    var nodeFixtureDraft: Draft {
        Draft(id: DraftID("drf_node_send"), accountID: AccountID("acc_node"),
              from: EmailAddress("me@example.com"), to: [EmailAddress("ada@example.com")],
              cc: [], bcc: [], subject: subject, bodyPlain: "Body", bodyMarkdown: "Body",
              createdBy: "test", aiGenerated: false, sourceThreadID: nil)
    }
}
