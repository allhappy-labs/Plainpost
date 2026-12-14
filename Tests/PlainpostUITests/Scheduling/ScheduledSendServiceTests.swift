import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

@MainActor
final class ScheduledSendServiceTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let account = AccountID("acc_node")

    private func draft(followUpAt: Date? = nil, alerts: Bool? = nil, subject: String = "Plans") -> Draft {
        Draft(
            id: DraftID("drf_a"), accountID: account, from: EmailAddress("me@x.test"),
            to: [EmailAddress("Ada <ada@x.test>")], cc: [], bcc: [], subject: subject, bodyPlain: "Hi",
            createdBy: "local-user", aiGenerated: false, sourceThreadID: nil,
            followUpAt: followUpAt, followUpAlerts: alerts
        )
    }

    private func service(_ scheduling: FakeNodeSchedulingClient, _ uploader: FakeNodeDraftUploader,
                         held: FakeNodeHeldDraftReader = FakeNodeHeldDraftReader()) -> ScheduledSendService {
        var next = 0
        return ScheduledSendService(scheduling: scheduling, uploader: uploader, heldDrafts: held, now: { [now] in now }, makeID: {
            next += 1
            return "job-\(next)"
        })
    }

    /// A reminder after a send the Node refuses has had its time checked here, and the Node
    /// says no reason: never "Check the send and reminder times".
    func testARefusedReminderAfterASendSaysTheNodeRefusedIt() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.refuseSchedules(of: .followUp)
        do {
            _ = try await service(scheduling, FakeNodeDraftUploader()).scheduleFollowUp(after: draft(followUpAt: now.addingTimeInterval(86_400)))
            XCTFail("the Node refused the reminder")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .failed("Your own server refused it."))
            XCTAssertEqual(ScheduledSendService.reminderProblem(error), "Reminder not set: Your own server refused it.")
        }
    }

    /// The job is pinned to the content this device's save put on the Node (and the revision
    /// it is filed at), so the Node never sends another device's later save in its place, and
    /// its own revision moves (removing a replaced Drafts copy) never refuse it.
    func testScheduleAndHandOffPinTheSavedContent() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let digest = String(repeating: "A", count: 43)
        uploader.outcome = .confirmed(pin: NodeDraftPin(revision: "6", digest: digest))
        let receipt = try await service(scheduling, uploader).schedule(draft(), at: now.addingTimeInterval(3_600))
        let job = await scheduling.job(receipt.jobID)
        let scheduled = try XCTUnwrap(job)
        let payload = ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: scheduled.payload)
        XCTAssertEqual(payload?.draftDigest, digest)
        XCTAssertEqual(payload?.draftRevision, "6")
        XCTAssertTrue(String(decoding: scheduled.payload, as: UTF8.self).contains(#""draft_digest":"\#(digest)""#))

        let unpinned = try ScheduledMailPayloadCodec.encode(ScheduledSendService.sendPayload(for: draft()))
        XCTAssertFalse(String(decoding: unpinned, as: UTF8.self).contains("draft_digest"), "no pin, nothing written")
        XCTAssertFalse(String(decoding: unpinned, as: UTF8.self).contains("draft_revision"), "no pin, nothing written")
    }

    func testScheduleUploadsThenSchedulesWithTheDisplayPayload() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let receipt = try await service(scheduling, uploader).schedule(draft(), at: now.addingTimeInterval(3_600))
        XCTAssertEqual(uploader.uploaded.map(\.id), [DraftID("drf_a")])
        XCTAssertEqual(uploader.bases, [nil], "a first upload expects the Node's current revision")
        XCTAssertEqual(receipt.jobID, "job-1")
        XCTAssertNil(receipt.followUpJobID)
        let jobListed = await scheduling.job("job-1")
        let job = try XCTUnwrap(jobListed)
        XCTAssertEqual(job.kind, .scheduledSend)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: job.payload),
                       ScheduledSendPayload(draftID: "drf_a", to: ["Ada <ada@x.test>"], subject: "Plans"))
    }

    func testScheduleWithAReminderSchedulesBothOrNeither() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let sendAt = now.addingTimeInterval(3_600)
        let receipt = try await service(scheduling, uploader).schedule(draft(followUpAt: sendAt.addingTimeInterval(86_400), alerts: false), at: sendAt)
        let followUpListed = await scheduling.job(try XCTUnwrap(receipt.followUpJobID))
        let followUp = try XCTUnwrap(followUpListed)
        let payload = try XCTUnwrap(ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: followUp.payload))
        XCTAssertFalse(payload.sent)
        XCTAssertFalse(payload.alerts)

        do {
            _ = try await service(scheduling, uploader).schedule(draft(followUpAt: sendAt, alerts: true), at: sendAt)
            XCTFail("a reminder at or before the send time is refused")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .reminderBeforeSend)
            XCTAssertEqual(error.message, "Pick a reminder time after the send time.")
        }
        XCTAssertEqual(uploader.uploaded.count, 1, "refused before anything is uploaded")
    }

    /// To and Cc over the Node's 16 KiB scheduled-job limit: refused with a plain reason
    /// before the draft goes up, so the Node never holds a draft it then won't schedule.
    func testTooManyRecipientsIsRefusedBeforeTheDraftIsUploaded() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let crowded = Draft(
            id: DraftID("drf_a"), accountID: account, from: EmailAddress("me@x.test"),
            to: [EmailAddress("Ada <ada@x.test>")], cc: (0..<600).map { EmailAddress("recipient-number-\($0)@example.test") },
            bcc: [], subject: "Plans", bodyPlain: "Hi", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil
        )
        XCTAssertGreaterThan(try ScheduledMailPayloadCodec.encode(ScheduledSendPayload(draft: crowded)).count,
                             ScheduledMailPayloadCodec.maximumPayloadBytes)
        let subject = service(scheduling, uploader)

        do {
            _ = try await subject.schedule(crowded, at: now.addingTimeInterval(3_600))
            XCTFail("too many recipients")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .tooManyRecipients)
            XCTAssertEqual(error.message, "This message has too many recipients to send later.")
        }
        XCTAssertEqual(uploader.uploaded, [], "nothing uploaded")
        let job = await scheduling.job("job-1")
        XCTAssertNil(job)

        do {
            _ = try await subject.saveEdit(crowded, jobID: "job-9", base: NodeHeldDraft.saved(draft(), revision: "4"))
            XCTFail("an edit adding too many recipients is refused too")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .tooManyRecipients)
        }
        XCTAssertEqual(uploader.uploaded, [], "nothing uploaded")
    }

    /// A hosted Node over its daily cap refuses the schedule: Send Later says so, not "Check
    /// the send and reminder times", and nothing is scheduled.
    func testAScheduleOverTheSendingLimitSaysSo() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.limitSchedules(of: .scheduledSend)
        do {
            _ = try await service(scheduling, FakeNodeDraftUploader()).schedule(draft(), at: now.addingTimeInterval(3_600))
            XCTFail("the Node refused the schedule")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .failed("You’ve scheduled as many messages as Plainpost Sync allows today. Try again tomorrow."))
            XCTAssertEqual(error.message, PlainpostSyncCopy.schedulingLimitReached)
        }
        let job = await scheduling.job("job-1")
        XCTAssertNil(job)
    }

    func testAReminderTheNodeRefusesTakesTheSendBack() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let sendAt = now.addingTimeInterval(3_600)
        await scheduling.refuseSchedules(of: .followUp)
        let subject = service(scheduling, FakeNodeDraftUploader())
        do {
            _ = try await subject.schedule(draft(followUpAt: sendAt.addingTimeInterval(60), alerts: true), at: sendAt)
            XCTFail("both or neither")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .failed("Couldn't schedule this message. Check the send and reminder times."),
                           "a refusal, never \"unreachable\"")
        }
        let send = await scheduling.job("job-1")
        XCTAssertEqual(send?.state, "cancelled", "the send was taken back")

        // When the send can't be taken back either, it stays scheduled and the receipt says so.
        await scheduling.setCancelUnreachable(true)
        let receipt = try await subject.schedule(draft(followUpAt: sendAt.addingTimeInterval(60), alerts: true), at: sendAt)
        XCTAssertNil(receipt.followUpJobID)
        XCTAssertNotNil(receipt.reminderProblem)
        let kept = await scheduling.job(receipt.jobID)
        XCTAssertEqual(kept?.state, "scheduled")
    }

    func testAScheduleWhoseAnswerWasLostIsRetriedAsTheSameJob() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        await scheduling.loseTheNextScheduleAnswer()
        do {
            _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .scheduleUncertain) }

        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        XCTAssertEqual(receipt.jobID, "job-1", "the retry reuses the job ID, so the Node replays it")
        var stored = await scheduling.stored
        XCTAssertEqual(stored.count, 1, "one job, never two")

        // A retry at another time adopts the job the Node already took and moves it.
        await scheduling.loseTheNextScheduleAnswer()
        let other = Draft(id: DraftID("drf_b"), accountID: account, from: EmailAddress("me@x.test"), to: [EmailAddress("ada@x.test")],
                          cc: [], bcc: [], subject: "Other", bodyPlain: "Hi", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
        do {
            _ = try await subject.schedule(other, at: now.addingTimeInterval(60))
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .scheduleUncertain) }
        let moved = try await subject.schedule(other, at: now.addingTimeInterval(120))
        stored = await scheduling.stored
        XCTAssertEqual(stored.count, 2)
        XCTAssertEqual(stored[moved.jobID]?.job.dueAt, now.addingTimeInterval(120))
    }

    func testRefusesAPastTimeAndAnUnreachableNodeWithoutQueuing() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        do {
            _ = try await service(scheduling, uploader).schedule(draft(), at: now)
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error.message, "That time has passed. Pick another.") }
        uploader.outcome = .nodeUnreachable
        do {
            _ = try await service(scheduling, uploader).schedule(draft(), at: now.addingTimeInterval(60))
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error.message, "Your own server isn't reachable") }
        uploader.outcome = .confirmed(pin: nil)
        await scheduling.setUnreachable(true)
        do {
            _ = try await service(scheduling, uploader).schedule(draft(), at: now.addingTimeInterval(60))
            XCTFail()
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .scheduleUncertain, "the draft is on the Node; whether it is scheduled is unknown")
            XCTAssertEqual(error.message, "Your own server didn't answer. It may already be scheduled. Check Scheduled before sending it.")
        }
        let stored = await scheduling.stored
        XCTAssertTrue(stored.isEmpty, "nothing is queued while the Node is unreachable")
    }

    func testChangeTimeAndCancel() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        try await subject.changeTime(jobID: receipt.jobID, accountID: account, to: now.addingTimeInterval(7_200))
        var job = await scheduling.job(receipt.jobID)
        XCTAssertEqual(job?.dueAt, now.addingTimeInterval(7_200))
        try await subject.cancel(jobID: receipt.jobID, accountID: account)
        job = await scheduling.job(receipt.jobID)
        XCTAssertEqual(job?.state, "cancelled")
    }

    func testChangeTimePastThePendingReminderIsRefusedWithTheReason() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        let sendAt = now.addingTimeInterval(3_600)
        let receipt = try await subject.schedule(draft(followUpAt: sendAt.addingTimeInterval(600), alerts: true), at: sendAt)
        do {
            try await subject.changeTime(jobID: receipt.jobID, accountID: account, to: sendAt.addingTimeInterval(600))
            XCTFail("a send can't move past its reminder")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .sendAfterReminder)
            XCTAssertEqual(error.message, "Pick a send time before its reminder.")
        }
        let job = await scheduling.job(receipt.jobID)
        XCTAssertEqual(job?.dueAt, sendAt, "nothing changed")
    }

    func testSendNowCancelsTheJobFirstAndCarriesItsReminder() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        let sendAt = now.addingTimeInterval(3_600)
        let receipt = try await subject.schedule(draft(followUpAt: sendAt.addingTimeInterval(86_400), alerts: false), at: sendAt)
        let reminder = try await subject.releaseForSendNow(jobID: receipt.jobID, accountID: account, draftID: DraftID("drf_a"))
        XCTAssertEqual(reminder?.dueAt, sendAt.addingTimeInterval(86_400))
        XCTAssertEqual(reminder?.alerts, false)
        let job = await scheduling.job(receipt.jobID)
        XCTAssertEqual(job?.state, "cancelled", "the job is never left behind")

        // Once the send started, Send Now (and Cancel) say so.
        let second = try await subject.schedule(draft(), at: sendAt)
        await scheduling.setState(second.jobID, "running")
        do {
            _ = try await subject.releaseForSendNow(jobID: second.jobID, accountID: account, draftID: DraftID("drf_a"))
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .alreadySending) }
    }

    func testSaveEditWhileTheJobRunsSaysAlreadySending() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let subject = service(scheduling, uploader)
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        await scheduling.setState(receipt.jobID, "running")
        uploader.outcome = .failed("The draft changed on your server.")
        do {
            try await subject.saveEdit(draft(), jobID: receipt.jobID, base: NodeHeldDraft.saved(draft(), revision: "4"))
            XCTFail("a save during the send is refused")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .alreadySending)
            XCTAssertEqual(error.message, "Already sending")
        }
        // A save that the Node takes, but whose summary update finds the job running.
        uploader.outcome = .confirmed(pin: nil)
        do {
            try await subject.saveEdit(draft(), jobID: receipt.jobID, base: NodeHeldDraft.saved(draft(), revision: "4"))
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .alreadySending) }
    }

    func testEditsTheNodeRefusesMapAJobsStateTheSameWayCancelDoes() async throws {
        let expectations: [(state: String, error: ScheduledSendError)] = [
            ("cancelled", .noLongerScheduled), ("failed", .notSent), ("running", .alreadySending), ("done", .alreadySending),
        ]
        for (state, expected) in expectations {
            let scheduling = FakeNodeSchedulingClient()
            let uploader = FakeNodeDraftUploader()
            let subject = service(scheduling, uploader)
            let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
            await scheduling.setState(receipt.jobID, state)
            let base = try NodeHeldDraft.saved(draft(), revision: "4")

            // The upload is refused.
            uploader.outcome = .failed("The draft changed on your server.")
            do {
                try await subject.saveEdit(draft(), jobID: receipt.jobID, base: base)
                XCTFail("\(state): refused")
            } catch let error as ScheduledSendError { XCTAssertEqual(error, expected, "saveEdit upload, \(state)") }

            // The upload is taken, and the summary update is refused.
            uploader.outcome = .confirmed(pin: nil)
            do {
                try await subject.saveEdit(draft(), jobID: receipt.jobID, base: base)
                XCTFail("\(state): refused")
            } catch let error as ScheduledSendError { XCTAssertEqual(error, expected, "saveEdit update, \(state)") }

            // Change Time.
            do {
                try await subject.changeTime(jobID: receipt.jobID, accountID: account, to: now.addingTimeInterval(7_200))
                XCTFail("\(state): refused")
            } catch let error as ScheduledSendError { XCTAssertEqual(error, expected, "changeTime, \(state)") }
        }
    }

    func testSaveEditFromAStaleRevisionSaysItChangedOnAnotherDevice() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let held = FakeNodeHeldDraftReader()
        let subject = ScheduledSendService(scheduling: scheduling, uploader: uploader, heldDrafts: held, now: { [now] in now })
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        let readAt6 = try NodeHeldDraft.saved(draft(), revision: "6")
        // The iPad saved new content at revision 8 after this device read revision 6.
        let theirs = draft(subject: "iPad's plans")
        uploader.nodeRevision = "8"
        try await held.hold(theirs, revision: "8")
        do {
            try await subject.saveEdit(draft(), jobID: receipt.jobID, base: readAt6)
            XCTFail("a stale edit is refused")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .changedElsewhere)
            XCTAssertEqual(error.message, "This message was changed on another device")
        }
        XCTAssertEqual(uploader.bases, [nil, "6"], "the first upload, then the save at the revision the edit started from")
        let next = try await subject.saveEdit(draft(), jobID: receipt.jobID, base: try NodeHeldDraft.saved(theirs, revision: "8"))
        XCTAssertEqual(uploader.bases.last, "8")
        XCTAssertEqual(next.revision, "10", "taken, then filed")
    }

    func testSaveEditRetriesWhenOnlyTheNodesFilingMovedTheRevision() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let held = FakeNodeHeldDraftReader()
        let subject = ScheduledSendService(scheduling: scheduling, uploader: uploader, heldDrafts: held, now: { [now] in now })
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        // Read at 6 while the Node was still filing it; filing moved it to 7, same content.
        uploader.nodeRevision = "7"
        try await held.hold(draft(), revision: "7")
        let edited = draft(subject: "New plans")
        let next = try await subject.saveEdit(edited, jobID: receipt.jobID, base: try NodeHeldDraft.saved(draft(), revision: "6"))
        XCTAssertEqual(next.revision, "9")
        XCTAssertEqual(uploader.bases, [nil, "6", "7"], "not reported as another device's change")
    }

    /// The Node took this edit, but the answer said otherwise (or was lost): it is this
    /// device's own save, not another device's.
    func testAnEditThatLandedIsConfirmedNotReportedAsAnotherDevicesChange() async throws {
        final class LandingButFailingUploader: NodeDraftUploading, @unchecked Sendable {
            let held: FakeNodeHeldDraftReader
            init(held: FakeNodeHeldDraftReader) { self.held = held }
            func upload(_ draft: Draft, baseRevision: String?) async throws -> NodeDraftUploadOutcome {
                guard let baseRevision else { return .confirmed(pin: nil) }
                try await held.hold(draft, revision: String(UInt64(baseRevision)! + 2))
                return .failed("Your server didn't confirm the draft. Try again.")
            }
        }
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = ScheduledSendService(scheduling: scheduling, uploader: LandingButFailingUploader(held: held),
                                           heldDrafts: held, now: { [now] in now })
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        let edited = draft(subject: "New plans")
        let next = try await subject.saveEdit(edited, jobID: receipt.jobID, base: try NodeHeldDraft.saved(draft(), revision: "6"))
        XCTAssertEqual(next.revision, "8", "the next save expects what the Node holds")
        let jobListed = await scheduling.job(receipt.jobID)
        let job = try XCTUnwrap(jobListed)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: job.payload)?.subject, "New plans",
                       "the summary update still runs")
    }

    func testACancelRetriedAfterALostAnswerSucceeds() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        await scheduling.loseTheNextCancelAnswer()
        do {
            try await subject.cancel(jobID: receipt.jobID, accountID: account)
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .nodeUnreachable) }
        try await subject.cancel(jobID: receipt.jobID, accountID: account) // already cancelled: success

        let failed = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        await scheduling.setState(failed.jobID, "failed")
        do {
            try await subject.cancel(jobID: failed.jobID, accountID: account)
            XCTFail()
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .notSent)
            XCTAssertEqual(error.message, "Not sent. The message is back in Drafts.")
        }
        let done = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        await scheduling.setState(done.jobID, "done")
        do {
            try await subject.cancel(jobID: done.jobID, accountID: account)
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .alreadySending) }
    }

    func testARetryAfterARestartAdoptsTheJobTheNodeAlreadyHas() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let sendAt = now.addingTimeInterval(3_600)
        await scheduling.loseTheNextScheduleAnswer()
        do {
            _ = try await service(scheduling, FakeNodeDraftUploader()).schedule(draft(), at: sendAt)
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .scheduleUncertain) }
        // After a restart a new service picks new job IDs; the Node refuses a second job for
        // the draft, and the retry adopts the first.
        var next = 100
        let restarted = ScheduledSendService(scheduling: scheduling, uploader: FakeNodeDraftUploader(), now: { [now] in now },
                                             makeID: { next += 1; return "job-\(next)" })
        await scheduling.refuseASecondJobForADraft()
        let receipt = try await restarted.schedule(draft(followUpAt: sendAt.addingTimeInterval(600), alerts: true),
                                                   at: sendAt.addingTimeInterval(60))
        XCTAssertEqual(receipt.jobID, "job-1", "the job the Node already has")
        let stored = await scheduling.stored
        XCTAssertEqual(stored["job-1"]?.job.dueAt, sendAt.addingTimeInterval(60), "moved to the retry's time")
        XCTAssertEqual(stored.values.filter { $0.job.kind == .scheduledSend }.count, 1, "never two")
        let reminder = try await restarted.reminder(for: DraftID("drf_a"), accountID: account)
        XCTAssertEqual(reminder?.dueAt, sendAt.addingTimeInterval(600), "and its reminder is set")
        XCTAssertEqual(receipt.followUpJobID, reminder?.jobID)
    }

    func testAReminderWhoseAnswerWasLostMayBeSet() async throws {
        XCTAssertEqual(ScheduledSendService.reminderProblem(ScheduledSendError.nodeUnreachable),
                       "The reminder may not be set: Your own server isn't reachable")
        XCTAssertEqual(ScheduledSendService.reminderProblem(ScheduledSendError.timeHasPassed),
                       "Reminder not set: That time has passed. Pick another.")
    }

    func testSaveEditUpdatesTheSummary() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        let edited = Draft(
            id: DraftID("drf_a"), accountID: account, from: EmailAddress("me@x.test"),
            to: [EmailAddress("grace@x.test")], cc: [], bcc: [], subject: "New plans", bodyPlain: "Hi",
            createdBy: "local-user", aiGenerated: false, sourceThreadID: nil
        )
        try await subject.saveEdit(edited, jobID: receipt.jobID, base: NodeHeldDraft.saved(draft(), revision: "4"))
        let jobListed = await scheduling.job(receipt.jobID)
        let job = try XCTUnwrap(jobListed)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: job.payload)?.subject, "New plans")
    }

    func testSetReminderMovesAddsAndRemovesTheScheduledMessagesReminder() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        let sendAt = now.addingTimeInterval(3_600)
        _ = try await subject.schedule(draft(), at: sendAt)
        try await subject.setReminder(for: draft(), sendAt: sendAt, followUpAt: sendAt.addingTimeInterval(600), alerts: true)
        var reminder = try await subject.reminder(for: DraftID("drf_a"), accountID: account)
        XCTAssertEqual(reminder?.dueAt, sendAt.addingTimeInterval(600))
        try await subject.setReminder(for: draft(), sendAt: sendAt, followUpAt: sendAt.addingTimeInterval(900), alerts: false)
        reminder = try await subject.reminder(for: DraftID("drf_a"), accountID: account)
        XCTAssertEqual(reminder?.dueAt, sendAt.addingTimeInterval(900))
        XCTAssertEqual(reminder?.alerts, false)
        do {
            try await subject.setReminder(for: draft(), sendAt: sendAt, followUpAt: sendAt, alerts: true)
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .reminderBeforeSend) }
        try await subject.setReminder(for: draft(), sendAt: sendAt, followUpAt: nil, alerts: true)
        reminder = try await subject.reminder(for: DraftID("drf_a"), accountID: account)
        XCTAssertNil(reminder)
    }

    /// Schedules a send at `sendAt` with a reminder at `reminderAt`, then moves both, against
    /// a fake that checks each change against the other job's committed time, as the Node does.
    private func moveBoth(from sendAt: Date, _ reminderAt: Date, to newSend: Date, _ newReminder: Date) async throws
        -> (send: Date?, reminder: Date?, calls: [String]) {
        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        let receipt = try await subject.schedule(draft(followUpAt: reminderAt, alerts: true), at: sendAt)
        try await subject.reschedule(jobID: receipt.jobID, draft: draft(), sendAt: newSend, followUpAt: newReminder, alerts: true)
        let send = await scheduling.job(receipt.jobID)?.dueAt
        let reminder = try await subject.reminder(for: DraftID("drf_a"), accountID: account)?.dueAt
        let calls = await scheduling.calls.filter { $0.hasPrefix("update") }
        return (send, reminder, calls)
    }

    func testMovingBothLaterUpdatesTheReminderFirst() async throws {
        let hour: TimeInterval = 3_600
        let moved = try await moveBoth(from: now + hour, now + 2 * hour, to: now + 3 * hour, now + 4 * hour)
        XCTAssertEqual(moved.send, now + 3 * hour)
        XCTAssertEqual(moved.reminder, now + 4 * hour)
        XCTAssertEqual(moved.calls, ["update job-2", "update job-1"], "reminder, then send")
    }

    func testMovingBothEarlierUpdatesTheSendFirst() async throws {
        let hour: TimeInterval = 3_600
        let moved = try await moveBoth(from: now + 3 * hour, now + 4 * hour, to: now + hour, now + 2 * hour)
        XCTAssertEqual(moved.send, now + hour)
        XCTAssertEqual(moved.reminder, now + 2 * hour)
        XCTAssertEqual(moved.calls, ["update job-1", "update job-2"], "send, then reminder")
    }

    func testSendEarlierAndReminderLaterPasses() async throws {
        let hour: TimeInterval = 3_600
        let moved = try await moveBoth(from: now + 2 * hour, now + 3 * hour, to: now + hour, now + 4 * hour)
        XCTAssertEqual(moved.send, now + hour)
        XCTAssertEqual(moved.reminder, now + 4 * hour)
    }

    func testSendLaterAndReminderEarlierPassesWhenValidAndIsRefusedHereWhenNot() async throws {
        let hour: TimeInterval = 3_600
        let moved = try await moveBoth(from: now + hour, now + 5 * hour, to: now + 2 * hour, now + 3 * hour)
        XCTAssertEqual(moved.send, now + 2 * hour)
        XCTAssertEqual(moved.reminder, now + 3 * hour)

        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        let receipt = try await subject.schedule(draft(followUpAt: now + 5 * hour, alerts: true), at: now + hour)
        do {
            try await subject.reschedule(jobID: receipt.jobID, draft: draft(), sendAt: now + 4 * hour, followUpAt: now + 3 * hour, alerts: true)
            XCTFail("a reminder before the send is refused")
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .reminderBeforeSend) }
        let updates = await scheduling.calls.filter { $0.hasPrefix("update") }
        XCTAssertTrue(updates.isEmpty, "refused before anything changed")
    }

    func testFollowUpAfterAnImmediateSendIsMarkedSent() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = service(scheduling, FakeNodeDraftUploader())
        let jobID = try await subject.scheduleFollowUp(after: draft(followUpAt: now.addingTimeInterval(86_400), alerts: true))
        let jobListed = await scheduling.job(try XCTUnwrap(jobID))
        let job = try XCTUnwrap(jobListed)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: job.payload)?.sent, true)
        let none = try await subject.scheduleFollowUp(after: draft())
        XCTAssertNil(none, "no reminder chosen, nothing scheduled")
    }

    func testACancelledReadIsRethrownNotReportedAsUnreachable() async throws {
        struct CancellingReader: NodeHeldDraftReading {
            func heldDraft(_ draftID: DraftID, accountID: AccountID) async throws -> NodeHeldDraft { throw CancellationError() }
        }
        let subject = ScheduledSendService(scheduling: FakeNodeSchedulingClient(), uploader: FakeNodeDraftUploader(),
                                           heldDrafts: CancellingReader(), now: { [now] in now })
        do {
            _ = try await subject.heldDraft(DraftID("drf_a"), accountID: account)
            XCTFail()
        } catch {
            XCTAssertTrue(error is CancellationError, "\(error)")
        }
    }
}
