import Foundation
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// This device's Send Later and follow-up alerts (CR-12; #95), as one presenter decides them for whichever process
/// posts them (the Mac service): which job calls for which alert, its ID, copy and tap, removal on a reply, the launch
/// cleanup, a miss alerted once, and permission asked once, in context.
@MainActor
final class DeviceJobAlertPresenterTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let account = AccountID("acc_direct")
    private let time: (Date) -> String = { _ in "Mon 09:00" }

    private func presenter(_ center: FakeDeviceJobAlertCenter, through: AlertBox<Date?> = AlertBox(nil), alerts: Bool = true,
                           preview: Bool = true) -> DeviceJobAlertPresenter {
        DeviceJobAlertPresenter(
            center: center, alerts: { _ in alerts }, previewEnabled: { preview }, soundEnabled: { false }, now: { [now] in now },
            missedAlertedThrough: { through.value }, setMissedAlertedThrough: { through.value = $0 }, timeText: time, platform: .mac)
    }

    private func followUp(_ jobID: String, in seconds: TimeInterval = 3_600) -> DeviceJobAlerts.FollowUp {
        .init(jobID: jobID, accountID: account, draftID: DraftID("drf-\(jobID)"), dueAt: now.addingTimeInterval(seconds),
              recipients: ["ada@example.test"], subject: "Plans")
    }

    private func missed(_ jobID: String, finished: TimeInterval = -10) -> DeviceJobAlerts.MissedSend {
        .init(jobID: jobID, accountID: account, draftID: DraftID("drf-\(jobID)"), dueAt: now.addingTimeInterval(-90_000),
              finishedAt: now.addingTimeInterval(finished), subject: "Invoice")
    }

    // MARK: Which jobs call for alerts

    func testTheAlertsTheCoresJobsCallFor() {
        let jobs: [CoreAPIV1.CoreJob] = [
            .init(jobID: "fu-alert", jobKind: .directFollowUp, accountID: account.rawValue, dueAt: 2_000, runAt: 2_000, state: .scheduled,
                  attempts: 0, createdAt: 1, followUp: .init(draftID: "d1", to: ["Ada <ada@example.test>"], subject: "Plans", alerts: true)),
            .init(jobID: "fu-quiet", jobKind: .directFollowUp, accountID: account.rawValue, dueAt: 2_000, runAt: 2_000, state: .scheduled,
                  attempts: 0, createdAt: 1, followUp: .init(draftID: "d2", to: [], subject: "Quiet", alerts: false)),
            .init(jobID: "fu-done", jobKind: .directFollowUp, accountID: account.rawValue, dueAt: 2_000, runAt: 2_000, state: .done,
                  attempts: 1, createdAt: 1, followUp: .init(draftID: "d3", alerts: true)),
            .init(jobID: "send-missed", jobKind: .directSendLater, accountID: account.rawValue, dueAt: 100, runAt: 100, state: .failed,
                  attempts: 1, createdAt: 1, finishedAt: 90_000, failure: .missed, undoSend: .init(draftID: "d4", expectedHash: "h")),
            .init(jobID: "send-refused", jobKind: .directSendLater, accountID: account.rawValue, dueAt: 100, runAt: 100, state: .failed,
                  attempts: 1, createdAt: 1, finishedAt: 200, failure: .refused, undoSend: .init(draftID: "d5", expectedHash: "h")),
        ]
        let alerts = DeviceJobAlerts(jobs: jobs) { $0.rawValue == "d4" ? "Invoice" : nil }
        XCTAssertEqual(alerts.followUps, [.init(jobID: "fu-alert", accountID: account, draftID: DraftID("d1"),
                                                dueAt: Date(timeIntervalSince1970: 2_000), recipients: ["Ada <ada@example.test>"],
                                                subject: "Plans")],
                       "only a live follow-up with Alert Me on")
        XCTAssertEqual(alerts.missedSends, [.init(jobID: "send-missed", accountID: account, draftID: DraftID("d4"),
                                                  dueAt: Date(timeIntervalSince1970: 100), finishedAt: Date(timeIntervalSince1970: 90_000),
                                                  subject: "Invoice")],
                       "only a miss alerts; a refusal is the draft's Not Sent row")
        XCTAssertEqual(DeviceJobAlertCopy.followUp(recipients: ["Ada <ada@example.test>"], subject: "Plans", showsPreview: true).title,
                       "No reply from Ada yet")
        XCTAssertEqual(DeviceJobAlertCopy.followUp(recipients: ["Ada <ada@example.test>"], subject: "Plans", showsPreview: false).body,
                       "Open Plainpost to view it.")
    }

    // MARK: Follow-ups

    /// A follow-up with Alert Me on has its alert pending at its time (so it fires with the app quit), its tap opens the
    /// sent message; a reply before it removes the alert (`JobDue` without notify), and at launch an alert whose job
    /// ended goes.
    func testAFollowUpAlertsAtItsTimeAndAReplyRemovesIt() async throws {
        let center = FakeDeviceJobAlertCenter()
        let subject = presenter(center)
        await subject.reconcile(DeviceJobAlerts(followUps: [followUp("fu-1"), followUp("fu-2")], missedSends: []))
        let id = DeviceJobAlertPresenter.followUpID("fu-1")
        let alert = try XCTUnwrap(center.pending[id])
        XCTAssertEqual(alert.date, now.addingTimeInterval(3_600))
        XCTAssertEqual(alert.title, "No reply from ada@example.test yet")
        XCTAssertEqual(alert.body, "Plans")
        XCTAssertEqual(alert.categoryIdentifier, "follow_up_due")
        XCTAssertEqual(alert.tap, .followUp(accountID: account, draftID: DraftID("drf-fu-1")))

        // A reply came first: the core completes it quietly.
        await subject.jobDue(jobID: "fu-1", notify: false)
        XCTAssertNil(center.pending[id])
        // Nobody replied, Alert Me on: the alert already pending at that time is it; nothing is added or removed.
        let counts = (center.added.count, center.removed.count)
        await subject.jobDue(jobID: "fu-2", notify: true)
        XCTAssertEqual(center.added.count, counts.0)
        XCTAssertEqual(center.removed.count, counts.1)

        // Launch after fu-2 ended while nothing ran: its pending alert goes; another alert stays.
        center.addPending("new-mail-1")
        await subject.reconcile(.none)
        XCTAssertNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-2")])
        XCTAssertNotNil(center.pending["new-mail-1"])
        // Reconciling again adds nothing twice, and a follow-up past its time gets no alert.
        await subject.reconcile(DeviceJobAlerts(followUps: [followUp("fu-3"), followUp("fu-late", in: -60)], missedSends: []))
        await subject.reconcile(DeviceJobAlerts(followUps: [followUp("fu-3")], missedSends: []))
        XCTAssertEqual(center.added.map(\.id).filter { $0.hasPrefix(DeviceJobAlertPresenter.followUpPrefix + "fu-3") }.count, 1)
        XCTAssertNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-late")])
    }

    func testPreviewOffHidesTheSubjectAndRecipients() async throws {
        let center = FakeDeviceJobAlertCenter()
        await presenter(center, preview: false).reconcile(DeviceJobAlerts(followUps: [followUp("fu-1")], missedSends: []))
        let alert = try XCTUnwrap(center.pending[DeviceJobAlertPresenter.followUpID("fu-1")])
        XCTAssertEqual(alert.title, "No reply yet")
        XCTAssertEqual(alert.body, "Open Plainpost to view it.")
    }

    // MARK: Permission and the account's policy

    /// Permission is asked the first time there is something to post, once; denied, nothing is posted.
    func testPermissionIsAskedOnceInContext() async {
        let quiet = FakeDeviceJobAlertCenter(authorization: .notDetermined)
        await presenter(quiet).reconcile(.none)
        XCTAssertEqual(quiet.authorizationRequests, 0, "nothing to post: no prompt")

        let granting = FakeDeviceJobAlertCenter(authorization: .notDetermined)
        let subject = presenter(granting)
        await subject.reconcile(DeviceJobAlerts(followUps: [followUp("fu-1")], missedSends: []))
        await subject.reconcile(DeviceJobAlerts(followUps: [followUp("fu-1"), followUp("fu-2")], missedSends: []))
        XCTAssertEqual(granting.authorizationRequests, 1)
        XCTAssertEqual(Set(granting.pending.keys), [DeviceJobAlertPresenter.followUpID("fu-1"), DeviceJobAlertPresenter.followUpID("fu-2")])

        let refusing = FakeDeviceJobAlertCenter(authorization: .notDetermined, grantsWhenAsked: false)
        await presenter(refusing).reconcile(DeviceJobAlerts(followUps: [followUp("fu-1")], missedSends: []))
        XCTAssertTrue(refusing.added.isEmpty)
        let denied = FakeDeviceJobAlertCenter(authorization: .denied)
        await presenter(denied).reconcile(DeviceJobAlerts(followUps: [followUp("fu-1")], missedSends: []))
        XCTAssertTrue(denied.added.isEmpty)
        XCTAssertEqual(denied.authorizationRequests, 0)
    }

    func testAnAccountThatNeverAlertsGetsNoneAndAsksNothing() async {
        let center = FakeDeviceJobAlertCenter(authorization: .notDetermined)
        await presenter(center, alerts: false).reconcile(DeviceJobAlerts(followUps: [followUp("fu-1")], missedSends: [missed("send-1")]))
        XCTAssertTrue(center.added.isEmpty)
        XCTAssertEqual(center.authorizationRequests, 0)
    }

    // MARK: Missed Send Later

    /// A missed Send Later alerts once, now, with the draft kept: not again at the next read or launch; its tap opens
    /// the draft.
    func testAMissedSendAlertsOnce() async throws {
        let center = FakeDeviceJobAlertCenter()
        let through = AlertBox<Date?>(nil)
        let subject = presenter(center, through: through)
        let send = missed("send-1")
        await subject.reconcile(DeviceJobAlerts(followUps: [], missedSends: [send]))
        let alert = try XCTUnwrap(center.added.first { $0.id == DeviceJobAlertPresenter.missedSendID("send-1") })
        XCTAssertNil(alert.date, "now")
        XCTAssertEqual(alert.title, "Invoice")
        XCTAssertEqual(alert.body, "Not sent: this Mac was off at Mon 09:00. Send now or pick a new time. It's in Drafts.")
        XCTAssertEqual(alert.categoryIdentifier, "send_later_missed")
        XCTAssertEqual(alert.tap, .missedSend(accountID: account, draftID: DraftID("drf-send-1")))
        XCTAssertEqual(through.value, send.finishedAt)
        await subject.reconcile(DeviceJobAlerts(followUps: [], missedSends: [send]))
        // A new presenter (the next launch) reads the same miss: still once.
        await presenter(center, through: through).reconcile(DeviceJobAlerts(followUps: [], missedSends: [send]))
        XCTAssertEqual(center.added.count, 1, "alerted once")
        // A later miss alerts.
        await subject.reconcile(DeviceJobAlerts(followUps: [], missedSends: [send, missed("send-2", finished: -1)]))
        XCTAssertEqual(center.added.map(\.id), [DeviceJobAlertPresenter.missedSendID("send-1"), DeviceJobAlertPresenter.missedSendID("send-2")])
    }

    /// Without permission a miss is said by the draft's Not Sent row, not replayed by a later grant.
    func testAMissWithoutPermissionIsNotReplayed() async {
        let center = FakeDeviceJobAlertCenter(authorization: .denied)
        let through = AlertBox<Date?>(nil)
        await presenter(center, through: through).reconcile(DeviceJobAlerts(followUps: [], missedSends: [missed("send-1")]))
        XCTAssertTrue(center.added.isEmpty)
        let granted = FakeDeviceJobAlertCenter()
        await presenter(granted, through: through).reconcile(DeviceJobAlerts(followUps: [], missedSends: [missed("send-1")]))
        XCTAssertTrue(granted.added.isEmpty)
    }

    // MARK: Refresh

    /// `follow` reads the jobs at once (the launch cleanup); `refresh` reads them again.
    func testFollowReadsNowAndRefreshReadsAgain() async {
        let center = FakeDeviceJobAlertCenter()
        center.addPending(DeviceJobAlertPresenter.followUpID("fu-ended"))
        let subject = presenter(center)
        var jobs = DeviceJobAlerts.none
        var reads = 0
        await subject.follow { reads += 1; return jobs }
        XCTAssertEqual(reads, 1)
        XCTAssertNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-ended")], "ended while nothing ran: gone at launch")
        jobs = DeviceJobAlerts(followUps: [followUp("fu-1")], missedSends: [])
        await subject.refresh()
        XCTAssertNotNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-1")])
        // A failed read changes nothing.
        let unreadable = presenter(center)
        await unreadable.follow { nil }
        XCTAssertNotNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-1")])
    }

    // MARK: The tap's hand-off

    /// The tap rides in the alert as a `plainpost-alert:` URL, which the app reads back; only a well-formed one is a tap.
    func testTheTapRoundTripsThroughTheAlertAndTheURL() throws {
        for tap in [DeviceJobAlertTap.followUp(accountID: account, draftID: DraftID("drf_1")),
                    .missedSend(accountID: AccountID("acc/odd&chars=1+2"), draftID: DraftID("drf_2"))] {
            XCTAssertEqual(tap.url.scheme, "plainpost-alert")
            XCTAssertEqual(DeviceJobAlertTap(url: tap.url), tap)
            XCTAssertEqual(DeviceJobAlertTap(userInfo: tap.userInfo as [AnyHashable: Any]), tap)
            XCTAssertEqual(DeviceJobAlertTap(openToken: tap.openToken), tap)
        }
        XCTAssertEqual(DeviceJobAlertTap.followUp(accountID: account, draftID: DraftID("drf_1")).url.absoluteString,
                       "plainpost-alert://follow-up?account=acc_direct&draft=drf_1")
        for bad in ["plainpost-alert://send-now?account=a&draft=d", "plainpost-alert://follow-up?account=a",
                    "plainpost-alert://follow-up?account=a&draft=d&draft=e", "plainpost-alert://follow-up?account=&draft=d",
                    "plainpost-alert://follow-up/extra?account=a&draft=d", "mailto:ada@example.test",
                    "plainpost-alert://follow-up?account=a&draft=\(String(repeating: "x", count: 97))"] {
            XCTAssertNil(DeviceJobAlertTap(url: try XCTUnwrap(URL(string: bad))), bad)
        }
        XCTAssertNil(DeviceJobAlertTap(userInfo: ["plainpost.openToken": "x"]))
    }
}

/// A value a test's closures share.
final class AlertBox<Value>: @unchecked Sendable {
    var value: Value
    init(_ value: Value) { self.value = value }
}
