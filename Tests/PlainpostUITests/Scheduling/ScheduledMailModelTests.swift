import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

@MainActor
final class ScheduledMailModelTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let node = AccountID("acc_node")
    private let direct = AccountID("acc_direct")
    private var localStore: [DraftID: Draft] = [:]
    private var discarded: [DraftID] = []

    private func draft(_ id: String = "drf_a") -> Draft {
        Draft(id: DraftID(id), accountID: node, from: EmailAddress("me@x.test"), to: [EmailAddress("Ada <ada@x.test>")],
              cc: [], bcc: [], subject: "Plans", bodyPlain: "Hi", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
    }

    private func model(_ scheduling: FakeNodeSchedulingClient, uploader: FakeNodeDraftUploader = FakeNodeDraftUploader(),
                       held: FakeNodeHeldDraftReader = FakeNodeHeldDraftReader(),
                       sent: MessageID? = MessageID("msg_sent"),
                       gate: (any SyncNodeFeatureGating)? = nil) -> ScheduledMailModel {
        let service = ScheduledSendService(scheduling: scheduling, uploader: uploader, heldDrafts: held, now: { [now] in now })
        let gate = gate ?? PerAccountFeatureGate { [node] _, account in account == node ? .available : .hidden }
        return ScheduledMailModel(
            service: service, gate: gate, accounts: { [node, direct] in [node, direct] },
            localDrafts: HeldLocalDrafts(
                draft: { [unowned self] in self.localStore[$0] },
                held: { [unowned self] in self.localStore.values.filter { $0.scheduledSendAt != nil } },
                save: { [unowned self] in self.localStore[$0.id] = $0 },
                discard: { [unowned self] in self.discarded.append($0.id); self.localStore[$0.id] = nil },
                snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }
            ),
            sentMessageID: { _, _ in sent },
            now: { [now] in now }, calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_GB")
        )
    }

    func testScheduleMarksTheLocalDraftHeldAndShowsTheUndoToast() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        localStore[DraftID("drf_a")] = draft()
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, receipt.dueAt, "the local copy leaves Drafts")
        XCTAssertTrue(subject.notice?.title.hasPrefix("Scheduled for ") == true, subject.notice?.title ?? "")
        XCTAssertEqual(subject.notice?.undo, .cancelScheduledSend(receipt))
        XCTAssertEqual(subject.scheduled.map(\.jobID), [receipt.jobID])

        await subject.undo(try XCTUnwrap(subject.notice))
        let job = await scheduling.job(receipt.jobID)
        XCTAssertEqual(job?.state, "cancelled")
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "Undo returns the draft to Drafts")
        XCTAssertTrue(subject.scheduled.isEmpty)
    }

    func testReloadListsScheduledAndRunningAndReconcilesFinishedJobs() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        for id in ["drf_a", "drf_b", "drf_c"] {
            localStore[DraftID(id)] = draft(id).scheduling(sendAt: now.addingTimeInterval(60), followUpAt: nil, followUpAlerts: nil)
            try await scheduling.schedule(jobID: "job-\(id)", kind: .scheduledSend, dueAt: now.addingTimeInterval(60),
                                          payload: ScheduledMailPayloadCodec.encode(ScheduledSendPayload(draft: draft(id))), accountID: node)
        }
        await scheduling.setState("job-drf_b", "done")
        await scheduling.setState("job-drf_c", "failed", lastError: "Refused")
        await subject.reload()
        XCTAssertEqual(subject.scheduled.map(\.draftID), [DraftID("drf_a")])
        XCTAssertEqual(subject.scheduled.first?.recipients, "Ada")
        XCTAssertEqual(subject.scheduled.first?.canEdit, true, "a scheduled job is editable from any device")
        XCTAssertEqual(discarded, [DraftID("drf_b")], "a sent message's local copy goes")
        XCTAssertNil(localStore[DraftID("drf_c")]?.scheduledSendAt, "a failed send is back in Drafts")
        XCTAssertEqual(subject.notice?.title, "A scheduled message went back to Drafts.")
    }

    func testAJobThatVanishesWhileSendingSaysTheMessageMayHaveBeenSent() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: now.addingTimeInterval(60), followUpAt: nil, followUpAlerts: nil)
        try await scheduling.schedule(jobID: "job-a", kind: .scheduledSend, dueAt: now.addingTimeInterval(60),
                                      payload: ScheduledMailPayloadCodec.encode(ScheduledSendPayload(draft: draft())), accountID: node)
        await scheduling.setState("job-a", "running")
        await subject.reload()
        XCTAssertEqual(subject.scheduled.first?.isSending, true)

        await scheduling.remove("job-a") // the account's jobs were removed mid-send
        await subject.reload()
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "back in Drafts")
        XCTAssertEqual(subject.notice?.title,
                       "A scheduled message went back to Drafts. It may already have been sent. Check Sent before sending it again.",
                       "it must not imply that nothing went out")
    }

    func testAJobThatVanishesBeforeItsTimeJustReturnsToDrafts() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: now.addingTimeInterval(3_600), followUpAt: nil, followUpAlerts: nil)
        await subject.reload()
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
        XCTAssertEqual(subject.notice?.title, "A scheduled message went back to Drafts.")
    }

    func testACopyWhoseMessageIsScheduledOnTheNodeLeavesDrafts() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        localStore[DraftID("drf_a")] = draft() // the schedule's answer was lost here
        try await scheduling.schedule(jobID: "job-a", kind: .scheduledSend, dueAt: now.addingTimeInterval(60),
                                      payload: ScheduledMailPayloadCodec.encode(ScheduledSendPayload(draft: draft())), accountID: node)
        await subject.reload()
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, now.addingTimeInterval(60))
    }

    func testReloadWhileTheNodeIsUnreachableLeavesLocalDraftsAlone() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: now.addingTimeInterval(60), followUpAt: nil, followUpAlerts: nil)
        await scheduling.setUnreachable(true)
        await subject.reload()
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
        XCTAssertEqual(subject.errorMessage, "Your own server isn't reachable")
    }

    func testACancelTheNodeDidNotTakeLeavesTheMessageScheduled() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        localStore[DraftID("drf_a")] = draft()
        _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        await scheduling.setCancelUnreachable(true)
        await subject.cancel(try XCTUnwrap(subject.scheduled.first))
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "still held: it would still send")
        XCTAssertEqual(subject.errorMessage, "Your own server isn't reachable")
    }

    func testFollowUpsListsDueOnesAndOpenDismisses() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let pending = try ScheduledMailPayloadCodec.encode(FollowUpPayload(followUpID: "f1", draftID: "drf_a", alerts: true, sent: true, to: ["Ada <ada@x.test>"], subject: "Plans"))
        let due = try ScheduledMailPayloadCodec.encode(FollowUpPayload(followUpID: "f2", draftID: "drf_b", alerts: true, sent: true, to: ["Ada <ada@x.test>"], subject: "Plans", due: true))
        let firedAt = Int(now.timeIntervalSince1970) - 60
        // The reminder that fired is done; the Node parked "<id>.due.<unix>" for the mailbox.
        try await scheduling.schedule(jobID: "fjob-2", kind: .followUp, dueAt: now.addingTimeInterval(-60), payload: pending, accountID: node)
        await scheduling.setState("fjob-2", "done")
        try await scheduling.schedule(jobID: "f2.due.\(firedAt)", kind: .followUp, dueAt: .distantFuture, payload: due, accountID: node)
        try await scheduling.schedule(jobID: "fjob-1", kind: .followUp, dueAt: now.addingTimeInterval(60), payload: pending, accountID: node)
        await subject.reload()
        XCTAssertEqual(subject.followUps.map(\.jobID), ["f2.due.\(firedAt)"], "only due follow-ups are listed")
        XCTAssertEqual(subject.pendingFollowUps.map(\.jobID), ["fjob-1"], "those still waiting are their own list")
        XCTAssertEqual(subject.followUps.first?.dueAt, Date(timeIntervalSince1970: TimeInterval(firedAt)), "shown with the time it fired")
        let opened = await subject.open(try XCTUnwrap(subject.followUps.first))
        XCTAssertEqual(opened, MessageID("msg_sent"))
        let job = await scheduling.job("f2.due.\(firedAt)")
        XCTAssertEqual(job?.state, "cancelled", "opening from Follow-ups dismisses it")
    }

    /// Remind Again and Change Time ask with the Remind Me popover's rows, and a pick reschedules.
    func testAFollowUpsPickerReschedulesItThroughTheRemindMeRows() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let due = try ScheduledMailPayloadCodec.encode(FollowUpPayload(followUpID: "f1", draftID: "drf_a", alerts: false, sent: true, to: ["ada@x.test"], subject: "Plans", due: true))
        try await scheduling.schedule(jobID: "f1.due.1792400000", kind: .followUp, dueAt: .distantFuture, payload: due, accountID: node)
        await subject.reload()
        let row = try XCTUnwrap(subject.followUps.first)
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "followUpPicker.\(UUID().uuidString)"))

        subject.requestRemindAgain(row)
        XCTAssertEqual(subject.requestedFollowUp?.jobID, row.jobID, "the mail keys stand aside while it's open")

        let picker = subject.makeFollowUpPicker(for: row, defaults: defaults)
        XCTAssertFalse(picker.showsModeGroup, "a follow-up already waits for a reply")
        XCTAssertNil(picker.header)
        XCTAssertFalse(picker.rows.contains(.removeReminder), "Dismiss is the row's own")
        let tomorrow = try XCTUnwrap(picker.rows.first { $0.id == "preset.tomorrow" })
        guard case let .preset(preset) = tomorrow else { return XCTFail("a preset") }
        _ = await picker.pick(tomorrow)
        let job = await scheduling.job("f1.due.1792400000")
        XCTAssertEqual(job?.state, "scheduled")
        XCTAssertEqual(job?.dueAt, preset.date)
        XCTAssertTrue(subject.followUps.isEmpty)
    }

    /// A follow-up whose sent message isn't here: it says so, and a due one stays.
    func testOpeningAFollowUpWhoseMessageIsntStoredKeepsItAndSaysSo() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling, sent: nil)
        let due = try ScheduledMailPayloadCodec.encode(FollowUpPayload(followUpID: "f1", draftID: "drf_a", alerts: false, sent: true, to: ["ada@x.test"], subject: "Plans", due: true))
        try await scheduling.schedule(jobID: "f1.due.1792400000", kind: .followUp, dueAt: .distantFuture, payload: due, accountID: node)
        await subject.reload()
        let row = try XCTUnwrap(subject.followUps.first)
        let opened = await subject.open(row)
        XCTAssertNil(opened)
        XCTAssertEqual(subject.unopenableFollowUpID, row.jobID)
        let job = await scheduling.job("f1.due.1792400000")
        XCTAssertNotEqual(job?.state, "cancelled", "not dismissed for a message nobody saw")
    }

    /// The Reminders view shows its own errors, not Send Now's.
    func testTheRemindersViewShowsOnlyFollowUpAndListingErrors() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        localStore[DraftID("drf_a")] = draft()
        _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        await scheduling.setCancelUnreachable(true)
        await subject.cancel(try XCTUnwrap(subject.scheduled.first))
        XCTAssertNotNil(subject.errorMessage, "a Scheduled action's error")
        let reminders = RemindersModel(snoozed: nil, scheduled: subject, hasNodeAccount: { true })
        XCTAssertNil(reminders.errorText)

        let due = try ScheduledMailPayloadCodec.encode(FollowUpPayload(followUpID: "f1", draftID: "drf_b", alerts: false, sent: true, to: ["ada@x.test"], subject: "Plans", due: true))
        try await scheduling.schedule(jobID: "f1.due.1792400000", kind: .followUp, dueAt: .distantFuture, payload: due, accountID: node)
        await subject.reload()
        await subject.dismiss(try XCTUnwrap(subject.followUps.first))
        XCTAssertNotNil(reminders.errorText, "a follow-up action's own")

        await scheduling.setCancelUnreachable(false)
        await subject.dismiss(try XCTUnwrap(subject.followUps.first))
        XCTAssertNil(reminders.errorText)

        await scheduling.setListingUnreachable(true)
        await subject.reload()
        XCTAssertNotNil(reminders.errorText, "nothing listed mustn't read as no reminders")
    }

    func testRemindAgainReschedulesTheParkedJobAsPending() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let due = try ScheduledMailPayloadCodec.encode(FollowUpPayload(followUpID: "f1", draftID: "drf_a", alerts: false, sent: true, to: ["ada@x.test"], subject: "Plans", due: true))
        try await scheduling.schedule(jobID: "f1.due.1792400000", kind: .followUp, dueAt: .distantFuture, payload: due, accountID: node)
        await subject.reload()
        await subject.remindAgain(try XCTUnwrap(subject.followUps.first), at: now.addingTimeInterval(86_400))
        let renewedListed = await scheduling.job("f1.due.1792400000")
        let renewed = try XCTUnwrap(renewedListed)
        XCTAssertEqual(renewed.state, "scheduled")
        XCTAssertEqual(renewed.dueAt, now.addingTimeInterval(86_400))
        let renewedPayload = try XCTUnwrap(ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: renewed.payload))
        XCTAssertEqual(renewedPayload.followUpID, "f1")
        XCTAssertFalse(renewedPayload.due, "pending again: it leaves Follow-ups until it fires")
        XCTAssertFalse(renewedPayload.alerts)
        XCTAssertTrue(subject.followUps.isEmpty)
    }

    // MARK: Lost answers

    func testALostScheduleAnswerKeepsTheCopyHeldUntilAListingShowsNoJob() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        localStore[DraftID("drf_a")] = draft()
        await scheduling.setUnreachable(true) // the upload lands; the schedule's answer doesn't
        do {
            _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .scheduleUncertain) }
        XCTAssertEqual(localStore[DraftID("drf_a")]?.scheduledSendAt, now.addingTimeInterval(3_600),
                       "kept out of Drafts: it may be scheduled")

        await subject.reload() // still unreachable: nothing changes
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt)

        await scheduling.setUnreachable(false)
        await subject.reload() // the Node has no job for it
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "back in Drafts")
        XCTAssertEqual(subject.notice?.title, "A scheduled message went back to Drafts.")
    }

    func testALostScheduleAnswerThatTheNodeTookStaysScheduled() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        localStore[DraftID("drf_a")] = draft()
        await scheduling.loseTheNextScheduleAnswer()
        do {
            _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
            XCTFail()
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .scheduleUncertain) }
        await subject.reload()
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
        XCTAssertEqual(subject.scheduled.map(\.draftID), [DraftID("drf_a")])
    }

    func testHeldCopiesForAnAccountWithoutSendLaterReturnToDrafts() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling, gate: PerAccountFeatureGate { _, _ in .hidden })
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: now.addingTimeInterval(60), followUpAt: nil, followUpAlerts: nil)
        await subject.reload()
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "never invisible")
        XCTAssertEqual(subject.notice?.title,
                       "A scheduled message is back in Drafts because Send Later isn't available for its account now. It may still be scheduled on your own server.")
    }

    // MARK: Definite hide only

    private let logical = String(repeating: "A", count: 42) + "Q"

    private var nodeSource: AccountMailSource {
        AccountMailSource.direct(node).nodeBacked(nodeID: "30000000-0000-4000-8000-000000000003", logicalMailboxID: logical,
                                                  providerIdentity: "ada@example.com")
    }

    /// The live gate over the core's answer for every feature (`FeatureAvailability`, CR-8).
    private func realGate(_ answer: SyncNodeFeatureAnswer) -> SyncNodeFeatureGate {
        SyncNodeFeatureGate.answering { _, _ in answer }
    }

    func testAnUnreadFeatureListLeavesTheHeldCopyHeld() async throws {
        let subject = model(FakeNodeSchedulingClient(), gate: realGate(.hidden(.connecting, definite: false)))
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: now.addingTimeInterval(60), followUpAt: nil, followUpAlerts: nil)
        await subject.reload()
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "not yet known to be hidden: still held")
        XCTAssertNil(subject.notice)
        XCTAssertEqual(subject.scheduled.map(\.isConfirmed), [false], "and still visible")
    }

    func testAMissingSourceLeavesTheHeldCopyHeld() async throws {
        // The core couldn't read the account's source.
        let subject = model(FakeNodeSchedulingClient(), gate: realGate(.hidden(.checkFailed, definite: false)))
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: now.addingTimeInterval(60), followUpAt: nil, followUpAlerts: nil)
        await subject.reload()
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
        XCTAssertNil(subject.notice)
    }

    func testADirectAccountReturnsItsHeldCopy() async throws {
        let subject = model(FakeNodeSchedulingClient(), gate: realGate(.hidden(.needsSync, definite: true)))
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: now.addingTimeInterval(60), followUpAt: nil, followUpAlerts: nil)
        await subject.reload()
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
        XCTAssertTrue(subject.notice?.title.hasPrefix("A scheduled message is back in Drafts because Send Later isn't available") == true)
    }

    func testANodeWithoutSendLaterReturnsItsHeldCopy() async throws {
        let subject = model(FakeNodeSchedulingClient(), gate: realGate(.hidden(.nodeLacksFeature, definite: true)))
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: now.addingTimeInterval(60), followUpAt: nil, followUpAlerts: nil)
        await subject.reload()
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
        XCTAssertNotNil(subject.notice)
    }

    // MARK: A copy the Node hasn't confirmed

    func testACopyTheUnreachableNodeCantConfirmHasAWayBackToDrafts() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        XCTAssertEqual(subject.scheduled.map(\.isConfirmed), [true])
        await scheduling.setUnreachable(true)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)
        XCTAssertFalse(row.isConfirmed, "Not confirmed by your Sync Node")
        XCTAssertFalse(row.canEdit)
        XCTAssertEqual(row.draftID, DraftID("drf_a"))
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "reload alone moves nothing")

        subject.returnToDrafts(row)
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt)
        XCTAssertTrue(subject.scheduled.isEmpty)
        XCTAssertEqual(subject.notice?.title, "It may still be scheduled on your own server. Check Scheduled before sending it.")
    }

    func testNoActionOnAnUnconfirmedRowEverReachesTheNode() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        await scheduling.setUnreachable(true)
        await subject.reload()
        await scheduling.setUnreachable(false)
        let row = try XCTUnwrap(subject.scheduled.first)
        XCTAssertFalse(row.isConfirmed)
        XCTAssertTrue(row.jobID.hasPrefix("unconfirmed-"))
        let before = await scheduling.calls

        await subject.cancel(row)
        await subject.sendNow(row)
        await subject.changeTime(row, to: now.addingTimeInterval(7_200))
        await subject.changeTimes(row, sendAt: now.addingTimeInterval(7_200), followUpAt: nil, alerts: true)
        let released = await subject.releaseHeld(row)
        let snapshot = await subject.openForEdit(row)

        XCTAssertFalse(released)
        XCTAssertNil(snapshot)
        let after = await scheduling.calls
        XCTAssertEqual(Array(after.dropFirst(before.count)).filter { $0.contains("unconfirmed") }, [],
                       "the stand-in job ID is never sent to the Node")
        XCTAssertFalse(after.dropFirst(before.count).contains { $0.hasPrefix("cancel") || $0.hasPrefix("update") },
                       "nothing was cancelled or changed on the Node")
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "the copy stays held")
        XCTAssertEqual(subject.notice?.title, ScheduledMailModel.unconfirmedActionNotice)
    }

    func testEditSnapshotOfAnUnconfirmedRowIsANoOpWithANotice() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        await scheduling.setUnreachable(true)
        await subject.reload()
        await scheduling.setUnreachable(false)
        let row = try XCTUnwrap(subject.scheduled.first)
        XCTAssertFalse(row.isConfirmed)
        subject.dismissNotice()
        let before = await scheduling.calls

        do {
            _ = try await subject.editSnapshot(row)
            XCTFail("an unconfirmed row has no snapshot to edit")
        } catch is CancellationError {
        }

        let after = await scheduling.calls
        XCTAssertEqual(after, before, "nothing reached the Node")
        XCTAssertEqual(subject.notice?.title, ScheduledMailModel.unconfirmedActionNotice)
        XCTAssertFalse(subject.isOpenForEdit(row.draftID))
    }

    func testAFailedToastUndoShowsItsReasonInTheToast() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        await scheduling.setCancelUnreachable(true)
        await subject.undo(try XCTUnwrap(subject.notice))
        XCTAssertEqual(subject.notice?.title, "Couldn't undo. Your own server isn't reachable. Cancel it in Scheduled.")
        XCTAssertNil(subject.notice?.undo)
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "still scheduled")

        await scheduling.setCancelUnreachable(false)
        await scheduling.setState(receipt.jobID, "running")
        subject.show(ScheduledMailNotice(title: "Scheduled", undo: .cancelScheduledSend(receipt)))
        await subject.undo(try XCTUnwrap(subject.notice))
        XCTAssertEqual(subject.notice?.title, "Already sending")
    }

    func testAReminderThatCouldNotBeCancelledWithUndoSaysItMayStillBeSet() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let withReminder = draft().scheduling(sendAt: nil, followUpAt: now.addingTimeInterval(86_400), followUpAlerts: true)
        let receipt = try await subject.schedule(withReminder, at: now.addingTimeInterval(3_600))
        let reminderJob = try XCTUnwrap(receipt.followUpJobID)
        await scheduling.failCancels(of: reminderJob)
        await subject.undo(try XCTUnwrap(subject.notice))
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "the message itself is back in Drafts")
        XCTAssertEqual(subject.notice?.title, "Cancelled, but its reminder may still be set. The message is back in Drafts.")
    }

    func testReturnToDraftsIgnoresAConfirmedRow() async throws {
        let subject = model(FakeNodeSchedulingClient())
        _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        subject.returnToDrafts(try XCTUnwrap(subject.scheduled.first))
        XCTAssertNotNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "a confirmed job is cancelled, not abandoned")
    }

    // MARK: Send Now fallbacks

    func testSendNowOnAJobAnotherDeviceCancelledDoesNotSendTheStaleLocalCopy() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, held: held)
        var handedOver: [Draft] = []
        subject.sendThroughOrdinaryPath = { draft, _ in handedOver.append(draft); return true }
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        try await held.hold(draft(), revision: "4")
        let row = try XCTUnwrap(subject.scheduled.first)
        try await scheduling.cancel(jobID: receipt.jobID, accountID: node) // the iPad cancelled it
        await held.release(row.draftID)

        await subject.sendNow(row)
        XCTAssertTrue(handedOver.isEmpty, "this model never started a Send Now for it")
        XCTAssertEqual(subject.errorMessage, "This message is no longer scheduled.")
    }

    func testAnUncertainSendNowSaysToCheckSent() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, held: held)
        subject.sendThroughOrdinaryPath = { _, _ in true }
        _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        try await held.hold(draft(), revision: "4")
        await subject.sendNow(try XCTUnwrap(subject.scheduled.first))
        subject.ordinarySendEnded(DraftID("drf_a"), .uncertain)
        XCTAssertEqual(subject.notice?.title, "Send Now may not have finished. Check Sent before sending it again.")
    }

    func testAReminderAfterSendWhoseAnswerWasLostMayBeSet() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        await scheduling.setUnreachable(true)
        await subject.followUpAfterSend(draft().scheduling(sendAt: nil, followUpAt: now.addingTimeInterval(86_400), followUpAlerts: true))
        XCTAssertEqual(subject.notice?.title, "The reminder may not be set: Your own server isn't reachable")
    }

    // MARK: Send Now

    func testSendNowCancelsTheJobFirstThenSendsTheNodesCopyWithItsReminder() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, held: held)
        var handedOver: [Draft] = []
        subject.sendThroughOrdinaryPath = { draft, _ in
            handedOver.append(draft)
            return true
        }
        let sendAt = now.addingTimeInterval(3_600)
        let withReminder = draft().scheduling(sendAt: nil, followUpAt: sendAt.addingTimeInterval(86_400), followUpAlerts: false)
        let receipt = try await subject.schedule(withReminder, at: sendAt)
        try await held.hold(draft().replacingContent(subject: "Latest plans"), revision: "4")

        await subject.sendNow(try XCTUnwrap(subject.scheduled.first))
        let job = await scheduling.job(receipt.jobID)
        XCTAssertEqual(job?.state, "cancelled", "the job is cancelled before the ordinary send")
        XCTAssertEqual(handedOver.map(\.subject), ["Latest plans"], "the Node's copy goes out")
        XCTAssertNil(handedOver.first?.scheduledSendAt)
        XCTAssertEqual(handedOver.first?.followUpAt, sendAt.addingTimeInterval(86_400), "the reminder travels to the ordinary send")
        XCTAssertEqual(handedOver.first?.followUpAlerts, false)
        XCTAssertNil(localStore[DraftID("drf_a")]?.scheduledSendAt, "if that send fails, it is in Drafts")
        XCTAssertNil(subject.errorMessage)
    }

    func testSendNowRetriedAfterALostCancelAnswerSendsOnce() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, held: held)
        var handedOver: [Draft] = []
        subject.sendThroughOrdinaryPath = { draft, _ in handedOver.append(draft); return true }
        let sendAt = now.addingTimeInterval(3_600)
        _ = try await subject.schedule(draft().scheduling(sendAt: nil, followUpAt: sendAt + 86_400, followUpAlerts: true), at: sendAt)
        try await held.hold(draft().replacingContent(subject: "Latest plans"), revision: "4")
        let row = try XCTUnwrap(subject.scheduled.first)

        await scheduling.loseTheNextCancelAnswer()
        await subject.sendNow(row)
        XCTAssertTrue(handedOver.isEmpty, "the cancel's answer was lost: nothing sent yet")
        XCTAssertEqual(subject.errorMessage, "Your own server isn't reachable")
        await held.release(row.draftID) // cancelled: the Node no longer serves it

        await subject.sendNow(row)
        XCTAssertEqual(handedOver.map(\.subject), ["Latest plans"], "the copy kept before the cancel goes out, once")
        XCTAssertEqual(handedOver.first?.followUpAt, sendAt + 86_400, "with its reminder")
        XCTAssertNil(subject.errorMessage)
    }

    func testAnUndoneSendNowSaysSo() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, held: held)
        subject.sendThroughOrdinaryPath = { _, _ in true }
        _ = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        try await held.hold(draft(), revision: "4")
        await subject.sendNow(try XCTUnwrap(subject.scheduled.first))
        subject.ordinarySendEnded(DraftID("drf_other"), .undone)
        XCTAssertNotEqual(subject.notice?.title, "Send Now was undone. The message is in Drafts and no longer scheduled.",
                          "only a Send Now's own send")
        subject.ordinarySendEnded(DraftID("drf_a"), .undone)
        XCTAssertEqual(subject.notice?.title, "Send Now was undone. The message is in Drafts and no longer scheduled.")
    }

    func testSendNowWithoutAnOrdinarySendCancelsNothing() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, held: held)
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        try await held.hold(draft(), revision: "4")
        await subject.sendNow(try XCTUnwrap(subject.scheduled.first))
        let job = await scheduling.job(receipt.jobID)
        XCTAssertEqual(job?.state, "scheduled")
        XCTAssertEqual(subject.errorMessage, "Send Now isn't available here.")
    }

    func testSendNowOnceTheSendStartedSaysAlreadySending() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, held: held)
        var handedOver = 0
        subject.sendThroughOrdinaryPath = { _, _ in handedOver += 1; return true }
        let receipt = try await subject.schedule(draft(), at: now.addingTimeInterval(3_600))
        try await held.hold(draft(), revision: "4")
        let row = try XCTUnwrap(subject.scheduled.first)
        await scheduling.setState(receipt.jobID, "running")
        await subject.sendNow(row)
        XCTAssertEqual(handedOver, 0, "never sent twice")
        XCTAssertEqual(subject.errorMessage, "Already sending")
    }

    // MARK: Editing from any device

    /// Schedules `draft` the way another device would: the Node holds it at `revision`, and
    /// this device has no local copy.
    private func scheduledElsewhere(_ draft: Draft, revision: String, scheduling: FakeNodeSchedulingClient,
                                    held: FakeNodeHeldDraftReader) async throws {
        try await scheduling.schedule(jobID: "job-\(draft.id.rawValue)", kind: .scheduledSend, dueAt: now.addingTimeInterval(3_600),
                                      payload: ScheduledMailPayloadCodec.encode(ScheduledSendPayload(draft: draft)), accountID: node)
        try await held.hold(draft, revision: revision)
    }

    func testASecondDeviceOpensAScheduledMessageFromTheNodeAndSavesAtItsRevision() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, uploader: uploader, held: held)
        try await scheduledElsewhere(draft().replacingContent(bodyMarkdown: "**Hi** Ada"), revision: "6", scheduling: scheduling, held: held)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)
        XCTAssertTrue(row.canEdit, "this device never had the draft, and can still edit it")
        XCTAssertNil(localStore[row.draftID])

        let snapshot = try await subject.editSnapshot(row)
        XCTAssertEqual(snapshot.subject, "Plans")
        XCTAssertEqual(snapshot.to, "Ada <ada@x.test>")
        XCTAssertEqual(snapshot.draftID, "drf_a")
        XCTAssertEqual(localStore[row.draftID]?.scheduledSendAt, row.dueAt, "the fetched copy is held here, out of Drafts")
        XCTAssertTrue(subject.isOpenForEdit(row.draftID))

        XCTAssertEqual(snapshot.bodyMarkdown, "**Hi** Ada", "the formatting came from the Node's Markdown source")

        let edited = try XCTUnwrap(localStore[row.draftID]).replacingContent(subject: "New plans")
        try await subject.saveEdit(edited, jobID: row.jobID)
        XCTAssertEqual(uploader.bases, ["6"], "saved at the revision it was read at")
        XCTAssertEqual(uploader.uploaded.last?.subject, "New plans")
        XCTAssertEqual(uploader.uploaded.last?.bodyMarkdown, "**Hi** Ada", "the save sends the source on")
        try await subject.saveEdit(edited.replacingContent(subject: "Newer plans"), jobID: row.jobID)
        XCTAssertEqual(uploader.bases, ["6", "8"], "a second save expects the revision the first one left (taken, then filed)")
    }

    func testOpeningTakesTheSendTimeAndReminderFromTheNodeNotTheLocalCopy() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, held: held)
        try await scheduledElsewhere(draft(), revision: "6", scheduling: scheduling, held: held)
        // This device's stale copy says another time and no reminder; another device moved the
        // send and set a reminder since.
        localStore[DraftID("drf_a")] = draft().scheduling(sendAt: now.addingTimeInterval(60), followUpAt: nil, followUpAlerts: nil)
        try await scheduling.update(jobID: "job-drf_a", dueAt: now.addingTimeInterval(7_200), payload: nil, accountID: node)
        try await scheduling.schedule(jobID: "fjob", kind: .followUp, dueAt: now.addingTimeInterval(90_000),
                                      payload: ScheduledMailPayloadCodec.encode(FollowUpPayload(
                                          followUpID: "f1", draftID: "drf_a", alerts: false, sent: false, to: [], subject: "Plans")),
                                      accountID: node)
        await subject.reload()
        _ = try await subject.editSnapshot(try XCTUnwrap(subject.scheduled.first))
        let opened = try XCTUnwrap(localStore[DraftID("drf_a")])
        XCTAssertEqual(opened.scheduledSendAt, now.addingTimeInterval(7_200))
        XCTAssertEqual(opened.followUpAt, now.addingTimeInterval(90_000))
        XCTAssertEqual(opened.followUpAlerts, false)
    }

    func testAnEditThatMovesTheReminderMovesItOnTheNodeAndOneBeforeTheSendIsRefused() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, uploader: uploader, held: held)
        try await scheduledElsewhere(draft(), revision: "6", scheduling: scheduling, held: held)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)
        _ = try await subject.editSnapshot(row)
        let base = try XCTUnwrap(localStore[row.draftID])

        do {
            try await subject.saveEdit(base.scheduling(sendAt: row.dueAt, followUpAt: row.dueAt, followUpAlerts: true), jobID: row.jobID)
            XCTFail("a reminder at the send time is refused")
        } catch let error as ScheduledSendError { XCTAssertEqual(error, .reminderBeforeSend) }
        XCTAssertTrue(uploader.uploaded.isEmpty, "refused before uploading")

        let later = row.dueAt.addingTimeInterval(86_400)
        try await subject.saveEdit(base.scheduling(sendAt: row.dueAt, followUpAt: later, followUpAlerts: true), jobID: row.jobID)
        let reminder = try await subject.service.reminder(for: row.draftID, accountID: node)
        XCTAssertEqual(reminder?.dueAt, later)
    }

    func testAnEditSavedWhileRemindersAreUnavailableLeavesTheReminder() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, held: held)
        try await scheduledElsewhere(draft(), revision: "6", scheduling: scheduling, held: held)
        try await scheduling.schedule(jobID: "fjob", kind: .followUp, dueAt: now.addingTimeInterval(90_000),
                                      payload: ScheduledMailPayloadCodec.encode(FollowUpPayload(
                                          followUpID: "f1", draftID: "drf_a", alerts: true, sent: false, to: [], subject: "Plans")),
                                      accountID: node)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)
        _ = try await subject.editSnapshot(row)
        // The composer drops the reminder from its input while reminders are unavailable.
        let edited = try XCTUnwrap(localStore[row.draftID]).replacingContent(subject: "New")
            .scheduling(sendAt: row.dueAt, followUpAt: nil, followUpAlerts: nil)
        try await subject.saveEdit(edited, jobID: row.jobID, updatesReminder: false)
        let reminder = try await subject.service.reminder(for: row.draftID, accountID: node)
        XCTAssertEqual(reminder?.dueAt, now.addingTimeInterval(90_000), "left unchanged, not removed")
        XCTAssertEqual(localStore[row.draftID]?.followUpAt, now.addingTimeInterval(90_000))
    }

    func testAnEditSavedAfterAnotherDeviceSavedSaysSoAndReloadsTheLatest() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, uploader: uploader, held: held)
        try await scheduledElsewhere(draft(), revision: "6", scheduling: scheduling, held: held)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)
        _ = try await subject.editSnapshot(row)

        // The iPad saves first: the Node is at revision 8 with its subject and formatting.
        try await held.hold(draft().replacingContent(subject: "iPad's plans", bodyMarkdown: "Bring **notes**"), revision: "8")
        uploader.nodeRevision = "8"
        do {
            try await subject.saveEdit(try XCTUnwrap(localStore[row.draftID]).replacingContent(subject: "Mine"), jobID: row.jobID)
            XCTFail("the stale edit must not overwrite the iPad's")
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .changedElsewhere)
            XCTAssertEqual(error.message, "This message was changed on another device")
        }

        let latest = try await subject.editSnapshot(row)
        XCTAssertEqual(latest.subject, "iPad's plans", "reopening shows the other device's version")
        XCTAssertEqual(latest.bodyMarkdown, "Bring **notes**", "with its formatting")
        try await subject.saveEdit(try XCTUnwrap(localStore[row.draftID]), jobID: row.jobID)
        XCTAssertEqual(uploader.bases.last, "8")
    }

    func testAttachmentsComeWithTheHeldDraft() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let held = FakeNodeHeldDraftReader()
        let subject = model(scheduling, uploader: uploader, held: held)
        let pdf = DraftAttachment(id: "att-1", filename: "plan.pdf", mimeType: "application/pdf", data: Data(repeating: 7, count: 2_048))
        try await scheduledElsewhere(draft().replacingContent(attachments: [pdf]), revision: "6", scheduling: scheduling, held: held)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)

        let snapshot = try await subject.editSnapshot(row)
        XCTAssertEqual(snapshot.attachments.map(\.filename), ["plan.pdf"])
        XCTAssertEqual(snapshot.attachments.first?.data, pdf.data, "the attachment's bytes came with the held message")
        try await subject.saveEdit(try XCTUnwrap(localStore[row.draftID]), jobID: row.jobID)
        XCTAssertEqual(uploader.uploaded.last?.attachments.map(\.data), [pdf.data], "saving keeps the attachment")
    }

    func testOpeningAMessageWhoseSendStartedSaysAlreadySending() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader() // the Node no longer serves it
        let subject = model(scheduling, held: held)
        try await scheduling.schedule(jobID: "job-drf_a", kind: .scheduledSend, dueAt: now.addingTimeInterval(60),
                                      payload: ScheduledMailPayloadCodec.encode(ScheduledSendPayload(draft: draft())), accountID: node)
        await subject.reload()
        do {
            _ = try await subject.editSnapshot(try XCTUnwrap(subject.scheduled.first))
            XCTFail()
        } catch let error as ScheduledSendError {
            XCTAssertEqual(error, .alreadySending)
        }
        XCTAssertFalse(subject.isOpenForEdit(DraftID("drf_a")))
        let opened = await subject.openForEdit(try XCTUnwrap(subject.scheduled.first))
        XCTAssertNil(opened)
        XCTAssertEqual(subject.errorMessage, "Already sending")
    }

    func testACancelledOpenShowsNothing() async throws {
        struct CancellingReader: NodeHeldDraftReading {
            func heldDraft(_ draftID: DraftID, accountID: AccountID) async throws -> NodeHeldDraft { throw CancellationError() }
        }
        let scheduling = FakeNodeSchedulingClient()
        let service = ScheduledSendService(scheduling: scheduling, uploader: FakeNodeDraftUploader(), heldDrafts: CancellingReader(),
                                           now: { [now] in now })
        let subject = ScheduledMailModel(service: service, gate: PerAccountFeatureGate { _, _ in .available }, accounts: { [node] in [node] },
                                         localDrafts: .none, sentMessageID: { _, _ in nil }, now: { [now] in now })
        try await scheduling.schedule(jobID: "job-a", kind: .scheduledSend, dueAt: now.addingTimeInterval(60),
                                      payload: ScheduledMailPayloadCodec.encode(ScheduledSendPayload(draft: draft())), accountID: node)
        await subject.reload()
        let opened = await subject.openForEdit(try XCTUnwrap(subject.scheduled.first))
        XCTAssertNil(opened)
        XCTAssertNil(subject.errorMessage, "a cancelled read is not an error")
    }

    func testDirectAccountsAreNeverAsked() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        XCTAssertTrue(subject.showsScheduled)
        XCTAssertEqual(subject.availability(.scheduledSend, for: direct), .hidden)
        await subject.reload()
        let calls = await scheduling.calls
        XCTAssertTrue(calls.isEmpty, "reload reads jobs only; the fake records writes")
    }
}
