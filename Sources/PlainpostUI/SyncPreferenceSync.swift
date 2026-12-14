import Foundation
import PlainpostCore
import PlainpostOperations

/// The sync a saved sync preference asks for (phase 4 plan, P4-f2), decided once for both apps:
/// Settings › an account's sync options (the recent limit, complete history, the mailbox
/// selection) start it after the save. The iPhone runs it on its device engine (`SyncNow`,
/// `HistoricalSync`), the Mac asks its service (the `.inboxSync` operation, recent or complete
/// history). Nil: the change brings in nothing new (turning something off, the real-time switch).
public enum SyncPreferenceSync: Equatable, Sendable {
    /// One pass over the account's selected mailboxes.
    case syncNow
    /// The account's complete history.
    case historicalSync

    /// After the account's preferences changed from `old` (nil: unknown) to `new`.
    public static func after(saving new: MailSyncPreferences, over old: MailSyncPreferences?) -> SyncPreferenceSync? {
        guard let old else { return new.downloadCompleteHistory ? .historicalSync : .syncNow }
        if new.downloadCompleteHistory, !old.downloadCompleteHistory { return .historicalSync }
        // With complete history on the whole mailbox is wanted already; a new window is synced now.
        if !new.downloadCompleteHistory,
           new.recentMessageLimit != old.recentMessageLimit || new.keepDays != old.keepDays {
            return .syncNow
        }
        return nil
    }

    /// After one mailbox's selection changed from `old` (nil: no preference, so off) to `new`.
    public static func after(saving new: MailboxSyncPreference, over old: MailboxSyncMode?) -> SyncPreferenceSync? {
        let old = old ?? .off
        guard new.mode != old else { return nil }
        switch new.mode {
        case .off: return nil
        case .complete: return .historicalSync
        // From complete to recent nothing new is wanted.
        case .recent: return old == .off ? .syncNow : nil
        }
    }
}
