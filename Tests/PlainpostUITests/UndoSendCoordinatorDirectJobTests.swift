import Foundation
import XCTest
@testable import PlainpostCore
import PlainpostDB
@testable import PlainpostUI
import PlainpostProtocolTypes

/// Undo Send on a Direct account (phase 6 plan, decision 13; P6-j2): Send schedules a job in the device's core,
/// due when the window ends, fenced at the source generation read at Send; Undo cancels it; the window's end
/// follows it to its outcome. The coordinator and its copy are shared: one test covers both apps.
@MainActor
final class UndoSendCoordinatorDirectJobTests: XCTestCase {
    private let start = Date(timeIntervalSince1970: 1_794_400_000)

    private func coordinator(
        _ jobs: FakeUndoSendDirectJobs, sender: NodeTestSender = NodeTestSender(), sleeper: NodeTestSleeper,
        clock: NodeTestClock? = nil, sourceAtSchedule: @escaping @MainActor (Draft) -> Int64? = { _ in nil },
        validateBeforeSend: @escaping @Sendable (Draft, Int64?) throws -> Void = { _, _ in },
        didSend: @escaping @MainActor (Draft) -> Void = { _ in }
    ) -> UndoSendCoordinator {
        let clock = clock ?? NodeTestClock(start)
        let coordinator = UndoSendCoordinator(
            sender: sender, now: { clock.now }, sleep: { try await sleeper.sleep($0) },
            sourceAtSchedule: sourceAtSchedule, validateBeforeSend: validateBeforeSend, didSend: didSend,
            nodeOutcomePolls: 3, nodeOutcomeInterval: .seconds(2))
        coordinator.directJobs = jobs
        return coordinator
    }

    func testSendSchedulesACoreJobAtTheGenerationCapturedAtSend() async throws {
        let jobs = FakeUndoSendDirectJobs()
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let clock = NodeTestClock(start)
        var generation: Int64 = 7
        var delivered: [DraftID] = []
        var sentFrom: [AccountID] = []
        let subject = coordinator(jobs, sender: sender, sleeper: sleeper, clock: clock,
                                  sourceAtSchedule: { _ in generation }, didSend: { sentFrom.append($0.accountID) })
        subject.onDelivered = { delivered.append($0.id) }
        let snapshot = ComposerRestoreSnapshot.directFixture()

        XCTAssertTrue(subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot))
        generation = 8 // a flip after Send: the job keeps the generation of Send
        await waitUntil { jobs.scheduled.count == 1 }
        XCTAssertEqual(jobs.scheduled.first?.generation, 7)
        XCTAssertEqual(jobs.scheduled.first?.dueAt, start.addingTimeInterval(6),
                       "due a moment after the window, so an Undo tapped as it ends reaches it unclaimed")
        XCTAssertEqual(subject.snackbarState, .pending(snapshot: snapshot, deadline: start.addingTimeInterval(5)))

        clock.advance(by: 5)
        await drive(sleeper) { subject.snackbarState == .sent }
        XCTAssertTrue(sender.drafts.isEmpty, "the core sends it; the app never does")
        XCTAssertEqual(delivered, [DraftID("drf_direct_send")])
        XCTAssertEqual(sentFrom, [AccountID("acc_direct")])
        XCTAssertTrue(jobs.cancelled.isEmpty)
    }

    /// Without a runtime hook, the generation is the core's as read at Send.
    func testWithoutAHookTheCoresGenerationAtSendIsUsed() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.source = 3
        let subject = coordinator(jobs, sleeper: NodeTestSleeper())
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await waitUntil { jobs.scheduled.count == 1 }
        XCTAssertEqual(jobs.scheduled.first?.generation, 3)
    }

    func testUndoInTheWindowCancelsTheJobAndNothingIsSent() async throws {
        let jobs = FakeUndoSendDirectJobs()
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sender: sender, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await waitUntil { jobs.scheduled.count == 1 }

        let restored = await subject.undo()
        XCTAssertEqual(restored, snapshot)
        XCTAssertEqual(jobs.cancelled, ["job-drf_direct_send"])
        XCTAssertNil(subject.snackbarState)
        await sleeper.resumeAll()
        XCTAssertEqual(jobs.outcomeReads, 0, "an undone job is never followed")
        XCTAssertTrue(sender.drafts.isEmpty)
    }

    /// Undo just as the core claimed it: the outcome decides, here sent ("too late to undo").
    func testUndoAfterTheClaimShowsTheSendWentOut() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.cancelResult = .alreadySending
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await waitUntil { jobs.scheduled.count == 1 }
        let restored = await subject.undo()
        XCTAssertNil(restored)
        XCTAssertEqual(subject.snackbarState, .undoTooLate)
    }

    /// The account moved to a Sync Node during the window: the core's claim fails the job (`sourceChanged`), the
    /// draft stays, and the user is told why. The app's own end-of-window check isn't what refuses it.
    func testAccountMovedDuringTheWindowFailsTheJobAndKeepsTheDraft() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.outcomes = [.notSent(.sourceChanged)]
        let validations = ValidationCounter()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper, validateBeforeSend: { _, _ in
            validations.count()
            throw PlainpostError.permissionDenied("account changed")
        })
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.hasFailedSend }
        XCTAssertEqual(subject.snackbarState, .failed(snapshot: snapshot, reason: UndoSendDirectJobFailure.sourceChanged.reason))
        XCTAssertEqual(validations.value, 0, "the core checks the source in the claim's transaction")
        XCTAssertTrue(jobs.cancelled.isEmpty)
        XCTAssertEqual(subject.restoreFailedSend(), snapshot)
        XCTAssertEqual(UndoSendToast.failedMessage(reason: UndoSendDirectJobFailure.sourceChanged.reason),
                       "Not sent: this account moved to \(NodeWording.current.productName) during Undo. Draft saved.")
    }

    /// A send that didn't reach the server waits in the core to try again: "Not sent yet", then, when the core
    /// reports the job failed (`JobFailed` → `CoreChangeSignal.jobsChanged`), the refusal, after the window.
    func testARefusalAfterTheWindowClosedShowsAsRefused() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.outcomes = [.waiting(attempts: 1)]
        let sleeper = NodeTestSleeper()
        let center = NotificationCenter()
        let subject = coordinator(jobs, sleeper: sleeper)
        subject.observeJobsChanged(on: center)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.snackbarState == .sendingLater }
        XCTAssertFalse(subject.isSendPending, "another message can be sent meanwhile")

        jobs.outcomes = [.notSent(.refused)]
        CoreChangeSignal.post(.jobsChanged, to: center)
        await waitUntil { subject.hasFailedSend }
        XCTAssertEqual(subject.snackbarState, .failed(snapshot: snapshot, reason: UndoSendDirectJobFailure.refused.reason))
    }

    /// A send still waiting that goes out on a later try shows "Sent" then, and the reminder is set.
    func testAWaitingSendThatGoesOutLaterShowsSent() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.outcomes = [.waiting(attempts: 1)]
        let sleeper = NodeTestSleeper()
        var delivered: [DraftID] = []
        let subject = coordinator(jobs, sleeper: sleeper)
        subject.onDelivered = { delivered.append($0.id) }
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.snackbarState == .sendingLater }
        XCTAssertTrue(delivered.isEmpty)

        jobs.outcomes = [.sent(late: false)]
        subject.jobsChanged()
        await waitUntil { subject.snackbarState == .sent }
        XCTAssertEqual(delivered, [DraftID("drf_direct_send")])
    }

    /// Client-runtime B4h: a send waiting in the core that goes out later is seen from its draft leaving Drafts
    /// (`draftDeleted` in the change set), not from a timer. The core marks the job done a moment after it records
    /// the send, so a first read that still says waiting is followed by one more.
    func testADraftLeavingNotATimerShowsAWaitingSendWentOut() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.outcomes = [.waiting(attempts: 1)]
        let sleeper = NodeTestSleeper()
        let center = NotificationCenter()
        let subject = coordinator(jobs, sleeper: sleeper)
        subject.observeDraftChanges(MailStoreChangeMonitor(notificationCenter: center, observeDistributedNotifications: false))
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.snackbarState == .sendingLater }
        let reads = jobs.outcomeReads
        // Every timer the coordinator has (the snackbar's clear among them) runs out: none reads the job.
        for _ in 0..<20 {
            await sleeper.resumeAll()
            await Task.yield()
        }
        XCTAssertEqual(jobs.outcomeReads, reads, "nothing reads the job again on a timer")

        // Another draft's change isn't this send's.
        Self.post(MailChangeSet(scopes: [.mailbox], draftIDs: [DraftID("drf_other")]), to: center)
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(jobs.outcomeReads, reads)

        jobs.outcomes = [.waiting(attempts: 1), .sent(late: true)]
        Self.post(MailChangeSet(scopes: [.mailbox], draftIDs: [DraftID("drf_direct_send")]), to: center)
        await waitUntil { jobs.outcomeReads == reads + 1 }
        await drive(sleeper) { subject.snackbarState == .sentLate }
        XCTAssertEqual(jobs.outcomeReads, reads + 2)
    }

    private static func post(_ changes: MailChangeSet, to center: NotificationCenter) {
        for scope in changes.signalScopes {
            center.post(name: MailStoreChangeSignal.notificationName, object: nil,
                        userInfo: [MailStoreChangeSignal.scopeUserInfoKey: scope.rawValue, MailStoreChangeSignal.changesUserInfoKey: changes])
        }
    }

    func testAnUncertainJobIsNeverOfferedAgain() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.outcomes = [.uncertain]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.hasUncertainSend }
        XCTAssertFalse(subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot))
        XCTAssertEqual(jobs.scheduled.count, 1)
    }

    /// "Quit during the window": the coordinator goes away mid-window (the app quit). Nothing cancels the job:
    /// the core sends it. The next run adopts it and tells how it ended, here late (the iPhone was away).
    func testQuitDuringTheWindowLeavesTheJobToTheCore() async throws {
        let jobs = FakeUndoSendDirectJobs()
        let sleeper = NodeTestSleeper()
        let snapshot = ComposerRestoreSnapshot.directFixture()
        weak var released: UndoSendCoordinator?
        do {
            let subject = coordinator(jobs, sleeper: sleeper)
            subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
            await waitUntil { jobs.scheduled.count == 1 }
            await waitUntilSleepIsPending(in: sleeper)
            released = subject
        }
        await sleeper.resumeAll()
        await waitUntil { released == nil }
        XCTAssertTrue(jobs.cancelled.isEmpty, "quitting never cancels the job")
        XCTAssertEqual(jobs.outcomeReads, 0)

        // The next run: the job is still unfinished in the core, then reported late.
        let job = UndoSendNodeJob(accountID: AccountID("acc_direct"), jobID: "job-drf_direct_send",
                                  draftID: DraftID("drf_direct_send"), setsReminder: false)
        jobs.unfinished = [(job, snapshot.directFixtureDraft)]
        jobs.outcomes = [.waiting(attempts: 0)]
        let center = NotificationCenter()
        let next = UndoSendCoordinator(sender: NodeTestSender(), sleep: { try await sleeper.sleep($0) })
        next.observeJobsChanged(on: center)
        next.directJobs = jobs
        await waitUntil { jobs.outcomeReads >= 1 }
        XCTAssertNil(next.snackbarState, "still waiting: nothing to tell")
        jobs.outcomes = [.sent(late: true)]
        CoreChangeSignal.post(.jobsChanged, to: center)
        await waitUntil { next.snackbarState == .sentLate }
    }

    /// The next run adopts a job an earlier run left, and its failure reopens the saved draft.
    func testAnAdoptedJobThatFailsOffersItsDraft() async throws {
        let jobs = FakeUndoSendDirectJobs()
        let draft = ComposerRestoreSnapshot.directFixture().directFixtureDraft
        let job = UndoSendNodeJob(accountID: draft.accountID, jobID: "job-earlier", draftID: draft.id, setsReminder: false)
        jobs.unfinished = [(job, draft)]
        jobs.outcomes = [.notSent(.sourceChanged)]
        let subject = UndoSendCoordinator(sender: NodeTestSender(), sleep: { try await NodeTestSleeper().sleep($0) })
        subject.directJobs = jobs
        await waitUntil { subject.hasFailedSend }
        let restored = subject.restoreFailedSend()
        XCTAssertEqual(restored?.draftID, draft.id.rawValue)
        XCTAssertEqual(restored?.subject, draft.subject)
    }

    /// An adopted job that went out on time shows nothing: it was sent as planned.
    func testAnAdoptedJobSentOnTimeShowsNothing() async throws {
        let jobs = FakeUndoSendDirectJobs()
        let draft = ComposerRestoreSnapshot.directFixture().directFixtureDraft
        jobs.unfinished = [(UndoSendNodeJob(accountID: draft.accountID, jobID: "job-earlier", draftID: draft.id,
                                            setsReminder: false), draft)]
        jobs.outcomes = [.sent(late: false)]
        let subject = UndoSendCoordinator(sender: NodeTestSender(), sleep: { try await NodeTestSleeper().sleep($0) })
        subject.directJobs = jobs
        await waitUntil { jobs.outcomeReads >= 1 }
        await Task.yield()
        XCTAssertNil(subject.snackbarState)
    }

    /// Nothing scheduled in the core (no writer, or refused at Send): the app sends it as before.
    func testAJobTheCoreDidNotTakeIsSentByTheApp() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.result = { _ in .notTaken }
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sender: sender, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.snackbarState == .sent }
        XCTAssertEqual(sender.drafts.map(\.id), [DraftID("drf_direct_send")])
    }

    /// A Sync Node account isn't a Direct job: no source, so the app's path (or the Node's hand-off) takes it.
    func testAnAccountTheCoreDoesNotSendForIsSentByTheApp() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.source = nil
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sender: sender, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.snackbarState == .sent }
        XCTAssertTrue(jobs.scheduled.isEmpty)
        XCTAssertEqual(sender.drafts.count, 1)
    }

    /// Send Separately on a Direct account: one job per recipient behind one window. One goes out, one waits to
    /// try again; when that one is refused, Open Draft reopens only its recipient's message.
    func testABatchOfDirectJobsShowsTheOnesStillWaitingThenTheirEnd() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.outcomesByJob = ["job-drf_batch_1": [.sent(late: false)], "job-drf_batch_2": [.waiting(attempts: 1)]]
        let sender = NodeTestSender()
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sender: sender, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        let drafts = [Self.batchDraft(1, to: "ada@example.com"), Self.batchDraft(2, to: "bob@example.com")]
        XCTAssertTrue(subject.schedule(drafts: drafts, restoring: snapshot))
        await waitUntil { jobs.scheduled.count == 2 }
        await drive(sleeper) { subject.snackbarState == .sendingLater }
        XCTAssertTrue(sender.drafts.isEmpty)
        XCTAssertEqual(subject.batchSummary, UndoSendBatchSummary(total: 2, sent: 1, later: 1))
        XCTAssertEqual(subject.batchSummary?.message(for: .sendingLater), "1 of 2 sent. 1 isn’t sent yet. Plainpost will keep trying.")

        jobs.outcomesByJob["job-drf_batch_2"] = [.notSent(.refused)]
        subject.jobsChanged()
        await waitUntil { subject.hasFailedSend }
        let restored = subject.restoreFailedSend()
        XCTAssertEqual(restored?.to, "bob@example.com")
        XCTAssertEqual(restored?.draftID, "drf_batch_2")
    }

    /// Undo of a Direct batch whose core didn't answer the cancel (the Mac service unreachable): there is no Sync
    /// Node to blame or Scheduled to check, so each such send is uncertain, as for a single send.
    func testABatchUndoTheCoreDidNotAnswerIsUncertain() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.cancelResult = .unknown
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let drafts = [Self.batchDraft(1, to: "ada@example.com"), Self.batchDraft(2, to: "bob@example.com")]
        XCTAssertTrue(subject.schedule(drafts: drafts, restoring: .directFixture()))
        await waitUntil { jobs.scheduled.count == 2 }

        let restored = await subject.undo()
        XCTAssertNil(restored)
        XCTAssertEqual(subject.snackbarState, .uncertain)
        XCTAssertEqual(subject.batchSummary?.unconfirmed, 0)
        XCTAssertEqual(subject.batchSummary?.uncertain, 2)
    }

    /// Undo in the window reached a Direct batch's jobs as their claim took them; the send failed before the
    /// server and the job waits to try again (scheduled, cancellable). The Undo still stops it, as for a single
    /// send: never "uncertain" while the core goes on to send it.
    func testABatchUndoOfAJobWaitingToRetryCancelsIt() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.cancelResults = [.alreadySending, .alreadySending]
        jobs.cancelResult = .cancelled
        jobs.outcomes = [.waiting(attempts: 1)]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        let drafts = [Self.batchDraft(1, to: "ada@example.com"), Self.batchDraft(2, to: "bob@example.com")]
        XCTAssertTrue(subject.schedule(drafts: drafts, restoring: snapshot))
        await waitUntil { jobs.scheduled.count == 2 }

        let undo = Task { await subject.undo() }
        await drive(sleeper) { jobs.cancelled.count == 4 }
        let restored = await undo.value
        XCTAssertEqual(restored, snapshot)
        XCTAssertNil(subject.snackbarState)
    }

    // MARK: P6-j2 follow-ups

    /// A read of the core's jobs that fails (the Mac service unreachable) keeps the job: it's read again, and its
    /// end still shows. Before, a failed read counted as gone and the user never heard how it ended.
    func testAJobTheCoreCouldNotReadIsReadAgainUntilItEnds() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.outcomes = [.waiting(attempts: 1)]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.snackbarState == .sendingLater }

        jobs.outcomes = [.unreadable]
        let reads = jobs.outcomeReads
        let awaiting1 = await subject.checkAwaitedDirectJobs()
        XCTAssertTrue(awaiting1, "an unread job is still awaited")
        XCTAssertEqual(jobs.outcomeReads, reads + 1)
        XCTAssertEqual(subject.snackbarState, .sendingLater)

        jobs.outcomes = [.notSent(.refused)]
        let awaiting2 = await subject.checkAwaitedDirectJobs()
        XCTAssertFalse(awaiting2)
        XCTAssertEqual(subject.snackbarState, .failed(snapshot: snapshot, reason: UndoSendDirectJobFailure.refused.reason))
    }

    /// An unread job at the window's end is one still waiting, never "uncertain": it shows "Not sent yet" and
    /// is followed.
    func testAJobUnreadAtTheWindowsEndShowsNotSentYet() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.outcomes = [.unreadable]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.snackbarState == .sendingLater }
        XCTAssertFalse(subject.hasUncertainSend)

        jobs.outcomes = [.sent(late: false)]
        subject.jobsChanged()
        await waitUntil { subject.snackbarState == .sent }
    }

    /// Undo whose cancel the core didn't answer ends uncertain, and the job is followed: its later failure
    /// replaces "uncertain" and reopens the draft, which may then be sent again.
    func testAnUncertainUndoIsFollowedToALaterFailure() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.cancelResult = .unknown
        jobs.outcomes = [.waiting(attempts: 0)]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await waitUntil { jobs.scheduled.count == 1 }
        let restored = await subject.undo()
        XCTAssertNil(restored)
        XCTAssertEqual(subject.snackbarState, .uncertain)

        let awaiting3 = await subject.checkAwaitedDirectJobs()
        XCTAssertTrue(awaiting3, "followed after the uncertain Undo")
        XCTAssertEqual(subject.snackbarState, .uncertain)

        jobs.outcomes = [.notSent(.sendFailed)]
        subject.jobsChanged()
        await waitUntil { subject.hasFailedSend }
        XCTAssertEqual(subject.snackbarState, .failed(snapshot: snapshot, reason: UndoSendDirectJobFailure.sendFailed.reason))
        XCTAssertEqual(subject.restoreFailedSend(), snapshot)
        XCTAssertTrue(subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot),
                      "surely not sent: no longer guarded as uncertain")
    }

    /// Undo reached the job as it ran; it waited to retry and the second cancel came too late too. Its later send
    /// shows as too late to undo, never a plain "Sent", and the reminder is set.
    func testAnUncertainUndoThatLaterSendsShowsTooLateToUndo() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.cancelResult = .alreadySending
        jobs.outcomes = [.waiting(attempts: 1)]
        let sleeper = NodeTestSleeper()
        var delivered: [DraftID] = []
        let subject = coordinator(jobs, sleeper: sleeper)
        subject.onDelivered = { delivered.append($0.id) }
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await waitUntil { jobs.scheduled.count == 1 }
        let undo = Task { await subject.undo() }
        await drive(sleeper) { jobs.cancelled.count == 2 }
        let restored = await undo.value
        XCTAssertNil(restored)
        XCTAssertEqual(subject.snackbarState, .uncertain)
        XCTAssertTrue(delivered.isEmpty)

        jobs.outcomes = [.sent(late: false)]
        subject.jobsChanged()
        await waitUntil { subject.snackbarState == .undoTooLate }
        XCTAssertEqual(delivered, [DraftID("drf_direct_send")])
        XCTAssertEqual(UndoSendToast.undoTooLateMessage, "Too late to undo. Sent.")
    }

    /// The followed job's end replaces only the "uncertain" its own Undo left: another outcome on screen waits.
    func testAFollowedJobsEndWaitsWhileAnotherSendShows() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.cancelResult = .unknown
        jobs.outcomes = [.waiting(attempts: 0)]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await waitUntil { jobs.scheduled.count == 1 }
        _ = await subject.undo()
        XCTAssertEqual(subject.snackbarState, .uncertain)

        // Another message is sent meanwhile: its window is on screen.
        jobs.cancelResult = .cancelled
        let other = Self.batchDraft(9, to: "cy@example.com")
        XCTAssertTrue(subject.schedule(draft: other, restoring: snapshot))
        jobs.outcomes = [.notSent(.sendFailed)]
        let awaiting4 = await subject.checkAwaitedDirectJobs()
        XCTAssertTrue(awaiting4)
        guard case .pending = subject.snackbarState else { return XCTFail("the new send's window stays") }
    }

    /// A Direct batch whose Undo the core didn't answer: each job is followed, and one's failure reopens only its
    /// recipient's message.
    func testABatchUncertainUndoIsFollowed() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.cancelResult = .unknown
        jobs.outcomesByJob = ["job-drf_batch_1": [.waiting(attempts: 0)], "job-drf_batch_2": [.waiting(attempts: 0)]]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let drafts = [Self.batchDraft(1, to: "ada@example.com"), Self.batchDraft(2, to: "bob@example.com")]
        XCTAssertTrue(subject.schedule(drafts: drafts, restoring: .directFixture()))
        await waitUntil { jobs.scheduled.count == 2 }
        _ = await subject.undo()
        XCTAssertEqual(subject.snackbarState, .uncertain)

        jobs.outcomesByJob["job-drf_batch_2"] = [.notSent(.refused)]
        subject.jobsChanged()
        await waitUntil { subject.hasFailedSend }
        XCTAssertNil(subject.batchSummary)
        let restored = subject.restoreFailedSend()
        XCTAssertEqual(restored?.to, "bob@example.com")
    }

    /// A job whose draft was deleted before the core sent it: no "Draft saved", since there is none.
    func testADeletedDraftsJobDoesNotClaimTheDraftWasSaved() async throws {
        let jobs = FakeUndoSendDirectJobs()
        jobs.outcomes = [.notSent(.draftMissing)]
        let sleeper = NodeTestSleeper()
        let subject = coordinator(jobs, sleeper: sleeper)
        let snapshot = ComposerRestoreSnapshot.directFixture()
        subject.schedule(draft: snapshot.directFixtureDraft, restoring: snapshot)
        await drive(sleeper) { subject.hasFailedSend }
        XCTAssertEqual(subject.snackbarState,
                       .failed(snapshot: snapshot, reason: "Not sent: the draft was deleted.", draftSaved: false))
        XCTAssertEqual(UndoSendDirectJobFailure(.draftMissing), .draftMissing)
        XCTAssertEqual(UndoSendToast.failedMessage(reason: UndoSendDirectJobFailure.draftMissing.reason, draftSaved: false),
                       "Not sent: the draft was deleted.")
        XCTAssertEqual(UndoSendToast.failedMessage(reason: nil, draftSaved: false), "Couldn’t send.")
        XCTAssertEqual(UndoSendToast.failedMessage(reason: nil), "Couldn’t send. Draft saved.")
    }

    /// "Not sent yet" is true whether the core tried and failed or hasn't run it yet (the iPhone busy).
    func testNotSentYetCopyHoldsWhetherOrNotTheCoreTried() {
        XCTAssertEqual(UndoSendToast.sendingLaterMessage, "Not sent yet. Plainpost will keep trying.")
        XCTAssertEqual(UndoSendBatchSummary(total: 3, sent: 0, later: 3).message(for: .sendingLater),
                       "3 aren’t sent yet. Plainpost will keep trying.")
    }

    // MARK: Helpers

    private static func batchDraft(_ index: Int, to recipient: String) -> Draft {
        Draft(id: DraftID("drf_batch_\(index)"), accountID: AccountID("acc_direct"),
              from: EmailAddress("me@example.com"), to: [EmailAddress(recipient)],
              cc: [], bcc: [], subject: "Direct send", bodyPlain: "Body", bodyMarkdown: "Body",
              createdBy: "test", aiGenerated: false, sourceThreadID: nil)
    }

    private func waitUntil(
        file: StaticString = #filePath, line: UInt = #line, _ condition: @escaping @MainActor () -> Bool
    ) async {
        for _ in 0..<500 {
            if condition() { return }
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(2))
        }
        XCTFail("Condition was not met.", file: file, line: line)
    }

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

    private func waitUntilSleepIsPending(in sleeper: NodeTestSleeper, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<500 {
            if await sleeper.hasPendingSleep { return }
            await Task.yield()
        }
        XCTFail("No sleep is pending.", file: file, line: line)
    }
}

@MainActor
final class FakeUndoSendDirectJobs: UndoSendDirectJobs {
    var source: Int64? = 1
    var result: (Draft) -> UndoSendNodeHandoffResult = { draft in
        .handedOff(UndoSendNodeJob(accountID: draft.accountID, jobID: "job-\(draft.id.rawValue)", draftID: draft.id,
                                   setsReminder: false))
    }
    var cancelResult: UndoSendNodeCancel = .cancelled
    /// Answered in order before `cancelResult`.
    var cancelResults: [UndoSendNodeCancel] = []
    /// Answered in order; the last repeats. `outcomesByJob` answers for its jobs first.
    var outcomes: [UndoSendDirectJobOutcome] = [.sent(late: false)]
    var outcomesByJob: [String: [UndoSendDirectJobOutcome]] = [:]
    var unfinished: [(job: UndoSendNodeJob, draft: Draft?)] = []
    private(set) var scheduled: [(draftID: DraftID, dueAt: Date, generation: Int64)] = []
    private(set) var cancelled: [String] = []
    private(set) var outcomeReads = 0

    func directSource(of draft: Draft) -> Int64? { source }

    func schedule(_ draft: Draft, dueAt: Date, sourceGeneration: Int64) async -> UndoSendNodeHandoffResult {
        scheduled.append((draft.id, dueAt, sourceGeneration))
        return result(draft)
    }

    func cancel(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel {
        cancelled.append(job.jobID)
        if !cancelResults.isEmpty { return cancelResults.removeFirst() }
        return cancelResult
    }

    func outcome(of job: UndoSendNodeJob) async -> UndoSendDirectJobOutcome {
        outcomeReads += 1
        if var queue = outcomesByJob[job.jobID], let first = queue.first {
            if queue.count > 1 { queue.removeFirst(); outcomesByJob[job.jobID] = queue }
            return first
        }
        let outcome = outcomes.first ?? .unknown
        if outcomes.count > 1 { outcomes.removeFirst() }
        return outcome
    }

    func unfinishedJobs() -> [(job: UndoSendNodeJob, draft: Draft?)] { unfinished }
}

private final class ValidationCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var calls = 0
    func count() { lock.withLock { calls += 1 } }
    var value: Int { lock.withLock { calls } }
}

private extension ComposerRestoreSnapshot {
    static func directFixture() -> Self {
        Self(to: "ada@example.com", cc: "", bcc: "", subject: "Direct send", bodyMarkdown: "Body",
             presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true)
    }

    var directFixtureDraft: Draft {
        Draft(id: DraftID("drf_direct_send"), accountID: AccountID("acc_direct"),
              from: EmailAddress("me@example.com"), to: [EmailAddress("ada@example.com")],
              cc: [], bcc: [], subject: subject, bodyPlain: "Body", bodyMarkdown: "Body",
              createdBy: "test", aiGenerated: false, sourceThreadID: nil)
    }
}
