import Foundation
import GRDB

// Node-mode tables live in their own migrator whose identifiers all start
// with `node-mode-`. It runs after the main migrator, and GRDB 7 tolerates
// identifiers a migrator does not know in `grdb_migrations`, so neither
// migrator ever sees the other's rows as a conflict. A failure rolls back that
// migration's transaction and is never rethrown. When it leaves the schema
// absent it is audited without its error text and local mail keeps working
// as Direct; when the schema already exists nothing changes.
extension SQLiteMailStore {
    static let nodeModeAccountSourcesMigration = "node-mode-v1-account-sources"
    package static let nodeModeMailIntentJournalMigration = "node-mode-v2-mail-intent-journal"
    package static let nodeModeMirrorMigration = "node-mode-v3-mirror"
    static let nodeModeMailIntentFolderActionsMigration = "node-mode-v4-mail-intent-folder-actions"
    package static let nodeModeConfirmedChangesMigration = "node-mode-v5-confirmed-mail-changes"
    package static let nodeModeMirrorUnreadCountsMigration = "node-mode-v6-mirror-unread-counts"
    static let nodeModeConfirmedChangeExpiryMigration = "node-mode-v7-confirmed-change-expiry"
    package static let nodeModeMailIntentBatchOperationsMigration = "node-mode-v8-mail-intent-batch-operations"
    package static let nodeModeMirrorPassStateMigration = "node-mode-v9-mirror-pass-state"
    static let nodeModeMigrations = [
        nodeModeAccountSourcesMigration, nodeModeMailIntentJournalMigration, nodeModeMirrorMigration,
        nodeModeMailIntentFolderActionsMigration, nodeModeConfirmedChangesMigration,
        nodeModeMirrorUnreadCountsMigration, nodeModeConfirmedChangeExpiryMigration,
        nodeModeMailIntentBatchOperationsMigration, nodeModeMirrorPassStateMigration,
    ]

    static func makeNodeModeMigrator(
        bodyFailpoint: (@Sendable () throws -> Void)? = nil
    ) -> DatabaseMigrator {
        var migrator = DatabaseMigrator()
        // Immediate checks cover only this migration's own writes, so an
        // unrelated orphan row elsewhere cannot make it fail on every launch.
        migrator.registerMigration(nodeModeAccountSourcesMigration, foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE account_mail_sources (
                    account_id TEXT PRIMARY KEY NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    kind TEXT NOT NULL CHECK (kind IN ('direct', 'node_backed')),
                    mode TEXT CHECK (mode IN ('node', 'fallback')),
                    node_id TEXT CHECK (node_id = lower(node_id)),
                    logical_mailbox_id TEXT,
                    provider_identity TEXT,
                    generation INTEGER NOT NULL CHECK (generation >= 0),
                    mode_changed_at REAL NOT NULL,
                    CHECK (
                        (kind = 'direct' AND mode IS NULL AND node_id IS NULL
                            AND logical_mailbox_id IS NULL)
                        OR (kind = 'node_backed' AND mode IS NOT NULL AND node_id IS NOT NULL
                            AND length(logical_mailbox_id) = 43 AND provider_identity IS NOT NULL)
                    )
                );
                CREATE UNIQUE INDEX account_mail_sources_logical
                    ON account_mail_sources (node_id, logical_mailbox_id)
                    WHERE kind = 'node_backed';
                CREATE INDEX messages_account_rfc_message_id
                    ON messages (account_id, rfc_message_id);
                """)
            // Tests only: fails after the DDL to prove the migration rolls back.
            try bodyFailpoint?()
        }
        // Operation IDs are canonical lower-case UUIDs. Message kinds name a
        // message, draft kinds a draft, and credential pushes only their
        // account: no row holds a body, a recipient or a secret. A Node
        // intent keeps the exact signed operation it dispatched
        // (`canonical_operation`) so it can settle after a restart: a signature
        // over IDs, a draft revision or flags, never a body (`save_draft` and
        // `credential_push` rows never store one) and never a credential.
        // Edited in place during Task 16 review (journal v2 is unreleased).
        migrator.registerMigration(nodeModeMailIntentJournalMigration, foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE mail_intent_journal (
                    operation_id TEXT PRIMARY KEY NOT NULL
                        CHECK (length(operation_id) = 36 AND operation_id = lower(operation_id)),
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    kind TEXT NOT NULL CHECK (kind IN ('mark_read','mark_unread','archive','delete','save_draft','send','credential_push')),
                    route TEXT CHECK (route IN ('node','direct')),
                    state TEXT NOT NULL,
                    message_id TEXT, draft_id TEXT,
                    created_at REAL NOT NULL, updated_at REAL NOT NULL,
                    idempotency_key TEXT
                        CHECK (idempotency_key IS NULL OR (length(idempotency_key) = 36 AND idempotency_key = lower(idempotency_key))),
                    canonical_operation BLOB
                        CHECK (canonical_operation IS NULL OR length(canonical_operation) BETWEEN 1 AND 65536),
                    content_hash TEXT CHECK (content_hash IS NULL OR (kind = 'send' AND length(content_hash) BETWEEN 1 AND 128)),
                    archive_mailbox TEXT CHECK (archive_mailbox IS NULL OR (kind = 'archive' AND length(archive_mailbox) BETWEEN 1 AND 1024)),
                    send_revision TEXT CHECK (send_revision IS NULL OR (kind = 'send' AND length(send_revision) BETWEEN 1 AND 20)),
                    reported INTEGER NOT NULL DEFAULT 0 CHECK (reported IN (0, 1)),
                    deferral_count INTEGER NOT NULL DEFAULT 0 CHECK (deferral_count >= 0),
                    deferral_reason TEXT CHECK (deferral_reason IS NULL OR deferral_reason IN ('mail_server_unreachable','sign_in_refused_for_now','google_unreachable')),
                    first_deferred_at REAL,
                    deferral_due_at REAL,
                    next_attempt_at REAL,
                    CHECK (state IN ('pending','dispatching','admitted','confirmed','uncertain','failed','unconfirmed_after_removal','unconfirmed')),
                    CHECK (state IN ('pending','failed') OR route IS NOT NULL),
                    CHECK (state NOT IN ('admitted','uncertain','unconfirmed_after_removal','unconfirmed') OR route = 'node'),
                    CHECK (canonical_operation IS NULL OR (route = 'node' AND kind NOT IN ('save_draft','credential_push'))),
                    CHECK (idempotency_key IS NULL OR (route = 'node' AND kind != 'credential_push')),
                    CHECK ((message_id IS NOT NULL) = (kind IN ('mark_read','mark_unread','archive','delete'))),
                    CHECK ((draft_id IS NOT NULL) = (kind IN ('save_draft','send')))
                );
                CREATE INDEX mail_intent_journal_account_state ON mail_intent_journal (account_id, state, created_at);
                CREATE INDEX mail_intent_journal_message ON mail_intent_journal (message_id) WHERE message_id IS NOT NULL;
                CREATE INDEX mail_intent_journal_idempotency_key ON mail_intent_journal (idempotency_key)
                    WHERE idempotency_key IS NOT NULL;
                CREATE INDEX mail_intent_journal_updated_at ON mail_intent_journal (updated_at);
                -- Stamps follow commit order: a write never stamps a row
                -- earlier than a change already committed, so a sweep that
                -- remembers the newest stamp it read never skips a row
                -- committed after it (writes are serialized).
                CREATE TRIGGER mail_intent_journal_stamp_after_insert AFTER INSERT ON mail_intent_journal
                WHEN NEW.updated_at < (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
                BEGIN
                    UPDATE mail_intent_journal
                    SET updated_at = (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
                    WHERE operation_id = NEW.operation_id;
                END;
                CREATE TRIGGER mail_intent_journal_stamp_after_update AFTER UPDATE OF updated_at ON mail_intent_journal
                WHEN NEW.updated_at < (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
                BEGIN
                    UPDATE mail_intent_journal
                    SET updated_at = (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
                    WHERE operation_id = NEW.operation_id;
                END;
                CREATE INDEX mail_intent_journal_unreported_send_outcome ON mail_intent_journal (updated_at)
                    WHERE kind = 'send' AND reported = 0
                      AND state IN ('failed', 'unconfirmed', 'unconfirmed_after_removal');
                """)
            // Tests only: the same failpoint runs in every Node-mode body.
            try bodyFailpoint?()
        }
        // The Node mirror's own bookkeeping. Mail itself stays in `messages`
        // and `mailbox_messages`, exactly like direct sync. A bootstrap row
        // records the binding it was written for, so a changed Node or logical
        // mailbox is detected and re-mirrored. Membership links record which
        // Node message owns each mirrored membership, so one Node message
        // never removes another's.
        migrator.registerMigration(nodeModeMirrorMigration, foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE node_mirror_cursors (
                    node_id TEXT PRIMARY KEY NOT NULL CHECK (node_id = lower(node_id)),
                    delta_cursor TEXT NOT NULL,
                    revision TEXT NOT NULL,
                    complete INTEGER NOT NULL CHECK (complete IN (0, 1)),
                    updated_at REAL NOT NULL
                );
                CREATE TABLE node_mirror_account_bootstrap (
                    account_id TEXT PRIMARY KEY NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    node_id TEXT NOT NULL CHECK (node_id = lower(node_id)),
                    logical_mailbox_id TEXT NOT NULL CHECK (length(logical_mailbox_id) = 43),
                    snapshot_cursor TEXT NOT NULL,
                    complete INTEGER NOT NULL CHECK (complete IN (0, 1)),
                    reconcile_state TEXT NOT NULL DEFAULT 'none'
                        CHECK (reconcile_state IN ('none', 'audit', 'awaiting_baseline')),
                    snapshot_generation INTEGER NOT NULL DEFAULT 0 CHECK (snapshot_generation >= 0),
                    sweep_pending INTEGER NOT NULL DEFAULT 0 CHECK (sweep_pending IN (0, 1)),
                    snapshot_retry_at REAL,
                    needs_reseed INTEGER NOT NULL DEFAULT 0 CHECK (needs_reseed IN (0, 1)),
                    ever_complete INTEGER NOT NULL DEFAULT 0 CHECK (ever_complete IN (0, 1)),
                    updated_at REAL NOT NULL
                );
                CREATE TABLE node_mirror_message_links (
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    node_message_id TEXT NOT NULL CHECK (length(node_message_id) > 0),
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    hydration_state TEXT NOT NULL CHECK (hydration_state IN ('pending', 'complete', 'failed')),
                    hydration_attempts INTEGER NOT NULL DEFAULT 0 CHECK (hydration_attempts >= 0),
                    hydration_next_at REAL,
                    snapshot_generation INTEGER NOT NULL DEFAULT 0 CHECK (snapshot_generation >= 0),
                    audit_retry_at REAL,
                    PRIMARY KEY (account_id, node_message_id)
                );
                CREATE INDEX node_mirror_message_links_message ON node_mirror_message_links (message_id);
                CREATE TABLE node_mirror_membership_links (
                    account_id TEXT NOT NULL,
                    node_message_id TEXT NOT NULL,
                    mailbox_path TEXT NOT NULL,
                    uid_validity INTEGER NOT NULL,
                    uid INTEGER NOT NULL,
                    PRIMARY KEY (account_id, mailbox_path, uid_validity, uid),
                    FOREIGN KEY (account_id, node_message_id)
                        REFERENCES node_mirror_message_links (account_id, node_message_id) ON DELETE CASCADE
                );
                CREATE INDEX node_mirror_membership_links_message
                    ON node_mirror_membership_links (account_id, node_message_id);
                CREATE TABLE node_mirror_attachment_links (
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
                    node_attachment_id TEXT NOT NULL,
                    PRIMARY KEY (message_id, ordinal)
                );
                """)
            // Tests only: the same failpoint runs in every Node-mode body.
            try bodyFailpoint?()
        }
        // Journal v4: flag, unflag and move. A move journals its destination
        // folder in `archive_mailbox` (the column holds an archive's or a
        // move's target mailbox). SQLite can't alter a CHECK, so the table is
        // rebuilt with the same rows, indexes and triggers.
        migrator.registerMigration(nodeModeMailIntentFolderActionsMigration, foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE mail_intent_journal_v4 (
                    operation_id TEXT PRIMARY KEY NOT NULL
                        CHECK (length(operation_id) = 36 AND operation_id = lower(operation_id)),
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    kind TEXT NOT NULL CHECK (kind IN ('mark_read','mark_unread','archive','delete','flag','unflag','move','save_draft','send','credential_push')),
                    route TEXT CHECK (route IN ('node','direct')),
                    state TEXT NOT NULL,
                    message_id TEXT, draft_id TEXT,
                    created_at REAL NOT NULL, updated_at REAL NOT NULL,
                    idempotency_key TEXT
                        CHECK (idempotency_key IS NULL OR (length(idempotency_key) = 36 AND idempotency_key = lower(idempotency_key))),
                    canonical_operation BLOB
                        CHECK (canonical_operation IS NULL OR length(canonical_operation) BETWEEN 1 AND 65536),
                    content_hash TEXT CHECK (content_hash IS NULL OR (kind = 'send' AND length(content_hash) BETWEEN 1 AND 128)),
                    archive_mailbox TEXT CHECK (archive_mailbox IS NULL OR (kind IN ('archive','move') AND length(archive_mailbox) BETWEEN 1 AND 1024)),
                    send_revision TEXT CHECK (send_revision IS NULL OR (kind = 'send' AND length(send_revision) BETWEEN 1 AND 20)),
                    reported INTEGER NOT NULL DEFAULT 0 CHECK (reported IN (0, 1)),
                    deferral_count INTEGER NOT NULL DEFAULT 0 CHECK (deferral_count >= 0),
                    deferral_reason TEXT CHECK (deferral_reason IS NULL OR deferral_reason IN ('mail_server_unreachable','sign_in_refused_for_now','google_unreachable')),
                    first_deferred_at REAL,
                    deferral_due_at REAL,
                    next_attempt_at REAL,
                    CHECK (state IN ('pending','dispatching','admitted','confirmed','uncertain','failed','unconfirmed_after_removal','unconfirmed')),
                    CHECK (state IN ('pending','failed') OR route IS NOT NULL),
                    CHECK (state NOT IN ('admitted','uncertain','unconfirmed_after_removal','unconfirmed') OR route = 'node'),
                    CHECK (canonical_operation IS NULL OR (route = 'node' AND kind NOT IN ('save_draft','credential_push'))),
                    CHECK (idempotency_key IS NULL OR (route = 'node' AND kind != 'credential_push')),
                    CHECK ((message_id IS NOT NULL) = (kind IN ('mark_read','mark_unread','archive','delete','flag','unflag','move'))),
                    CHECK (kind != 'move' OR archive_mailbox IS NOT NULL),
                    CHECK ((draft_id IS NOT NULL) = (kind IN ('save_draft','send')))
                );
                """)
            // A journal created before 2026-10-05 lacks the columns later added to the v2
            // migration in place, so copy only the columns both tables have; the rest take
            // their defaults. (`SELECT *` failed on the column count on every launch.)
            let oldColumns = try String.fetchAll(database, sql: "SELECT name FROM pragma_table_info('mail_intent_journal')")
            let newColumns = Set(try String.fetchAll(database, sql: "SELECT name FROM pragma_table_info('mail_intent_journal_v4')"))
            let shared = oldColumns.filter(newColumns.contains).map { "\"\($0)\"" }.joined(separator: ", ")
            try database.execute(sql: "INSERT INTO mail_intent_journal_v4 (\(shared)) SELECT \(shared) FROM mail_intent_journal")
            try database.execute(sql: """
                DROP TABLE mail_intent_journal;
                ALTER TABLE mail_intent_journal_v4 RENAME TO mail_intent_journal;
                CREATE INDEX mail_intent_journal_account_state ON mail_intent_journal (account_id, state, created_at);
                CREATE INDEX mail_intent_journal_message ON mail_intent_journal (message_id) WHERE message_id IS NOT NULL;
                CREATE INDEX mail_intent_journal_idempotency_key ON mail_intent_journal (idempotency_key)
                    WHERE idempotency_key IS NOT NULL;
                CREATE INDEX mail_intent_journal_updated_at ON mail_intent_journal (updated_at);
                -- Stamps follow commit order: a write never stamps a row
                -- earlier than a change already committed, so a sweep that
                -- remembers the newest stamp it read never skips a row
                -- committed after it (writes are serialized).
                CREATE TRIGGER mail_intent_journal_stamp_after_insert AFTER INSERT ON mail_intent_journal
                WHEN NEW.updated_at < (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
                BEGIN
                    UPDATE mail_intent_journal
                    SET updated_at = (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
                    WHERE operation_id = NEW.operation_id;
                END;
                CREATE TRIGGER mail_intent_journal_stamp_after_update AFTER UPDATE OF updated_at ON mail_intent_journal
                WHEN NEW.updated_at < (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
                BEGIN
                    UPDATE mail_intent_journal
                    SET updated_at = (SELECT MAX(updated_at) FROM mail_intent_journal WHERE operation_id != NEW.operation_id)
                    WHERE operation_id = NEW.operation_id;
                END;
                CREATE INDEX mail_intent_journal_unreported_send_outcome ON mail_intent_journal (updated_at)
                    WHERE kind = 'send' AND reported = 0
                      AND state IN ('failed', 'unconfirmed', 'unconfirmed_after_removal');
                """)
            try bodyFailpoint?()
        }
        // A confirmed message change the Node may not show yet
        // (`SQLiteMailStore+ConfirmedMailChanges`): one row per message, its
        // placement (the provider coordinates the change removed, JSON) and
        // its flag. No body, recipient or secret.
        migrator.registerMigration(nodeModeConfirmedChangesMigration, foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE mail_confirmed_changes (
                    message_id TEXT PRIMARY KEY NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    operation_id TEXT NOT NULL,
                    destination TEXT,
                    removed_keys TEXT,
                    destination_keys TEXT,
                    flagged INTEGER CHECK (flagged IN (0, 1)),
                    confirmed_at REAL NOT NULL,
                    CHECK (removed_keys IS NOT NULL OR flagged IS NOT NULL)
                );
                CREATE INDEX mail_confirmed_changes_account ON mail_confirmed_changes (account_id);
                """)
            try bodyFailpoint?()
        }
        // The Sync Node's own unread count of each folder of an account the
        // device mirrors only recent mail of (`SQLiteMailStore+NodeMirrorUnreadCounts`),
        // written for one Node binding. `path_key` is the folder the path
        // names, as folder counts group paths (`FolderUnread.folderKey`: exact,
        // INBOX in any case is `INBOX`); `local_unread`
        // is the device's own count when the Node's was read, so a later local
        // change (a message read here) still moves the number shown.
        migrator.registerMigration(nodeModeMirrorUnreadCountsMigration, foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE node_mirror_unread_counts (
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    path_key TEXT NOT NULL CHECK (length(path_key) BETWEEN 1 AND 1024),
                    mailbox_path TEXT NOT NULL CHECK (length(mailbox_path) BETWEEN 1 AND 1024),
                    node_id TEXT NOT NULL CHECK (node_id = lower(node_id)),
                    logical_mailbox_id TEXT NOT NULL CHECK (length(logical_mailbox_id) = 43),
                    is_inbox INTEGER NOT NULL CHECK (is_inbox IN (0, 1)),
                    server_unread INTEGER NOT NULL CHECK (server_unread >= 0),
                    local_unread INTEGER NOT NULL CHECK (local_unread >= 0),
                    read_at REAL NOT NULL,
                    PRIMARY KEY (account_id, path_key)
                );
                """)
            try bodyFailpoint?()
        }
        // When a confirmed placement the Node may never make stops being held
        // (`showNodeMailRuleRun`): NULL for a change its route confirmed, which
        // holds until a Node read shows it.
        migrator.registerMigration(nodeModeConfirmedChangeExpiryMigration, foreignKeyChecks: .immediate) { database in
            try database.execute(sql: "ALTER TABLE mail_confirmed_changes ADD COLUMN expires_at REAL")
            try bodyFailpoint?()
        }
        // One Node operation that carries many journal rows (an archive batch): its signed
        // bytes are stored once, under the key every row carries, not on each row. It goes
        // with the last row that carries its key, and with the account.
        migrator.registerMigration(nodeModeMailIntentBatchOperationsMigration, foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE mail_intent_batch_operations (
                    idempotency_key TEXT PRIMARY KEY NOT NULL
                        CHECK (length(idempotency_key) = 36 AND idempotency_key = lower(idempotency_key)),
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    canonical_operation BLOB NOT NULL CHECK (length(canonical_operation) BETWEEN 1 AND 65536),
                    created_at REAL NOT NULL
                );
                CREATE TRIGGER mail_intent_batch_operations_prune AFTER DELETE ON mail_intent_journal
                WHEN OLD.idempotency_key IS NOT NULL
                BEGIN
                    DELETE FROM mail_intent_batch_operations
                    WHERE idempotency_key = OLD.idempotency_key
                      AND NOT EXISTS (SELECT 1 FROM mail_intent_journal WHERE idempotency_key = OLD.idempotency_key);
                END;
                """)
            try bodyFailpoint?()
        }
        // When a device last mirrored each Node without a failure, for an account's
        // "Synced …" status. The Mac's service mirrors and the app reads it, so it lives here,
        // not in the mirror's memory.
        migrator.registerMigration(nodeModeMirrorPassStateMigration, foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE node_mirror_pass_state (
                    node_id TEXT PRIMARY KEY NOT NULL CHECK (node_id = lower(node_id)),
                    last_succeeded_at REAL NOT NULL
                )
                """)
            try bodyFailpoint?()
        }
        return migrator
    }

    /// Runs the Node-mode migrator. Returns `false`, never throws, on failure.
    func migrateNodeMode() -> Bool {
        // A split store's Node-mode tables are the core's (P4-f0): never create them in the app DB
        // again, even when one of these migrations failed before the split.
        if (try? databasePool.read({ try Self.storeSplitApplied($0) })) == true {
            nodeModeSchemaState.markAvailable(Self.nodeModeMigrations)
            return true
        }
        do {
            try nodeModeMigrationFailpoint?()
            try Self.makeNodeModeMigrator(bodyFailpoint: nodeModeMigrationBodyFailpoint)
                .migrate(databasePool)
            nodeModeSchemaState.markAvailable(Self.nodeModeMigrations)
            return true
        } catch {
            return false
        }
    }

    /// Throws when the probe itself cannot read the database; callers fail
    /// closed on that. Each caller probes the one migration its queries depend
    /// on (v1 sources by default), so a later migration never hides earlier
    /// data from a store that has not migrated it, and an earlier one never
    /// stands in for a table that is missing.
    package func nodeModeSchemaStatus(
        migration: String = SQLiteMailStore.nodeModeAccountSourcesMigration
    ) throws -> NodeModeSchemaStatus {
        if nodeModeSchemaState.isAvailable(migration) { return .available }
        let applied = try databasePool.read { database -> Bool in
            let hasLedger = try Bool.fetchOne(
                database,
                sql: "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name = 'grdb_migrations')"
            ) ?? false
            guard hasLedger else { return false }
            return try Bool.fetchOne(
                database,
                sql: "SELECT EXISTS(SELECT 1 FROM grdb_migrations WHERE identifier = ?)",
                arguments: [migration]
            ) ?? false
        }
        guard applied else { return .absent }
        nodeModeSchemaState.markAvailable([migration])
        return .available
    }
}

extension SQLiteMailStore {
    /// The first Node-mode migration whose table is truly absent, in migrator
    /// order. A probe error returns nil: the schema may exist, so nothing is
    /// audited.
    func firstAbsentNodeModeMigration() -> String? {
        Self.nodeModeMigrations.first { (try? nodeModeSchemaStatus(migration: $0)) == .absent }
    }
}

// The Node send reservations' table (moved here from the deleted `+NodeSendIntent` writers, P6-f).

extension SQLiteMailStore {
    func migrateNodeSendIntent() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v63-node-send-intent") { database in
            try database.execute(sql: """
                CREATE TABLE node_send_intents (
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    source_generation INTEGER NOT NULL,
                    idempotency_key TEXT NOT NULL,
                    canonical_operation_sha256 BLOB NOT NULL CHECK (length(canonical_operation_sha256) = 32),
                    state TEXT NOT NULL CHECK (state IN ('reserved', 'pending', 'uncertain', 'applied', 'rejected', 'conflicted')),
                    created_at REAL NOT NULL,
                    updated_at REAL NOT NULL,
                    PRIMARY KEY (account_id, idempotency_key)
                );
                CREATE INDEX node_send_intents_unresolved
                    ON node_send_intents (account_id, state);
                """)
        }
        migrator.registerMigration("v64-node-send-canonical-operation") { database in
            try database.execute(sql: "ALTER TABLE node_send_intents ADD COLUMN canonical_operation BLOB")
        }
        try migrator.migrate(databasePool)
    }
}

/// Remembers, per store instance and per Node-mode migration, that its
/// schema is present. A migration only ever moves to `available`: an applied
/// migration is never undone, so a later transient failure (a re-run of
/// `migrate()` hitting SQLITE_BUSY, say) cannot downgrade the instance and let
/// Node-mode accounts sync directly. Until then every read probes
/// `grdb_migrations`, so a table created later by another process or launch is
/// picked up.
final class NodeModeSchemaState: @unchecked Sendable {
    private let lock = NSLock()
    private var available: Set<String> = []

    func isAvailable(_ migration: String) -> Bool { lock.withLock { available.contains(migration) } }

    func markAvailable(_ migrations: [String]) {
        lock.withLock { available.formUnion(migrations) }
    }
}

package enum NodeModeSchemaStatus: Equatable, Sendable {
    case available
    /// The table is truly absent: every account is Direct.
    case absent
}

// The queued-change and Node bulk job tables' migrations (moved from the deleted `+QueuedMailChanges` and
// `+NodeBulkHidden` writers, P6-f; the core owns the rows since the split).
extension SQLiteMailStore {
    package func migrateQueuedMailChanges() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v107-mail-queued-changes", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS mail_queued_changes (
                    operation_id TEXT PRIMARY KEY NOT NULL,
                    message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
                    kind TEXT NOT NULL,
                    removed_keys TEXT NOT NULL,
                    was_flagged INTEGER NOT NULL CHECK (was_flagged IN (0, 1)),
                    shown_at REAL NOT NULL
                );
                CREATE INDEX IF NOT EXISTS mail_queued_changes_message ON mail_queued_changes (message_id);
                """)
        }
        try migrator.migrate(databasePool)
    }

    static func createNodeBulkHiddenTables(_ database: Database) throws {
        try database.execute(sql: """
            CREATE TABLE IF NOT EXISTS node_bulk_jobs (
                job_id TEXT PRIMARY KEY NOT NULL,
                account_id TEXT NOT NULL,
                mailbox_path TEXT NOT NULL,
                payload BLOB NOT NULL,
                due_at REAL NOT NULL,
                scheduled INTEGER NOT NULL DEFAULT 0,
                created_at REAL NOT NULL
            );
            CREATE TABLE IF NOT EXISTS node_bulk_hidden (
                job_id TEXT NOT NULL REFERENCES node_bulk_jobs(job_id) ON DELETE CASCADE,
                message_id TEXT NOT NULL,
                conversation_key TEXT NOT NULL,
                PRIMARY KEY (job_id, message_id)
            );
            CREATE INDEX IF NOT EXISTS node_bulk_hidden_message ON node_bulk_hidden(message_id);
            """)
    }
}
