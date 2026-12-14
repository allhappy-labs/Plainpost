import Foundation
import GRDB
import PlainpostCore
import PlainpostOperations
import PlainpostProtocolTypes

/// One account's sync while it runs, as the service's syncs leave it in the store: the mailbox it
/// works on and what it does there (the core's `SyncStatus.activity`), counted (`completed` of
/// `total` messages of that one mailbox) when the sync knows its totals, and whether it is the
/// account's first.
public struct AccountSyncProgress: Equatable, Sendable {
    /// What a Direct pass does in its mailbox (core-api-v1 `syncActivity.kind`).
    public enum Activity: String, Equatable, Sendable {
        /// New mail and changes.
        case checking
        /// The mailbox's first download.
        case downloading
        /// Mail below the recent window (complete history).
        case history
    }

    public let accountID: AccountID
    public let completed: Int?
    public let total: Int?
    /// The account has never finished a sync (a Direct Inbox without its baseline, a Sync
    /// Node account whose mirror never completed a bootstrap). A durable latch: a later sync
    /// (Sync now, a re-bootstrap) is never a first one again.
    public let isFirstSync: Bool
    /// The mailbox the counts are of, and its display name; nil when the sync names none.
    public let mailboxPath: String?
    public let mailboxName: String?
    public let activity: Activity?

    public init(
        accountID: AccountID, completed: Int?, total: Int?, isFirstSync: Bool,
        mailboxPath: String? = nil, mailboxName: String? = nil, activity: Activity? = nil
    ) {
        self.accountID = accountID
        self.completed = completed
        self.total = total
        self.isFirstSync = isFirstSync
        self.mailboxPath = mailboxPath
        self.mailboxName = mailboxName
        self.activity = activity
    }
}

/// One account's sync health, as the core's device sync engine keeps it (`SyncStatus.health`,
/// docs/plans/2026-11-20-sync-priority-and-health.md): ok, retrying a transient failure quietly,
/// or failing with what's wrong and what fixes it. The apps only present it.
public struct AccountSyncHealth: Equatable, Sendable {
    public enum State: String, Equatable, Sendable { case ok, retrying, failing }

    public let accountID: AccountID
    public let state: State
    /// When the run of failed passes began; nil when ok.
    public let since: Date?
    public let failures: Int
    /// core-api-v1 `syncHealth.problem` and `action`, as sent (an unknown one kept as is).
    public let problem: String?
    public let action: String?
    /// The core's user-facing sentence ("Gmail refused the app password for me@example.com.").
    public let reason: String?

    public init(
        accountID: AccountID, state: State, since: Date? = nil, failures: Int = 0,
        problem: String? = nil, action: String? = nil, reason: String? = nil
    ) {
        self.accountID = accountID
        self.state = state
        self.since = since
        self.failures = failures
        self.problem = problem
        self.action = action
        self.reason = reason
    }

    init?(accountID: AccountID, _ health: CoreAPIV1.SyncHealth?) {
        guard let health else { return nil }
        let state: State
        switch health.state {
        case .ok: state = .ok
        case .retrying: state = .retrying
        case .failing: state = .failing
        // A state this build doesn't know isn't shown as a failure.
        case .unknown: state = .retrying
        }
        self.init(
            accountID: accountID, state: state, since: health.since.map(Date.init(timeIntervalSince1970:)),
            failures: health.failures ?? 0, problem: health.problem?.rawValue, action: health.action?.rawValue,
            reason: health.reason
        )
    }
}

extension SQLiteMailStore {
    /// A sync that reported no progress for this long stopped: it no longer shows as
    /// "Updating…" (whatever error or other state the account has shows instead).
    public static let syncProgressFreshness: TimeInterval = 600

    /// Every account's first sync has finished: a Direct account's Inbox has its baseline, a
    /// Sync Node account's mirror has bootstrapped once. Unlike `accountSyncProgress`, this has no
    /// freshness limit: a first sync that stalled offline still hasn't finished. An account whose
    /// source can't be read can't report one, so it doesn't hold the wait.
    public func everyAccountFinishedFirstSync() throws -> Bool {
        let accounts = try readAccounts()
        var states: [String: CoreAPIV1.AccountSyncState]?
        for account in accounts {
            guard let source = try? mailSource(accountID: account.id) else { continue }
            if states == nil {
                states = try syncStates(of: accounts)
            }
            if source.kind == .nodeBacked {
                let state = states?[account.id.rawValue]
                guard try state?.mirrorBootstrapEverComplete == true
                    || nodeMirrorWindowFilled(accountID: account.id, state: state) else { return false }
                continue
            }
            // The first Inbox state, ignoring ASCII case, in path order (as `COLLATE NOCASE` read it).
            let inbox = states?[account.id.rawValue]?.mailboxes.first {
                $0.mailboxPath.utf8.map { (65 ... 90).contains($0) ? $0 + 32 : $0 }.elementsEqual("inbox".utf8)
            }
            guard let inbox, inbox.baselineComplete || inbox.complete else { return false }
        }
        return true
    }

    /// The accounts' sync states by account (`SyncStatus`), one request for all.
    private func syncStates(of accounts: [Account]) throws -> [String: CoreAPIV1.AccountSyncState] {
        Dictionary(try coreReads().syncStatus(accountIDs: accounts.map(\.id)).map { ($0.accountID, $0) },
                   uniquingKeysWith: { first, _ in first })
    }

    #if DEBUG
    /// UI acceptance: rows a test expects unchanged across something that must touch no mail.
    public struct UIAcceptanceRowCounts: Equatable, Sendable {
        public let messages: Int
        /// Mail actions and sends, not the app's own background work.
        public let actions: Int
    }

    public func uiAcceptanceRowCounts() throws -> UIAcceptanceRowCounts {
        // The messages are the core's since the store split (v109): counted through its read seam.
        let messages = try coreReads().messageCounts(accountIDs: []).active
        let actions = try databasePool.read { database in
            try Int.fetchOne(
                database,
                sql: "SELECT COUNT(*) FROM durable_jobs WHERE kind IN ('approved-delivery', 'deny-send')"
            ) ?? 0
        }
        return UIAcceptanceRowCounts(messages: messages, actions: actions)
    }
    #endif

    /// A Sync Node account whose snapshot has listed its whole recent-mail window. The rest of
    /// that snapshot only links mail the device already held (`NodeMailMirror`'s adopt-only
    /// pages, possibly thousands of messages of history): nothing new arrives, so it is neither
    /// a sync to show nor a first sync still running. A complete-history download never fills.
    /// The listed count is the core's (`SyncStatus.mirrorListedCount`, P6-f).
    func nodeMirrorWindowFilled(accountID: AccountID, state: CoreAPIV1.AccountSyncState?) throws -> Bool {
        if let filled = state?.mirrorWindowFilled { return filled }
        let preferences = try syncPreferences(accountID: accountID)
        guard !preferences.downloadCompleteHistory else { return false }
        // A time-windowed account whose mirror hasn't yet reported its cutoff/floor state is not filled.
        if preferences.keepDays != nil { return false }
        return (state?.mirrorListedCount ?? 0) >= preferences.recentMessageLimit
    }

    /// Each account's sync health (`SyncStatus.health`), for the accounts this device syncs with
    /// their providers itself (Direct, and Sync Node accounts in fallback); an account the core
    /// keeps none for (no pass yet) is left out, and so is one whose source can't be read.
    public func accountSyncHealth() throws -> [AccountSyncHealth] {
        let accounts = try readAccounts().filter { (try? mailSource(accountID: $0.id).runsDirectSync) == true }
        guard !accounts.isEmpty else { return [] }
        let states = try syncStates(of: accounts)
        return accounts.compactMap { account in
            AccountSyncHealth(accountID: account.id, states[account.id.rawValue]?.health)
        }
    }

    /// The accounts syncing now, from what the service records:
    /// - a Direct account: the mailbox its running pass works on (`SyncStatus.activity`), counted
    ///   by that mailbox's `mailbox_sync_state` row while it imports; between passes nothing,
    ///   whatever rows a failed pass left incomplete. A store whose engine records no activity
    ///   (no health yet) falls back to the most recently updated mailbox still importing
    ///   (updated within `syncProgressFreshness`): one mailbox's numbers, never a sum of
    ///   unrelated ones. An account with no Inbox state yet is waiting for its first sync;
    /// - a Sync Node account: its mirror bootstrap while incomplete (or not started) and its
    ///   recent-mail window not yet full (`nodeMirrorWindowFilled`), which knows no totals.
    /// One that reported nothing for `syncProgressFreshness` (a bootstrap whose row hasn't
    /// moved, a first sync that never started since the account's source was set) is left out.
    public func accountSyncProgress(now: Date = Date()) throws -> [AccountSyncProgress] {
        var progress: [AccountSyncProgress] = []
        func fresh(_ updatedAt: Double?) -> Bool {
            guard let updatedAt else { return false }
            return now.timeIntervalSince1970 - updatedAt <= Self.syncProgressFreshness
        }
        let accounts = try readAccounts()
        let states = accounts.isEmpty ? [:] : try syncStates(of: accounts)
        for account in accounts {
            let source = try mailSource(accountID: account.id)
            let state = states[account.id.rawValue]
            // When the account was set up (or last changed mode): the clock for a sync that
            // has reported nothing yet.
            let sourceChangedAt = state?.sourceChangedAt
            if source.kind == .nodeBacked {
                // The bootstrap row's flags and time come with the account's sync state (P6-f).
                guard state?.mirrorBootstrapComplete != true,
                      try !nodeMirrorWindowFilled(accountID: account.id, state: state) else { continue }
                let bootstrapUpdatedAt = state?.mirrorBootstrapUpdatedAt
                guard fresh(bootstrapUpdatedAt ?? sourceChangedAt) else { continue }
                progress.append(AccountSyncProgress(
                    accountID: account.id, completed: nil, total: nil, isFirstSync: state?.mirrorBootstrapEverComplete != true
                ))
                continue
            }
            let rows = state?.mailboxes ?? []
            let inbox = rows.first { $0.mailboxPath.caseInsensitiveCompare("INBOX") == .orderedSame }
            let isFirstSync = inbox.map { !$0.baselineComplete && !$0.complete } ?? true
            func importing(_ row: CoreAPIV1.MailboxSyncStateRow) -> Bool {
                !row.complete && ["discovery", "recent-import", "backfill"].contains(row.phase)
            }
            if let activity = state?.activity {
                let row = rows.first { $0.mailboxPath == activity.mailboxPath }
                // A pass that stopped reporting (the process ended mid-pass) drops out like any other.
                guard fresh(max(activity.startedAt, row?.updatedAt ?? 0)) else { continue }
                let counted = row.flatMap { row -> (Int, Int)? in
                    guard importing(row), activity.kind != .checking, let total = row.estimatedTotal, total > 0 else { return nil }
                    return (row.downloaded, total)
                }
                progress.append(AccountSyncProgress(
                    accountID: account.id, completed: counted?.0, total: counted?.1, isFirstSync: isFirstSync,
                    mailboxPath: activity.mailboxPath, mailboxName: activity.mailboxName,
                    activity: AccountSyncProgress.Activity(rawValue: activity.kind.rawValue)
                ))
                continue
            }
            // The engine records every pass's activity: none now means no pass runs (one that
            // failed leaves its mailboxes incomplete, and they don't linger as "Updating…").
            let tracksActivity = state?.health != nil
            let running = tracksActivity ? [] : rows.filter { importing($0) && fresh($0.updatedAt) }
            if running.isEmpty {
                // No Inbox state at all: the first sync hasn't reported yet. Without a source
                // row there is no clock here; the app drops it after 10 minutes without change.
                guard inbox == nil, sourceChangedAt.map({ fresh($0) }) ?? true else { continue }
                progress.append(AccountSyncProgress(accountID: account.id, completed: nil, total: nil, isFirstSync: true))
                continue
            }
            // One mailbox's numbers: the one that moved last.
            let latest = running.max { $0.updatedAt < $1.updatedAt }
            let counted = latest.flatMap { row -> (Int, Int)? in
                guard let total = row.estimatedTotal, total > 0 else { return nil }
                return (row.downloaded, total)
            }
            progress.append(AccountSyncProgress(
                accountID: account.id, completed: counted?.0, total: counted?.1, isFirstSync: isFirstSync,
                mailboxPath: latest?.mailboxPath,
                activity: latest.map { $0.phase == "backfill" ? .history : .downloading }
            ))
        }
        return progress
    }
}
