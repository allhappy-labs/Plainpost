import Foundation
import PlainpostCore
import PlainpostDB

#if canImport(UserNotifications)
@preconcurrency import UserNotifications
#endif

/// Where `LocalReminderNotifier` puts its alerts: the system's notification center, or a fake in tests.
public protocol ReminderNotificationCentering: Sendable {
    /// Whether alerts may be posted. Never asks: the app's own permission flow does that.
    func isAuthorized() async -> Bool
    /// Adds (or replaces, by `notification.id`) an alert at `date`; nil posts it now.
    func add(_ notification: PlainpostNotification, at date: Date?) async throws
    /// Removes these alerts, pending and already delivered.
    func remove(ids: [String]) async
    /// The IDs of the alerts still pending.
    func pendingIDs() async -> [String]
}

/// A Direct reminder's local notification, on both apps (phase 6 decision 19; P6-d1s). The reminder is a job in
/// the device's mail core; its alert is a `UNNotificationRequest` under the job's ID, scheduled for its time when
/// it is set, so it fires even when the app isn't running. Then it follows the core:
///
/// - Unsnooze, Remove Reminder, Change Time's old job: removed (`removed(jobIDs:)`).
/// - `JobDue` without `notify` (a reply woke it, it was cancelled or handed off to a Sync Node, or a block rule
///   silences its return): removed, so a blocked sender's reminder doesn't pop.
/// - `JobDue` `returnedNow` with `notify` (a switch the Node couldn't take): alerts now.
/// - `JobDue` at its time with `notify`: already shown by the system at that time.
///
/// `reconcile(live:)` squares the pending alerts with the core's live reminders after a launch (an end the app
/// didn't hear while it wasn't running), for reminders it didn't set itself (pulled back from a Node), and after a
/// rule change.
///
/// A reminder whose message a rule silences now (a mute, a block, Suppress Notification: `silenced`) has no pending
/// alert at all, as the core's return won't alert (`JobDue` notify false): an alert waiting for its time would show
/// before that `JobDue` could take it back, and on the Mac the service that runs the job can't touch the app's
/// notifications (another bundle), so with the app closed nothing would. Rules change in the app (or reach it while
/// it runs), and each change reconciles. What the app can't take back while it isn't running is an end before the
/// time that it didn't hear (a reply waking If no reply; a hand-off to a Node): that alert still shows at its time,
/// over a conversation already back in the Inbox; the next launch before then removes it.
///
/// This device's Send Later and follow-ups (a Direct account's on the Mac, CR-12) aren't alerted here: the Mac
/// service, which runs them, posts their alerts (`DeviceJobAlertPresenter`; #95), so a reply while the app is quit
/// still takes a follow-up's alert back. The app only removes the ones it posted before that, once
/// (`removeAppPostedDeviceJobAlerts`), so nothing shows twice.
@MainActor
public final class LocalReminderNotifier {
    /// The identifier of a reminder's alert: the Mac's `ReminderReturnNotifier` uses the same one for a return, so
    /// the two never show twice.
    public nonisolated static func notificationID(_ jobID: String) -> String { "reminder-return-\(jobID)" }
    nonisolated static let prefix = "reminder-return-"

    private let center: any ReminderNotificationCentering
    /// Whether the account alerts at all (its Inbox notification policy isn't None).
    private let alerts: (AccountID) -> Bool
    /// Whether a rule silences the message's alert now (`ReminderAlertRules.silence`).
    private let silenced: (MessageID, AccountID) -> Bool
    private let previewEnabled: () -> Bool
    private let soundEnabled: () -> Bool
    private let userInfo: (MessageID, AccountID) -> [String: String]
    private let now: () -> Date
    private var observation: (center: NotificationCenter, token: any NSObjectProtocol)?
    private var storeObservations: [(center: NotificationCenter, token: any NSObjectProtocol)] = []
    private var isReconciling = false
    private var reconcileAgain = false

    public init(
        center: any ReminderNotificationCentering,
        alerts: @escaping (AccountID) -> Bool = { _ in true },
        silenced: @escaping (MessageID, AccountID) -> Bool = { _, _ in false },
        previewEnabled: @escaping () -> Bool = { PlainpostNotificationPreference.newMailPreviewEnabled },
        soundEnabled: @escaping () -> Bool = { PlainpostNotificationPreference.notificationSoundsEnabled },
        userInfo: @escaping (MessageID, AccountID) -> [String: String] = { _, _ in [:] },
        now: @escaping () -> Date = Date.init
    ) {
        self.center = center
        self.alerts = alerts
        self.silenced = silenced
        self.previewEnabled = previewEnabled
        self.soundEnabled = soundEnabled
        self.userInfo = userInfo
        self.now = now
    }

    /// A reminder was set: its alert at its time. Nothing without permission, on an account that never alerts, or
    /// for a message a rule silences (and an alert it had goes).
    public func scheduled(_ reminder: DirectReminder) async {
        guard !silenced(reminder.messageID, reminder.accountID) else {
            await center.remove(ids: [Self.notificationID(reminder.jobID)])
            return
        }
        guard reminder.dueAt > now(), alerts(reminder.accountID), await center.isAuthorized() else { return }
        try? await center.add(notification(jobID: reminder.jobID, messageID: reminder.messageID, accountID: reminder.accountID,
                                           subject: reminder.subject, sender: reminder.sender), at: reminder.dueAt)
    }

    /// Reminders ended here (Unsnooze, Remove Reminder, the old job of a Change Time): no alert.
    public func removed(jobIDs: [String]) async {
        guard !jobIDs.isEmpty else { return }
        await center.remove(ids: jobIDs.map(Self.notificationID))
    }

    /// The core's `JobDue` for a Direct reminder.
    public func jobDue(_ due: CoreChangeSignal.JobDue) async {
        let id = Self.notificationID(due.jobID)
        guard due.notify else {
            // It was cancelled or handed off, or a rule silences its return: no alert.
            await center.remove(ids: [id])
            return
        }
        // At its time the system has shown it already; a return ahead of its time (a switch the Node couldn't take)
        // alerts now, in place of the pending one.
        guard due.end == "returnedNow" else { return }
        let accountID = AccountID(due.accountID)
        guard alerts(accountID), !silenced(MessageID(due.messageID), accountID), await center.isAuthorized() else {
            await center.remove(ids: [id])
            return
        }
        try? await center.add(notification(jobID: due.jobID, messageID: MessageID(due.messageID), accountID: accountID,
                                           subject: due.subject, sender: due.sender), at: nil)
    }

    /// Squares the pending alerts with `live`, every live reminder on this device: a pending alert whose reminder
    /// is over, or that a rule silences now, goes, and a live one ahead of its time without an alert gets one.
    public func reconcile(live: [DirectReminder]) async {
        let live = live.filter { !silenced($0.messageID, $0.accountID) }
        let pending = Set(await center.pendingIDs().filter { $0.hasPrefix(Self.prefix) })
        let liveIDs = Set(live.map { Self.notificationID($0.jobID) })
        let stale = pending.subtracting(liveIDs)
        if !stale.isEmpty { await center.remove(ids: stale.sorted()) }
        for reminder in live where !pending.contains(Self.notificationID(reminder.jobID)) && !reminder.isRunning {
            await scheduled(reminder)
        }
    }

    /// Follows `CoreChangeSignal.jobDue` posted to `center` (the Mac service's, or the iPhone's own engine's).
    public func observe(_ center: NotificationCenter = CoreChangeSignal.defaultCenter) {
        if let observation { observation.center.removeObserver(observation.token) }
        let token = center.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { [weak self] note in
            guard case .jobDue(let due)? = CoreChangeSignal.event(from: note) else { return }
            Task { @MainActor in await self?.jobDue(due) }
        }
        observation = (center, token)
    }

    // MARK: This device's Send Later and follow-ups (CR-12): the service's now (#95)

    /// Removes the device job alerts this app posted before the Mac service took them over (a follow-up's pending
    /// alert would otherwise show beside the service's), once: `done` says whether it ran, `markDone` records it.
    /// The service sets its own for every live job. Alerts already delivered stay in Notification Center.
    public func removeAppPostedDeviceJobAlerts(done: () -> Bool = { LocalReminderNotifier.appPostedDeviceJobAlertsRemoved() },
                                               markDone: () -> Void = { LocalReminderNotifier.markAppPostedDeviceJobAlertsRemoved() }) async {
        guard !done() else { return }
        let ids = await center.pendingIDs().filter { id in DeviceJobAlertPresenter.prefixes.contains { id.hasPrefix($0) } }
        if !ids.isEmpty { await center.remove(ids: ids.sorted()) }
        markDone()
    }

    nonisolated static let appPostedDeviceJobAlertsRemovedKey = "plainpost.deviceJobAlerts.appPostedRemoved"

    public nonisolated static func appPostedDeviceJobAlertsRemoved() -> Bool {
        UserDefaults.standard.bool(forKey: appPostedDeviceJobAlertsRemovedKey)
    }

    public nonisolated static func markAppPostedDeviceJobAlertsRemoved() {
        UserDefaults.standard.set(true, forKey: appPostedDeviceJobAlertsRemovedKey)
    }

    /// Reconciles at each change a rule save or delete may be (`MailStoreChangeSignal` `.all`), so a sender blocked
    /// or muted after its reminder was set loses its alert (`silenced`). `live` reads every live reminder (nil: the
    /// read failed, and nothing changes).
    public func followRuleChanges(on centers: [NotificationCenter], live: @escaping @MainActor () -> [DirectReminder]?) {
        for observation in storeObservations { observation.center.removeObserver(observation.token) }
        storeObservations = centers.map { center in
            (center, center.addObserver(forName: MailStoreChangeSignal.notificationName, object: nil, queue: nil) { [weak self] note in
                guard MailStoreChangeSignal.scope(from: note) == .all else { return }
                Task { @MainActor in await self?.reconcile(reading: live) }
            })
        }
    }

    /// One reconcile at a time; changes during one run it once more.
    func reconcile(reading live: @MainActor () -> [DirectReminder]?) async {
        guard !isReconciling else {
            reconcileAgain = true
            return
        }
        isReconciling = true
        repeat {
            reconcileAgain = false
            if let reminders = live() { await reconcile(live: reminders) }
        } while reconcileAgain
        isReconciling = false
    }

    isolated deinit {
        if let observation { observation.center.removeObserver(observation.token) }
        for observation in storeObservations { observation.center.removeObserver(observation.token) }
    }

    /// The alert, as the Mac's alert for a returned reminder words it (`ReminderReturnNotifier`).
    private func notification(jobID: String, messageID: MessageID, accountID: AccountID, subject: String, sender: String) -> PlainpostNotification {
        let subject = subject.trimmingCharacters(in: .whitespacesAndNewlines)
        return PlainpostNotification(
            id: Self.notificationID(jobID),
            title: "Reminder",
            body: previewEnabled() ? "\(sender): \(subject.isEmpty ? "(No subject)" : subject)" : "Open Plainpost to view it.",
            categoryIdentifier: "reminder_return",
            userInfo: userInfo(messageID, accountID),
            playsSound: soundEnabled()
        )
    }
}

#if canImport(UserNotifications)
/// The system's notification center for `LocalReminderNotifier`. Outside an app bundle (SwiftPM tests) it does
/// nothing, as `SystemUserNotificationCenterAdapter`.
public final class SystemReminderNotificationCenter: ReminderNotificationCentering, @unchecked Sendable {
    private let center: UNUserNotificationCenter?

    public init() {
        center = Bundle.main.bundleURL.pathExtension == "app" ? .current() : nil
    }

    public func isAuthorized() async -> Bool {
        guard let center else { return false }
        switch await center.notificationSettings().authorizationStatus {
        case .authorized, .provisional, .ephemeral: return true
        default: return false
        }
    }

    public func add(_ notification: PlainpostNotification, at date: Date?) async throws {
        guard let center else { return }
        let content = UNMutableNotificationContent()
        content.title = notification.title
        content.body = notification.body
        content.categoryIdentifier = notification.categoryIdentifier
        content.userInfo = notification.userInfo
        if let resourceName = PlainpostNotificationSound.resolveResourceName(for: notification) {
            content.sound = UNNotificationSound(named: UNNotificationSoundName(resourceName))
        }
        let trigger = date.map {
            UNCalendarNotificationTrigger(
                dateMatching: Calendar.current.dateComponents([.year, .month, .day, .hour, .minute, .second], from: $0), repeats: false)
        }
        try await center.add(UNNotificationRequest(identifier: notification.id, content: content, trigger: trigger))
    }

    public func remove(ids: [String]) async {
        guard let center else { return }
        center.removePendingNotificationRequests(withIdentifiers: ids)
        center.removeDeliveredNotifications(withIdentifiers: ids)
    }

    public func pendingIDs() async -> [String] {
        guard let center else { return [] }
        return await center.pendingNotificationRequests().map(\.identifier)
    }
}
#endif
