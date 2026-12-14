import XCTest
@testable import PlainpostCore
@testable import PlainpostUI
import PlainpostRuntimeTestSupport
import PlainpostNodeSeeding

@MainActor
final class MailSessionScheduledMailTests: XCTestCase {
    private func reminderDraft(_ id: String = "drf_a", account: AccountID = AccountID("acc")) -> Draft {
        Draft(id: DraftID(id), accountID: account, from: EmailAddress("me@x.test"),
              to: [EmailAddress("ada@x.test")], cc: [], bcc: [], subject: "Plans", bodyPlain: "Hi",
              createdBy: "local-user", aiGenerated: false, sourceThreadID: nil,
              followUpAt: Date().addingTimeInterval(86_400), followUpAlerts: true)
    }

    func testDeliveredDraftsWithAReminderReachTheModel() async throws {
        let session = MailSession.preview()
        let scheduling = FakeNodeSchedulingClient()
        let gate = FakeSyncNodeFeatureGate([.scheduledSend: .available, .followUp: .available])
        session.installScheduledMail(ScheduledMailModel(
            service: ScheduledSendService(scheduling: scheduling, uploader: FakeNodeDraftUploader()),
            gate: gate, accounts: { [AccountID("acc")] }, localDrafts: .none, sentMessageID: { _, _ in nil }
        ))
        XCTAssertNotNil(session.scheduledMail)
        session.undoSend.onDelivered?(reminderDraft())
        for _ in 0..<100 {
            if try await !scheduling.jobs(kind: .followUp, accountID: AccountID("acc")).isEmpty { break }
            try await Task.sleep(for: .milliseconds(10))
        }
        let jobs = try await scheduling.jobs(kind: .followUp, accountID: AccountID("acc"))
        XCTAssertEqual(jobs.count, 1)
    }

    func testSendNowUsesTheSessionsOrdinarySend() async throws {
        let session = MailSession.preview()
        let gate = FakeSyncNodeFeatureGate([.scheduledSend: .available, .followUp: .available])
        session.syncNodeFeatures = gate
        let model = ScheduledMailModel(
            service: ScheduledSendService(scheduling: FakeNodeSchedulingClient(), uploader: FakeNodeDraftUploader()),
            gate: gate, accounts: { [AccountID("acc")] }, localDrafts: .none, sentMessageID: { _, _ in nil }
        )
        XCTAssertNil(model.sendThroughOrdinaryPath)
        session.installScheduledMail(model)
        XCTAssertNotNil(model.sendThroughOrdinaryPath, "Send Now hands off to the session's Undo Send")
        XCTAssertTrue(session.undoSend.nodeHandoff === model, "an account on a reachable Node sends through the Node")
    }

    func testUndoingASendNowSaysTheMessageIsNoLongerScheduled() async throws {
        let session = MailSession.preview()
        let gate = FakeSyncNodeFeatureGate([.scheduledSend: .available, .followUp: .available])
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let box = SchedulingDraftBox()
        let model = ScheduledMailModel(
            service: ScheduledSendService(scheduling: scheduling, uploader: FakeNodeDraftUploader(), heldDrafts: held),
            gate: gate, accounts: { [AccountID("acc")] },
            localDrafts: HeldLocalDrafts(
                draft: { box.drafts[$0] }, held: { box.drafts.values.filter { $0.scheduledSendAt != nil } },
                save: { box.drafts[$0.id] = $0 }, discard: { box.drafts[$0.id] = nil },
                snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }),
            sentMessageID: { _, _ in nil })
        session.installScheduledMail(model)
        let draft = Draft(id: DraftID("drf_a"), accountID: AccountID("acc"), from: EmailAddress("me@x.test"),
                          to: [EmailAddress("ada@x.test")], cc: [], bcc: [], subject: "Plans", bodyPlain: "Hi",
                          createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
        _ = try await model.schedule(draft, at: Date().addingTimeInterval(3_600))
        try await held.hold(draft, revision: "4")
        await model.sendNow(try XCTUnwrap(model.scheduled.first))
        XCTAssertTrue(session.undoSend.isSendPending, "Send Now went to the session's Undo Send")
        // The account follows its Node, so the send was handed to it: Undo cancels it there.
        let restored = await session.undoSend.undo()
        XCTAssertEqual(restored?.draftID, "drf_a")
        let undoJobs = try await scheduling.jobs(kind: .scheduledSend, accountID: AccountID("acc")).filter {
            ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: $0.payload)?.undoSend == true
        }
        XCTAssertEqual(undoJobs.map(\.state), ["cancelled"])
        XCTAssertEqual(model.notice?.title, "Send Now was undone. The message is in Drafts and no longer scheduled.")
    }

    func testTheIPhoneRuntimeInstallsSendLaterAndKeepsHeldDraftsOutOfDrafts() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let node = try XCTUnwrap(fixture.node)
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .allInboxes, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        XCTAssertNotNil(session.scheduledMail, "the iPhone uploads through its Node mail bridge")
        XCTAssertNotNil(session.scheduledMail?.sendThroughOrdinaryPath)

        let local = HeldLocalDraftsProbe(runtime.heldLocalDraftActions())
        let draft = Draft(id: DraftID("drf_held_1"), accountID: node.id, from: node.email, to: [EmailAddress("ada@x.test")],
                          cc: [], bcc: [], subject: "Plans", bodyPlain: "Hi", createdBy: "local-user", aiGenerated: false,
                          sourceThreadID: nil)
        try local.save(draft)
        XCTAssertEqual(runtime.localDrafts(accountID: node.id).map(\.id), [draft.id], "an ordinary draft is in Drafts")
        let sendAt = Date().addingTimeInterval(3_600)
        try local.save(draft.scheduling(sendAt: sendAt, followUpAt: nil, followUpAlerts: nil))
        XCTAssertTrue(runtime.localDrafts(accountID: node.id).isEmpty, "a held draft is listed in Scheduled, not Drafts")
        XCTAssertEqual(local.held().map(\.id), [draft.id])
        XCTAssertEqual(local.draft(draft.id)?.scheduledSendAt?.timeIntervalSince1970.rounded(),
                       sendAt.timeIntervalSince1970.rounded())
    }

    /// A Send that failed (here: refused before it left, as the 2026-10-25 photo was) leaves
    /// its draft in Drafts marked "Not sent", and in the iPhone's Not Sent list, until it is
    /// edited or sent again.
    func testADraftWhoseSendFailedStaysInDraftsMarkedNotSent() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let node = try XCTUnwrap(fixture.node)
        let runtime = try fixture.deviceWideRuntime(nodeMail: RecordingDeviceNodeMailBridge())
        defer { Task { await runtime.shutdown() } }
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .allInboxes, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        let local = HeldLocalDraftsProbe(runtime.heldLocalDraftActions())
        let draft = Draft(id: DraftID("drf_photo_1"), accountID: node.id, from: node.email, to: [EmailAddress("mary@x.test")],
                          cc: [], bcc: [], subject: "Photo", bodyPlain: "Here it is", createdBy: "local-user", aiGenerated: false,
                          sourceThreadID: nil, followUpAt: Date().addingTimeInterval(86_400), followUpAlerts: true)
        try local.save(draft)
        XCTAssertNil(session.draftSendProblems(node.id)[draft.id], "a draft never sent has no mark")

        let operationID = UUID().uuidString.lowercased()
        _ = try runtime.store.journalMailIntent(operationID: operationID, accountID: node.id, kind: .send, messageID: nil,
                                                draftID: draft.id, contentHash: draft.contentHash, now: Date())
        XCTAssertNil(session.draftSendProblems(node.id)[draft.id], "a queued send is not a failure yet")
        _ = try runtime.store.refuseUnroutedMailIntent(operationID: operationID, now: Date())

        XCTAssertEqual(runtime.localDrafts(accountID: node.id).map(\.id), [draft.id], "the draft is still in Drafts")
        XCTAssertEqual(session.draftSendProblems(node.id)[draft.id], .notSent(reason: nil))
        XCTAssertEqual(session.notSentDrafts().map(\.draft.id), [draft.id], "and in the Not Sent list")

        // Edited since: still not sent, so still marked, until it is sent again or deleted.
        try local.save(Draft(id: draft.id, accountID: node.id, from: node.email, to: draft.to, cc: [], bcc: [],
                             subject: "Photo", bodyPlain: "Here it is, smaller", createdBy: "local-user", aiGenerated: false,
                             sourceThreadID: nil))
        XCTAssertEqual(session.draftSendProblems(node.id)[draft.id], .notSent(reason: nil))
        // Sent again (a newer Send, now waiting): no mark.
        _ = try runtime.store.journalMailIntent(operationID: UUID().uuidString.lowercased(), accountID: node.id, kind: .send,
                                                messageID: nil, draftID: draft.id, contentHash: draft.contentHash,
                                                now: Date().addingTimeInterval(1))
        XCTAssertNil(session.draftSendProblems(node.id)[draft.id])
        XCTAssertTrue(session.notSentDrafts().isEmpty)
    }

    /// A read-only session sends nothing from a Not Sent row, on either app: iPhone's lists hid
    /// the action, and the Mac's context menu went straight to this.
    func testSendNowDoesNothingInAReadOnlySession() {
        let session = MailSession.make(allowsMailboxMutations: { false })
        XCTAssertFalse(session.offersSendNow(reminderDraft(), problem: .notSent(reason: "Plainpost Sync was paused.")))
        XCTAssertFalse(session.sendDraftNow(reminderDraft()))
        XCTAssertFalse(session.undoSend.isSendPending)
    }

    /// Device B holds a copy (it opened the scheduled message to edit). The Node held the send and
    /// failed it at the resume; device A then sent its own copy while paused again. Nothing on the
    /// Node's job says so, so B's row still reads Not sent. On its Node a second send conflicts
    /// there. In fallback the send would go straight to the provider: a duplicate, so there is no
    /// Send Now without the Node.
    func testBOffersNoSendNowWithoutItsNodeAfterASendTheNodeCantShow() async throws {
        let account = AccountID("acc")
        let session = MailSession.preview()
        let gate = FakeSyncNodeFeatureGate([.scheduledSend: .available, .followUp: .available])
        session.syncNodeFeatures = gate
        let scheduling = FakeNodeSchedulingClient()
        let held = FakeNodeHeldDraftReader()
        let box = SchedulingDraftBox()
        let model = ScheduledMailModel(
            service: ScheduledSendService(scheduling: scheduling, uploader: FakeNodeDraftUploader(), heldDrafts: held),
            gate: gate, accounts: { [account] },
            localDrafts: HeldLocalDrafts(
                draft: { box.drafts[$0] }, held: { box.drafts.values.filter { $0.scheduledSendAt != nil } },
                save: { box.drafts[$0.id] = $0 }, discard: { box.drafts[$0.id] = nil },
                snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }),
            sentMessageID: { _, _ in nil })
        session.installScheduledMail(model)

        // A scheduled it; here the same fake Node answers B, which opens it to edit and so holds a copy.
        let draft = Draft(id: DraftID("drf_a"), accountID: account, from: EmailAddress("me@x.test"),
                          to: [EmailAddress("ada@x.test")], cc: [], bcc: [], subject: "Plans", bodyPlain: "Hi",
                          createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
        let receipt = try await ScheduledSendService(scheduling: scheduling, uploader: FakeNodeDraftUploader()).schedule(draft, at: Date().addingTimeInterval(3_600))
        try await held.hold(draft, revision: "4")
        await model.reload()
        _ = try await model.editSnapshot(try XCTUnwrap(model.scheduled.first))
        XCTAssertNotNil(box.drafts[draft.id]?.scheduledSendAt, "B's copy, held")

        await scheduling.setState(receipt.jobID, "failed", lastError: ScheduledSendService.heldSendReason)
        await model.reload()
        let copy = try XCTUnwrap(box.drafts[draft.id])
        XCTAssertNil(copy.scheduledSendAt, "back in B's Drafts")
        let problem = session.draftSendProblems(account)[draft.id]
        XCTAssertEqual(problem, .notSent(reason: ScheduledSendService.heldSendReason), "A's send leaves no mark for B to read")
        XCTAssertTrue(session.offersSendNow(copy, problem: problem), "on its Node, the Node refuses a second send")

        // B loses its Node: the Reconcile's last word stands, and a send would go to the provider.
        gate.availabilities[.scheduledSend] = .unavailable(reason: "fallback")
        XCTAssertFalse(session.offersSendNow(copy, problem: problem))
        XCTAssertFalse(session.sendDraftNow(copy))
        XCTAssertFalse(session.undoSend.isSendPending)
    }

    func testAFailedScheduledSendMarksItsDraftNotSent() {
        func job(_ id: String, draft: String, state: String, dueIn: TimeInterval, lastError: String? = nil) -> ScheduledMailJob {
            ScheduledMailJob(jobID: id, dueAt: Date(timeIntervalSince1970: 1_800_000_000 + dueIn),
                             content: .send(ScheduledSendPayload(draftID: draft, to: ["a@x.test"], subject: "S")),
                             state: state, lateBySeconds: nil, lastError: lastError)
        }
        let failed = ScheduledMailModel.sendOutcomes([
            job("1", draft: "drf_a", state: "failed", dueIn: 0, lastError: "Your mail provider couldn't be reached."),
            job("2", draft: "drf_b", state: "failed", dueIn: 0, lastError: "It may have been sent."),
            job("3", draft: "drf_c", state: "failed", dueIn: 0), job("4", draft: "drf_c", state: "scheduled", dueIn: 60),
            job("5", draft: "drf_d", state: "failed", dueIn: 0), job("6", draft: "drf_d", state: "done", dueIn: 60),
        ])
        XCTAssertEqual(failed.compactMapValues(\.problem), [
            DraftID("drf_a"): .notSent(reason: "Your mail provider couldn't be reached."),
            DraftID("drf_b"): .mayHaveBeenSent,
        ], "a draft scheduled again, or sent since, is not marked")
        XCTAssertEqual(failed[DraftID("drf_d")]?.at, Date(timeIntervalSince1970: 1_800_000_060), "the newest job speaks")
    }

    /// The newer outcome wins; at the same time "May have been sent" does, so an older "Not
    /// sent" never hides a send that may have gone out.
    func testTheNewestSendOutcomeWinsAndMayHaveBeenSentIsNeverHidden() {
        let earlier = Date(timeIntervalSince1970: 1_800_000_000), later = earlier.addingTimeInterval(60)
        let notSent = DraftSendOutcome(problem: .notSent(reason: nil), at: earlier)
        let mayHave = DraftSendOutcome(problem: .mayHaveBeenSent, at: later)
        XCTAssertEqual(DraftSendOutcome.newest(notSent, mayHave)?.problem, .mayHaveBeenSent)
        XCTAssertEqual(DraftSendOutcome.newest(mayHave, notSent)?.problem, .mayHaveBeenSent)
        let sentLater = DraftSendOutcome(problem: nil, at: later)
        XCTAssertNil(DraftSendOutcome.newest(notSent, sentLater)?.problem, "a later Send clears it")
        let sameTime = DraftSendOutcome(problem: .mayHaveBeenSent, at: earlier)
        XCTAssertEqual(DraftSendOutcome.newest(notSent, sameTime)?.problem, .mayHaveBeenSent)
        XCTAssertEqual(DraftSendOutcome.newest(sameTime, notSent)?.problem, .mayHaveBeenSent)
        XCTAssertEqual(DraftSendOutcome.newest(nil, notSent), notSent)
    }

    func testARuntimeWithoutAnUploaderHasNoScheduledMail() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self)
        let runtime = try fixture.deviceWideRuntime()
        defer { Task { await runtime.shutdown() } }
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .allInboxes, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        XCTAssertNil(session.scheduledMail, "no Node mail bridge: nothing to upload to")
    }
}

/// Calls `HeldLocalDrafts`' closures from tests.
@MainActor
private struct HeldLocalDraftsProbe {
    let actions: HeldLocalDrafts
    init(_ actions: HeldLocalDrafts) { self.actions = actions }
    func save(_ draft: Draft) throws { try actions.save(draft) }
    func held() -> [Draft] { actions.held() }
    func draft(_ id: DraftID) -> Draft? { actions.draft(id) }
}
