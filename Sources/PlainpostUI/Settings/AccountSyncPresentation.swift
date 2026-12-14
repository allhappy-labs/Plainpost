import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostOperations

enum KeepOnDeviceOption: Hashable, Identifiable {
    case oneMonth, threeMonths, sixMonths, oneYear, allMail
    /// Honest representation of a legacy count-based account whose `keepDays` is nil and complete history is off,
    /// so Settings never displays "1 month" while the engine is keeping a message count, and selecting "1 month"
    /// always triggers a real preference change.
    case recentMessages(Int)

    static let standardOptions: [KeepOnDeviceOption] = [.oneMonth, .threeMonths, .sixMonths, .oneYear, .allMail]

    var id: Self { self }

    var days: Int? {
        switch self {
        case .oneMonth: 30
        case .threeMonths: 90
        case .sixMonths: 180
        case .oneYear: 365
        case .allMail, .recentMessages: nil
        }
    }

    /// Short enough to sit beside "Keep on this device" on an iPhone's row: "1 month", "All mail".
    var title: String {
        switch self {
        case .oneMonth: "1 month"
        case .threeMonths: "3 months"
        case .sixMonths: "6 months"
        case .oneYear: "1 year"
        case .allMail: "All mail"
        case .recentMessages(let count): "Last \(count.formatted())"
        }
    }

    static func pickerOptions(current: KeepOnDeviceOption) -> [KeepOnDeviceOption] {
        if case .recentMessages = current {
            return [current] + standardOptions
        }
        return standardOptions
    }

    static func current(downloadCompleteHistory: Bool, keepDays: Int?, recentMessageLimit: Int = 100) -> KeepOnDeviceOption {
        if downloadCompleteHistory { return .allMail }
        guard let keepDays else { return .recentMessages(max(1, recentMessageLimit)) }
        let limited = standardOptions.filter { $0.days != nil }
        // Ties round down, so an in-between value keeps the smaller download.
        return limited.min {
            abs($0.days! - keepDays) < abs($1.days! - keepDays)
        } ?? .oneMonth
    }
}

enum MailboxDisplayName {
    static func name(for path: String) -> String {
        if path.caseInsensitiveCompare("INBOX") == .orderedSame { return "Inbox" }
        let last = path.split(whereSeparator: { $0 == "/" || $0 == "." }).last.map(String.init) ?? path
        return last.caseInsensitiveCompare("INBOX") == .orderedSame ? "Inbox" : last
    }
}

/// Download progress copy; with no estimate yet (nil or 0) it is just "Downloading".
public enum DownloadProgressText {
    public static func text(downloaded: Int, estimatedTotal: Int?) -> String {
        guard let total = estimatedTotal, total > 0 else { return "Downloading" }
        return "Downloading \(downloaded.formatted()) of \(total.formatted())"
    }
}

enum MailboxSyncStatusText {
    static func text(_ status: MailboxSyncStatus) -> String? {
        if status.lastError != nil || status.phase == .failed { return "Couldn't sync this folder" }
        // A finished download keeps its phase until the next sync starts; it's done, not
        // "Downloading 415 of 415".
        if status.complete { return nil }
        switch status.phase {
        case .discovery, .recentImport, .backfill:
            return DownloadProgressText.text(downloaded: status.downloaded, estimatedTotal: status.estimatedTotal)
        case .paused: return "Paused"
        case .incremental, .idle, .failed: return nil
        }
    }
}


/// The host's complete-history download acts on the runtime's selected account only, so the
/// account page uses it, and shows its progress, only when it is that account's page.
enum AccountHistoryDownloadScope {
    static func appliesToPage(pageAccountID: AccountID, hostAccountID: AccountID?) -> Bool {
        hostAccountID == pageAccountID
    }

    /// The account page's Status: a sync failure first, then the host's history progress for
    /// this account, then the account's own sync status.
    static func status(
        lastSyncError: String?,
        hostStatus: String?,
        pageAccountID: AccountID,
        hostAccountID: AccountID?,
        syncStatusMessage: String
    ) -> String {
        if let lastSyncError { return lastSyncError }
        if let hostStatus, appliesToPage(pageAccountID: pageAccountID, hostAccountID: hostAccountID) {
            return hostStatus
        }
        return syncStatusMessage
    }
}

/// A direct account's Status on its settings page, the same on both apps: a failure, this
/// page's own sync in progress, then when the device's sync engine last synced it. The
/// engine (feed refresh, instant updates, background sync) never goes through the page's
/// model, so its mailbox sync state is the record of the account having synced.
///
/// The core's sync `health` decides what counts as a failure, so the page agrees with the mailbox
/// rows and the alerts: quiet while the core retries, the core's reason once it is failing. Only
/// without a health for the account (a pass that failed before the core ran it) does the host's
/// own pass error (`hostPassError`) or a folder's recorded error stand in.
enum DirectAccountSyncStatus {
    static func text(
        lastSyncError: String?,
        hostPassError: String? = nil,
        health: AccountSyncHealth? = nil,
        accountTitle: String? = nil,
        progress: IMAPSyncProgress?,
        mailboxStatuses: [MailboxSyncStatus],
        syncedThisSession: Bool,
        now: Date = Date()
    ) -> String {
        if let lastSyncError { return lastSyncError }
        if let health {
            if let problem = SyncStatusPresentation.problem(health, accountTitle: accountTitle) {
                return problem.message
            }
        } else if let hostPassError {
            return hostPassError
        }
        if let progress { return AccountSetupViewModel.syncProgressMessage(progress) }
        if let lastSynced = mailboxStatuses.filter({ $0.lastError == nil }).map(\.updatedAt).max() {
            return SyncNodeAccountSyncStatus.syncedText(lastSynced, now: now)
        }
        if let health {
            if let note = SyncStatusPresentation.retryNote([health]) { return note }
        } else if !mailboxStatuses.isEmpty {
            return "Couldn't sync"
        }
        return syncedThisSession ? "Up to date" : "Not synced yet"
    }
}

/// A Sync Node account's Status: this device's own sync never runs while the Node is
/// reachable, so the Node's word stands in for it. A failure first, then a Node problem,
/// then when this device last mirrored the Node.
enum SyncNodeAccountSyncStatus {
    static func text(
        lastSyncError: String?,
        health: SyncNodeAccountHealth?,
        lastSyncedAt: Date?,
        now: Date = Date(),
        wording: NodeWording = .current
    ) -> String {
        if let lastSyncError { return lastSyncError }
        if let health, health.needsAttention { return health.title(wording) }
        if let lastSyncedAt { return syncedText(lastSyncedAt, now: now) }
        // Not mirrored yet since launch: say who syncs it rather than "Not synced yet".
        return SyncNodeAccountHealth.ready.title(wording)
    }

    static func syncedText(_ date: Date, now: Date) -> String {
        if now.timeIntervalSince(date) < 60 { return "Synced just now" }
        let formatter = RelativeDateTimeFormatter()
        formatter.unitsStyle = .full
        return "Synced \(formatter.localizedString(for: date, relativeTo: now))"
    }
}
