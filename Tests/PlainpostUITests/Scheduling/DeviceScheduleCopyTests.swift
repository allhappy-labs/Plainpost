import Foundation
import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

/// CR-12: a Direct account's Send Later and follow-ups where the device runs them (the Mac) and where it doesn't (the
/// iPhone), through the one shared presenter both apps render (`ScheduleAvailabilityCopy`, the compose menu's and send
/// options' state, the Scheduled row), and the app's side of their alerts (the Mac service posts them: #95). Every test runs
/// on both apps: the platform is a parameter, not the build.
@MainActor
final class DeviceScheduleCopyTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let account = AccountID("acc_direct")
    private let time: (Date) -> String = { _ in "Mon 09:00" }

    // MARK: The platform table

    func testTheMacRunsSendLaterAndFollowUpsAndTheIPhoneNeither() {
        XCTAssertEqual(PlainpostDevicePlatform.mac.deviceJobs, [.sendLater, .followUp])
        XCTAssertEqual(PlainpostDevicePlatform.iPhone.deviceJobs, [])
        #if os(iOS)
        XCTAssertEqual(PlainpostDevicePlatform.current, .iPhone)
        #else
        XCTAssertEqual(PlainpostDevicePlatform.current, .mac)
        #endif
    }

    // MARK: Mac, Direct account: on this Mac

    func testOnTheMacSendLaterAndRemindMeSayTheyRunOnThisMac() {
        var state = ComposerScheduleMenuState(sendLater: .availableOnDevice, followUp: .availableOnDevice,
                                              hasReminder: false, reminderText: nil)
        state.platform = .mac
        let sends = "Sends from this Mac. If it's asleep or off then, it sends when it wakes or you log in."
        let reminds = "Reminds you on this Mac if nobody replies."
        XCTAssertEqual(state.items, [.sendLater(enabled: true, footnote: sends),
                                     .remindMe(title: "Remind Me…", enabled: true, footnote: reminds)])
        XCTAssertEqual(state.sendOptionFooters.sendLater, sends)
        XCTAssertEqual(state.sendOptionFooters.reminder, reminds)
        // The rows themselves are enabled, with no reason on them.
        let rows = state.sendOptions(canSendLater: true, canRemind: true, presets: [], now: now)
        XCTAssertEqual(rows, [.pickSendLaterDate(enabled: true, footnote: nil),
                              .remindIfNoReply(date: now.addingTimeInterval(3 * 86_400), enabled: true, footnote: nil),
                              .pickReminderDate(title: "Pick date…", enabled: true, footnote: nil)])
    }

    func testTheScheduledRowSaysFromThisMacOnlyForOneThisDeviceSends() {
        XCTAssertEqual(ScheduleAvailabilityCopy.scheduledOrigin(onDevice: true, platform: .mac), "From this Mac")
        XCTAssertNil(ScheduleAvailabilityCopy.scheduledOrigin(onDevice: false, platform: .mac))
        let mac = ScheduledSendRow(jobID: "j", accountID: account, draftID: DraftID("d"), recipients: "Ada", subject: "Plans",
                                   dueAt: now, isSending: false, canEdit: false, isOnDevice: true)
        let node = ScheduledSendRow(jobID: "j", accountID: account, draftID: DraftID("d"), recipients: "Ada", subject: "Plans",
                                    dueAt: now, isSending: false, canEdit: true)
        #if os(macOS)
        XCTAssertEqual(mac.origin, "From this Mac")
        XCTAssertEqual(MailRowContent.scheduled(mac, time: "Mon").note?.text, "From this Mac")
        #endif
        XCTAssertNil(node.origin)
        XCTAssertNil(MailRowContent.scheduled(node, time: "Mon").note)
        // A row this device sends offers no Edit: changing the draft would fail its job (draftChanged).
        XCTAssertEqual(ScheduledRowActionsState(row: mac).actions, [.changeTime, .sendNow, .cancel])
    }

    func testAMissedSendSaysTheMacWasOffAndWhatToDo() {
        XCTAssertEqual(ScheduleAvailabilityCopy.missedSend(at: now, platform: .mac, timeText: time),
                       "Not sent: this Mac was off at Mon 09:00. Send now or pick a new time.")
        XCTAssertEqual(ScheduleAvailabilityCopy.deviceSendNotSentReason(.missed, dueAt: now, platform: .mac, timeText: time),
                       "Not sent: this Mac was off at Mon 09:00. Send now or pick a new time.")
        XCTAssertNil(ScheduleAvailabilityCopy.deviceSendNotSentReason(.sendUncertain, dueAt: now, platform: .mac, timeText: time),
                     "one that may have gone out reads as May Have Been Sent")
        XCTAssertEqual(ScheduleAvailabilityCopy.deviceSendNotSentReason(.draftChanged, dueAt: now, platform: .mac, timeText: time),
                       "Not sent: the draft changed after it was scheduled.")
    }

    /// The draft's Drafts row, from this device's finished jobs: a miss and a refusal are Not Sent with the reason,
    /// an uncertain send is May Have Been Sent, a sent one leaves no mark.
    func testDeviceOutcomesMarkTheDraftFromTheCoresReason() {
        func job(_ draft: String, _ state: String, _ failure: CoreAPIV1.CoreJobFailure?) -> ScheduledMailJob {
            ScheduledMailJob(jobID: "job-\(draft)", dueAt: now,
                             content: .send(ScheduledSendPayload(draftID: draft, to: [], subject: "")),
                             state: state, onDevice: true, deviceFailure: failure)
        }
        let outcomes = ScheduledMailModel.sendOutcomes(
            [job("missed", "failed", .missed), job("unsure", "failed", .sendUncertain), job("sent", "done", nil)], timeText: time)
        XCTAssertEqual(outcomes[DraftID("missed")]?.problem,
                       .notSent(reason: ScheduleAvailabilityCopy.missedSend(at: now, timeText: time)))
        XCTAssertEqual(outcomes[DraftID("unsure")]?.problem, .mayHaveBeenSent)
        XCTAssertNil(outcomes[DraftID("sent")]?.problem)
    }

    /// The core's finished device Send Later as the Scheduled model reads it.
    func testAFinishedDeviceSendLaterIsListedWithItsReason() throws {
        let failed = CoreAPIV1.CoreJob(
            jobID: "send-1", jobKind: .directSendLater, accountID: account.rawValue, dueAt: 100, runAt: 100, state: .failed,
            attempts: 1, createdAt: 50, finishedAt: 90_000, failure: .missed, failureMessage: "the device was off",
            undoSend: .init(draftID: "drf_1", expectedHash: "h"))
        let listed = try XCTUnwrap(CoreScheduledMailClient.finishedSend(failed))
        XCTAssertEqual(listed.state, "failed")
        XCTAssertTrue(listed.onDevice)
        XCTAssertEqual(listed.deviceFailure, .missed)
        XCTAssertEqual(listed.content.send?.draftID, "drf_1")
        var undo = failed
        undo.jobKind = .undoSend
        XCTAssertNil(CoreScheduledMailClient.finishedSend(undo), "Undo Send's jobs are the snackbar's, not Scheduled's")
    }

    // MARK: iPhone, Direct account: unchanged, the Needs Plainpost Sync sheet

    func testOnTheIPhoneADirectAccountKeepsTheNeedsPlainpostSyncSheet() throws {
        // The iPhone declares no device jobs, so the core answers Send Later and follow-ups hidden with needsSync.
        let hidden = SyncNodeFeatureAnswer(availability: .hidden, reason: .needsSync, definite: true)
        var state = ComposerScheduleMenuState(sendLater: hidden.availability, followUp: hidden.availability,
                                              hasReminder: false, reminderText: nil)
        state.platform = .iPhone
        XCTAssertEqual(state.items, [], "nothing listed: the entry point answers with the sheet")
        XCTAssertNil(state.sendOptionFooters.sendLater)
        XCTAssertNil(state.sendOptionFooters.reminder)
        XCTAssertEqual(RemindMeRoute.resolve(feature: .sendLater, answer: hidden, accountEmail: "a@b.test", isHosted: false),
                       .needsSync(.sendLater))
        XCTAssertEqual(RemindMeRoute.resolve(feature: .followUps, answer: hidden, accountEmail: "a@b.test", isHosted: false),
                       .needsSync(.followUps))
        let sendLater = try XCTUnwrap(NeedsPlainpostSyncCopy(route: .needsSync(.sendLater)))
        XCTAssertEqual(sendLater.title, "Send Later needs Plainpost Sync")
        XCTAssertEqual(sendLater.body, "It sends your message at the right time even when your devices are off.")
        let followUps = try XCTUnwrap(NeedsPlainpostSyncCopy(route: .needsSync(.followUps)))
        XCTAssertEqual(followUps.title, "Follow-up reminders need Plainpost Sync")
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .needsSync, feature: .sendLater).hasPrefix("Send Later needs an account on"), true)
    }

    func testANodeAccountSaysNothingAboutTheDeviceOnEitherApp() {
        for platform in [PlainpostDevicePlatform.mac, .iPhone] {
            var state = ComposerScheduleMenuState(sendLater: .available, followUp: .available, hasReminder: false, reminderText: nil)
            state.platform = platform
            XCTAssertEqual(state.items, [.sendLater(enabled: true, footnote: nil), .remindMe(title: "Remind Me…", enabled: true, footnote: nil)])
            XCTAssertNil(state.sendOptionFooters.sendLater)
            XCTAssertNil(ScheduleAvailabilityCopy.footnote(.followUps, availability: .available, platform: platform))
        }
        XCTAssertEqual(ScheduleAvailabilityCopy.footnote(.sendLater, availability: .unavailable(reason: "r"), platform: .mac), "r")
    }

    // MARK: Alerts: the service's (#95)

    /// The app posts no device job alerts any more (the Mac service does, `DeviceJobAlertPresenter`): at upgrade the
    /// ones it posted go, once, and a reminder's alert stays.
    func testTheAppRemovesTheDeviceJobAlertsItPostedOnce() async {
        let center = FakeReminderNotificationCenter()
        center.addForeign(DeviceJobAlertPresenter.followUpID("fu-1"))
        center.addForeign(DeviceJobAlertPresenter.missedSendID("send-1"))
        center.addForeign(LocalReminderNotifier.notificationID("job-1"))
        let notifier = LocalReminderNotifier(center: center)
        var done = false
        await notifier.removeAppPostedDeviceJobAlerts(done: { done }, markDone: { done = true })
        XCTAssertEqual(Set(center.pending.keys), [LocalReminderNotifier.notificationID("job-1")])
        XCTAssertEqual(center.removed, [[DeviceJobAlertPresenter.followUpID("fu-1"), DeviceJobAlertPresenter.missedSendID("send-1")]])
        XCTAssertTrue(done)
        // Once: an alert under that prefix later (none should exist) isn't the app's to touch.
        center.addForeign(DeviceJobAlertPresenter.followUpID("fu-2"))
        await notifier.removeAppPostedDeviceJobAlerts(done: { done }, markDone: { done = true })
        XCTAssertNotNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-2")])
    }

    /// A tap on the service's alert reaches the app as a `plainpost-alert:` URL and resolves like a notification
    /// open: a follow-up opens its sent message (else Reminders), a missed Send Later its draft.
    func testADeviceJobAlertTapOpensTheSentMessageOrTheDraft() {
        let draft = DraftID("drf_1")
        let followUp = DeviceJobAlertTap.followUp(accountID: account, draftID: draft)
        let found = PlainpostNotificationOpenDestination.resolve(followUp) { accountID, draftID in
            accountID == self.account && draftID == draft ? MessageID("msg_sent") : nil
        }
        XCTAssertEqual(found, .followUp(messageID: "msg_sent"))
        XCTAssertEqual(PlainpostNotificationOpenDestination.resolve(followUp) { _, _ in nil }, .followUp(messageID: nil),
                       "not in this Mac's mail: Reminders, where the follow-up is")
        XCTAssertEqual(PlainpostNotificationOpenDestination.resolve(.missedSend(accountID: account, draftID: draft)) { _, _ in nil },
                       .draft(accountID: account.rawValue, draftID: "drf_1"))
        // The token the app's open path carries is the URL itself, and only a well-formed one is a tap.
        XCTAssertEqual(DeviceJobAlertTap(openToken: followUp.openToken), followUp)
        XCTAssertLessThanOrEqual(followUp.openToken.utf8.count, 256)
        XCTAssertNil(DeviceJobAlertTap(openToken: "someOpaqueDigest"))
    }
}
