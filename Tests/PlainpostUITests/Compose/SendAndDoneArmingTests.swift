import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostTestSupport
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostUI

/// Send & Done in the core, as both apps' Undo Send coordinator arms it (docs/plans/2026-11-29-parity-core-design.md):
/// a send handed to a job is armed with that job at once (the core settles it, with the app gone too); one the app
/// sends itself is armed with no sends once it went; an undone one isn't armed at all. The window's held Done waits
/// for the core's end.
@MainActor
final class SendAndDoneArmingTests: XCTestCase {
    private func draft() -> (Draft, ComposerRestoreSnapshot) {
        let snapshot = ComposerRestoreSnapshot(
            to: "alice@example.com", cc: "", bcc: "", subject: "Re: Plans", bodyMarkdown: "Yes",
            attachments: [], presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true)
        let draft = Draft(id: DraftID("drf_send_done"), accountID: AccountID("acc_test"),
                          from: EmailAddress("me@example.com"), to: [EmailAddress("alice@example.com")],
                          cc: [], bcc: [], subject: "Re: Plans", bodyPlain: "Yes", bodyMarkdown: "Yes",
                          createdBy: "test", aiGenerated: false, sourceThreadID: nil, attachments: [])
        return (draft, snapshot)
    }

    private func waitUntil(_ condition: @MainActor () -> Bool, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<500 {
            if condition() { return }
            try? await Task.sleep(for: .milliseconds(10))
        }
        XCTFail("Condition was not met.", file: file, line: line)
    }

    func testAnInAppSendIsArmedWithNoSendsOnceItWent() async {
        let arming = RecordingArming()
        var gate: SendAndDoneGate?
        let coordinator = UndoSendCoordinator(sender: ArmingTestSender(), sleep: { _ in })
        coordinator.sendAndDone = arming
        coordinator.onSendAndDone = { gate = $1 }
        let (draft, snapshot) = draft()
        let target = SendAndDoneTarget(messageID: "msg_1", originWindowID: nil)

        XCTAssertTrue(coordinator.schedule(draft: draft, restoring: snapshot, doneTarget: target))
        XCTAssertEqual(gate?.makesDoneInCore, true, "the core makes the Done; the window only shows it")
        await waitUntil { gate?.result == true }
        XCTAssertEqual(arming.arms, [.init(armID: target.armID, messageID: "msg_1", accountID: "acc_test", jobs: [])])
        let done = await gate?.coreDone()
        XCTAssertEqual(done, .made(undoEntryID: "undo-1"))
    }

    func testASendHandedToAJobIsArmedWithItAtOnce() async {
        let arming = RecordingArming()
        let jobs = HeldDirectJobs()
        var gate: SendAndDoneGate?
        let coordinator = UndoSendCoordinator(sender: ArmingTestSender(), sleep: { _ in try await Task.sleep(for: .seconds(60)) })
        coordinator.directJobs = jobs
        coordinator.sendAndDone = arming
        coordinator.onSendAndDone = { gate = $1 }
        let (draft, snapshot) = draft()
        let target = SendAndDoneTarget(messageID: "msg_1", originWindowID: nil)

        XCTAssertTrue(coordinator.schedule(draft: draft, restoring: snapshot, doneTarget: target))
        await waitUntil { !arming.arms.isEmpty }
        XCTAssertEqual(arming.arms, [.init(armID: target.armID, messageID: "msg_1", accountID: "acc_test",
                                           jobs: ["job-1"])], "armed with the job inside the Undo window")
        XCTAssertNil(gate?.result, "the window still holds it")
        _ = await coordinator.undo()
        XCTAssertEqual(gate?.result, false, "Undo takes it back; the core's CancelJob takes the core's Done back")
        XCTAssertEqual(arming.arms.count, 1, "nothing armed after an Undo")
    }

    func testAnUndoneInAppSendArmsNothing() {
        let arming = RecordingArming()
        let coordinator = UndoSendCoordinator(sender: ArmingTestSender(), sleep: { _ in try await Task.sleep(for: .seconds(60)) })
        coordinator.sendAndDone = arming
        let (draft, snapshot) = draft()
        coordinator.schedule(draft: draft, restoring: snapshot, doneTarget: SendAndDoneTarget(messageID: "msg_1", originWindowID: nil))
        XCTAssertNotNil(coordinator.undoLatestSend())
        XCTAssertEqual(arming.arms, [])
    }

    /// Finding 2: the arm that says the send went never overtakes the job's arm still in flight, so the core learns
    /// the job first (and keeps waiting for it: a later arm never drops a send).
    func testTheSentArmWaitsForTheJobsArm() async {
        let arming = RecordingArming()
        var release: CheckedContinuation<Void, Never>?
        var inFlight = 0
        var overlapped = false
        arming.answer = {
            if inFlight > 0 { overlapped = true }
            inFlight += 1
            defer { inFlight -= 1 }
            if arming.arms.count == 1 { await withCheckedContinuation { release = $0 } }
            return true
        }
        var gate: SendAndDoneGate?
        let coordinator = UndoSendCoordinator(sender: ArmingTestSender(), sleep: { _ in })
        coordinator.directJobs = HeldDirectJobs()
        coordinator.sendAndDone = arming
        coordinator.onSendAndDone = { gate = $1 }
        let (draft, snapshot) = draft()
        let target = SendAndDoneTarget(messageID: "msg_1", originWindowID: nil)
        XCTAssertTrue(coordinator.schedule(draft: draft, restoring: snapshot, doneTarget: target))
        await waitUntil { release != nil }
        await waitUntil { !coordinator.isSendPending } // its snackbar settled ("Sending later", then cleared)
        for _ in 0..<50 { await Task.yield() }
        XCTAssertEqual(arming.arms.count, 1, "the send's end waits for the job's arm")
        release?.resume()
        await waitUntil { gate?.result == true }
        XCTAssertFalse(overlapped)
        XCTAssertEqual(arming.arms.map(\.jobs), [["job-1"], []])
    }

    /// Finding 6: an unreadable status (the Mac service unreachable) is read again, never taken as "not made"; the
    /// core's event ends the wait without a read.
    func testTheCoresEndIsHeardAndAReadFailureIsRetried() async throws {
        let store = try SQLiteMailStore(path: SQLiteTestFiles.databaseURL("send-and-done-end").path)
        let reads = Counter()
        let failing = CoreSendAndDone(store: store, undoWindow: { .seconds(5) }, centers: [NotificationCenter()],
                                      backstop: .milliseconds(10), readStatus: { _ in
            let n = reads.next()
            if n < 3 { throw CocoaError(.fileReadUnknown) }
            return .init(accountID: "acc_test", messageID: "msg_1", armed: false, outcome: .done, undoEntryID: "undo-9")
        })
        let ended = await failing.end(of: "sd-1")
        XCTAssertEqual(ended, .made(undoEntryID: "undo-9"))
        XCTAssertGreaterThanOrEqual(reads.value, 3)

        let center = NotificationCenter()
        let armed = CoreSendAndDone(store: store, undoWindow: { .seconds(5) }, centers: [center], backstop: .seconds(3600),
                                    readStatus: { _ in .init(accountID: "acc_test", messageID: "msg_1", armed: true) })
        let waiting = Task { await armed.end(of: "sd-2") }
        try await Task.sleep(for: .milliseconds(100))
        CoreChangeSignal.post(.sendAndDoneEnded(.init(id: "sd-other", accountID: "acc_test", messageID: "m", outcome: "done")), to: center)
        CoreChangeSignal.post(.sendAndDoneEnded(.init(id: "sd-2", accountID: "acc_test", messageID: "msg_1", outcome: "done",
                                                      undoEntryID: "undo-2")), to: center)
        let heard = await waiting.value
        XCTAssertEqual(heard, .made(undoEntryID: "undo-2"))
        let notFound = CoreSendAndDone(store: store, undoWindow: { .seconds(5) }, centers: [NotificationCenter()], readStatus: { _ in nil })
        let missing = await notFound.end(of: "sd-3")
        XCTAssertEqual(missing, .notMade, "only a Done the core doesn't hold is not made")
    }

    /// Offered for a reply or forward with something to send, on both apps.
    func testSendAndDoneIsOfferedForAnAnsweredConversation() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.prepareNewMessage()
        XCTAssertFalse(composer.offersSendAndDone)
        composer.prepareReply(context: ComposerReplyContext(
            sourceThreadID: nil, sourceMessageID: MessageID("m_reply"), rfcMessageID: nil, references: [],
            recipient: "maria@example.com", subject: "Plans", senderName: "Maria", dateLabel: "Sep 26", quotedBody: "Hi"))
        XCTAssertEqual(composer.offersSendAndDone, composer.canPerformSendAction)
    }
}

@MainActor
private final class RecordingArming: SendAndDoneArming {
    struct Arm: Equatable {
        let armID: String
        let messageID: String
        let accountID: String
        let jobs: [String]
    }

    var arms: [Arm] = []
    /// Each arm waits for this before it answers (an arm still in flight).
    var answer: (@MainActor () async -> Bool)?

    func arm(_ target: SendAndDoneTarget, accountID: AccountID, jobIDs: [String], reach: SendAndDoneReach) async -> Bool {
        arms.append(Arm(armID: target.armID, messageID: target.messageID, accountID: accountID.rawValue, jobs: jobIDs))
        return await answer?() ?? true
    }

    func end(of armID: String) async -> CoreMadeAction { .made(undoEntryID: "undo-1") }
}

/// A Direct account whose Undo Send the core holds as job-1, cancellable.
@MainActor
private final class HeldDirectJobs: UndoSendDirectJobs {
    func directSource(of draft: Draft) -> Int64? { 1 }

    func schedule(_ draft: Draft, dueAt: Date, sourceGeneration: Int64) async -> UndoSendNodeHandoffResult {
        .handedOff(UndoSendNodeJob(accountID: draft.accountID, jobID: "job-1", draftID: draft.id, setsReminder: false))
    }

    func cancel(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel { .cancelled }

    func outcome(of job: UndoSendNodeJob) async -> UndoSendDirectJobOutcome { .waiting(attempts: 0) }
}

private struct ArmingTestSender: DirectComposerSending {
    func send(draft: Draft) async throws -> DirectComposerSendResult {
        DirectComposerSendResult(messageID: "msg_sent", remoteSentCopyAppended: true)
    }
}

private final class Counter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    var value: Int { lock.withLock { count } }
    func next() -> Int { lock.withLock { count += 1; return count - 1 } }
}
