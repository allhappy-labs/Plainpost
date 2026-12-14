import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostOperations

/// The Node-mode writes the hosts still make themselves (P6-f), through the writer core: a Sync Node account's
/// read/unread shown at once before its Node answers (the seen intent, and its withdrawal on refusal), and the
/// Node bulk mail jobs' hidden rows (`NodeBulkMailCoordinator`). Everything else the Node tables hold is the core's
/// Node client's (decision 6). `CoreNodeHostMailWriter` (PlainpostCoreNodeStore) is the one implementation, over
/// the core's `HostMirrorWrite`; a composition without a writer core passes `RefusingNodeHostMailWriter`.
public protocol NodeHostMailWriting: Sendable {
    /// A Sync Node account's read/unread shown at once, before its Node answers (P4-f1b): the message's read state
    /// and durable seen intent plus the audit row, without a Direct flag job.
    func recordDesiredSeen(messageID: MessageID, seen: Bool, actor: Actor) throws

    /// Withdraws a seen intent the Node refused. Returns whether the shown state changed.
    @discardableResult
    func withdrawSeenIntent(messageID: MessageID, desiredSeen: Bool) throws -> Bool

    /// Records a Node bulk mail job and hides its rows.
    func hideForNodeBulkJob(_ job: NodeBulkHiddenJob) throws

    /// The Node answered the job's schedule.
    func markNodeBulkJobScheduled(jobID: String) throws

    /// Settles the job. Returns the rows still in its mailbox.
    @discardableResult
    func releaseNodeBulkJob(jobID: String) throws -> [NodeBulkHiddenRow]
}

/// The Node host writer of a composition that has no writer core (R4 M6): every write throws
/// `CoreWriteBoundaryError.noCoreWriter` before anything is written, in every build.
public struct RefusingNodeHostMailWriter: NodeHostMailWriting {
    public init() {}

    private func refuse(_ function: String) -> CoreWriteBoundaryError {
        CoreWriteBoundaryError.noCoreWriter(function: function)
    }

    public func recordDesiredSeen(messageID: MessageID, seen: Bool, actor: Actor) throws { throw refuse(#function) }
    public func withdrawSeenIntent(messageID: MessageID, desiredSeen: Bool) throws -> Bool { throw refuse(#function) }
    public func hideForNodeBulkJob(_ job: NodeBulkHiddenJob) throws { throw refuse(#function) }
    public func markNodeBulkJobScheduled(jobID: String) throws { throw refuse(#function) }
    public func releaseNodeBulkJob(jobID: String) throws -> [NodeBulkHiddenRow] { throw refuse(#function) }
}

// The app-DB halves of the mirror writes the core runs (decision 10): facts the core can't read,
// and writes to tables that stay in the app DB. The SQLiteMailStore methods use the same code.
public extension SQLiteMailStore {
    /// Whether the core's registry has the account: the first check of the bootstrap guard
    /// (`requireBootstrapScope`).
    func nodeMirrorAccountExists(accountID: AccountID) throws -> Bool {
        try databasePool.read { try Self.registryHasAccount(accountID.rawValue, in: $0) }
    }

    /// The Mac's local new-mail alert for a fresh Inbox arrival a core mirror commit reported (its
    /// `newMailCandidate`): what `writeIncomingMessage`'s `applyLocalNotificationState` does after
    /// its guard, in its own transaction. Returns whether an alert was queued (the caller then
    /// posts `.operations`, as `commitMirroredMessage` does).
    @discardableResult
    func recordMirroredNewMailCandidate(
        accountID: AccountID, messageID: MessageID, providerArrivalAt: Date, now: Date = Date()
    ) throws -> Bool {
        try databasePool.write { database in
            try Self.insertMacNewMailEvent(
                database: database, accountID: accountID, messageID: messageID,
                providerArrivalAt: providerArrivalAt, now: now
            )
        }
    }
}

extension SQLiteMailStore {
    /// Queues the Mac's local new-mail alert (`mac_new_mail_events`) for an arrival within the
    /// alert window; the alert waits for the mail rules. Returns whether it inserted one.
    static func insertMacNewMailEvent(
        database: Database, accountID: AccountID, messageID: MessageID, providerArrivalAt: Date, now: Date
    ) throws -> Bool {
        // A local alert may follow a slower background refresh (see
        // `newMailNotificationWindow`).
        let localAlertWindow = Self.newMailNotificationWindow
        let timestamp = now.timeIntervalSince1970
        let providerTimestamp = providerArrivalAt.timeIntervalSince1970
        guard timestamp >= providerTimestamp, timestamp - providerTimestamp <= localAlertWindow else { return false }
        let eventID = "mac-mail-event-" + stableNotificationID(
            "\(accountID.rawValue)\u{1f}\(messageID.rawValue)"
        )
        try database.execute(
            sql: """
                INSERT OR IGNORE INTO mac_new_mail_events (
                    id, account_id, message_id, state, provider_arrival_at,
                    expires_at, created_at, updated_at
                ) VALUES (?, ?, ?, 'awaiting_rules', ?, ?, ?, ?)
                """,
            arguments: [
                eventID, accountID.rawValue, messageID.rawValue,
                providerTimestamp, providerTimestamp + localAlertWindow,
                timestamp, timestamp,
            ]
        )
        return database.changesCount > 0
    }
}

// MARK: - The app-DB half of the mail-source writes

/// What the app DB knows about an account's pending work, which `replaceMailSource` checks and
/// the core can't read (Swift's own wrapper passes them; the core reads its own since CR-5, and CR-6 moves this caller).
package struct MailSourceAppFacts: Equatable, Sendable {
    /// Unfinished delivery jobs (approved-delivery, deny-send) of the account or of no account.
    package let deliveryJobsUnresolved: Bool
    /// Unfinished jobs of any kind of the account or of no account. (A Direct sync running when
    /// the account joins its Node isn't a fact here: the core's sync checks the source in each
    /// write's transaction and stops.)
    package let jobsUnresolved: Bool
    /// An account deletion is pending.
    package let deletionPending: Bool
}

extension SQLiteMailStore {
    /// `replaceMailSource`'s app-DB facts for `accountID`, read in one read.
    package func mailSourceAppFacts(accountID: AccountID, now: Date) throws -> MailSourceAppFacts {
        try databasePool.read { database in
            MailSourceAppFacts(
                deliveryJobsUnresolved: try Self.mailSourceJobsUnresolved(database, accountID: accountID, deliveryOnly: true),
                jobsUnresolved: try Self.mailSourceJobsUnresolved(database, accountID: accountID, deliveryOnly: false),
                deletionPending: try Self.accountDeletionPending(database, accountID: accountID)
            )
        }
    }

    /// Whether an account deletion is pending (both mail-source moves refuse it).
    package func accountDeletionPending(accountID: AccountID) throws -> Bool {
        try databasePool.read { try Self.accountDeletionPending($0, accountID: accountID) }
    }

    /// Whether another account has `account`'s id or address (createNodeBackedAccount refuses it).
    package func nodeBackedAccountExists(_ account: Account) throws -> Bool {
        try databasePool.read { try Self.nodeBackedAccountExists($0, account: account) }
    }

    /// Seeding (DEBUG): the registry row of a Node-backed account the core just created or had already bound (kept
    /// when there: a crash between the core write and this one leaves it missing, and the next run adds it); an
    /// unsplit test store's app-DB row. Returns whether it wrote one.
    package func insertNodeBackedAccountRow(_ account: Account) throws -> Bool {
        try databasePool.write { database in
            try Self.insertNodeBackedAccountRow(database, account: account, ignoringExisting: true)
        }
    }

    /// Cancels the account's unfinished Smart Inbox runs after its source left direct sync at
    /// `generation`: those recorded under an older one (nil: all). Returns whether any changed.
    package func endDirectWork(of accountID: AccountID, before generation: Int64? = nil, now: Date) throws -> Bool {
        try databasePool.write { database in
            try self.endDirectWork(of: accountID, before: generation, database: database, now: now)
        }
    }

    /// Cancels the account's unfinished Smart Inbox runs, which name a Direct source generation
    /// that no longer exists (its sync is the core's since P4-g). With `generation`, only those
    /// recorded below it (P6-e: a replayed flip never ends work a later flip back to direct sync
    /// queued). Returns whether any changed.
    package func endDirectWork(of accountID: AccountID, before generation: Int64? = nil, database: Database, now: Date) throws -> Bool {
        let rows = try Row.fetchAll(
            database,
            sql: """
                SELECT id, kind, payload_json FROM durable_jobs
                WHERE state IN ('queued', 'running', 'paused') AND cancellation_requested = 0
                  AND kind = 'ai-operation'
                """
        )
        var ended = false
        for row in rows {
            guard let input = try? JSONDecoder().decode(PlainpostAIOperationInput.self, from: Data((row["payload_json"] as String).utf8)),
                  input.operation == .recategorizeInbox, input.accountID == accountID,
                  let recorded = input.expectedDirectSourceGeneration,
                  generation.map({ recorded < $0 }) ?? true else { continue }
            try cancelJob(database: database, id: row["id"], now: now)
            ended = true
        }
        return ended
    }

    /// Whether the registry has another account with `account`'s id or address.
    package static func nodeBackedAccountExists(_ database: Database, account: Account) throws -> Bool {
        let email = account.email.rawValue.lowercased()
        return try registryAccounts(in: database).contains {
            $0.accountID == account.id.rawValue || $0.email.lowercased() == email
        }
    }

    /// Returns whether it wrote a row (`ignoringExisting`: an existing one stays). Seeding only: production's Node
    /// catalog accounts are the core switcher's registry rows.
    @discardableResult
    package static func insertNodeBackedAccountRow(_ database: Database, account: Account, ignoringExisting: Bool) throws -> Bool {
        guard try tableExists(database, schema: "main", "accounts") else {
            #if DEBUG
            guard try coreRegistryAttached(database) else { return false }
            try seedRegistryAccount(
                account, authentication: .password, state: .ready, origin: .node,
                conflict: ignoringExisting ? .keepRow : .replace, database: database)
            return database.changesCount == 1
            #else
            return false
            #endif
        }
        try database.execute(
            sql: """
                INSERT \(ignoringExisting ? "OR IGNORE " : "")INTO main.accounts (
                    id, display_name, email, username, sent_mailbox,
                    imap_host, imap_port, smtp_host, smtp_port
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
            arguments: [
                account.id.rawValue, account.displayName, account.email.rawValue, account.username,
                account.sentMailbox, account.imapHost, String(account.imapPort), account.smtpHost,
                String(account.smtpPort),
            ]
        )
        return database.changesCount == 1
    }

    package static func mailSourceJobsUnresolved(_ database: Database, accountID: AccountID, deliveryOnly: Bool) throws -> Bool {
        try Bool.fetchOne(
            database,
            sql: """
                SELECT EXISTS(
                    SELECT 1 FROM durable_jobs
                    WHERE state IN ('queued', 'running', 'paused', 'delivery-uncertain')
                      AND ((ownership_kind = 'account' AND owner_account_id = ?)
                           OR ownership_kind != 'account')
                      AND (? = 0 OR kind IN ('approved-delivery', 'deny-send'))
                )
                """,
            arguments: [accountID.rawValue, deliveryOnly]
        ) ?? false
    }

    /// The app DB's half of the deletion fact: an unsplit test store's `account_deletion_intents` row. A split store
    /// has none since v117 (CR-10): the core reads its own `core_account_deletions` in the source op's transaction.
    package static func accountDeletionPending(_ database: Database, accountID: AccountID) throws -> Bool {
        guard try tableExists(database, schema: "main", "account_deletion_intents") else { return false }
        return try Bool.fetchOne(
            database, sql: "SELECT EXISTS(SELECT 1 FROM main.account_deletion_intents WHERE account_id = ?)",
            arguments: [accountID.rawValue]
        ) ?? false
    }
}
