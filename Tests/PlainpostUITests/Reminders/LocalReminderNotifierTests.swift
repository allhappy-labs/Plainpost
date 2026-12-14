import Foundation
import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest

/// A Direct reminder's local notification (P6-d1s, decision 19): one `UNNotificationRequest` per job, set at its
/// time, following the core's `JobDue`.
final class FakeReminderNotificationCenter: ReminderNotificationCentering, @unchecked Sendable {
    struct Added: Equatable {
        let notification: PlainpostNotification
        let date: Date?
    }

    private let lock = NSLock()
    private var _authorized = true
    private var _pending: [String: Added] = [:]
    private var _added: [Added] = []
    private var _removed: [[String]] = []

    var authorized: Bool {
        get { lock.withLock { _authorized } }
        set { lock.withLock { _authorized = newValue } }
    }
    var pending: [String: Added] { lock.withLock { _pending } }
    var added: [Added] { lock.withLock { _added } }
    var removed: [[String]] { lock.withLock { _removed } }

    func isAuthorized() async -> Bool { authorized }

    func add(_ notification: PlainpostNotification, at date: Date?) async throws {
        lock.withLock {
            let added = Added(notification: notification, date: date)
            _added.append(added)
            // An alert for now is delivered at once, not pending.
            if date == nil { _pending[notification.id] = nil } else { _pending[notification.id] = added }
        }
    }

    func remove(ids: [String]) async {
        lock.withLock {
            _removed.append(ids)
            for id in ids { _pending[id] = nil }
        }
    }

    func pendingIDs() async -> [String] { lock.withLock { Array(_pending.keys) } }

    /// Something else's pending alert (a new-mail one), which reconciling never touches.
    func addForeign(_ id: String) {
        lock.withLock {
            _pending[id] = Added(notification: PlainpostNotification(id: id, title: "", body: "", categoryIdentifier: "x", userInfo: [:]),
                                 date: Date())
        }
    }
}

@MainActor
final class LocalReminderNotifierTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let account = AccountID("acc_direct")

    private func reminder(_ jobID: String = "job-1", in seconds: TimeInterval = 3_600, running: Bool = false) -> DirectReminder {
        DirectReminder(jobID: jobID, accountID: account, messageID: MessageID("m-\(jobID)"), subject: "Plans", sender: "Ada",
                       dueAt: now.addingTimeInterval(seconds), mode: .standard, isRunning: running)
    }

    private func notifier(_ center: FakeReminderNotificationCenter, alerts: Bool = true, preview: Bool = true,
                          silenced: @escaping (MessageID, AccountID) -> Bool = { _, _ in false }) -> LocalReminderNotifier {
        LocalReminderNotifier(
            center: center, alerts: { _ in alerts }, silenced: silenced, previewEnabled: { preview }, soundEnabled: { false },
            userInfo: { messageID, _ in ["plainpost.openToken": "token-\(messageID.rawValue)"] }, now: { [now] in now })
    }

    private func due(_ jobID: String = "job-1", end: String, notify: Bool) -> CoreChangeSignal.JobDue {
        CoreChangeSignal.JobDue(jobID: jobID, accountID: account.rawValue, end: end, notify: notify, messageID: "m-\(jobID)",
                                subject: "Plans", sender: "Ada")
    }

    func testScheduleAddsOneRequestAtItsTimeUnderTheJobID() async throws {
        let center = FakeReminderNotificationCenter()
        await notifier(center).scheduled(reminder())
        let added = try XCTUnwrap(center.pending["reminder-return-job-1"])
        XCTAssertEqual(added.date, now.addingTimeInterval(3_600))
        XCTAssertEqual(added.notification.title, "Reminder")
        XCTAssertEqual(added.notification.body, "Ada: Plans")
        XCTAssertEqual(added.notification.categoryIdentifier, "reminder_return")
        XCTAssertEqual(added.notification.userInfo, ["plainpost.openToken": "token-m-job-1"], "a tap opens the conversation")
        XCTAssertEqual(LocalReminderNotifier.notificationID("job-1"), "reminder-return-job-1",
                       "the Mac's return alert's ID, so the two never show twice")
    }

    func testScheduleNeverAsksForPermissionAndKeepsQuietWithoutIt() async {
        let center = FakeReminderNotificationCenter()
        center.authorized = false
        await notifier(center).scheduled(reminder())
        XCTAssertTrue(center.added.isEmpty)
    }

    func testScheduleKeepsQuietOnAnAccountThatNeverAlertsOrForAPastTime() async {
        let center = FakeReminderNotificationCenter()
        await notifier(center, alerts: false).scheduled(reminder())
        await notifier(center).scheduled(reminder("job-2", in: -60))
        XCTAssertTrue(center.added.isEmpty)
    }

    func testPreviewOffHidesTheSubject() async throws {
        let center = FakeReminderNotificationCenter()
        await notifier(center, preview: false).scheduled(reminder())
        XCTAssertEqual(try XCTUnwrap(center.pending["reminder-return-job-1"]).notification.body, "Open Plainpost to view it.")
    }

    func testCancelRemovesTheRequest() async {
        let center = FakeReminderNotificationCenter()
        let subject = notifier(center)
        await subject.scheduled(reminder())
        await subject.removed(jobIDs: ["job-1"])
        XCTAssertNil(center.pending["reminder-return-job-1"])
        XCTAssertEqual(center.removed, [["reminder-return-job-1"]])
    }

    func testAHandOffRemovesTheRequest() async {
        let center = FakeReminderNotificationCenter()
        let subject = notifier(center)
        await subject.scheduled(reminder())
        await subject.jobDue(due(end: "handedOff", notify: false))
        XCTAssertNil(center.pending["reminder-return-job-1"], "the Sync Node alerts it now")
        XCTAssertEqual(center.added.count, 1, "no alert of its own")
    }

    func testNotifyFalseRemovesTheRequestForEveryQuietEnd() async {
        for end in ["due", "reply", "cancel", "handedOff", "aNewerEnd"] {
            let center = FakeReminderNotificationCenter()
            let subject = notifier(center)
            await subject.scheduled(reminder())
            await subject.jobDue(due(end: end, notify: false))
            XCTAssertNil(center.pending["reminder-return-job-1"], "\(end): a blocked sender's reminder doesn't pop")
            // Only the reminder's: a device follow-up's alert is the Mac service's (#95).
            XCTAssertEqual(center.removed, [["reminder-return-job-1"]], end)
        }
    }

    func testReturnedNowAlertsAtOnce() async throws {
        let center = FakeReminderNotificationCenter()
        let subject = notifier(center)
        await subject.scheduled(reminder())
        await subject.jobDue(due(end: "returnedNow", notify: true))
        let last = try XCTUnwrap(center.added.last)
        XCTAssertNil(last.date, "now, not at its time")
        XCTAssertEqual(last.notification.id, "reminder-return-job-1", "in place of the pending one")
        XCTAssertNil(center.pending["reminder-return-job-1"])
    }

    func testReturnedNowWithoutPermissionOrOnAQuietAccountOnlyRemoves() async {
        let center = FakeReminderNotificationCenter()
        await notifier(center).scheduled(reminder())
        center.authorized = false
        await notifier(center).jobDue(due(end: "returnedNow", notify: true))
        XCTAssertNil(center.pending["reminder-return-job-1"])
        XCTAssertEqual(center.added.count, 1)
    }

    func testDueWithNotifyLeavesTheSystemsAlertAlone() async {
        let center = FakeReminderNotificationCenter()
        let subject = notifier(center)
        await subject.scheduled(reminder())
        await subject.jobDue(due(end: "due", notify: true))
        XCTAssertEqual(center.added.count, 1, "the system showed it at its time")
        XCTAssertTrue(center.removed.isEmpty)
    }

    func testReconcileRemovesEndedAndAddsMissingAndKeepsOthers() async {
        let center = FakeReminderNotificationCenter()
        let subject = notifier(center)
        await subject.scheduled(reminder("ended"))
        await subject.scheduled(reminder("kept"))
        center.addForeign("new-mail-x")
        await subject.reconcile(live: [reminder("kept"), reminder("pulled-back", in: 7_200), reminder("running", running: true),
                                       reminder("late", in: -60)])
        XCTAssertEqual(Set(center.pending.keys), ["reminder-return-kept", "reminder-return-pulled-back", "new-mail-x"])
        XCTAssertEqual(center.removed, [["reminder-return-ended"]])
        XCTAssertEqual(center.added.filter { $0.notification.id == "reminder-return-kept" }.count, 1, "not added twice")
    }

    /// A blocked or muted sender's reminder: the core's return won't alert (`JobDue` notify false), so no alert
    /// waits for its time, which with the Mac app closed nothing could take back (the service is another bundle).
    func testASilencedMessageGetsNoAlertAndLosesOneItHad() async throws {
        let center = FakeReminderNotificationCenter()
        var blocked: Set<MessageID> = [MessageID("m-blocked")]
        let subject = notifier(center, silenced: { messageID, _ in blocked.contains(messageID) })
        await subject.scheduled(reminder("blocked"))
        XCTAssertTrue(center.added.isEmpty, "never set")
        await subject.scheduled(reminder("later-blocked"))
        XCTAssertNotNil(center.pending["reminder-return-later-blocked"])

        // The sender is blocked after the reminder was set: the rule change reconciles.
        blocked.insert(MessageID("m-later-blocked"))
        let changes = NotificationCenter()
        subject.followRuleChanges(on: [changes], live: { [self] in [reminder("blocked"), reminder("later-blocked")] })
        changes.post(name: MailStoreChangeSignal.notificationName, object: nil, userInfo: [MailStoreChangeSignal.scopeUserInfoKey: "mailbox"])
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertNotNil(center.pending["reminder-return-later-blocked"], "a mailbox change isn't a rule change")
        changes.post(name: MailStoreChangeSignal.notificationName, object: nil, userInfo: [MailStoreChangeSignal.scopeUserInfoKey: "all"])
        let deadline = Date().addingTimeInterval(5)
        while center.pending["reminder-return-later-blocked"] != nil, Date() < deadline { try await Task.sleep(for: .milliseconds(20)) }
        XCTAssertTrue(center.pending.isEmpty)
        XCTAssertTrue(center.added.allSatisfy { $0.notification.id == "reminder-return-later-blocked" })

        // A return ahead of its time for a silenced message (the core says notify false; a stale true still keeps quiet).
        await subject.jobDue(due("blocked", end: "returnedNow", notify: true))
        XCTAssertFalse(center.added.contains { $0.notification.id == "reminder-return-blocked" })
    }

    func testObservesJobDueSignals() async throws {
        let center = FakeReminderNotificationCenter()
        let subject = notifier(center)
        await subject.scheduled(reminder())
        let signals = NotificationCenter()
        subject.observe(signals)
        CoreChangeSignal.post(.jobDue(due(end: "cancel", notify: false)), to: signals)
        let deadline = Date().addingTimeInterval(5)
        while center.pending["reminder-return-job-1"] != nil, Date() < deadline { try await Task.sleep(for: .milliseconds(20)) }
        XCTAssertNil(center.pending["reminder-return-job-1"])
    }
}
