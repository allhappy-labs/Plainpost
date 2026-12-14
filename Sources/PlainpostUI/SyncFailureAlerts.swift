import Foundation
import PlainpostCore
import PlainpostDB

/// The local notifications of sync failures, from the core's sync health (both apps;
/// docs/plans/2026-11-20-sync-priority-and-health.md): one per account and failure episode, and
/// only for a failure the user has to fix (a refused password or sign-in, a permission, a
/// certificate that keeps failing). A connection that's down raises none, however long it lasts:
/// the app shows it. The alert is withdrawn once the account syncs again.
///
/// The health and its episode (the problem, and since when) are the core's; what is remembered
/// here is only which episode was already announced, so a relaunch doesn't announce it again. It is
/// presentation bookkeeping, like the system's own list of delivered notifications, not a state
/// machine: nothing here retries or decides whether a failure counts.
actor SyncFailureAlerts {
    static let shared = SyncFailureAlerts()

    private let scheduler: any LocalNotificationScheduling
    /// The defaults suite the announced episodes are kept in (nil: the standard one).
    private let suiteName: String?
    static let defaultsKey = "Plainpost.syncFailureAlerts.announced"

    init(scheduler: (any LocalNotificationScheduling)? = nil, suiteName: String? = nil) {
        self.scheduler = scheduler ?? Self.systemScheduler()
        self.suiteName = suiteName
    }

    private var defaults: UserDefaults { suiteName.flatMap(UserDefaults.init(suiteName:)) ?? .standard }

    private static func systemScheduler() -> any LocalNotificationScheduling {
        #if canImport(UserNotifications)
        if defaultNotificationSchedulerSelection() == .userNotifications { return UserNotificationsLocalScheduler() }
        #endif
        return NoopLocalNotificationScheduler()
    }

    /// The announced episodes by account, loaded once and kept here, so two windows reconciling
    /// at once never announce the same episode twice (each claims it before it awaits).
    private var announcedCache: [String: String]?

    private var announced: [String: String] {
        get {
            if let announcedCache { return announcedCache }
            let stored = defaults.dictionary(forKey: Self.defaultsKey) as? [String: String] ?? [:]
            announcedCache = stored
            return stored
        }
        set {
            announcedCache = newValue
            defaults.set(newValue, forKey: Self.defaultsKey)
        }
    }

    /// Announces each account's new failure episode once, and withdraws an announced alert once
    /// its account syncs again (`ok`) or is gone from `healths` (removed, or moved to its Sync
    /// Node). A transient failure after the announced one (a moment offline) withdraws nothing:
    /// the core keeps the actionable failure until a pass succeeds. `titles` name the accounts.
    func reconcile(_ healths: [AccountSyncHealth], titles: [AccountID: String]) async {
        let present = Set(healths.map(\.accountID.rawValue))
        for key in announced.keys where !present.contains(key) {
            announced[key] = nil
            await scheduler.withdraw(ids: [PlainpostNotification.syncFailedID(AccountID(key))])
        }
        for health in healths {
            let key = health.accountID.rawValue
            if let problem = SyncStatusPresentation.problem(health, accountTitle: titles[health.accountID]), problem.alerts {
                guard announced[key] != problem.episode else { continue }
                let previous = announced[key]
                announced[key] = problem.episode // claimed before the await: a reentrant call skips it
                do {
                    try await scheduler.schedule(.syncFailed(accountID: health.accountID, message: problem.message))
                } catch {
                    // Notifications off or denied: nothing announced, so a later reconcile may try again.
                    if announced[key] == problem.episode { announced[key] = previous }
                }
            } else if health.state == .ok, announced[key] != nil {
                announced[key] = nil
                await scheduler.withdraw(ids: [PlainpostNotification.syncFailedID(health.accountID)])
            }
        }
    }
}
