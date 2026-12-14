import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

extension PlainpostAppRuntime {
    /// Decision 19 (P6-d1s), both apps: a Direct account's Remind Me runs on this device's core (the iPhone's own,
    /// the Mac service's), with a local notification at its time. Installed with Undo Send's jobs, on a runtime that
    /// may change mail and has no Sync Node authority.
    func installDirectReminders() {
        guard directReminderJobs == nil else { return }
        let store = store
        // The core says where the account's Remind Me runs (`FeatureAvailability`, CR-8): this device for a Direct one.
        let jobs = CoreDirectReminderJobs(store: store) { [weak self] in
            self?.syncNodeFeatureGate.availability(of: .snooze, for: $0) == .availableOnDevice
        }
        let notifier = LocalReminderNotifier(
            center: SystemReminderNotificationCenter(),
            // The account's Inbox notification policy, as a Node reminder's return alert asks (None: no alert).
            alerts: { ((try? store.inboxNotificationPolicy(accountID: $0)) ?? .default) != .none },
            // A rule that silences the message's alert now: no alert waits for its time (see `LocalReminderNotifier`).
            silenced: { ReminderAlertRules.silence($0, accountID: $1, in: store) },
            userInfo: { [weak self] messageID, _ in
                #if os(macOS)
                return MacNewMailDelivery.individualUserInfo(for: messageID, in: store)
                #else
                return self?.notificationMessageToken(for: messageID.rawValue).map { ["plainpost.openToken": $0] } ?? [:]
                #endif
            }
        )
        #if DEBUG && os(macOS)
        notifier.observe(MailStoreChangeSignal.debugKeepsChangesInProcess ? NotificationCenter.default : CoreChangeSignal.defaultCenter)
        #else
        notifier.observe(CoreChangeSignal.defaultCenter)
        #endif
        directReminderJobs = jobs
        localReminderNotifier = notifier
        // At launch the alerts follow what the core holds: a reminder that ended while the app didn't hear it, and
        // one pulled back from a Sync Node, which this app didn't set. And again at each rule change.
        let live: @MainActor () -> [DirectReminder]? = { [weak jobs] in try? jobs?.reminders(accountID: nil) }
        #if os(macOS)
        notifier.followRuleChanges(on: [NotificationCenter.default, DistributedNotificationCenter.default()], live: live)
        #else
        notifier.followRuleChanges(on: [NotificationCenter.default], live: live)
        #endif
        Task { @MainActor [weak notifier] in await notifier?.reconcile(reading: live) }
        // This device's Send Later and follow-ups (a Direct account's on the Mac, CR-12): the service posts their
        // alerts (#95). The ones this app posted before that go, once, so nothing shows twice. None on the iPhone.
        #if os(macOS)
        Task { @MainActor [weak notifier] in await notifier?.removeAppPostedDeviceJobAlerts() }
        #endif
    }
}
