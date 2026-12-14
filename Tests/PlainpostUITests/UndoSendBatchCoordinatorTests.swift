import Foundation
import XCTest
@testable import PlainpostCore
import PlainpostDB
@testable import PlainpostUI

/// Send Separately: several drafts behind one Undo window, delivered one after another, each
/// guarded on its own against a blind resend.
@MainActor
final class UndoSendBatchCoordinatorTests: XCTestCase {
    private let start = Date(timeIntervalSince1970: 1_792_400_000)

    // MARK: Sent by the app

    func testABatchIsPendingUnderOneUndoWindowThenDeliversInOrder() async throws {
        let sender = BatchSender()
        let sleeper = NodeTestSleeper()
        let clock = NodeTestClock(start)
        var sent: [DraftID] = []
        var delivered: [DraftID] = []
        let subject = UndoSendCoordinator(sender: sender, now: { clock.now }, sleep: { try await sleeper.sleep($0) },
                                          didSend: { sent.append($0.id) })
        subject.onDelivered = { delivered.append($0.id) }
        let drafts = BatchFixture.drafts

        XCTAssertTrue(subject.schedule(drafts: drafts, restoring: BatchFixture.snapshot))
        XCTAssertEqual(subject.snackbarState, .pending(snapshot: BatchFixture.snapshot, deadline: start.addingTimeInterval(5)))
        XCTAssertEqual(subject.batchSummary, UndoSendBatchSummary(total: 3))
        XCTAssertTrue(subject.isSendPending)
        XCTAssertFalse(subject.schedule(drafts: drafts, restoring: BatchFixture.snapshot), "one send at a time")

        await drive(sleeper) { subject.snackbarState == .sent }
        XCTAssertEqual(sender.events, ["start drf_1", "end drf_1", "start drf_2", "end drf_2", "start drf_3", "end drf_3"],
                       "one after another, in order")
        XCTAssertEqual(sent, drafts.map(\.id))
        XCTAssertEqual(delivered, drafts.map(\.id))
        XCTAssertEqual(subject.batchSummary, UndoSendBatchSummary(total: 3, sent: 3))
        XCTAssertEqual(subject.batchSummary?.message(for: .sent), "Sent 3 messages")
    }

    func testUndoBeforeTheDeadlineReturnsTheComposedMessageAndSendsNothing() async throws {
        let sender = BatchSender()
        let sleeper = NodeTestSleeper()
        let subject = UndoSendCoordinator(sender: sender, sleep: { try await sleeper.sleep($0) })
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)

        let restored = await subject.undo()
        XCTAssertEqual(restored, BatchFixture.snapshot)
        XCTAssertEqual(restored?.fanOutDraftIDs, ["drf_2", "drf_3"])
        XCTAssertNil(subject.snackbarState)
        XCTAssertNil(subject.batchSummary)
        await sleeper.resumeAll()
        for _ in 0..<20 { await Task.yield() }
        XCTAssertTrue(sender.events.isEmpty)
    }

    func testABatchWithAnUncertainDraftIsRefused() {
        let uncertain = BatchFixture.drafts[1]
        let intent = DirectSendIntent(draftID: uncertain.id, contentHash: uncertain.contentHash,
                                      accountID: uncertain.accountID, sourceGeneration: 1, state: .uncertain)
        let subject = UndoSendCoordinator(sender: BatchSender(), uncertainIntents: [intent])
        XCTAssertFalse(subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot))
        XCTAssertEqual(subject.snackbarState, .uncertain)
        XCTAssertFalse(subject.isSendPending)
    }

    /// The draft that failed comes back addressed to its recipient only: Open Draft never mails
    /// the others a second time.
    func testAPartialFailureReopensADraftForTheRecipientsNotReached() async throws {
        let sender = BatchSender(failing: ["drf_2": BatchFailure.delivery])
        let sleeper = NodeTestSleeper()
        var sent: [DraftID] = []
        let subject = UndoSendCoordinator(sender: sender, sleep: { try await sleeper.sleep($0) },
                                          didSend: { sent.append($0.id) })
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        await drive(sleeper) { subject.hasFailedSend }

        let expected = BatchFixture.snapshot.readdressed(to: "bob@x.test", bcc: "", draftID: "drf_2", fanOut: nil)
        XCTAssertEqual(subject.snackbarState, .failed(snapshot: expected))
        XCTAssertEqual(subject.batchSummary, UndoSendBatchSummary(total: 3, sent: 2, notSent: 1))
        XCTAssertEqual(subject.batchSummary?.message(for: .failed(snapshot: expected)), "2 of 3 sent. 1 wasn’t.")
        XCTAssertEqual(sent, [DraftID("drf_1"), DraftID("drf_3")])
        XCTAssertEqual(subject.restoreFailedSend(), expected)
        XCTAssertNil(subject.batchSummary)
    }

    /// The first message carried the Bcc: when it fails, its Bcc comes back with it.
    func testAFailedFirstMessageKeepsItsBcc() async throws {
        let sender = BatchSender(failing: ["drf_1": BatchFailure.delivery, "drf_3": BatchFailure.delivery])
        let sleeper = NodeTestSleeper()
        let subject = UndoSendCoordinator(sender: sender, sleep: { try await sleeper.sleep($0) })
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        await drive(sleeper) { subject.hasFailedSend }
        let restored = subject.restoreFailedSend()
        XCTAssertEqual(restored, BatchFixture.snapshot.readdressed(
            to: "ada@x.test, cy@x.test", bcc: "boss@x.test", draftID: "drf_1", fanOut: ["drf_3"]))
        XCTAssertEqual(restored?.sendsSeparately, true, "the two not reached still get a message each")
    }

    func testWhenNothingWentTheComposedMessageComesBack() async throws {
        let sender = BatchSender(failing: ["drf_1": BatchFailure.delivery, "drf_2": BatchFailure.delivery,
                                           "drf_3": BatchFailure.delivery])
        let sleeper = NodeTestSleeper()
        let subject = UndoSendCoordinator(sender: sender, sleep: { try await sleeper.sleep($0) })
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        await drive(sleeper) { subject.hasFailedSend }
        XCTAssertEqual(subject.batchSummary?.message(for: .failed(snapshot: BatchFixture.snapshot)), "None of 3 sent. 3 weren’t.")
        XCTAssertEqual(subject.restoreFailedSend(), BatchFixture.snapshot)
    }

    /// An uncertain outcome guards only its own draft.
    func testAnUncertainDraftMarksOnlyThatDraft() async throws {
        let sender = BatchSender(failing: ["drf_2": DirectSendIntentError.alreadySubmitted(.uncertain)])
        let sleeper = NodeTestSleeper()
        let subject = UndoSendCoordinator(sender: sender, sleep: { try await sleeper.sleep($0) })
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        await drive(sleeper) { subject.snackbarState == .uncertain }
        XCTAssertEqual(subject.batchSummary, UndoSendBatchSummary(total: 3, sent: 2, uncertain: 1))
        XCTAssertEqual(subject.batchSummary?.message(for: .uncertain),
                       "2 of 3 sent. 1 may have gone: check Sent mail before sending again.")
        XCTAssertNil(subject.restoreFailedSend())

        XCTAssertFalse(subject.schedule(draft: BatchFixture.drafts[1], restoring: BatchFixture.snapshot))
        XCTAssertTrue(subject.schedule(draft: BatchFixture.drafts[0], restoring: BatchFixture.snapshot),
                      "the others aren't guarded")
        XCTAssertNil(subject.batchSummary, "a single send shows no batch counts")
    }

    /// Failed beats uncertain: the failed recipients get Open Draft, the uncertain one doesn't.
    func testAFailureAndAnUncertainDraftShowTheFailure() async throws {
        let sender = BatchSender(failing: ["drf_2": BatchFailure.delivery,
                                           "drf_3": DirectSendIntentError.alreadySubmitted(.submitting)])
        let sleeper = NodeTestSleeper()
        let subject = UndoSendCoordinator(sender: sender, sleep: { try await sleeper.sleep($0) })
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        await drive(sleeper) { subject.hasFailedSend }
        let expected = BatchFixture.snapshot.readdressed(to: "bob@x.test", bcc: "", draftID: "drf_2", fanOut: nil)
        XCTAssertEqual(subject.snackbarState, .failed(snapshot: expected))
        XCTAssertEqual(subject.batchSummary?.message(for: .failed(snapshot: expected)),
                       "1 of 3 sent. 1 wasn’t. 1 may have gone: check Sent mail.")
        XCTAssertFalse(subject.schedule(draft: BatchFixture.drafts[2], restoring: BatchFixture.snapshot))
    }

    func testAQueuedDraftShowsTheBatchAsQueued() async throws {
        let sender = BatchSender(queued: ["drf_3"])
        let sleeper = NodeTestSleeper()
        let subject = UndoSendCoordinator(sender: sender, sleep: { try await sleeper.sleep($0) })
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        await drive(sleeper) { subject.snackbarState == .queuedForSyncNode }
        XCTAssertEqual(subject.batchSummary?.message(for: .queuedForSyncNode), "2 of 3 sent. 1 queued for Plainpost Sync")
    }

    // MARK: Handed to the Sync Node

    func testEveryDraftIsHandedOffAndUndoCancelsEachAfterItsHandoff() async throws {
        let handoff = BatchHandoff()
        handoff.holdsHandoff = true
        let sender = BatchSender()
        let sleeper = NodeTestSleeper()
        let subject = nodeCoordinator(handoff, sender: sender, sleeper: sleeper)
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        await waitUntil { handoff.handedOff.count == 3 }
        XCTAssertEqual(Set(handoff.dueAts), [start.addingTimeInterval(7)])

        let undo = Task { await subject.undo() }
        for _ in 0..<20 { await Task.yield() }
        XCTAssertTrue(handoff.cancelled.isEmpty, "a cancel never reaches the Node before its job")
        handoff.releaseHandoffs()
        let restored = await undo.value
        XCTAssertEqual(restored, BatchFixture.snapshot)
        XCTAssertEqual(handoff.cancelled.sorted(), ["drf_1", "drf_2", "drf_3"], "every cancel, sent together")
        XCTAssertNil(subject.snackbarState)
        await sleeper.resumeAll()
        for _ in 0..<20 { await Task.yield() }
        XCTAssertTrue(sender.events.isEmpty)
        XCTAssertEqual(handoff.stateReads, 0)
    }

    /// Some drafts the Node takes, one it doesn't: that one is sent from the app, the rest by
    /// the Node.
    func testAMixedBatchSendsWhatTheNodeDidntTakeFromTheApp() async throws {
        let handoff = BatchHandoff()
        handoff.declines = ["drf_2"]
        handoff.results["drf_3"] = .notTaken
        handoff.states["drf_1"] = [.waiting]
        let sender = BatchSender()
        let sleeper = NodeTestSleeper()
        var sent: [DraftID] = []
        let clock = NodeTestClock(start)
        let subject = UndoSendCoordinator(sender: sender, now: { clock.now }, sleep: { try await sleeper.sleep($0) },
                                          didSend: { sent.append($0.id) }, nodeOutcomePolls: 1)
        subject.nodeHandoff = handoff
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        await waitUntil { handoff.handedOff.count == 2 }
        XCTAssertEqual(handoff.handedOff, ["drf_1", "drf_3"])

        await drive(sleeper) { subject.snackbarState == .queuedForSyncNode }
        XCTAssertEqual(sender.events.filter { $0.hasPrefix("start") }, ["start drf_2", "start drf_3"])
        XCTAssertEqual(sent, BatchFixture.drafts.map(\.id))
        XCTAssertEqual(subject.batchSummary, UndoSendBatchSummary(total: 3, sent: 3, queued: 1))
    }

    func testUndoOfAMixedBatchCancelsOnlyWhatTheNodeHolds() async throws {
        let handoff = BatchHandoff()
        handoff.declines = ["drf_2"]
        let sender = BatchSender()
        let sleeper = NodeTestSleeper()
        let subject = nodeCoordinator(handoff, sender: sender, sleeper: sleeper)
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        XCTAssertNil(subject.undoLatestSend(), "drafts on the Node are undone through undo()")
        let restored = await subject.undo()
        XCTAssertEqual(restored, BatchFixture.snapshot)
        XCTAssertEqual(handoff.cancelled.sorted(), ["drf_1", "drf_3"])
        await sleeper.resumeAll()
        for _ in 0..<20 { await Task.yield() }
        XCTAssertTrue(sender.events.isEmpty)
    }

    /// A late Undo catches only part of the batch: the draft that comes back is addressed only
    /// to the recipients whose message was stopped, and the snackbar says the rest went.
    func testALateUndoRestoresOnlyTheRecipientsItStopped() async throws {
        let handoff = BatchHandoff()
        handoff.cancelResults["drf_2"] = .alreadySending
        handoff.states["drf_2"] = [.sent]
        var sent: [DraftID] = []
        let sleeper = NodeTestSleeper()
        let clock = NodeTestClock(start)
        let subject = UndoSendCoordinator(sender: BatchSender(), now: { clock.now }, sleep: { try await sleeper.sleep($0) },
                                          didSend: { sent.append($0.id) }, nodeOutcomePolls: 3)
        subject.nodeHandoff = handoff
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)

        let restored = await subject.undo()
        XCTAssertEqual(restored, BatchFixture.snapshot.readdressed(
            to: "ada@x.test, cy@x.test", bcc: "boss@x.test", draftID: "drf_1", fanOut: ["drf_3"]))
        XCTAssertEqual(subject.snackbarState, .undoTooLate)
        XCTAssertEqual(subject.batchSummary, UndoSendBatchSummary(total: 3, sent: 1, notSent: 2, tooLate: 1))
        XCTAssertEqual(subject.batchSummary?.message(for: .undoTooLate), "Too late to undo 1 of 3: it was sent.")
        XCTAssertEqual(sent, [DraftID("drf_2")])
    }

    /// A slow Node answers each cancel only after a while: every cancel is sent before any
    /// answer comes back, so a late but in-window Undo of a long batch reaches every job
    /// together instead of the last ones after their send started.
    func testUndoSendsEveryCancelAtOnce() async throws {
        let handoff = BatchHandoff()
        handoff.holdsCancel = true
        let drafts = (1...10).map { BatchFixture.draft("drf_\($0)", to: "r\($0)@x\($0).test") }
        let snapshot = ComposerRestoreSnapshot(
            to: drafts.flatMap(\.to).map(\.rawValue).joined(separator: ", "), cc: "", bcc: "", subject: "Hello",
            bodyMarkdown: "Body", presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true,
            draftID: "drf_1", fanOutDraftIDs: drafts.dropFirst().map(\.id.rawValue)
        )
        let sleeper = NodeTestSleeper()
        let subject = nodeCoordinator(handoff, sender: BatchSender(), sleeper: sleeper)
        subject.schedule(drafts: drafts, restoring: snapshot)
        await waitUntil { handoff.handedOff.count == 10 }

        let undo = Task { await subject.undo() }
        await waitUntil { handoff.cancelled.count == 10 }
        XCTAssertEqual(Set(handoff.cancelled), Set(drafts.map(\.id.rawValue)), "all ten cancels are out before one answer")
        handoff.holdsCancel = false
        handoff.releaseCancels()
        let restored = await undo.value
        XCTAssertEqual(restored, snapshot)
        XCTAssertNil(subject.snackbarState)
        XCTAssertNil(subject.batchSummary)
        await sleeper.resumeAll()
    }

    func testAnUndoTooLateForEveryDraftRestoresNothing() async throws {
        let handoff = BatchHandoff()
        handoff.defaultCancel = .alreadySending
        let sleeper = NodeTestSleeper()
        let subject = nodeCoordinator(handoff, sender: BatchSender(), sleeper: sleeper)
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        let restored = await subject.undo()
        XCTAssertNil(restored)
        XCTAssertEqual(subject.snackbarState, .undoTooLate)
        XCTAssertEqual(subject.batchSummary?.message(for: .undoTooLate), "Too late to undo. All 3 were sent.")
    }

    /// One draft the Node may have sent on Undo: uncertain, guarded, and left out of the restore.
    func testAnUndoThatMayHaveSentOneDraftIsUncertainForThatDraftOnly() async throws {
        let handoff = BatchHandoff()
        handoff.cancelResults["drf_3"] = .mayHaveBeenSent
        let sleeper = NodeTestSleeper()
        let subject = nodeCoordinator(handoff, sender: BatchSender(), sleeper: sleeper)
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        let restored = await subject.undo()
        XCTAssertEqual(restored, BatchFixture.snapshot.readdressed(
            to: "ada@x.test, bob@x.test", bcc: "boss@x.test", draftID: "drf_1", fanOut: ["drf_2"]))
        XCTAssertEqual(subject.snackbarState, .uncertain)
        XCTAssertFalse(subject.schedule(draft: BatchFixture.drafts[2], restoring: BatchFixture.snapshot))
        XCTAssertTrue(subject.schedule(draft: BatchFixture.drafts[0], restoring: BatchFixture.snapshot))
    }

    func testANodeJobThatFailedReopensOnlyItsRecipient() async throws {
        let handoff = BatchHandoff()
        handoff.states["drf_3"] = [.notSent]
        let sleeper = NodeTestSleeper()
        let subject = nodeCoordinator(handoff, sender: BatchSender(), sleeper: sleeper)
        subject.schedule(drafts: BatchFixture.drafts, restoring: BatchFixture.snapshot)
        await drive(sleeper) { subject.hasFailedSend }
        XCTAssertEqual(subject.batchSummary, UndoSendBatchSummary(total: 3, sent: 2, notSent: 1))
        XCTAssertEqual(subject.restoreFailedSend(),
                       BatchFixture.snapshot.readdressed(to: "cy@x.test", bcc: "", draftID: "drf_3", fanOut: nil))
    }

    // MARK: Snapshot and copy

    func testASnapshotWithoutFanOutDraftsDecodes() throws {
        let encoded = try JSONEncoder().encode(BatchFixture.snapshot)
        var legacy = try XCTUnwrap(JSONSerialization.jsonObject(with: encoded) as? [String: Any])
        XCTAssertEqual(legacy["fanOutDraftIDs"] as? [String], ["drf_2", "drf_3"])
        XCTAssertEqual(try JSONDecoder().decode(ComposerRestoreSnapshot.self, from: encoded), BatchFixture.snapshot)
        legacy.removeValue(forKey: "fanOutDraftIDs")
        legacy.removeValue(forKey: "sendsSeparately")
        let decoded = try JSONDecoder().decode(ComposerRestoreSnapshot.self,
                                               from: JSONSerialization.data(withJSONObject: legacy))
        XCTAssertNil(decoded.fanOutDraftIDs)
        XCTAssertNil(decoded.sendsSeparately)
        XCTAssertEqual(decoded.draftID, "drf_1")
    }

    func testThePendingCountdownNamesTheBatch() {
        let deadline = start.addingTimeInterval(10)
        XCTAssertEqual(UndoSendPendingPresentation(deadline: deadline, date: start.addingTimeInterval(3), count: 4).message,
                       "Sending 4 messages in 7s")
        XCTAssertEqual(UndoSendPendingPresentation(deadline: deadline, date: start.addingTimeInterval(3)).message,
                       "Sending in 7s", "a single send reads as before")
        XCTAssertEqual(UndoSendPendingPresentation(deadline: deadline, date: deadline, count: 4).message, "Sending 4 messages…")
    }

    // MARK: Helpers

    private func nodeCoordinator(_ handoff: BatchHandoff, sender: BatchSender, sleeper: NodeTestSleeper) -> UndoSendCoordinator {
        let clock = NodeTestClock(start)
        let subject = UndoSendCoordinator(sender: sender, now: { clock.now }, sleep: { try await sleeper.sleep($0) },
                                          nodeOutcomePolls: 3, nodeOutcomeInterval: .seconds(2))
        subject.nodeHandoff = handoff
        return subject
    }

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
}

enum BatchFixture {
    static func draft(_ id: String, to: String, bcc: [String] = []) -> Draft {
        Draft(id: DraftID(id), accountID: AccountID("acc_batch"), from: EmailAddress("me@x.test"),
              to: [EmailAddress(to)], cc: [], bcc: bcc.map { EmailAddress($0) }, subject: "Hello",
              bodyPlain: "Body", bodyMarkdown: "Body", createdBy: "test", aiGenerated: false, sourceThreadID: nil)
    }

    static let drafts = [
        draft("drf_1", to: "ada@x.test", bcc: ["boss@x.test"]),
        draft("drf_2", to: "bob@x.test"),
        draft("drf_3", to: "cy@x.test"),
    ]

    static let snapshot = ComposerRestoreSnapshot(
        to: "ada@x.test, bob@x.test", cc: "cy@x.test", bcc: "boss@x.test", subject: "Hello", bodyMarkdown: "Body",
        presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true, draftID: "drf_1",
        fanOutDraftIDs: ["drf_2", "drf_3"]
    )
}

extension ComposerRestoreSnapshot {
    func readdressed(to: String, bcc: String, draftID: String, fanOut: [String]?) -> ComposerRestoreSnapshot {
        ComposerRestoreSnapshot(
            to: to, cc: "", bcc: bcc, subject: subject, bodyMarkdown: bodyMarkdown, attachments: attachments,
            presentationMode: presentationMode, replyContext: replyContext, includesQuotedHistory: includesQuotedHistory,
            draftID: draftID, fromAccountID: fromAccountID, fanOutDraftIDs: fanOut,
            sendsSeparately: fanOut == nil ? nil : true
        )
    }
}

private enum BatchFailure: Error { case delivery }

/// Records each send's start and end; fails or queues the drafts it is told to.
private final class BatchSender: DirectComposerSending, @unchecked Sendable {
    private let lock = NSLock()
    private var log: [String] = []
    private let failing: [String: Error]
    private let queued: Set<String>

    init(failing: [String: Error] = [:], queued: Set<String> = []) {
        self.failing = failing
        self.queued = queued
    }

    var events: [String] { lock.withLock { log } }

    func send(draft: Draft) async throws -> DirectComposerSendResult {
        lock.withLock { log.append("start \(draft.id.rawValue)") }
        await Task.yield()
        lock.withLock { log.append("end \(draft.id.rawValue)") }
        if let error = failing[draft.id.rawValue] { throw error }
        let isQueued = queued.contains(draft.id.rawValue)
        return DirectComposerSendResult(messageID: "msg_\(draft.id.rawValue)", remoteSentCopyAppended: !isQueued,
                                        isQueuedForSyncNode: isQueued)
    }
}

/// A Sync Node that answers per draft. Its job IDs are its drafts' IDs.
@MainActor
private final class BatchHandoff: UndoSendNodeHandoff {
    var declines: Set<String> = []
    var results: [String: UndoSendNodeHandoffResult] = [:]
    var cancelResults: [String: UndoSendNodeCancel] = [:]
    var defaultCancel: UndoSendNodeCancel = .cancelled
    /// Answered in order per draft; the last repeats. Unlisted drafts are sent.
    var states: [String: [UndoSendNodeState]] = [:]
    var holdsHandoff = false
    var holdsCancel = false
    private var heldCancels: [CheckedContinuation<Void, Never>] = []
    private(set) var handedOff: [String] = []
    private(set) var dueAts: [Date] = []
    private(set) var cancelled: [String] = []
    private(set) var stateReads = 0
    private var held: [CheckedContinuation<Void, Never>] = []

    func takesSend(of draft: Draft) -> Bool { !declines.contains(draft.id.rawValue) }

    func handOff(_ draft: Draft, dueAt: Date) async -> UndoSendNodeHandoffResult {
        handedOff.append(draft.id.rawValue)
        dueAts.append(dueAt)
        if holdsHandoff { await withCheckedContinuation { held.append($0) } }
        return results[draft.id.rawValue]
            ?? .handedOff(UndoSendNodeJob(accountID: draft.accountID, jobID: draft.id.rawValue, draftID: draft.id,
                                          setsReminder: false))
    }

    func releaseHandoffs() {
        let waiting = held
        held.removeAll()
        waiting.forEach { $0.resume() }
    }

    func releaseCancels() {
        let waiting = heldCancels
        heldCancels.removeAll()
        waiting.forEach { $0.resume() }
    }

    func cancel(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel {
        cancelled.append(job.jobID)
        if holdsCancel { await withCheckedContinuation { heldCancels.append($0) } }
        return cancelResults[job.jobID] ?? defaultCancel
    }

    func state(of job: UndoSendNodeJob) async -> UndoSendNodeState {
        stateReads += 1
        var answers = states[job.jobID] ?? [.sent]
        let state = answers.first ?? .unknown
        if answers.count > 1 { answers.removeFirst() }
        states[job.jobID] = answers
        return state
    }
}
