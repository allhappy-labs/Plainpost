import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// The Sync Node side of Undo Send (`ScheduledMailModel` as `UndoSendNodeHandoff`): the
/// message becomes a scheduled send due when the Undo window ends, and this device's copy is
/// held out of Drafts until the Node says how it ended.
@MainActor
final class UndoSendNodeHandoffTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let node = AccountID("acc_node")
    private let direct = AccountID("acc_direct")
    private var localStore: [DraftID: Draft] = [:]
    private var discarded: [DraftID] = []
    private var followUpAvailable = true
    private var sendLater: SyncNodeFeatureAvailability = .available

    private func draft(followUpAt: Date? = nil) -> Draft {
        Draft(id: DraftID("drf_a"), accountID: node, from: EmailAddress("me@x.test"), to: [EmailAddress("Ada <ada@x.test>")],
              cc: [], bcc: [], subject: "Plans", bodyPlain: "Hi", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil,
              followUpAt: followUpAt, followUpAlerts: followUpAt == nil ? nil : true)
    }

    private func model(_ scheduling: FakeNodeSchedulingClient, uploader: any NodeDraftUploading = FakeNodeDraftUploader()) -> ScheduledMailModel {
        let ids = IDSequence()
        let service = ScheduledSendService(scheduling: scheduling, uploader: uploader, heldDrafts: FakeNodeHeldDraftReader(),
                                           now: { [now] in now }, makeID: { ids.next() })
        let gate = PerAccountFeatureGate { [unowned self] feature, account in
            guard account == self.node else { return .hidden }
            switch feature {
            case .followUp: return self.followUpAvailable ? .available : .unavailable(reason: "Your own server isn't reachable")
            default: return self.sendLater
            }
        }
        localStore[DraftID("drf_a")] = draft()
        return ScheduledMailModel(
            service: service, gate: gate, accounts: { [node, direct] in [node, direct] },
            localDrafts: HeldLocalDrafts(
                draft: { [unowned self] in self.localStore[$0] },
                held: { [unowned self] in self.localStore.values.filter { $0.scheduledSendAt != nil } },
                save: { [unowned self] in self.localStore[$0.id] = $0 },
                discard: { [unowned self] in self.discarded.append($0.id); self.localStore[$0.id] = nil },
                snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }
            ),
            sentMessageID: { _, _ in nil }, now: { [now] in now }
        )
    }

    private var due: Date { now.addingTimeInterval(10) }

    func testOnlyAnAccountFollowingAReachableNodeHandsItsSendOff() throws {
        let subject = model(FakeNodeSchedulingClient())
        XCTAssertTrue(subject.takesSend(of: draft()))
        sendLater = .unavailable(reason: "Your own server isn't reachable")
        XCTAssertFalse(subject.takesSend(of: draft()), "an account in fallback sends from the app")
        sendLater = .hidden
        XCTAssertFalse(subject.takesSend(of: draft()))
    }

    func testHandOffSchedulesAnUndoSendJobDueAtTheWindowsEndAndHoldsTheCopy() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let subject = model(scheduling, uploader: uploader)

        let result = await subject.handOff(draft(), dueAt: due)
        guard case let .handedOff(job) = result else { return XCTFail("\(result)") }
        XCTAssertEqual(job.draftID, DraftID("drf_a"))
        XCTAssertEqual(uploader.uploaded.map(\.id), [DraftID("drf_a")], "the draft is on the Node first")
        let stored = await scheduling.job(job.jobID)
        XCTAssertEqual(stored?.kind, .scheduledSend)
        XCTAssertEqual(stored?.dueAt, due)
        let payload = try XCTUnwrap(stored.flatMap { ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: $0.payload) })
        XCTAssertTrue(payload.undoSend, "the Node leaves out its on-time sent push")
        XCTAssertEqual(payload.draftID, "drf_a")
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, due, "out of Drafts while the Node holds it")
    }

    func testAReminderGoesWithTheJobWhenRemindersAreAvailable() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let remindAt = now.addingTimeInterval(86_400)
        guard case let .handedOff(job) = await subject.handOff(draft(followUpAt: remindAt), dueAt: due) else { return XCTFail() }
        XCTAssertTrue(job.setsReminder)
        let reminders = try await scheduling.jobs(kind: .followUp, accountID: node)
        XCTAssertEqual(reminders.map(\.dueAt), [remindAt])

        followUpAvailable = false
        let other = model(FakeNodeSchedulingClient())
        guard case let .handedOff(plain) = await other.handOff(draft(followUpAt: remindAt), dueAt: due) else { return XCTFail() }
        XCTAssertFalse(plain.setsReminder)
    }

    func testADraftTheNodeDidNotTakeIsLeftToTheApp() async throws {
        let uploader = FakeNodeDraftUploader()
        uploader.outcome = .nodeUnreachable
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling, uploader: uploader)
        let answer1 = await subject.handOff(draft(), dueAt: due)
        XCTAssertEqual(answer1, .notTaken)
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "the copy is an ordinary draft again")
        let jobs = try await scheduling.jobs(kind: .scheduledSend, accountID: node)
        XCTAssertTrue(jobs.isEmpty)
    }

    func testAScheduleTheNodeRefusedIsLeftToTheApp() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.refuseSchedules(of: .scheduledSend)
        let subject = model(scheduling)
        let answer2 = await subject.handOff(draft(), dueAt: due)
        XCTAssertEqual(answer2, .notTaken)
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
    }

    func testAWindowAlreadyOverIsLeftToTheApp() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let answer3 = await subject.handOff(draft(), dueAt: now)
        XCTAssertEqual(answer3, .notTaken)
        let calls = await scheduling.calls
        XCTAssertTrue(calls.isEmpty)
    }

    /// The schedule's answer was lost: the same operation again replays it, so there is one job.
    func testALostScheduleAnswerIsReplayedIntoOneJob() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.loseTheNextScheduleAnswer()
        let subject = model(scheduling)
        guard case .handedOff = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
        let jobs = try await scheduling.jobs(kind: .scheduledSend, accountID: node)
        XCTAssertEqual(jobs.count, 1)
    }

    /// The first schedule landed but its answer was lost, and the retry had to be signed again,
    /// which the Node refuses (409 for the key with other bytes). The job exists: it is handed
    /// off, never left to the app as well.
    func testARefusedRetryOfALostScheduleFindsTheJob() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.loseTheNextScheduleAnswer()
        await scheduling.refuseReplays()
        let subject = model(scheduling)
        let result = await subject.handOff(draft(), dueAt: due)
        guard case let .handedOff(job) = result else { return XCTFail("\(result)") }
        let stored = await scheduling.job(job.jobID)
        XCTAssertEqual(stored?.state, "scheduled")
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, due)
    }

    func testARefusedRetryOfALostScheduleIsUncertainWhenTheListingCantBeRead() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.loseTheNextScheduleAnswer()
        await scheduling.refuseReplays()
        await scheduling.setListingUnreachable(true)
        let subject = model(scheduling)
        guard case .uncertain = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
    }

    /// The account fell back to its provider between the upload and the schedule: nothing was
    /// sent to the Node, so the app sends it itself (through the fallback), as before.
    func testAnAccountThatFellBackBeforeTheScheduleIsLeftToTheApp() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = HookedUploader { [unowned self] in self.sendLater = .unavailable(reason: "Your own server isn't reachable") }
        let subject = model(scheduling, uploader: uploader)
        let result = await subject.handOff(draft(), dueAt: due)
        XCTAssertEqual(result, .notTaken)
        let calls = await scheduling.calls
        XCTAssertTrue(calls.isEmpty, "no schedule went to the Node")
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
    }

    /// No answer at all after the draft went up: the job may exist, so the app must never send
    /// it too. The copy stays held, for the Scheduled mailbox to settle.
    func testAScheduleWithNoAnswerIsUncertain() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let subject = model(scheduling, uploader: uploader)
        await scheduling.setUnreachable(true)
        guard case let .uncertain(job) = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
        XCTAssertEqual(job.draftID, DraftID("drf_a"))
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, due)
    }

    func testCancelReturnsTheCopyToDrafts() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        guard case let .handedOff(job) = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
        let answer4 = await subject.cancel(job)
        XCTAssertEqual(answer4, .cancelled)
        let stored = await scheduling.job(job.jobID)
        XCTAssertEqual(stored?.state, "cancelled")
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
    }

    func testCancelOfAJobAlreadySendingSaysSoAndKeepsTheCopyHeld() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        guard case let .handedOff(job) = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
        await scheduling.setState(job.jobID, "running")
        let answer5 = await subject.cancel(job)
        XCTAssertEqual(answer5, .alreadySending)
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, due)
    }

    func testCancelWithNoAnswerIsUnknown() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        guard case let .handedOff(job) = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
        await scheduling.setCancelUnreachable(true)
        await scheduling.setUnreachable(false)
        let answer6 = await subject.cancel(job)
        XCTAssertEqual(answer6, .unknown)
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, due)
    }

    /// Undo of a job that failed in a way that may have sent it (the connection dropped after
    /// DATA): not "not sent", so the composer doesn't come back as if nothing went.
    func testCancelOfAJobThatFailedAndMayHaveGoneSaysSo() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        guard case let .handedOff(job) = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
        await scheduling.setState(job.jobID, "failed", lastError: "It may have been sent. Check Sent before sending it again.")
        let uncertain = await subject.cancel(job)
        XCTAssertEqual(uncertain, .mayHaveBeenSent)

        await scheduling.setState(job.jobID, "failed", lastError: "A recipient's address was refused.")
        let refused = await subject.cancel(job)
        XCTAssertEqual(refused, .notSent)
    }

    /// An Undo Send done while the app wasn't following it (a relaunch mid-window, or it was
    /// still queued when the snackbar stopped): its reminder is set once the Node lists it
    /// done, unless the Node already has one for it.
    func testAReloadSetsTheReminderOfAnUndoSendThatFinishedUnwatched() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let remindAt = now.addingTimeInterval(86_400)
        followUpAvailable = false
        guard case let .handedOff(job) = await subject.handOff(draft(followUpAt: remindAt), dueAt: due) else { return XCTFail() }
        XCTAssertFalse(job.setsReminder)
        followUpAvailable = true
        await scheduling.setState(job.jobID, "done")
        await subject.reload()
        XCTAssertEqual(discarded, [DraftID("drf_a")])
        let reminders = try await scheduling.jobs(kind: .followUp, accountID: node)
        XCTAssertEqual(reminders.map(\.dueAt), [remindAt])
        let payload = reminders.first.flatMap { ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: $0.payload) }
        XCTAssertEqual(payload?.sent, true)
    }

    func testAReloadLeavesTheReminderThatWentWithTheJob() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let remindAt = now.addingTimeInterval(86_400)
        guard case let .handedOff(job) = await subject.handOff(draft(followUpAt: remindAt), dueAt: due) else { return XCTFail() }
        XCTAssertTrue(job.setsReminder)
        await scheduling.setState(job.jobID, "done")
        await subject.reload()
        let reminders = try await scheduling.jobs(kind: .followUp, accountID: node)
        XCTAssertEqual(reminders.count, 1)
    }

    /// An uncertain hand-off's job the Node doesn't list was never made: nothing will send it.
    func testCancelOfAnUncertainJobTheNodeNeverMadeIsNotSent() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let job = UndoSendNodeJob(accountID: node, jobID: "never-made", draftID: DraftID("drf_a"), setsReminder: false)
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: due, followUpAt: nil, followUpAlerts: nil)
        let answer7 = await subject.cancel(job)
        XCTAssertEqual(answer7, .notSent)
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
    }

    func testStateFollowsTheJobAndSettlesTheCopy() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        guard case let .handedOff(job) = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
        let answer8 = await subject.state(of: job)
        XCTAssertEqual(answer8, .waiting)
        await scheduling.setState(job.jobID, "running")
        let answer9 = await subject.state(of: job)
        XCTAssertEqual(answer9, .waiting)
        await scheduling.setState(job.jobID, "done")
        let answer10 = await subject.state(of: job)
        XCTAssertEqual(answer10, .sent)
        XCTAssertEqual(discarded, [DraftID("drf_a")], "a sent message's copy goes")
    }

    func testAFailedJobIsNotSentUnlessItMayHaveGone() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        guard case let .handedOff(job) = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
        await scheduling.setState(job.jobID, "failed", lastError: "A recipient's address was refused.")
        let answer11 = await subject.state(of: job)
        XCTAssertEqual(answer11, .notSent)
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "back in Drafts")

        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: due, followUpAt: nil, followUpAlerts: nil)
        await scheduling.setState(job.jobID, "failed", lastError: "It may have been sent. Check Sent before sending it again.")
        let answer12 = await subject.state(of: job)
        XCTAssertEqual(answer12, .uncertain)
        await scheduling.setState(job.jobID, "failed", lastError: "lease expired after the last attempt")
        let answer13 = await subject.state(of: job)
        XCTAssertEqual(answer13, .uncertain, "an internal reason proves nothing")
        await scheduling.setState(job.jobID, "cancelled")
        let answer14 = await subject.state(of: job)
        XCTAssertEqual(answer14, .notSent, "cancelled elsewhere, in Scheduled")
    }

    func testStateWithNoAnswerIsUnknown() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        guard case let .handedOff(job) = await subject.handOff(draft(), dueAt: due) else { return XCTFail() }
        await scheduling.setUnreachable(true)
        let answer15 = await subject.state(of: job)
        XCTAssertEqual(answer15, .unknown)
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, due)
    }

    /// A Scheduled reload while the hand-off is on its way finds the held copy with no job
    /// yet: it leaves it held instead of returning it to Drafts.
    func testAReloadDuringTheHandOffLeavesTheCopyHeld() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = BlockingUploader()
        let ids = IDSequence()
        let service = ScheduledSendService(scheduling: scheduling, uploader: uploader, heldDrafts: FakeNodeHeldDraftReader(),
                                           now: { [now] in now }, makeID: { ids.next() })
        localStore[DraftID("drf_a")] = draft()
        let subject = ScheduledMailModel(
            service: service, gate: PerAccountFeatureGate { [node] _, account in account == node ? .available : .hidden },
            accounts: { [node] in [node] },
            localDrafts: HeldLocalDrafts(
                draft: { [unowned self] in self.localStore[$0] },
                held: { [unowned self] in self.localStore.values.filter { $0.scheduledSendAt != nil } },
                save: { [unowned self] in self.localStore[$0.id] = $0 },
                discard: { [unowned self] in self.discarded.append($0.id); self.localStore[$0.id] = nil },
                snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }
            ),
            sentMessageID: { _, _ in nil }, now: { [now] in now })
        let handOff = Task { await subject.handOff(draft(), dueAt: due) }
        await uploader.waitUntilUploading()
        await subject.reload()
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, due)
        XCTAssertNil(subject.notice)
        await uploader.release()
        guard case .handedOff = await handOff.value else { return XCTFail() }
    }
}

private final class IDSequence: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    func next() -> String { lock.withLock { count += 1; return "id-\(count)" } }
}

private final class HookedUploader: NodeDraftUploading, @unchecked Sendable {
    private let hook: @MainActor () -> Void
    init(_ hook: @escaping @MainActor () -> Void) { self.hook = hook }
    func upload(_ draft: Draft, baseRevision: String?) async throws -> NodeDraftUploadOutcome {
        await hook()
        return .confirmed(pin: nil)
    }
}

private actor BlockingUploader: NodeDraftUploading {
    private var waiting: CheckedContinuation<Void, Never>?
    private var started = false

    func upload(_ draft: Draft, baseRevision: String?) async throws -> NodeDraftUploadOutcome {
        started = true
        await withCheckedContinuation { waiting = $0 }
        return .confirmed(pin: nil)
    }

    func waitUntilUploading() async {
        while !started { await Task.yield() }
    }

    func release() {
        waiting?.resume()
        waiting = nil
    }
}
