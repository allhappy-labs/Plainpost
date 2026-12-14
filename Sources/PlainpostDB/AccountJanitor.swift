import Foundation
import GRDB
import os
import PlainpostCore
import PlainpostProtocolTypes

/// One app-DB table with an account column, and how its rows go when the account leaves the core's registry.
public struct AccountScopedTable: Equatable, Sendable {
    public enum Disposition: Equatable, Sendable {
        /// A `DELETE` on the column.
        case delete
        /// The account's deletion plan (`LocalAccountDeletion`): rows with an ownership descriptor whose jobs,
        /// schedules, artifacts and audit entries go together, with the Smart Inbox and rule-run fix-ups of jobs
        /// other accounts share and the audit log's redaction journal.
        case deletionPlan
    }

    public let table: String
    public let column: String
    public let disposition: Disposition

    public init(_ table: String, _ column: String, _ disposition: Disposition) {
        self.table = table
        self.column = column
        self.disposition = disposition
    }
}

/// Every app-DB table with an account column (core-account-registry design §2.5, CR-10). The app DB has no
/// `accounts` table and so no cascades: `AccountJanitor` removes what an account leaves here. A test walks the
/// schema (`PRAGMA table_info`) and fails on a table with a column naming an account that is neither listed nor
/// exempt, so a new table can't be forgotten.
public enum AccountScopedTables {
    /// In deletion order: dependent rows first.
    public static let all: [AccountScopedTable] = [
        .init("mac_new_mail_events", "account_id", .delete),
        .init("mac_new_mail_deliveries", "account_id", .delete),
        .init("thread_summaries", "account_id", .delete),
        .init("auto_drafts", "account_id", .delete),
        .init("message_translations", "source_account_id", .delete),
        .init("smart_inbox_work_items", "owner_account_id", .deletionPlan),
        .init("durable_operation_artifacts", "owner_account_id", .deletionPlan),
        .init("operation_schedules", "owner_account_id", .deletionPlan),
        .init("durable_jobs", "owner_account_id", .deletionPlan),
        .init("audit_entries", "owner_account_id", .deletionPlan),
    ]

    /// Tables whose account column keeps its rows when an account goes, and why.
    public static let exempt: [String: String] = [
        "user_record_repull": "account_ids_json is the accounts present at a deletion: the re-pull's baseline",
        "signature_defaults": "account_address keys by address; a deletion forgets it while the address is known",
    ]
}

/// Cleans the app DB after accounts leave the core's registry (core-account-registry design §2.5, CR-10, Q1 b):
/// shared by both apps' writers (the iPhone app, the Mac service; `CoreMailEngine`).
///
/// - **One path for both triggers.** On `AccountsChanged`, and at every writer's open once its core is open, the
///   janitor reads `Accounts` and removes the rows of every account it doesn't list. The event needn't say which
///   account went, so a missed or coalesced event costs nothing: the next event or the next open removes the orphans,
///   and nothing reads them meanwhile because every app-side query starts from the registry.
/// - **Guarded.** It runs only on an `Accounts` reply with `loaded: true`: a failed or half-open core never empties
///   the caches. Deletes are idempotent, and each orphan's cleanup holds that account's deletion permit.
/// - Secrets are not its job: `DeleteAccount` deletes them in the core.
public struct AccountJanitor: Sendable {
    public enum Outcome: Equatable, Sendable {
        /// The registry couldn't be read or isn't loaded: nothing was deleted.
        case skipped
        /// These accounts' rows were removed (none: nothing was left behind).
        case cleaned([AccountID])
    }

    private let store: SQLiteMailStore
    static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "account-janitor")

    public init(store: SQLiteMailStore) {
        self.store = store
    }

    /// Reconciles the app DB against the registry; logs what fails (the next trigger tries again).
    @discardableResult
    public func run() async -> Outcome {
        // The app DB first, the registry after: an account gets rows here only once the registry has it, so every
        // account seen with rows that is still live is in the later read. Read the other way round, an account added
        // between the two reads (rows written after a registry read that missed it) lost its rows.
        let withRows: [AccountID]
        do {
            withRows = try await store.databasePool.read { try Self.orphanAccountIDs(live: [], database: $0) }
        } catch {
            Self.logger.error("Finding accounts' leftover rows failed: \(String(describing: error), privacy: .public)")
            return .skipped
        }
        let live: Set<String>
        do {
            guard let accounts = try store.janitorRegistryAccountIDs() else { return .skipped }
            live = accounts
        } catch {
            Self.logger.info("Account cleanup waits for the registry: \(String(describing: type(of: error)), privacy: .public)")
            return .skipped
        }
        let orphans = withRows.filter { !live.contains($0.rawValue) }
        var cleaned: [AccountID] = []
        for accountID in orphans {
            do {
                try await store.cleanUpAccountTheRegistryDropped(accountID)
                cleaned.append(accountID)
            } catch {
                // The plan refused (an ambiguous ownership descriptor, a plan that changed under it): the account's
                // caches still go; its jobs, schedules and audit entries wait for the next run.
                Self.logger.error("Cleaning up a removed account failed: \(String(describing: error), privacy: .public)")
                do {
                    try await store.databasePool.write { try Self.deleteAccountScopedRows(of: accountID.rawValue, database: $0) }
                } catch {
                    Self.logger.error("Removing a removed account's caches failed: \(String(describing: error), privacy: .public)")
                }
            }
        }
        if !cleaned.isEmpty { MailStoreChangeSignal.post(scope: .accounts) }
        return .cleaned(cleaned)
    }

    /// The accounts that have rows in an account-scoped table and aren't in `live`, sorted.
    static func orphanAccountIDs(live: Set<String>, database: Database) throws -> [AccountID] {
        let liveJSON = String(decoding: try JSONEncoder().encode(live.sorted()), as: UTF8.self)
        var found: Set<String> = []
        for scoped in AccountScopedTables.all where try SQLiteMailStore.tableExists(database, schema: "main", scoped.table) {
            let column = SQLiteMailStore.quoted(scoped.column)
            found.formUnion(try String.fetchAll(
                database,
                sql: """
                    SELECT DISTINCT \(column) FROM main.\(SQLiteMailStore.quoted(scoped.table))
                    WHERE \(column) IS NOT NULL AND \(column) NOT IN (SELECT value FROM json_each(?))
                    """,
                arguments: [liveJSON]
            ))
        }
        return found.sorted().map { AccountID($0) }
    }

    /// The `delete` tables' rows of `accountID`, in `database`'s transaction (the deletion's own app-DB part runs it
    /// too). The `deletionPlan` tables are the plan's.
    static func deleteAccountScopedRows(of accountID: String, database: Database) throws {
        for scoped in AccountScopedTables.all where scoped.disposition == .delete {
            guard try SQLiteMailStore.tableExists(database, schema: "main", scoped.table) else { continue }
            try database.execute(
                sql: "DELETE FROM main.\(SQLiteMailStore.quoted(scoped.table)) WHERE \(SQLiteMailStore.quoted(scoped.column)) = ?",
                arguments: [accountID]
            )
        }
    }
}

extension SQLiteMailStore {
    /// The registry's account IDs for the janitor; nil when it must not run: the core hasn't loaded its registry, or
    /// the store has no core (a DEBUG unsplit test store keeps its own `accounts` table and its cascades).
    func janitorRegistryAccountIDs() throws -> Set<String>? {
        guard coreStorePath != nil else { return nil }
        let result = try coreReads().registry()
        guard result.loaded else { return nil }
        return Set(result.accounts.map(\.accountID))
    }
}
