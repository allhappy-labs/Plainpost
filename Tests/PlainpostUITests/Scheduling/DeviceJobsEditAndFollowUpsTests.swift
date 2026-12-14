import Foundation
@testable import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

/// #96, the shared Scheduled model over the core's answers (`CoreScheduledMailClient`), on both apps. A Direct
/// account's Send Later that this device runs (the Mac's device job) opens for Edit and saves with its job kept; its
/// follow-ups are listed in Follow-ups (parked once due) and in Reminders (pending on sent mail), with Dismiss and
/// Remind Again. The iPhone declares no device jobs: its Node rows are as they were.
@MainActor
final class DeviceJobsEditAndFollowUpsTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let direct = AccountID("acc_direct")
    private let node = AccountID("acc_node")
    private var localStore: [DraftID: Draft] = [:]

    private func draft(_ id: String = "drf_mac", account: AccountID? = nil) -> Draft {
        Draft(id: DraftID(id), accountID: account ?? direct, from: EmailAddress("me@x.test"), to: [EmailAddress("Ada <ada@x.test>")],
              cc: [], bcc: [], subject: "Plans", bodyPlain: "Hi", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
    }

    private func model(_ core: ScriptedCore, accounts: [AccountID]? = nil,
                       gate: PerAccountFeatureGate? = nil) -> ScheduledMailModel {
        let client = CoreScheduledMailClient(request: { try core.answer($0) })
        let service = ScheduledSendService(scheduling: client, uploader: UploadForbidden(), now: { [now] in now })
        let gate = gate ?? PerAccountFeatureGate { [direct] _, account in account == direct ? .availableOnDevice : .available }
        let accounts = accounts ?? [direct]
        return ScheduledMailModel(
            service: service, gate: gate, accounts: { accounts },
            localDrafts: HeldLocalDrafts(
                draft: { [unowned self] in self.localStore[$0] },
                held: { [unowned self] in self.localStore.values.filter { $0.scheduledSendAt != nil } },
                save: { [unowned self] in self.localStore[$0.id] = $0 },
                discard: { [unowned self] in self.localStore[$0.id] = nil },
                snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }),
            sentMessageID: { _, _ in MessageID("msg_sent") },
            now: { [now] in now }, calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_GB"))
    }

    /// A Send Later of `drf_mac` this device runs, held here, in `state`.
    private func heldDeviceSend(_ core: ScriptedCore, state: String = "scheduled") {
        localStore[DraftID("drf_mac")] = draft().scheduling(sendAt: now.addingTimeInterval(3_600), followUpAt: nil, followUpAlerts: nil)
        core.sends = [.init(jobID: "sl-1", scheduleKind: .sendLater, route: .device, dueAt: now.addingTimeInterval(3_600).timeIntervalSince1970,
                            state: state, target: .init(send: .init(draftID: "drf_mac", expectedHash: String(repeating: "a", count: 64))))]
    }

    // MARK: Edit in place (the Mac's device Send Later)

    func testADeviceSendLaterOffersEditUntilItsSendStarts() async {
        let core = ScriptedCore()
        heldDeviceSend(core)
        let subject = model(core)
        await subject.reload()
        let row = subject.scheduled.first
        XCTAssertEqual(row?.isOnDevice, true)
        XCTAssertEqual(row?.canEdit, true)
        XCTAssertEqual(row.map { ScheduledRowActionsState(row: $0).actions }, [.edit, .changeTime, .sendNow, .cancel])

        core.sends[0].state = "running"
        await subject.reload()
        XCTAssertEqual(subject.scheduled.first?.canEdit, false, "a send a claim took can't be edited")
        XCTAssertEqual(subject.scheduled.first.map { ScheduledRowActionsState(row: $0).actions }, [.changeTime, .sendNow, .cancel])
    }

    func testEditingADeviceSendLaterOpensTheStoredDraftAndSavingKeepsItsJob() async throws {
        let core = ScriptedCore()
        heldDeviceSend(core)
        let subject = model(core)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)

        let opened = await subject.openForEdit(row)
        let snapshot = try XCTUnwrap(opened)
        XCTAssertEqual(snapshot.draftID, "drf_mac")
        XCTAssertTrue(subject.isOpenForEdit(row.draftID))

        // The composer's save (with the job named) already replaced the stored draft; the model uploads nothing and
        // leaves the send's job alone.
        let edited = draft().replacingContent(subject: "New plans", bodyMarkdown: "Hi again")
            .scheduling(sendAt: row.dueAt, followUpAt: nil, followUpAlerts: nil)
        localStore[edited.id] = edited
        try await subject.saveEdit(edited, jobID: row.jobID)
        XCTAssertEqual(core.writes, [], "no schedule, update or cancel: the job is kept")
        XCTAssertEqual(localStore[edited.id]?.subject, "New plans")
        XCTAssertEqual(localStore[edited.id]?.scheduledSendAt, row.dueAt, "still held")
        XCTAssertEqual(subject.scheduled.map(\.jobID), ["sl-1"])
    }

    /// #106: a Send Later whose first attempt failed waits to retry, unclaimed; the core lists it `scheduled` and takes
    /// an edit naming its job (keeping its retry). The row offers Edit and the edit opens and saves with the job named;
    /// only a claim (`running`) is sending.
    func testADeviceSendLaterWaitingToRetryOpensForEditAndSavesWithItsJob() async throws {
        let core = ScriptedCore()
        heldDeviceSend(core, state: "scheduled") // what ScheduledMail answers for a job waiting to retry
        let subject = model(core)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)
        XCTAssertEqual(row.isSending, false)
        XCTAssertEqual(ScheduledRowActionsState(row: row).actions, [.edit, .changeTime, .sendNow, .cancel])
        XCTAssertTrue(ScheduledSendService.isChangeable(state: "scheduled"))
        XCTAssertFalse(ScheduledSendService.isChangeable(state: "running"), "a claim is sending")
        XCTAssertFalse(ScheduledSendService.isChangeable(state: "failed"))

        let saves = InputLog()
        let account = Account(id: direct, displayName: "Direct", email: EmailAddress("me@x.test"), imapHost: "imap.x.test", smtpHost: "smtp.x.test")
        let composer = ComposerViewModel(
            composer: UnavailableComposerDraftHandler(), sendScheduler: RecordingSendScheduler(),
            fromAccounts: ComposerFromAccounts(
                accounts: { [account] }, defaultAccountID: { account.id }, owner: { _ in nil },
                makeComposer: { account in InputLoggingDraftHandler(account: account, log: saves) }))
        composer.configureScheduling(gate: PerAccountFeatureGate { _, _ in .availableOnDevice }, scheduledMail: subject, now: { [now] in now })
        let opened = await subject.openForEdit(row)
        XCTAssertNil(subject.errorMessage)
        composer.restore(from: try XCTUnwrap(opened))
        composer.subject = "Fixed the typo"
        let saved = await composer.saveScheduledEdit()
        XCTAssertTrue(saved, composer.displayStatusMessage)
        XCTAssertEqual(saves.inputs.last?.sendLaterJobID, "sl-1")
        XCTAssertEqual(core.writes, [], "the job and its retry are kept")

        // #110: Change Time on it, which the core takes (the new time replacing its backoff): offered, and sent as an
        // update of the job's time.
        XCTAssertTrue(ScheduledRowActionsState(row: row).isEnabled(.changeTime))
        await subject.changeTime(row, to: now.addingTimeInterval(3 * 3_600))
        XCTAssertNil(subject.errorMessage)
        XCTAssertEqual(core.writes, ["update sendLater sl-1 time"])

        // A claim took it for the retry: the row says sending and offers no Edit, and neither Change Time, Send Now
        // nor Cancel.
        core.sends[0].state = "running"
        await subject.reload()
        let sending = try XCTUnwrap(subject.scheduled.first)
        XCTAssertEqual(sending.canEdit, false)
        XCTAssertEqual(sending.isSending, true)
        XCTAssertEqual(ScheduledRowActionsState(row: sending).entries.map(\.isEnabled), [false, false, false])
    }

    func testADeviceSendLaterThatStartedSendingSaysSoInsteadOfOpening() async throws {
        let core = ScriptedCore()
        heldDeviceSend(core)
        let subject = model(core)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)
        core.sends[0].state = "running"
        let snapshot = await subject.openForEdit(row)
        XCTAssertNil(snapshot)
        XCTAssertEqual(subject.errorMessage, "Already sending")
        XCTAssertFalse(subject.isOpenForEdit(row.draftID))

        core.sends = []
        let gone = await subject.openForEdit(row)
        XCTAssertNil(gone)
        XCTAssertEqual(subject.errorMessage, "This message is no longer scheduled. It's in Drafts.")
    }

    /// Changing an edited message's reminder on this device: a new time alone moves it; new text replaces it.
    func testAnEditMovesOrReplacesTheDeviceReminder() async throws {
        let core = ScriptedCore()
        heldDeviceSend(core)
        let reminderAt = now.addingTimeInterval(90_000)
        core.followUps = [.init(jobID: "fu-1", scheduleKind: .followUp, route: .device, dueAt: reminderAt.timeIntervalSince1970,
                                state: "scheduled", target: .init(followUp: .init(draftID: "drf_mac", alerts: true, to: draft().to.map(\.rawValue),
                                                                                   subject: "Plans", from: "me@x.test")))]
        let subject = model(core)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)
        let opened = await subject.openForEdit(row)
        XCTAssertNotNil(opened)

        let later = reminderAt.addingTimeInterval(3_600)
        try await subject.saveEdit(draft().scheduling(sendAt: row.dueAt, followUpAt: later, followUpAlerts: true), jobID: row.jobID)
        XCTAssertEqual(core.writes, ["update followUp fu-1 time"], "the same reminder at a new time")

        core.writes = []
        try await subject.saveEdit(draft().replacingContent(subject: "New plans", bodyMarkdown: "Hi")
            .scheduling(sendAt: row.dueAt, followUpAt: later, followUpAlerts: true), jobID: row.jobID)
        XCTAssertEqual(core.writes.count, 2)
        XCTAssertTrue(core.writes.first?.hasPrefix("schedule followUp ") == true, "the new one first: \(core.writes)")
        XCTAssertEqual(core.writes.last, "cancel followUp fu-1")
    }

    // MARK: Follow-ups and Reminders (the Mac's device follow-ups)

    private func deviceFollowUps(_ core: ScriptedCore) {
        let firedAt = now.addingTimeInterval(-7_200)
        core.followUps = [
            .init(jobID: "fu-due", scheduleKind: .followUp, route: .device, dueAt: firedAt.timeIntervalSince1970, state: "scheduled",
                  target: .init(followUp: .init(draftID: "drf_due", alerts: true, sent: true, to: ["ada@x.test"], subject: "Due",
                                                from: "me@x.test", due: true))),
            .init(jobID: "fu-pending", scheduleKind: .followUp, route: .device, dueAt: now.addingTimeInterval(86_400).timeIntervalSince1970,
                  state: "scheduled", target: .init(followUp: .init(draftID: "drf_pending", alerts: false, sent: true, to: ["bo@x.test"],
                                                                    subject: "Pending", from: "me@x.test"))),
            // Waiting for its draft to be sent: not about a conversation yet.
            .init(jobID: "fu-unsent", scheduleKind: .followUp, route: .device, dueAt: now.addingTimeInterval(90_000).timeIntervalSince1970,
                  state: "scheduled", target: .init(followUp: .init(draftID: "drf_unsent", alerts: true, to: ["cy@x.test"], subject: "Unsent",
                                                                    from: "me@x.test"))),
        ]
    }

    func testDeviceFollowUpsAreListedInFollowUpsAndReminders() async {
        let core = ScriptedCore()
        deviceFollowUps(core)
        let subject = model(core)
        await subject.reload()
        XCTAssertEqual(subject.followUps.map(\.jobID), ["fu-due"])
        XCTAssertEqual(subject.followUps.first?.dueAt, now.addingTimeInterval(-7_200), "with the time it came due")
        XCTAssertEqual(subject.followUps.first?.isDue, true)
        XCTAssertEqual(subject.followUps.first?.isOnDevice, true)
        XCTAssertEqual(subject.followUps.first?.subject, "Due")
        XCTAssertEqual(subject.pendingFollowUps.map(\.jobID), ["fu-pending"])
        XCTAssertEqual(subject.pendingFollowUps.first?.dueAt, now.addingTimeInterval(86_400))
        XCTAssertEqual(subject.pendingFollowUps.first?.isDue, false)
        XCTAssertNil(subject.remindersError)
    }

    func testDismissAndRemindAgainOnADeviceFollowUp() async throws {
        let core = ScriptedCore()
        deviceFollowUps(core)
        let subject = model(core)
        await subject.reload()
        let due = try XCTUnwrap(subject.followUps.first)

        await subject.remindAgain(due, at: now.addingTimeInterval(3_600))
        XCTAssertEqual(core.writes, ["update followUp fu-due time"], "only a new time: the core un-parks it")

        core.writes = []
        await subject.dismiss(due)
        XCTAssertEqual(core.writes, ["cancel followUp fu-due"])
        XCTAssertFalse(subject.followUps.contains { $0.jobID == "fu-due" })

        // Opening the due one shows its sent message and dismisses it, as a Node's.
        deviceFollowUps(core)
        await subject.reload()
        core.writes = []
        let opened = await subject.open(try XCTUnwrap(subject.followUps.first))
        XCTAssertEqual(opened, MessageID("msg_sent"))
        XCTAssertEqual(core.writes, ["cancel followUp fu-due"])
    }

    /// A parked follow-up already alerted at its time: no alert waits for it.
    func testAParkedDeviceFollowUpHasNoPendingAlert() {
        let job = { (id: String, due: Bool?) in
            CoreAPIV1.CoreJob(jobID: id, jobKind: .directFollowUp, accountID: "acc_direct", dueAt: 100, runAt: 100, state: .scheduled,
                              attempts: 0, createdAt: 50, followUp: .init(draftID: "drf_\(id)", alerts: true, due: due))
        }
        let alerts = DeviceJobAlerts(jobs: [job("pending", nil), job("parked", true)]) { _ in nil }
        XCTAssertEqual(alerts.followUps.map(\.jobID), ["pending"])
    }

    // MARK: The iPhone: no device jobs, its rows as they were

    func testTheIPhonesNodeRowsAreUnchanged() async throws {
        XCTAssertEqual(PlainpostDevicePlatform.iPhone.deviceJobs, [], "the iPhone runs no device jobs")
        let core = ScriptedCore()
        localStore[DraftID("drf_node")] = draft("drf_node", account: node)
            .scheduling(sendAt: now.addingTimeInterval(3_600), followUpAt: nil, followUpAlerts: nil)
        let firedAt = now.addingTimeInterval(-600)
        core.route = .node
        core.sends = [.init(jobID: "node-send", scheduleKind: .sendLater, route: .node, dueAt: now.addingTimeInterval(3_600).timeIntervalSince1970,
                            state: "scheduled", target: .init(send: .init(draftID: "drf_node", to: ["ada@x.test"], subject: "Plans", undoSend: false)))]
        core.followUps = [
            .init(jobID: "fu-node.due.\(Int(firedAt.timeIntervalSince1970))", scheduleKind: .followUp, route: .node,
                  dueAt: now.addingTimeInterval(1_000_000).timeIntervalSince1970, state: "scheduled",
                  target: .init(followUp: .init(draftID: "drf_old", followUpID: "fu-node", alerts: true, sent: true, to: ["ada@x.test"],
                                                subject: "Old", due: true))),
            .init(jobID: "fu-waiting", scheduleKind: .followUp, route: .node, dueAt: now.addingTimeInterval(86_400).timeIntervalSince1970,
                  state: "scheduled", target: .init(followUp: .init(draftID: "drf_other", followUpID: "fu-waiting", alerts: true, sent: true,
                                                                    to: ["bo@x.test"], subject: "Other"))),
        ]
        let subject = model(core, accounts: [node], gate: PerAccountFeatureGate { _, _ in .available })
        await subject.reload()

        let row = try XCTUnwrap(subject.scheduled.first)
        XCTAssertEqual(row, ScheduledSendRow(jobID: "node-send", accountID: node, draftID: DraftID("drf_node"),
                                             recipients: ScheduledMailRecipients.label(["ada@x.test"]),
                                             subject: "Plans", dueAt: now.addingTimeInterval(3_600), isSending: false, canEdit: true))
        XCTAssertNil(row.origin)
        XCTAssertEqual(ScheduledRowActionsState(row: row).entries, [.edit, .changeTime, .sendNow, .cancel].map {
            ScheduledRowActionsState.Entry(action: $0, isEnabled: true)
        }, "a Node's scheduled row offers Edit and Change Time as before (#110 changes only device jobs)")
        XCTAssertEqual(subject.followUps, [FollowUpRow(
            jobID: "fu-node.due.\(Int(firedAt.timeIntervalSince1970))", accountID: node, followUpID: "fu-node", draftID: DraftID("drf_old"),
            recipients: ScheduledMailRecipients.label(["ada@x.test"]), subject: "Old", to: ["ada@x.test"], alerts: true, dueAt: firedAt)])
        XCTAssertEqual(subject.pendingFollowUps, [FollowUpRow(
            jobID: "fu-waiting", accountID: node, followUpID: "fu-waiting", draftID: DraftID("drf_other"),
            recipients: ScheduledMailRecipients.label(["bo@x.test"]),
            subject: "Other", to: ["bo@x.test"], alerts: true, dueAt: now.addingTimeInterval(86_400), isDue: false)])

        // Remind Again on a Node follow-up still sends its payload, as before.
        await subject.remindAgain(try XCTUnwrap(subject.followUps.first), at: now.addingTimeInterval(3_600))
        XCTAssertEqual(core.writes, ["update followUp fu-node.due.\(Int(firedAt.timeIntervalSince1970)) time+target"])
    }

    // MARK: The composer names the job (Mac) or doesn't (a Node's edit)

    func testTheComposersSaveOfADeviceSendLaterNamesItsJob() async throws {
        let core = ScriptedCore()
        heldDeviceSend(core)
        let subject = model(core)
        await subject.reload()
        let row = try XCTUnwrap(subject.scheduled.first)
        let saves = InputLog()
        let account = Account(id: direct, displayName: "Direct", email: EmailAddress("me@x.test"), imapHost: "imap.x.test", smtpHost: "smtp.x.test")
        let composer = ComposerViewModel(
            composer: UnavailableComposerDraftHandler(), sendScheduler: RecordingSendScheduler(),
            fromAccounts: ComposerFromAccounts(
                accounts: { [account] }, defaultAccountID: { account.id }, owner: { _ in nil },
                makeComposer: { account in InputLoggingDraftHandler(account: account, log: saves) }))
        composer.configureScheduling(gate: PerAccountFeatureGate { _, _ in .availableOnDevice }, scheduledMail: subject, now: { [now] in now })
        let opened = await subject.openForEdit(row)
        composer.restore(from: try XCTUnwrap(opened))
        XCTAssertEqual(composer.heldScheduledSend?.jobID, "sl-1", "edits in place")
        composer.subject = "New plans"
        let saved = await composer.saveScheduledEdit()
        XCTAssertTrue(saved, composer.displayStatusMessage)
        XCTAssertEqual(saves.inputs.last?.sendLaterJobID, "sl-1")
        XCTAssertEqual(saves.inputs.last?.subject, "New plans")
        XCTAssertEqual(core.writes, [])

        // Save Draft (⌘S) or Keep Draft on close saves the same way: the job is named, never a plain save.
        composer.subject = "Newer plans"
        try await composer.saveDraft()
        XCTAssertEqual(saves.inputs.last?.sendLaterJobID, "sl-1")
        XCTAssertEqual(saves.inputs.last?.subject, "Newer plans")

        // The core refused it (the send started meanwhile): the copy is the core's, and the edit stays open.
        saves.refusal = "This message is already sending, so it can't be changed."
        composer.subject = "Too late"
        let refused = await composer.saveScheduledEdit()
        XCTAssertFalse(refused)
        XCTAssertEqual(composer.displayStatusMessage, "This message is already sending, so it can't be changed.")
    }
}

/// The core's answers for the routed scheduling calls, from the jobs a test sets; `writes` logs each write.
private final class ScriptedCore: @unchecked Sendable {
    private let lock = NSLock()
    private var _sends: [CoreAPIV1.ScheduledMailJob] = []
    private var _followUps: [CoreAPIV1.ScheduledMailJob] = []
    private var _writes: [String] = []
    var route: CoreAPIV1.MailScheduleRoute = .device

    var sends: [CoreAPIV1.ScheduledMailJob] {
        get { lock.withLock { _sends } }
        set { lock.withLock { _sends = newValue } }
    }
    var followUps: [CoreAPIV1.ScheduledMailJob] {
        get { lock.withLock { _followUps } }
        set { lock.withLock { _followUps = newValue } }
    }
    var writes: [String] {
        get { lock.withLock { _writes } }
        set { lock.withLock { _writes = newValue } }
    }

    func answer(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        let applied = CoreAPIV1.Result.scheduleMailResult(.init(outcome: .applied, route: route))
        switch request {
        case let .scheduledMail(read):
            let jobs: [CoreAPIV1.ScheduledMailJob] = switch read.scheduleKind {
            case .sendLater: sends
            case .followUp: followUps
            default: []
            }
            return .scheduledMailResult(.init(outcome: .applied, route: route, jobs: jobs))
        case let .scheduleMail(schedule):
            writes.append("schedule \(schedule.scheduleKind.rawValue) \(schedule.jobID)")
            return applied
        case let .updateScheduledMail(update):
            writes.append("update \(update.scheduleKind.rawValue) \(update.jobID) \(update.target == nil ? "time" : "time+target")")
            return applied
        case let .cancelScheduledMail(cancel):
            writes.append("cancel \(cancel.scheduleKind.rawValue) \(cancel.jobID)")
            lock.withLock {
                _followUps.removeAll { $0.jobID == cancel.jobID }
                _sends.removeAll { $0.jobID == cancel.jobID }
            }
            return applied
        default:
            throw ScheduledMailError.invalid
        }
    }
}

/// A device Send Later uploads nothing.
private struct UploadForbidden: NodeDraftUploading {
    func upload(_ draft: Draft, baseRevision: String?) async throws -> NodeDraftUploadOutcome {
        XCTFail("a device job's draft never goes to a Node")
        return .failed("no Node")
    }
}

private final class InputLog: @unchecked Sendable {
    private let lock = NSLock()
    private var _inputs: [ComposerDraftInput] = []
    private var _refusal: String?
    var inputs: [ComposerDraftInput] { lock.withLock { _inputs } }
    var refusal: String? {
        get { lock.withLock { _refusal } }
        set { lock.withLock { _refusal = newValue } }
    }
    func append(_ input: ComposerDraftInput) { lock.withLock { _inputs.append(input) } }
}

/// Saves as the runtime's per-account handler does, logging each input; a set refusal is the core's.
private final class InputLoggingDraftHandler: ComposerDraftSessionHandling, @unchecked Sendable {
    private let account: Account
    private let log: InputLog
    private let identity = ComposerDraftIdentity()

    init(account: Account, log: InputLog) {
        self.account = account
        self.log = log
    }

    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        if let refusal = log.refusal { throw PlainpostError.validationFailed(refusal) }
        log.append(input)
        return try ComposerDraftBuilder.makeDraft(
            input: input, id: identity.current(orCreate: { DraftID("drf_\(UUID().uuidString.lowercased())") }),
            accountID: account.id, from: account.email,
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
    }

    func beginNewDraftSession() { identity.reset() }
    func restoreDraftSession(draftID: String, revision: Int64?) { identity.restore(DraftID(draftID), revision: revision) }
    func discardDraft(draftID: String) throws { identity.reset() }
}
