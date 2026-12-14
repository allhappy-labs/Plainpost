import CryptoKit
import Foundation
import GRDB
import PlainpostCore
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostSecrets

// Mail-source and sync-state reads of the store (phase 5 batch P5-r5): each asks the store's core (`coreReads()`:
// MailSources, SyncPreferences and SyncStatus of core-api-v1) and keeps what it made of the rows before (its defaults,
// the limit's clamp, a mode or phase it doesn't know). The SQL they replaced is pinned by
// core/store/sqlite/testdata/query-fixture-sync-state-* (Swift's answers over the same rows).

extension CoreReadClient {
    /// The most accounts one `SyncStatus` names.
    public static let syncStatusAccountsPerRequest = CoreAPIV1.syncStatusAccountIDsMaxItems

    /// `SyncPreferences`: the account's stored preferences (nil without a row) and its mailbox modes as stored, by
    /// path in byte order.
    public func syncPreferenceRows(accountID: AccountID) throws -> CoreAPIV1.SyncPreferencesResult {
        guard case .syncPreferencesResult(let result) = try call(.syncPreferences(.init(accountID: accountID.rawValue)))
        else { throw ReadError.unexpectedResult }
        return result
    }

    /// `SyncStatus`: each account's mailbox states (by path in byte order), when its source last changed mode and
    /// when its Node mirror bootstrap last moved, in the order given. No accounts reads nothing.
    public func syncStatus(accountIDs: [AccountID]) throws -> [CoreAPIV1.AccountSyncState] {
        var states: [CoreAPIV1.AccountSyncState] = []
        for start in stride(from: 0, to: accountIDs.count, by: Self.syncStatusAccountsPerRequest) {
            let batch = accountIDs[start ..< min(start + Self.syncStatusAccountsPerRequest, accountIDs.count)]
            guard case .syncStatusResult(let result) = try call(.syncStatus(.init(accountIDs: batch.map(\.rawValue))))
            else { throw ReadError.unexpectedResult }
            states += result.accounts
        }
        return states
    }

    /// The core's `account_mail_sources` rows as stored, unvalidated.
    public func mailSourceRows() throws -> [CoreAPIV1.MailSourceRow] {
        guard case .mailSourcesResult(let result) = try call(.mailSources(.init())) else { throw ReadError.unexpectedResult }
        return result.sources
    }
}

extension SQLiteMailStore {
    /// Saves the default time-based "Keep on this device" window (1 month = 30 days) for a newly connected account
    /// so its first sync matches Settings ("1 month").
    public func saveDefaultSyncKeepDays(accountID: AccountID) throws {
        try saveSyncPreferences(MailSyncPreferences(
            accountID: accountID,
            keepDays: MailSyncPreferences.defaultKeepDays
        ))
    }

    /// Only migration v41 reaches this (`ensureSyncJobScope`, over the app DB as it was before the store split), so it
    /// stays on the app DB's own tables (`allow-migration`).
    static func makeSyncJobScope(
        database: Database,
        input: PlainpostInboxSyncInput
    ) throws -> SyncJobScope {
        let accountID = input.accountID.rawValue
        let preferenceRow = try Row.fetchOne(
            database,
            sql: "SELECT * FROM sync_preferences WHERE account_id = ?",
            arguments: [accountID]
        )
        let preferences = MailSyncPreferences(
            accountID: input.accountID,
            downloadCompleteHistory: preferenceRow?["download_complete_history"] ?? false,
            recentMessageLimit: preferenceRow?["recent_message_limit"] ?? 100,
            realTimeMonitoringEnabled: preferenceRow?["real_time_monitoring_enabled"] ?? true
        )
        let mailboxPreferences = try Row.fetchAll(
            database,
            sql: """
                SELECT mailbox_path, mode FROM mailbox_sync_preferences
                WHERE account_id = ? ORDER BY mailbox_path
                """,
            arguments: [accountID]
        ).compactMap { row -> MailboxSyncPreference? in
            guard let mode = MailboxSyncMode(rawValue: row["mode"]) else { return nil }
            return MailboxSyncPreference(
                accountID: input.accountID,
                mailboxPath: row["mailbox_path"],
                mode: mode
            )
        }
        let availableMailboxes = try Row.fetchAll(
            database,
            sql: "SELECT path, name, special_use, is_selectable FROM mailboxes WHERE account_id = ? ORDER BY path",
            arguments: [accountID]
        ).map { row in
            let path: String = row["path"]
            return Mailbox(
                id: MailboxID("sync-scope-\(path)"),
                accountID: input.accountID,
                name: row["name"],
                path: path,
                specialUse: row["special_use"],
                isSelectable: row["is_selectable"] ?? true
            )
        }
        let effectiveModes = MailboxSyncSelection.effectiveModes(
            availableMailboxes: availableMailboxes,
            preferences: mailboxPreferences
        )
        let selectedModes = effectiveModes
            .filter { $0.value != .off }
            .sorted { $0.key < $1.key }
        let mailboxPaths = selectedModes.map(\.key)
        let fingerprint = Self.syncScopeFingerprint(
            preferences: preferences,
            selectedModes: selectedModes
        )
        let previouslyReadyForScope = try Row.fetchOne(
            database,
            sql: """
                SELECT 1 FROM account_sync_readiness
                WHERE account_id = ? AND state = 'ready' AND scope_fingerprint = ?
                """,
            arguments: [accountID, fingerprint]
        ) != nil
        let establishesReadiness = input.scope != .incremental || previouslyReadyForScope
        let wantsCompleteHistory = preferences.downloadCompleteHistory
            || selectedModes.contains(where: { $0.value == .complete })
        // A UIDVALIDITY change resets the phase to discovery, so a stale
        // `complete` flag never counts as a finished download.
        let finishedHistoryMailboxes = wantsCompleteHistory && !mailboxPaths.isEmpty
            ? Set(try String.fetchAll(
                database,
                sql: """
                    SELECT mailbox_path FROM mailbox_sync_state
                    WHERE account_id = ? AND phase = 'backfill' AND complete = 1
                    """,
                arguments: [accountID]
            ))
            : []
        let completeHistoryFinished = wantsCompleteHistory
            && !mailboxPaths.isEmpty
            && finishedHistoryMailboxes.isSuperset(of: mailboxPaths)
        return SyncJobScope(
            fingerprint: fingerprint,
            mailboxPaths: mailboxPaths,
            recentMessageLimit: preferences.recentMessageLimit,
            downloadCompleteHistory: input.scope == .completeHistory
                || preferences.downloadCompleteHistory
                || selectedModes.contains(where: { $0.value == .complete }),
            // A pending history import must still inspect older UIDs when a
            // scheduled or real-time sync is the next pass after suspension.
            // Once every selected mailbox finished it, new mail is fresh mail
            // and the pass stays incremental, so Inbox arrivals can notify.
            incrementalOnly: input.scope == .incremental
                && (!wantsCompleteHistory || completeHistoryFinished),
            establishesReadiness: establishesReadiness,
            reconciliationGeneration: Self.requiresRemoteStateReconciliation(input) ? 1 : 0
        )
    }

    public func syncPreferences(accountID: AccountID) throws -> MailSyncPreferences {
        guard let row = try coreReads().syncPreferenceRows(accountID: accountID).preferences else {
            return MailSyncPreferences(accountID: accountID)
        }
        return MailSyncPreferences(
            accountID: accountID,
            downloadCompleteHistory: row.downloadCompleteHistory,
            recentMessageLimit: row.recentMessageLimit,
            realTimeMonitoringEnabled: row.realTimeMonitoringEnabled,
            keepDays: row.keepDays
        )
    }

    public func mailboxSyncPreferences(accountID: AccountID) throws -> [MailboxSyncPreference] {
        try coreReads().syncPreferenceRows(accountID: accountID).mailboxes.compactMap { row in
            guard let mode = MailboxSyncMode(rawValue: row.mode) else { return nil }
            return MailboxSyncPreference(accountID: accountID, mailboxPath: row.mailboxPath, mode: mode)
        }
    }

    /// The newest error-free mailbox sync update of `accountID`, or of every cached
    /// account when it is nil. Nil when none has synced, or `accountID` isn't a cached account.
    public func lastSuccessfulMailboxSyncAt(accountID: AccountID? = nil) throws -> Date? {
        let accounts = try readAccounts().map(\.id).filter { accountID == nil || $0 == accountID }
        return try coreReads().syncStatus(accountIDs: accounts)
            .flatMap(\.mailboxes)
            .filter { $0.lastError == nil }
            .map(\.updatedAt)
            .max()
            .map(Date.init(timeIntervalSince1970:))
    }

    public func mailboxSyncStatuses(accountID: AccountID) throws -> [MailboxSyncStatus] {
        try (coreReads().syncStatus(accountIDs: [accountID]).first?.mailboxes ?? []).map { row in
            MailboxSyncStatus(
                accountID: accountID,
                mailboxPath: row.mailboxPath,
                phase: MailboxSyncPhase(rawValue: row.phase) ?? .failed,
                downloaded: row.downloaded,
                estimatedTotal: row.estimatedTotal,
                complete: row.complete,
                lastError: row.lastError,
                updatedAt: Date(timeIntervalSince1970: row.updatedAt)
            )
        }
    }
}

public extension SQLiteMailStore {
    /// An account without a stored row, or any account while the schema is
    /// absent, is Direct at generation 0. Throws when the store is unreadable.
    func mailSource(accountID: AccountID) throws -> AccountMailSource {
        try explicitMailSource(accountID: accountID) ?? .direct(accountID)
    }

    /// A legacy account can still be read as Direct, but local iOS provider
    /// access requires an explicit source row.
    func explicitMailSource(accountID: AccountID) throws -> AccountMailSource? {
        guard try nodeModeSchemaStatus() == .available else { return nil }
        // Only this account's row is validated, as the SQL read only it.
        guard let row = try coreReads().mailSourceRows().first(where: { $0.accountID == accountID.rawValue }) else {
            return nil
        }
        return try CoreReadMapping.mailSource(row)
    }

    func requireDirectMailSource(accountID: AccountID) throws {
        guard try nodeModeSchemaStatus() == .available,
              let source = try explicitMailSource(accountID: accountID) else {
            throw NodeMailModeStoreError.schemaUnavailable
        }
        guard source.kind == .direct else { throw NodeMailModeStoreError.generationConflict }
    }

    /// The account syncs with its provider on this device: Direct, or a Node account in
    /// fallback while its Node is away.
    func requireDirectSyncSource(accountID: AccountID) throws {
        guard try nodeModeSchemaStatus() == .available,
              let source = try explicitMailSource(accountID: accountID) else {
            throw NodeMailModeStoreError.schemaUnavailable
        }
        guard source.runsDirectSync else { throw NodeMailModeStoreError.generationConflict }
    }

    /// One source per cached account, in account order.
    func mailSources() throws -> [AccountMailSource] {
        // Not `self.accounts`, which reads a failed query as no accounts: then nothing would look Node-backed.
        let accounts = try readAccounts()
        guard try nodeModeSchemaStatus() == .available else { return accounts.map { .direct($0.id) } }
        var byAccount: [AccountID: AccountMailSource] = [:]
        for source in try coreReads().mailSources() {
            byAccount[source.accountID] = source
        }
        return accounts.map { byAccount[$0.id] ?? .direct($0.id) }
    }

    /// Accounts whose mail this Mac syncs with the provider. With the schema
    /// absent that is every account; if the schema or the sources cannot be
    /// read it is none, so a Node-mode account is never synced directly by
    /// mistake.
    var directSyncAccounts: [Account] {
        (try? readDirectSyncAccounts()) ?? []
    }

    /// `directSyncAccounts`, throwing when the accounts, the schema or the sources can't be
    /// read: for a caller that must tell "none" from "unreadable" (the core's account
    /// registry, which keeps its registrations on a failed read).
    func readDirectSyncAccounts() throws -> [Account] {
        let accounts = try readAccounts()
        switch try nodeModeSchemaStatus() {
        case .absent:
            return accounts
        case .available:
            break
        }
        let rows = try coreReads().mailSourceRows()
        let nodeModeAccountIDs = Set(rows.filter { $0.source == "node_backed" && $0.mode == "node" }.map(\.accountID))
        return accounts.filter { !nodeModeAccountIDs.contains($0.id.rawValue) }
    }

    /// Fails closed: an unreadable source does not run direct sync.
    func runsDirectSync(accountID: AccountID) -> Bool {
        (try? mailSource(accountID: accountID))?.runsDirectSync ?? false
    }
}
