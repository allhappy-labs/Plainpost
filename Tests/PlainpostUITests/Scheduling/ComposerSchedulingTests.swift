import Observation
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// The device's draft store, shared by the composer's draft handler and the model's
/// `HeldLocalDrafts`, as the runtime's SQLite store is.
@MainActor
final class SchedulingDraftBox {
    var drafts: [DraftID: Draft] = [:]
}

/// One account's drafts, one draft ID per message (like the runtime's per-account handler).
final class SchedulingTestDraftHandler: ComposerDraftSessionHandling, @unchecked Sendable {
    private let account: Account
    private let save: @Sendable (Draft) -> Void
    private let remove: @Sendable (DraftID) -> Void
    private let identity = ComposerDraftIdentity()

    init(account: Account, save: @escaping @Sendable (Draft) -> Void, remove: @escaping @Sendable (DraftID) -> Void) {
        self.account = account
        self.save = save
        self.remove = remove
    }

    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        let draft = try ComposerDraftBuilder.makeDraft(
            input: input, id: identity.current(orCreate: { DraftID("drf_\(UUID().uuidString.lowercased())") }),
            accountID: account.id, from: account.email,
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
        save(draft)
        return draft
    }

    func beginNewDraftSession() { identity.reset() }
    func restoreDraftSession(draftID: String, revision: Int64?) { identity.restore(DraftID(draftID), revision: revision) }
    func discardDraft(draftID: String) throws {
        remove(DraftID(draftID))
        identity.reset()
    }
}

/// Records what the composer hands to the ordinary send.
@MainActor
final class RecordingSendScheduler: ComposerSendScheduling {
    var isSendPending = false
    private(set) var scheduled: [Draft] = []

    func schedule(draft: Draft, restoring snapshot: ComposerRestoreSnapshot) -> Bool {
        scheduled.append(draft)
        return true
    }
}

@MainActor
enum ComposerSchedulingFixtures {
    static let node = Account(id: AccountID("acc_node"), displayName: "Node", email: EmailAddress("node@x.test"),
                              imapHost: "imap.x.test", smtpHost: "smtp.x.test")
    static let direct = Account(id: AccountID("acc_direct"), displayName: "Direct", email: EmailAddress("direct@x.test"),
                                imapHost: "imap.x.test", smtpHost: "smtp.x.test")

    /// A composer that sends from the Node and the Direct account, saving into `box`.
    static func twoAccountComposer(defaultAccount: AccountID, box: SchedulingDraftBox,
                                   sendScheduler: RecordingSendScheduler = RecordingSendScheduler()) -> ComposerViewModel {
        let accounts = [node, direct]
        return ComposerViewModel(
            composer: UnavailableComposerDraftHandler(),
            sendScheduler: sendScheduler,
            fromAccounts: ComposerFromAccounts(
                accounts: { accounts }, defaultAccountID: { defaultAccount }, owner: { _ in nil },
                makeComposer: { account in
                    SchedulingTestDraftHandler(
                        account: account,
                        save: { draft in MainActor.assumeIsolated { box.drafts[draft.id] = draft } },
                        remove: { id in MainActor.assumeIsolated { box.drafts[id] = nil } })
                }
            )
        )
    }
}

@MainActor
final class ComposerSchedulingTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let node = AccountID("acc_node")
    private let direct = AccountID("acc_direct")
    private var availability: [AccountID: SyncNodeFeatureAvailability] = [:]
    /// This device's drafts: the composer saves here and the model's `HeldLocalDrafts` reads here.
    private let box = SchedulingDraftBox()
    private var heldStore: [DraftID: Draft] {
        get { box.drafts }
        set { box.drafts = newValue }
    }

    private func makeScheduledMail(_ gate: any SyncNodeFeatureGating, scheduling: FakeNodeSchedulingClient,
                                   uploader: FakeNodeDraftUploader, held: FakeNodeHeldDraftReader) -> ScheduledMailModel {
        let service = ScheduledSendService(scheduling: scheduling, uploader: uploader, heldDrafts: held, now: { [now] in now })
        let box = box
        let localDrafts = HeldLocalDrafts(
            draft: { box.drafts[$0] },
            held: { box.drafts.values.filter { $0.scheduledSendAt != nil } },
            save: { box.drafts[$0.id] = $0 },
            discard: { box.drafts[$0.id] = nil },
            snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }
        )
        return ScheduledMailModel(service: service, gate: gate, accounts: { [node, direct] in [node, direct] },
                                  localDrafts: localDrafts, sentMessageID: { _, _ in nil }, now: { [now] in now })
    }

    private func makeComposer(sendScheduler: RecordingSendScheduler = RecordingSendScheduler())
        -> (ComposerViewModel, FakeNodeSchedulingClient, ScheduledMailModel, FakeNodeDraftUploader, FakeNodeHeldDraftReader) {
        availability = [node: .available, direct: .hidden]
        let gate = PerAccountFeatureGate { [unowned self] _, account in self.availability[account] ?? .hidden }
        let scheduling = FakeNodeSchedulingClient()
        let uploader = FakeNodeDraftUploader()
        let held = FakeNodeHeldDraftReader()
        let scheduledMail = makeScheduledMail(gate, scheduling: scheduling, uploader: uploader, held: held)
        let composer = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: node, box: box, sendScheduler: sendScheduler)
        composer.configureScheduling(gate: gate, scheduledMail: scheduledMail, now: { [now] in now })
        composer.to = "ada@x.test"
        composer.subject = "Plans"
        composer.bodyMarkdown = "Hi"
        return (composer, scheduling, scheduledMail, uploader, held)
    }

    private func secondComposer(_ scheduledMail: ScheduledMailModel,
                                sendScheduler: RecordingSendScheduler = RecordingSendScheduler()) -> ComposerViewModel {
        let composer = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: node, box: box, sendScheduler: sendScheduler)
        composer.configureScheduling(gate: PerAccountFeatureGate { _, _ in .available }, scheduledMail: scheduledMail, now: { [now] in now })
        return composer
    }

    func testSendLaterSchedulesAndClosesTheComposer() async throws {
        let (composer, scheduling, scheduledMail, uploader, _) = makeComposer()
        XCTAssertEqual(composer.sendLaterAvailability, .available)
        let scheduled = await composer.sendLater(at: now.addingTimeInterval(3_600))
        XCTAssertTrue(scheduled)
        XCTAssertTrue(composer.isSendScheduled)
        let stored = await scheduling.stored
        XCTAssertEqual(stored.count, 1)
        XCTAssertNotNil(scheduledMail.notice)
        let draftID = DraftID(try XCTUnwrap(composer.lastDraftID))
        XCTAssertEqual(heldStore[draftID]?.scheduledSendAt, now.addingTimeInterval(3_600), "the local copy is held")
        XCTAssertEqual(uploader.uploaded.first?.bodyMarkdown, "Hi")
    }

    func testFormattingAndBccTravelWithTheUpload() async throws {
        let (composer, _, _, uploader, _) = makeComposer()
        composer.bcc = "boss@x.test"
        composer.bodyMarkdown = "See you **Monday**"
        _ = await composer.sendLater(at: now.addingTimeInterval(3_600))
        XCTAssertEqual(uploader.uploaded.first?.bodyMarkdown, "See you **Monday**")
        XCTAssertEqual(uploader.uploaded.first?.bcc, [EmailAddress("boss@x.test")])
    }

    func testSendLaterInThePastIsRefusedWithTheReason() async {
        let (composer, scheduling, _, uploader, _) = makeComposer()
        let scheduled = await composer.sendLater(at: now)
        XCTAssertFalse(scheduled)
        XCTAssertEqual(composer.displayStatusMessage, "That time has passed. Pick another.")
        let stored = await scheduling.stored
        XCTAssertTrue(stored.isEmpty)
        XCTAssertTrue(uploader.uploaded.isEmpty)
    }

    func testAReminderAtOrBeforeTheSendTimeIsRefusedBeforeUploading() async {
        let (composer, scheduling, _, uploader, _) = makeComposer()
        composer.setFollowUp(now.addingTimeInterval(3_600))
        let scheduled = await composer.sendLater(at: now.addingTimeInterval(3_600))
        XCTAssertFalse(scheduled)
        XCTAssertEqual(composer.displayStatusMessage, "Pick a reminder time after the send time.")
        XCTAssertTrue(uploader.uploaded.isEmpty)
        let stored = await scheduling.stored
        XCTAssertTrue(stored.isEmpty)
    }

    func testFallbackShowsSendLaterDisabledWithTheReason() async {
        let (composer, scheduling, _, uploader, _) = makeComposer()
        availability[node] = .unavailable(reason: "Your own server isn't reachable")
        // The views re-read the gate when compose opens, the app returns, or the send options open.
        composer.refreshSchedulingAvailability()
        XCTAssertEqual(composer.sendLaterAvailability, .unavailable(reason: "Your own server isn't reachable"))
        XCTAssertFalse(composer.canSendLater)
        let scheduled = await composer.sendLater(at: now.addingTimeInterval(3_600))
        XCTAssertFalse(scheduled)
        XCTAssertEqual(composer.displayStatusMessage, "Your own server isn't reachable")
        let stored = await scheduling.stored
        XCTAssertTrue(stored.isEmpty, "nothing is queued")
        XCTAssertTrue(uploader.uploaded.isEmpty)
    }

    func testAnUnconfirmedRowCannotBeEditedInPlace() async throws {
        let (composer, scheduling, scheduledMail, _, _) = makeComposer()
        _ = await composer.sendLater(at: now.addingTimeInterval(3_600))
        await scheduling.setUnreachable(true)
        await scheduledMail.reload()
        await scheduling.setUnreachable(false)
        let row = try XCTUnwrap(scheduledMail.scheduled.first)
        XCTAssertFalse(row.isConfirmed)
        scheduledMail.dismissNotice()

        let editor = secondComposer(scheduledMail)
        editor.beginEditingScheduledSend(row)

        XCTAssertNil(editor.heldScheduledSend, "the stand-in job ID never becomes the composer's edit target")
        XCTAssertEqual(scheduledMail.notice?.title, ScheduledMailModel.unconfirmedActionNotice)
    }

    func testRemindMeIsDisabledUntilTheComposerCanSend() {
        let (composer, _, _, _, _) = makeComposer()
        XCTAssertEqual(composer.followUpAvailability, .available)
        XCTAssertTrue(composer.canRemindMe)
        composer.to = ""
        XCTAssertFalse(composer.canSend)
        XCTAssertFalse(composer.canRemindMe, "no recipient: nothing could be sent with a reminder")
        composer.to = "ada@x.test"
        composer.bodyMarkdown = ""
        XCTAssertFalse(composer.canRemindMe, "no body")
    }

    func testTheSendButtonBecomesSaveWhileEditingAScheduledMessage() async throws {
        let (writer, _, scheduledMail, _, held) = makeComposer()
        XCTAssertEqual(writer.sendActionTitle, "Send")
        XCTAssertEqual(writer.sendActionSymbol(sending: "arrow.up"), "arrow.up")
        XCTAssertTrue(writer.canPerformSendAction)
        _ = await writer.sendLater(at: now.addingTimeInterval(3_600))
        let draftID = DraftID(try XCTUnwrap(writer.lastDraftID))
        try await held.hold(try XCTUnwrap(heldStore[draftID]), revision: "6")
        let snapshot = try await scheduledMail.editSnapshot(try XCTUnwrap(scheduledMail.scheduled.first))
        let second = secondComposer(scheduledMail)
        second.restore(from: snapshot)
        XCTAssertEqual(second.sendActionTitle, "Save")
        XCTAssertEqual(second.sendActionSymbol(sending: "arrow.up"), "checkmark")
        XCTAssertEqual(second.canPerformSendAction, second.canSaveDraft)
        second.subject = "Changed"
        let done = await second.performSendAction()
        XCTAssertTrue(done, "an in-place edit saves instead of sending")
        XCTAssertEqual(second.heldScheduledSend?.draftID, draftID, "and stays a scheduled message")
    }

    func testPerformSendActionSendsAnOrdinaryMessage() async {
        let scheduler = RecordingSendScheduler()
        let (composer, _, _, _, _) = makeComposer(sendScheduler: scheduler)
        let done = await composer.performSendAction()
        XCTAssertTrue(done)
        XCTAssertEqual(scheduler.scheduled.count, 1)
    }

    func testTheScheduleMenuAppearsOnlyWhereTheFromAccountOffersSomething() {
        let (composer, _, _, _, _) = makeComposer()
        XCTAssertTrue(composer.offersScheduleMenu)
        XCTAssertEqual(composer.scheduleMenuSymbol, "clock")
        composer.setFollowUp(now.addingTimeInterval(86_400))
        XCTAssertEqual(composer.scheduleMenuSymbol, "bell.badge")
        composer.selectFromAccount(direct)
        XCTAssertFalse(composer.offersScheduleMenu, "a Direct account gets no menu at all")
    }

    func testTheMenuFollowsTheGateWhenTheNodeGoesToFallbackWhileComposeIsOpen() {
        let gate = PerAccountFeatureGate { _, _ in .available }
        let scheduledMail = makeScheduledMail(gate, scheduling: FakeNodeSchedulingClient(), uploader: FakeNodeDraftUploader(),
                                              held: FakeNodeHeldDraftReader())
        let composer = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: node, box: box)
        composer.configureScheduling(gate: gate, scheduledMail: scheduledMail, now: { [now] in now })
        composer.refreshSchedulingAvailability()
        XCTAssertEqual(gate.refreshCount, 1, "the views re-read the gate outside any body")
        XCTAssertEqual(composer.sendLaterAvailability, .available)
    }

    func testAChangeTheGateAnnouncesRedrawsTheComposerWithTheNewAnswer() {
        var answer = SyncNodeFeatureAvailability.available
        let gate = PerAccountFeatureGate { _, _ in answer }
        let scheduledMail = makeScheduledMail(gate, scheduling: FakeNodeSchedulingClient(), uploader: FakeNodeDraftUploader(),
                                              held: FakeNodeHeldDraftReader())
        let composer = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: node, box: box)
        composer.configureScheduling(gate: gate, scheduledMail: scheduledMail, now: { [now] in now })
        let redraws = ObservationLog()
        withObservationTracking { _ = composer.sendLaterAvailability } onChange: { redraws.note() }

        answer = .unavailable(reason: "Your own server isn't reachable")
        XCTAssertEqual(composer.sendLaterAvailability, .available, "a read answers from the cache, not the gate")
        gate.announceChange()
        XCTAssertEqual(redraws.count, 1, "a change the gate announces redraws what read it")
        XCTAssertEqual(composer.sendLaterAvailability, .unavailable(reason: "Your own server isn't reachable"))
    }

    func testReadingAvailabilityNeverAsksTheGate() {
        var asks = 0
        let gate = PerAccountFeatureGate { _, _ in
            asks += 1
            return .available
        }
        let scheduledMail = makeScheduledMail(gate, scheduling: FakeNodeSchedulingClient(), uploader: FakeNodeDraftUploader(),
                                              held: FakeNodeHeldDraftReader())
        let composer = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: node, box: box)
        composer.configureScheduling(gate: gate, scheduledMail: scheduledMail, now: { [now] in now })
        let asked = asks
        for _ in 0..<20 {
            // What a body reads, as often as SwiftUI renders it.
            _ = composer.offersScheduleMenu
            _ = composer.canSendLater
            _ = ComposerScheduleMenuState(composer: composer).items
        }
        XCTAssertEqual(asks, asked, "rendering reads the cached answers; the gate (and its store reads) stay untouched")
    }

    func testTheThreeDayReminderPresetShowsOnlyWhereRemindersDo() {
        let now = Date(timeIntervalSince1970: 1_792_400_000)
        let node = ComposerScheduleMenuState(sendLater: .available, followUp: .available, hasReminder: false, reminderText: nil)
            .sendOptions(canSendLater: true, canRemind: true, presets: [], now: now)
        XCTAssertTrue(node.contains(.remindIfNoReply(date: now.addingTimeInterval(3 * 86_400), enabled: true, footnote: nil)))
        XCTAssertTrue(node.contains(.pickSendLaterDate(enabled: true, footnote: nil)))

        let direct = ComposerScheduleMenuState(sendLater: .hidden, followUp: .hidden, hasReminder: false, reminderText: nil)
            .sendOptions(canSendLater: false, canRemind: true, presets: [], now: now)
        XCTAssertEqual(direct, [], "a Direct account's sheet has nothing scheduled")

        let fallback = ComposerScheduleMenuState(sendLater: .unavailable(reason: "r"), followUp: .unavailable(reason: "r"),
                                                 hasReminder: false, reminderText: nil)
            .sendOptions(canSendLater: false, canRemind: true, presets: [], now: now)
        XCTAssertTrue(fallback.contains(.remindIfNoReply(date: now.addingTimeInterval(3 * 86_400), enabled: false, footnote: "r")),
                      "an unreachable Node shows it disabled with the reason")
    }

    func testTheSendLaterPresetsListInTheSheetWhenAvailable() {
        let now = Date(timeIntervalSince1970: 1_792_400_000)
        let preset = TimePreset(id: .tomorrowMorning, title: "Tomorrow Morning", date: now.addingTimeInterval(50_000), trailingText: "Tue 09:00")
        let rows = ComposerScheduleMenuState(sendLater: .available, followUp: .hidden, hasReminder: false, reminderText: nil)
            .sendOptions(canSendLater: true, canRemind: true, presets: [preset], now: now)
        XCTAssertEqual(rows, [.sendLaterPreset(preset, enabled: true), .pickSendLaterDate(enabled: true, footnote: nil)])
    }

    func testSwitchingFromToAnAccountWithoutRemindersClearsTheReminderWithANotice() {
        let (composer, _, _, _, _) = makeComposer()
        composer.setFollowUp(now.addingTimeInterval(86_400))
        XCTAssertNotNil(composer.followUpAt)
        composer.selectFromAccount(direct)
        XCTAssertNil(composer.followUpAt)
        XCTAssertEqual(composer.schedulingNotice, "Reminders aren't available from direct@x.test, so the reminder was removed.")
        XCTAssertEqual(composer.displayStatusMessage, "Reminders aren't available from direct@x.test, so the reminder was removed.")
        XCTAssertEqual(composer.sendLaterAvailability, .hidden, "Direct accounts hide Send Later")
        XCTAssertEqual(composer.followUpAvailability, .hidden)
    }

    func testWithoutSchedulingConfiguredEverythingIsHidden() {
        let composer = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: node, box: box)
        XCTAssertEqual(composer.sendLaterAvailability, .hidden)
        XCTAssertEqual(composer.followUpAvailability, .hidden)
        XCTAssertFalse(composer.canSendLater)
    }

    func testTheReminderTravelsWithAnImmediateSendDraft() async throws {
        let (composer, _, _, _, _) = makeComposer()
        composer.setFollowUp(now.addingTimeInterval(86_400))
        composer.followUpAlerts = false
        let draft = try composer.draftForSchedulingTests()
        XCTAssertEqual(draft.followUpAt, now.addingTimeInterval(86_400))
        XCTAssertEqual(draft.followUpAlerts, false)
        XCTAssertNil(draft.scheduledSendAt)
    }

    func testDeliveredDraftsWithAReminderScheduleTheirFollowUp() async throws {
        let (composer, scheduling, scheduledMail, _, _) = makeComposer()
        composer.setFollowUp(now.addingTimeInterval(86_400))
        let draft = try composer.draftForSchedulingTests()
        await scheduledMail.followUpAfterSend(draft)
        let jobs = try await scheduling.jobs(kind: .followUp, accountID: node)
        XCTAssertEqual(jobs.count, 1)
    }

    func testASecondDevicesComposerEditsAScheduledMessageInPlace() async throws {
        let (writer, _, scheduledMail, uploader, held) = makeComposer()
        writer.bodyMarkdown = "See you **Monday**"
        _ = await writer.sendLater(at: now.addingTimeInterval(3_600))
        let draftID = DraftID(try XCTUnwrap(writer.lastDraftID))
        try await held.hold(try XCTUnwrap(heldStore[draftID]), revision: "6")
        heldStore[draftID] = nil // the second device has no local copy
        let row = try XCTUnwrap(scheduledMail.scheduled.first)

        let snapshot = try await scheduledMail.editSnapshot(row)
        let second = secondComposer(scheduledMail)
        second.restore(from: snapshot)
        XCTAssertEqual(second.heldScheduledSend?.jobID, row.jobID, "opened from Scheduled, it edits in place")
        XCTAssertEqual(second.subject, "Plans")
        XCTAssertEqual(second.bodyMarkdown, "See you **Monday**", "the formatting made it to the other device")

        second.subject = "New plans"
        let saved = await second.saveScheduledEdit()
        XCTAssertTrue(saved, second.displayStatusMessage)
        XCTAssertEqual(uploader.bases.last, "6")
        XCTAssertEqual(uploader.uploaded.last?.subject, "New plans")
        XCTAssertEqual(uploader.uploaded.last?.id, draftID, "the same message, edited in place")
        XCTAssertEqual(heldStore[draftID]?.scheduledSendAt, row.dueAt, "still held, out of Drafts")
    }

    func testAnEditSavedThroughTheComposerWhileRemindersAreUnavailableKeepsTheReminder() async throws {
        let (writer, _, scheduledMail, _, held) = makeComposer()
        let reminderAt = now.addingTimeInterval(90_000)
        writer.setFollowUp(reminderAt)
        _ = await writer.sendLater(at: now.addingTimeInterval(3_600))
        let draftID = DraftID(try XCTUnwrap(writer.lastDraftID))
        try await held.hold(try XCTUnwrap(heldStore[draftID]), revision: "6")
        let row = try XCTUnwrap(scheduledMail.scheduled.first)

        // Reminders are unavailable where the edit is made (the Node is away for them).
        let editor = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: node, box: box)
        editor.configureScheduling(
            gate: PerAccountFeatureGate { feature, _ in feature == .followUp ? .unavailable(reason: "No reminders now") : .available },
            scheduledMail: scheduledMail, now: { [now] in now })
        editor.restore(from: try await scheduledMail.editSnapshot(row))
        editor.subject = "New plans"
        let saved = await editor.saveScheduledEdit()
        XCTAssertTrue(saved, editor.displayStatusMessage)

        XCTAssertEqual(heldStore[draftID]?.subject, "New plans")
        XCTAssertEqual(heldStore[draftID]?.followUpAt, reminderAt, "the composer dropped it; the copy keeps it")
        let reminder = try await scheduledMail.service.reminder(for: draftID, accountID: node)
        XCTAssertEqual(reminder?.dueAt, reminderAt, "and so does the Node")
    }

    func testAConflictingSaveShowsTheOtherDevicesVersion() async throws {
        let (writer, _, scheduledMail, uploader, held) = makeComposer()
        _ = await writer.sendLater(at: now.addingTimeInterval(3_600))
        let draftID = DraftID(try XCTUnwrap(writer.lastDraftID))
        let original = try XCTUnwrap(heldStore[draftID])
        try await held.hold(original, revision: "6")
        let row = try XCTUnwrap(scheduledMail.scheduled.first)
        let editor = secondComposer(scheduledMail)
        editor.restore(from: try await scheduledMail.editSnapshot(row))

        let theirs = original.replacingContent(subject: "iPad's plans", bodyMarkdown: "Bring **notes**")
        try await held.hold(theirs, revision: "8")
        uploader.nodeRevision = "8"
        editor.subject = "Mine"
        let saved = await editor.saveScheduledEdit()
        XCTAssertFalse(saved)
        XCTAssertEqual(editor.displayStatusMessage, "This message was changed on another device")
        XCTAssertEqual(editor.subject, "iPad's plans", "the latest version is reloaded")
        XCTAssertEqual(editor.bodyMarkdown, "Bring **notes**", "with its formatting")
        XCTAssertEqual(editor.heldScheduledSend?.jobID, row.jobID, "still editing in place")
    }

    func testRestoringAHeldDraftWithoutOpeningItFromScheduledDoesNotEditInPlace() async throws {
        let (composer, _, scheduledMail, _, _) = makeComposer()
        _ = await composer.sendLater(at: now.addingTimeInterval(3_600))
        let reopened = secondComposer(scheduledMail)
        reopened.restore(from: ComposerRestoreSnapshot(to: "ada@x.test", cc: "", bcc: "", subject: "Plans", bodyMarkdown: "Hi",
                                                       presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true,
                                                       draftID: composer.lastDraftID, fromAccountID: node))
        XCTAssertNil(reopened.heldScheduledSend, "edit mode needs the Node's revision, which only Scheduled's open fetches")
    }

    func testSendOnAScheduledMessageCancelsItsJobFirstThenSendsOrdinarily() async throws {
        let (writer, scheduling, scheduledMail, _, held) = makeComposer()
        writer.setFollowUp(now.addingTimeInterval(86_400))
        _ = await writer.sendLater(at: now.addingTimeInterval(3_600))
        let draftID = DraftID(try XCTUnwrap(writer.lastDraftID))
        try await held.hold(try XCTUnwrap(heldStore[draftID]), revision: "6")
        let row = try XCTUnwrap(scheduledMail.scheduled.first)
        let sender = RecordingSendScheduler()
        let editor = secondComposer(scheduledMail, sendScheduler: sender)
        editor.restore(from: try await scheduledMail.editSnapshot(row))
        XCTAssertEqual(editor.followUpAt, now.addingTimeInterval(86_400), "the Node's reminder")

        let sent = try await editor.send()
        XCTAssertTrue(sent)
        let job = await scheduling.job(row.jobID)
        XCTAssertEqual(job?.state, "cancelled", "the job is cancelled before the ordinary send, never left behind")
        XCTAssertEqual(sender.scheduled.map(\.id), [draftID])
        XCTAssertNil(sender.scheduled.first?.scheduledSendAt)
        XCTAssertEqual(sender.scheduled.first?.followUpAt, now.addingTimeInterval(86_400), "its reminder goes with the ordinary send")
        XCTAssertNil(editor.heldScheduledSend)
    }

    func testSendOnAScheduledMessageRetriedAfterALostCancelAnswerSends() async throws {
        let (writer, scheduling, scheduledMail, _, held) = makeComposer()
        _ = await writer.sendLater(at: now.addingTimeInterval(3_600))
        let draftID = DraftID(try XCTUnwrap(writer.lastDraftID))
        try await held.hold(try XCTUnwrap(heldStore[draftID]), revision: "6")
        let row = try XCTUnwrap(scheduledMail.scheduled.first)
        let sender = RecordingSendScheduler()
        let editor = secondComposer(scheduledMail, sendScheduler: sender)
        editor.restore(from: try await scheduledMail.editSnapshot(row))

        await scheduling.loseTheNextCancelAnswer()
        var sent = try await editor.send()
        XCTAssertFalse(sent)
        XCTAssertEqual(editor.displayStatusMessage, "Your own server isn't reachable")
        XCTAssertTrue(sender.scheduled.isEmpty)

        sent = try await editor.send() // the job is already cancelled: that counts
        XCTAssertTrue(sent, editor.displayStatusMessage)
        XCTAssertEqual(sender.scheduled.map(\.id), [draftID], "sent once")
    }

    func testAnImmediateSendWhileRemindersAreUnavailableSaysTheReminderWasntSet() async throws {
        let sender = RecordingSendScheduler()
        let (composer, _, _, _, _) = makeComposer(sendScheduler: sender)
        composer.setFollowUp(now.addingTimeInterval(86_400))
        availability[node] = .unavailable(reason: "Your own server isn't reachable")
        let sent = try await composer.send()
        XCTAssertTrue(sent)
        XCTAssertNil(sender.scheduled.first?.followUpAt)
        XCTAssertEqual(composer.displayStatusMessage, "Sending in 5s. The reminder wasn't set: Your own server isn't reachable")
    }

    func testAnUncertainScheduleBlocksASecondSendFromTheComposer() async throws {
        let (composer, scheduling, _, _, _) = makeComposer()
        await scheduling.setUnreachable(true)
        let scheduled = await composer.sendLater(at: now.addingTimeInterval(3_600))
        XCTAssertFalse(scheduled)
        XCTAssertEqual(composer.displayStatusMessage,
                       "Your own server didn't answer. It may already be scheduled. Check Scheduled before sending it.")
        XCTAssertFalse(composer.canSend, "never one tap from a second send")
        let draftID = DraftID(try XCTUnwrap(composer.lastDraftID))
        XCTAssertNotNil(heldStore[draftID]?.scheduledSendAt, "kept out of Drafts")
    }

    func testSendOnAScheduledMessageThatStartedSendingIsRefused() async throws {
        let (writer, scheduling, scheduledMail, _, held) = makeComposer()
        _ = await writer.sendLater(at: now.addingTimeInterval(3_600))
        let draftID = DraftID(try XCTUnwrap(writer.lastDraftID))
        try await held.hold(try XCTUnwrap(heldStore[draftID]), revision: "6")
        let row = try XCTUnwrap(scheduledMail.scheduled.first)
        let sender = RecordingSendScheduler()
        let editor = secondComposer(scheduledMail, sendScheduler: sender)
        editor.restore(from: try await scheduledMail.editSnapshot(row))
        await scheduling.setState(row.jobID, "running")

        let sent = try await editor.send()
        XCTAssertFalse(sent)
        XCTAssertTrue(sender.scheduled.isEmpty, "never sent twice")
        XCTAssertEqual(editor.displayStatusMessage, "Already sending")
    }

    func testDiscardingAScheduledMessageCancelsItsJobFirst() async throws {
        let (writer, scheduling, scheduledMail, _, held) = makeComposer()
        _ = await writer.sendLater(at: now.addingTimeInterval(3_600))
        let draftID = DraftID(try XCTUnwrap(writer.lastDraftID))
        try await held.hold(try XCTUnwrap(heldStore[draftID]), revision: "6")
        let row = try XCTUnwrap(scheduledMail.scheduled.first)
        let editor = secondComposer(scheduledMail)
        editor.restore(from: try await scheduledMail.editSnapshot(row))

        await scheduling.setCancelUnreachable(true)
        do {
            try await editor.discardDraft()
            XCTFail("a scheduled message whose job can't be cancelled is not deleted")
        } catch {}
        XCTAssertNotNil(heldStore[draftID], "kept: it is still scheduled")

        await scheduling.setCancelUnreachable(false)
        try await editor.discardDraft()
        let job = await scheduling.job(row.jobID)
        XCTAssertEqual(job?.state, "cancelled")
        XCTAssertNil(heldStore[draftID])
    }
}
