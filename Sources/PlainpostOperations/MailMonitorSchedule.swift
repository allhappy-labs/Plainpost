import Foundation
import PlainpostCore

/// When a device's own mail monitor syncs an account: the one rule both apps follow (R4 M7), the
/// Mac service's `ServiceMailMonitor` and the iPhone runtime's monitor (`PlainpostAppRuntime`).
///
/// "Instant updates" (`MailSyncPreferences.realTimeMonitoringEnabled`, Settings › account) decides
/// only whether the core keeps an IDLE watch on the account's INBOX (the core reads the preference
/// itself). With it off the account is still polled: every account the device syncs with its
/// provider itself gets the periodic pass, every `periodicInterval`, and raises new-mail alerts
/// from it. This is the iPhone's behaviour before R4, kept for both apps; the Mac used to skip such
/// an account entirely until the user refreshed.
public enum MailMonitorSchedule {
    /// How often the periodic pass runs.
    public static let periodicInterval: Duration = .seconds(5 * 60)

    /// Whether an account with Instant updates `on` (or off) gets the periodic pass.
    public static func pollsPeriodically(instantUpdates _: Bool) -> Bool { true }

    /// Whether the core keeps an IDLE watch on the account's INBOX.
    public static func watchesWithIDLE(instantUpdates: Bool) -> Bool { instantUpdates }

    /// The accounts the periodic pass syncs, of `syncedHere` (the accounts the device syncs with
    /// their providers itself), in a stable order. An account whose preferences can't be read
    /// counts as Instant updates on, the preferences' default.
    public static func periodicPassAccountIDs(
        _ syncedHere: some Sequence<AccountID>, preferences: any MailSyncPreferenceRepository
    ) -> [AccountID] {
        Set(syncedHere)
            .filter { pollsPeriodically(instantUpdates: (try? preferences.syncPreferences(accountID: $0))?.realTimeMonitoringEnabled ?? true) }
            .sorted { $0.rawValue < $1.rawValue }
    }
}
