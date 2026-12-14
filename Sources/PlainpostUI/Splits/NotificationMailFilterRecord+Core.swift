import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

extension NotificationMailFilterRecord {
    /// The notification extension's record for these accounts' policies and the store's splits, sender pins and
    /// Smart Inbox switch as they are now: the core's `NotificationFilterRecord` (P5-T2a; smart-inbox-rules-v1's
    /// notification-record-v1 pins it). Without Smart Inbox there is no Important tab, so Important alerts everything.
    static func current(
        store: SQLiteMailStore, policies: [(address: String, policy: InboxNotificationPolicy)]
    ) throws -> NotificationMailFilterRecord {
        let accounts = try store.notificationFilterRecordAccounts(policies: policies.map { ($0.address, $0.policy.rawValue) })
        var byAddress: [String: Account] = [:]
        for account in accounts {
            byAddress[account.address] = Account(
                policy: Policy(rawValue: account.policy.rawValue) ?? .important,
                claimingCategories: Set(account.claimingCategories),
                pinnedImportant: Set(account.pinnedImportant),
                pinnedElsewhere: Set(account.pinnedElsewhere)
            )
        }
        return NotificationMailFilterRecord(accounts: byAddress)
    }
}
