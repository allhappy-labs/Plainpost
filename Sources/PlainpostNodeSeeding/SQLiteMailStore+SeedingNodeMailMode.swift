// DEBUG test seeding (P6-f): the Swift Node-mode store writers production deleted, kept for tests that seed
// Node-backed accounts and mirrored rows. Not a twin of the core: seeding only.
#if DEBUG
import Foundation
import GRDB
import PlainpostDB
import PlainpostCore
import PlainpostOperations
import PlainpostProtocolTypes




public extension SQLiteMailStore {
    var nodeModeSchemaAvailable: Bool {
        (try? nodeModeSchemaStatus()) == .available
    }

    /// Adds an account that lives on a Sync Node: the account, its inbox and its
    /// Node-backed source in one write. A Node mailbox already bound to an
    /// account returns that account unchanged, so running it again on every
    /// launch is safe. Another account with the same id or address is refused.
    /// Posts an `.accounts` change when it writes.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    @discardableResult
    func createNodeBackedAccount(_ account: Account, source: AccountMailSource) throws -> AccountID {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard try nodeModeSchemaStatus() == .available else {
            throw NodeMailModeStoreError.schemaUnavailable
        }
        try source.validate()
        guard source.accountID == account.id, source.kind == .nodeBacked, source.mode == .node, source.generation == 1,
              let nodeID = source.nodeID, let logicalMailboxID = source.logicalMailboxID
        else { throw AccountMailSourceError.invalidSource }
        let created: AccountID? = try databasePool.write { database in
            if let bound = try String.fetchOne(
                database,
                sql: """
                    SELECT account_id FROM account_mail_sources
                    WHERE kind = 'node_backed' AND node_id = ? AND logical_mailbox_id = ?
                    """,
                arguments: [nodeID, logicalMailboxID]
            ) {
                return AccountID(bound)
            }
            guard try !Self.nodeBackedAccountExists(database, account: account) else {
                throw NodeMailModeStoreError.accountExists
            }
            try Self.insertNodeBackedAccountRow(database, account: account, ignoringExisting: false)
            try database.execute(
                sql: "INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES (?, ?, ?, ?, ?)",
                arguments: ["mbx_\(account.id.rawValue)_inbox", account.id.rawValue, "INBOX", "INBOX", "\\Inbox"]
            )
            try database.execute(
                sql: """
                    INSERT INTO account_mail_sources (
                        account_id, kind, mode, node_id, logical_mailbox_id,
                        provider_identity, generation, mode_changed_at
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                    """,
                arguments: [
                    account.id.rawValue, source.kind.rawValue, source.mode?.rawValue, nodeID, logicalMailboxID,
                    source.providerIdentity, source.generation, Date().timeIntervalSince1970,
                ]
            )
            // A split store's accounts are the core registry's (CR-6): the catalog account's row, as the core's
            // switcher writes it.
            if try Self.coreRegistryAttached(database) {
                try Self.seedRegistryAccount(
                    account, authentication: .password, state: .ready, origin: .node, database: database)
            }
            return nil
        }
        if let created { return created }
        MailStoreChangeSignal.post(scope: .accounts)
        return account.id
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Compare-and-swap. `source` must be derived from the stored source at
    /// `expectedGeneration` (its generation is exactly one ahead); a stale
    /// writer gets `generationConflict`. Posts an `.accounts` change.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    @discardableResult
    func replaceMailSource(
        _ source: AccountMailSource,
        expectedGeneration: Int64
    ) throws -> AccountMailSource {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard try nodeModeSchemaStatus() == .available else {
            throw NodeMailModeStoreError.schemaUnavailable
        }
        try source.validate()
        guard expectedGeneration >= 0, expectedGeneration < Int64.max,
              source.generation == expectedGeneration + 1
        else { throw NodeMailModeStoreError.generationConflict }
        let now = Date()
        let (written, endedDirectWork) = try databasePool.write { database -> (Bool, Bool) in
            let storedGeneration = try Int64.fetchOne(
                database,
                sql: "SELECT generation FROM account_mail_sources WHERE account_id = ?",
                arguments: [source.accountID.rawValue]
            ) ?? 0
            guard storedGeneration == expectedGeneration else {
                throw NodeMailModeStoreError.generationConflict
            }
            let directSendUnresolved = try Bool.fetchOne(
                database,
                sql: "SELECT EXISTS(SELECT 1 FROM direct_send_intents WHERE account_id = ? AND state IN ('submitting', 'uncertain'))",
                arguments: [source.accountID.rawValue]
            ) ?? false
            guard !directSendUnresolved else { throw NodeMailModeStoreError.directSendUnresolved }
            let nodeSendUnresolved = try Bool.fetchOne(
                database,
                sql: "SELECT EXISTS(SELECT 1 FROM node_send_intents WHERE account_id = ? AND state IN ('reserved', 'pending', 'uncertain'))",
                arguments: [source.accountID.rawValue]
            ) ?? false
            guard !nodeSendUnresolved else { throw NodeMailModeStoreError.nodeSendUnresolved }
            // A Sync Node account moving between its Node and fallback, or a Direct account
            // joining its Node, waits only for changes on their way to its provider. Direct sync
            // jobs and Smart Inbox work (shared by every account) are fenced by the source
            // generation when they run; waiting for them kept a phone's accounts in fallback for
            // hours, and a moved account on the phone while its syncs sat queued for a retry.
            let stored = try Row.fetchOne(
                database,
                sql: "SELECT kind, mode, node_id, logical_mailbox_id, provider_identity FROM account_mail_sources WHERE account_id = ?",
                arguments: [source.accountID.rawValue]
            )
            let storedKind = stored.map { $0["kind"] as String } ?? AccountMailSourceKind.direct.rawValue
            let modeOnly = stored.map { stored in
                source.kind == .nodeBacked && stored["kind"] as String == AccountMailSourceKind.nodeBacked.rawValue
                    && stored["node_id"] as String? == source.nodeID
                    && stored["logical_mailbox_id"] as String? == source.logicalMailboxID
                    && stored["provider_identity"] as String? == source.providerIdentity
            } ?? false
            let joinsNode = source.kind == .nodeBacked && storedKind == AccountMailSourceKind.direct.rawValue
            let storedRunsDirectSync = storedKind == AccountMailSourceKind.direct.rawValue
                || stored?["mode"] as String? == NodeBackedMode.fallback.rawValue
            let leavesDirectSync = storedRunsDirectSync && !source.runsDirectSync
            let operationUnresolved = try Self.mailSourceJobsUnresolved(
                database, accountID: source.accountID, deliveryOnly: modeOnly || joinsNode
            )
            guard !operationUnresolved else { throw NodeMailModeStoreError.operationUnresolved }
            let deletionPending = try Self.accountDeletionPending(database, accountID: source.accountID)
            guard !deletionPending else { throw NodeMailModeStoreError.generationConflict }
            try database.execute(
                sql: """
                    INSERT INTO account_mail_sources (
                        account_id, kind, mode, node_id, logical_mailbox_id,
                        provider_identity, generation, mode_changed_at
                    ) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                    ON CONFLICT(account_id) DO UPDATE SET
                        kind = excluded.kind,
                        mode = excluded.mode,
                        node_id = excluded.node_id,
                        logical_mailbox_id = excluded.logical_mailbox_id,
                        provider_identity = excluded.provider_identity,
                        generation = excluded.generation,
                        mode_changed_at = excluded.mode_changed_at
                    """,
                arguments: [
                    source.accountID.rawValue,
                    source.kind.rawValue,
                    source.mode?.rawValue,
                    source.nodeID,
                    source.logicalMailboxID,
                    source.providerIdentity,
                    source.generation,
                    Date().timeIntervalSince1970,
                ]
            )
            // The account's Direct syncs and Smart Inbox runs could never run again at the
            // new source: they end, so Activity doesn't show them waiting forever and the
            // other accounts' Smart Inbox isn't held behind them.
            let ended = leavesDirectSync ? try self.endDirectWork(of: source.accountID, database: database, now: now) : false
            return (true, ended)
        }
        if endedDirectWork { MailStoreChangeSignal.post(scope: .operations) }
        guard written else { throw NodeMailModeStoreError.operationUnresolved }
        MailStoreChangeSignal.post(scope: .accounts)
        return source
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Cancels the account's unfinished Smart Inbox runs, which name a Direct source generation
    /// that no longer exists (its sync is the core's since P4-g). With `generation`, only those
    /// recorded below it (P6-e: a replayed flip never ends work a later flip back to direct sync
    /// queued). Returns whether any changed.
    func endDirectWork(of accountID: AccountID, before generation: Int64? = nil, database: Database, now: Date) throws -> Bool {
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

    /// The account's Sync Node is gone and this device added the account: it syncs directly
    /// again. Unlike `replaceMailSource`, work waiting on the Node doesn't hold this back; the
    /// Node can never answer it. Its journaled changes stay unsent.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func releaseNodeBackedAccountToDirect(_ source: AccountMailSource) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard try nodeModeSchemaStatus() == .available else { throw NodeMailModeStoreError.schemaUnavailable }
        guard source.kind == .nodeBacked else { throw NodeMailModeStoreError.generationConflict }
        let direct = source.revertedToDirect()
        try direct.validate()
        try databasePool.write { database in
            let stored = try Row.fetchOne(
                database,
                sql: "SELECT kind, generation FROM account_mail_sources WHERE account_id = ?",
                arguments: [source.accountID.rawValue]
            )
            guard let stored, stored["kind"] as String == AccountMailSourceKind.nodeBacked.rawValue,
                  stored["generation"] as Int64 == source.generation else {
                throw NodeMailModeStoreError.generationConflict
            }
            let deletionPending = try Self.accountDeletionPending(database, accountID: source.accountID)
            guard !deletionPending else { throw NodeMailModeStoreError.generationConflict }
            try database.execute(
                sql: """
                    UPDATE account_mail_sources
                    SET kind = 'direct', mode = NULL, node_id = NULL, logical_mailbox_id = NULL,
                        provider_identity = NULL, generation = ?, mode_changed_at = ?
                    WHERE account_id = ?
                    """,
                arguments: [direct.generation, Date().timeIntervalSince1970, source.accountID.rawValue]
            )
        }
        MailStoreChangeSignal.post(scope: .accounts)
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// The local message holding the exact IMAP membership, if any.
    func resolveStableMessageKey(_ key: StableMessageKey) throws -> MessageID? {
        try stableMessageKeyRow(key).map { MessageID($0.messageID) }
    }

    /// Returns the existing message ID for the key; throws messageIdentityMismatch when the stored RFC Message-ID differs from `rfcMessageID` (secondary check).
    func verifyStableMessageKey(_ key: StableMessageKey, rfcMessageID: String?) throws -> MessageID? {
        guard let row = try stableMessageKeyRow(key) else { return nil }
        if let expected = rfcMessageID.flatMap(Self.normalizedRFCMessageID),
           let stored = row.rfcMessageID.flatMap(Self.normalizedRFCMessageID),
           expected != stored {
            throw NodeMailModeStoreError.messageIdentityMismatch
        }
        return MessageID(row.messageID)
    }
}

// MARK: - Mail intent journal

// Every user mail change on a Node-backed account is journaled before it is
// dispatched, and the journal is the admitted-work guard: once work may have
// left toward the Node it can never be dispatched directly or resent. The
// APIs probe only `node-mode-v2-mail-intent-journal`. While that table is
// truly absent there are no intents: reads return nothing and writes throw
// `schemaUnavailable`. A probe or read error always propagates.
public extension SQLiteMailStore {
    /// False while the journal table is absent or its probe cannot read the database.
    var mailIntentJournalAvailable: Bool {
        (try? mailIntentJournalStatus()) == .available
    }

    /// Journals a new intent as `pending` with no route. Re-journaling the same
    /// intent returns the stored row; a different intent under the same ID is
    /// a `generationConflict`.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func journalMailIntent(
        operationID: String,
        accountID: AccountID,
        kind: MailIntentKind,
        messageID: MessageID?,
        draftID: DraftID?,
        contentHash: String? = nil,
        archiveMailbox: String? = nil,
        sendLaterBaseRevision: String? = nil,
        sendLaterCarriesMarkdown: Bool = false,
        now: Date
    ) throws -> MailIntentRecord {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        let isSendLater = sendLaterBaseRevision != nil || sendLaterCarriesMarkdown
        guard MailIntentRecord.isValidOperationID(operationID),
              MailIntentRecord.hasValidTarget(kind: kind, messageID: messageID, draftID: draftID),
              contentHash == nil || kind == .send,
              MailIntentRecord.hasValidFolder(kind: kind, folder: archiveMailbox),
              !isSendLater || kind == .saveDraft,
              sendLaterBaseRevision.map({ UInt64($0) != nil }) ?? true
        else { throw NodeMailModeStoreError.invalidMailIntent }
        try requireMailIntentJournal()
        return try databasePool.write { database in
            if let existing = try Self.fetchMailIntent(database, operationID: operationID) {
                guard existing.accountID == accountID, existing.kind == kind,
                      existing.messageID == messageID, existing.draftID == draftID,
                      existing.contentHash == contentHash, existing.archiveMailbox == archiveMailbox,
                      existing.sendLaterBaseRevision == sendLaterBaseRevision,
                      existing.sendLaterCarriesMarkdown == sendLaterCarriesMarkdown
                else { throw NodeMailModeStoreError.generationConflict }
                return existing
            }
            if isSendLater {
                // Only a Send Later save names the v81 columns, so every other change works
                // on a journal that hasn't gained them.
                try database.execute(
                    sql: """
                        INSERT INTO mail_intent_journal (
                            operation_id, account_id, kind, route, state, message_id, draft_id,
                            created_at, updated_at, content_hash, archive_mailbox,
                            send_later_base_revision, send_later_carries_markdown
                        ) VALUES (?, ?, ?, NULL, 'pending', ?, ?, ?, ?, ?, ?, ?, ?)
                        """,
                    arguments: [
                        operationID, accountID.rawValue, kind.rawValue, messageID?.rawValue, draftID?.rawValue,
                        now.timeIntervalSince1970, now.timeIntervalSince1970, contentHash, archiveMailbox,
                        sendLaterBaseRevision, sendLaterCarriesMarkdown ? 1 : 0,
                    ]
                )
                return try Self.requireMailIntent(database, operationID: operationID)
            }
            try database.execute(
                sql: """
                    INSERT INTO mail_intent_journal (
                        operation_id, account_id, kind, route, state, message_id, draft_id,
                        created_at, updated_at, content_hash, archive_mailbox
                    ) VALUES (?, ?, ?, NULL, 'pending', ?, ?, ?, ?, ?, ?)
                    """,
                arguments: [
                    operationID, accountID.rawValue, kind.rawValue, messageID?.rawValue, draftID?.rawValue,
                    now.timeIntervalSince1970, now.timeIntervalSince1970, contentHash, archiveMailbox,
                ]
            )
            return try Self.requireMailIntent(database, operationID: operationID)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Journals many message intents of one kind (an archive batch) as `pending`, all in one
    /// write: either every row exists afterwards or none does.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func journalMailIntents(
        _ entries: [(operationID: String, accountID: AccountID, messageID: MessageID)],
        kind: MailIntentKind,
        archiveMailbox: String?,
        now: Date
    ) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard kind.targetsMessage, MailIntentRecord.hasValidFolder(kind: kind, folder: archiveMailbox),
              entries.allSatisfy({ MailIntentRecord.isValidOperationID($0.operationID) })
        else { throw NodeMailModeStoreError.invalidMailIntent }
        try requireMailIntentJournal()
        try databasePool.write { database in
            for entry in entries {
                try database.execute(
                    sql: """
                        INSERT INTO mail_intent_journal (
                            operation_id, account_id, kind, route, state, message_id, draft_id,
                            created_at, updated_at, content_hash, archive_mailbox
                        ) VALUES (?, ?, ?, NULL, 'pending', ?, NULL, ?, ?, NULL, ?)
                        """,
                    arguments: [
                        entry.operationID, entry.accountID.rawValue, kind.rawValue, entry.messageID.rawValue,
                        now.timeIntervalSince1970, now.timeIntervalSince1970, archiveMailbox,
                    ]
                )
            }
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// `pending → dispatching(node)` for the rows of one Node operation that carries them
    /// all (an archive batch), in one write: the signed bytes are stored once, under the key
    /// each row now carries (`mail_intent_batch_operations`). A row
    /// that is no longer `pending` and unrouted fails the whole write (`generationConflict`).
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func beginMailIntentDispatches(
        operationIDs: [String],
        canonicalOperation: Data,
        idempotencyKey: String,
        now: Date
    ) throws -> [MailIntentRecord] {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard MailIntentRecord.isValidOperationID(idempotencyKey), let first = operationIDs.first else {
            throw NodeMailModeStoreError.invalidMailIntent
        }
        try requireMailIntentJournal()
        try requireBatchOperations()
        return try databasePool.write { database in
            let accountID = try Self.requireMailIntent(database, operationID: first).accountID
            try database.execute(
                sql: """
                    INSERT INTO mail_intent_batch_operations (idempotency_key, account_id, canonical_operation, created_at)
                    VALUES (?, ?, ?, ?)
                    """,
                arguments: [idempotencyKey, accountID.rawValue, canonicalOperation, now.timeIntervalSince1970]
            )
            var begun: [MailIntentRecord] = []
            for operationID in operationIDs {
                try database.execute(
                    sql: """
                        UPDATE mail_intent_journal
                        SET state = 'dispatching', route = 'node', updated_at = ?,
                            canonical_operation = NULL, idempotency_key = ?, send_revision = NULL,
                            next_attempt_at = NULL
                        WHERE operation_id = ? AND state = 'pending' AND route IS NULL AND account_id = ?
                        """,
                    arguments: [now.timeIntervalSince1970, idempotencyKey, operationID, accountID.rawValue]
                )
                guard database.changesCount == 1 else { throw NodeMailModeStoreError.generationConflict }
                try Self.clearDirectDeferrals(database, operationID: operationID)
                begun.append(try Self.requireMailIntent(database, operationID: operationID))
            }
            return begun
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// An archive batch signed again under `newKey` (a stale authority epoch): its bytes are
    /// stored under the new key, every row of it still `dispatching` moves to that key, and
    /// the old bytes go once no row carries them.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func storeMailIntentBatchOperation(
        replacing oldKey: String, idempotencyKey newKey: String, canonicalOperation: Data, now: Date
    ) throws -> [MailIntentRecord] {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard MailIntentRecord.isValidOperationID(newKey), !canonicalOperation.isEmpty else {
            throw NodeMailModeStoreError.invalidMailIntent
        }
        try requireMailIntentJournal()
        try requireBatchOperations()
        return try databasePool.write { database in
            guard let accountID = try String.fetchOne(
                database, sql: "SELECT account_id FROM mail_intent_batch_operations WHERE idempotency_key = ?", arguments: [oldKey]
            ) else { throw NodeMailModeStoreError.mailIntentNotFound }
            try database.execute(
                sql: """
                    INSERT INTO mail_intent_batch_operations (idempotency_key, account_id, canonical_operation, created_at)
                    VALUES (?, ?, ?, ?)
                    """,
                arguments: [newKey, accountID, canonicalOperation, now.timeIntervalSince1970]
            )
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal SET idempotency_key = ?, updated_at = ?
                    WHERE idempotency_key = ? AND route = 'node' AND state = 'dispatching' AND canonical_operation IS NULL
                    """,
                arguments: [newKey, now.timeIntervalSince1970, oldKey]
            )
            guard database.changesCount > 0 else { throw NodeMailModeStoreError.generationConflict }
            try database.execute(
                sql: """
                    DELETE FROM mail_intent_batch_operations WHERE idempotency_key = ?
                      AND NOT EXISTS (SELECT 1 FROM mail_intent_journal WHERE idempotency_key = ?)
                    """,
                arguments: [oldKey, oldKey]
            )
            return try Row.fetchAll(
                database, sql: "SELECT * FROM mail_intent_journal WHERE idempotency_key = ? ORDER BY operation_id",
                arguments: [newKey]
            ).map(Self.decodeMailIntent)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Drops an archive batch's stored bytes once no row carries its key (its rows were
    /// signed again one by one).
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func pruneMailIntentBatchOperation(idempotencyKey: String) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try requireBatchOperations()
        try databasePool.write { database in
            try database.execute(
                sql: """
                    DELETE FROM mail_intent_batch_operations WHERE idempotency_key = ?
                      AND NOT EXISTS (SELECT 1 FROM mail_intent_journal WHERE idempotency_key = ?)
                    """,
                arguments: [idempotencyKey, idempotencyKey]
            )
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Every intent signed under `idempotencyKey` (an archive batch's rows share one), or
    /// the one whose operation ID it is.
    func mailIntents(idempotencyKey: String) throws -> [MailIntentRecord] {
        guard try mailIntentJournalStatus() == .available else { return [] }
        return try databasePool.read { database in
            try Row.fetchAll(
                database,
                sql: "SELECT * FROM mail_intent_journal WHERE operation_id = ? OR idempotency_key = ?",
                arguments: [idempotencyKey, idempotencyKey]
            ).map(Self.decodeMailIntent)
        }
    }

    /// Compare-and-swap `pending → dispatching` that fixes the route. Direct
    /// dispatch needs `MailIntentGuard.mayDispatchDirect`; a second caller, or
    /// any intent that already started, gets `generationConflict`.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func beginMailIntentDispatch(
        operationID: String,
        route: MailIntentRoute,
        canonicalOperation: Data? = nil,
        idempotencyKey: String? = nil,
        sendRevision: String? = nil,
        now: Date
    ) throws -> MailIntentRecord {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard (canonicalOperation == nil && idempotencyKey == nil && sendRevision == nil) || route == .node,
              idempotencyKey.map(MailIntentRecord.isValidOperationID) ?? true,
              sendRevision.map({ UInt64($0) != nil }) ?? true
        else { throw NodeMailModeStoreError.invalidMailIntent }
        try requireMailIntentJournal()
        return try databasePool.write { database in
            guard let current = try Self.fetchMailIntent(database, operationID: operationID) else {
                throw NodeMailModeStoreError.mailIntentNotFound
            }
            let allowed = switch route {
            case .direct: MailIntentGuard.mayDispatchDirect(current)
            case .node: current.state == .pending && current.route == nil
            }
            guard allowed else { throw NodeMailModeStoreError.generationConflict }
            // A direct dispatch never overtakes an older, still-unrouted
            // change to the same message or draft: the drain sends them in
            // order (the provider's final state is the newer change's).
            if route == .direct, try Self.fetchOlderPendingIntent(database, sharingTargetWith: current) != nil {
                throw NodeMailModeStoreError.generationConflict
            }
            // A dispatch that begins is the attempt the back-off waited for.
            // A Node dispatch also ends any run of direct deferrals: their
            // count, window and reason are the mail server's, not the Node's.
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal
                    SET state = 'dispatching', route = ?, updated_at = ?,
                        canonical_operation = ?, idempotency_key = ?, send_revision = ?,
                        next_attempt_at = NULL
                    WHERE operation_id = ? AND state = 'pending' AND route IS NULL
                    """,
                arguments: [
                    route.rawValue, now.timeIntervalSince1970,
                    canonicalOperation, idempotencyKey ?? (canonicalOperation == nil ? nil : operationID), sendRevision,
                    operationID,
                ]
            )
            if route == .node, database.changesCount == 1 {
                try Self.clearDirectDeferrals(database, operationID: operationID)
            }
            guard database.changesCount == 1 else { throw NodeMailModeStoreError.generationConflict }
            return try Self.requireMailIntent(database, operationID: operationID)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Records a dispatch outcome. Only the moves in `MailIntentTransition`
    /// are allowed; anything else is a `generationConflict`.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func recordMailIntentOutcome(
        operationID: String,
        state: MailIntentState,
        now: Date
    ) throws -> MailIntentRecord {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try requireMailIntentJournal()
        return try databasePool.write { database in
            guard let current = try Self.fetchMailIntent(database, operationID: operationID) else {
                throw NodeMailModeStoreError.mailIntentNotFound
            }
            guard MailIntentTransition.mayRecordOutcome(from: current.state, to: state, route: current.route) else {
                throw NodeMailModeStoreError.generationConflict
            }
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal SET state = ?, updated_at = ?
                    WHERE operation_id = ? AND state = ? AND route = ?
                    """,
                arguments: [
                    state.rawValue, now.timeIntervalSince1970, operationID,
                    current.state.rawValue, current.route?.rawValue,
                ]
            )
            guard database.changesCount == 1 else { throw NodeMailModeStoreError.generationConflict }
            // An outcome ends the run of deferrals (a refusal has its own
            // message, so an earlier network reason is not kept for it).
            try Self.clearDirectDeferrals(database, operationID: operationID)
            return try Self.requireMailIntent(database, operationID: operationID)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    #if DEBUG
    /// The intent a Node receipt belongs to: its operation ID or the key it
    /// was re-signed under.
    func mailIntent(idempotencyKey: String) throws -> MailIntentRecord? {
        guard try mailIntentJournalStatus() == .available else { return nil }
        return try databasePool.read { database in
            try Row.fetchOne(
                database,
                sql: "SELECT * FROM mail_intent_journal WHERE operation_id = ? OR idempotency_key = ? LIMIT 1",
                arguments: [idempotencyKey, idempotencyKey]
            ).map(Self.decodeMailIntent)
        }
    }
    #endif

    /// The exact signed operation a Node intent dispatched, for replay.
    func mailIntentCanonicalOperation(operationID: String) throws -> Data? {
        guard try mailIntentJournalStatus() == .available else { return nil }
        let batches = try nodeModeSchemaStatus(migration: Self.nodeModeMailIntentBatchOperationsMigration) == .available
        return try databasePool.read { database in
            // A row of an archive batch reads its batch's bytes, stored once under its key.
            try Data.fetchOne(
                database,
                sql: batches
                    ? """
                      SELECT COALESCE(j.canonical_operation, b.canonical_operation)
                      FROM mail_intent_journal j
                      LEFT JOIN mail_intent_batch_operations b ON b.idempotency_key = j.idempotency_key
                      WHERE j.operation_id = ?
                      """
                    : "SELECT canonical_operation FROM mail_intent_journal WHERE operation_id = ?",
                arguments: [operationID]
            )
        }
    }

    /// Stores the exact signed operation a Node intent is about to send.
    /// Only a `dispatching` intent may replace its operation (a re-signing
    /// after a stale authority epoch); an `uncertain` one may only gain the
    /// first one (a send whose draft save landed). Admitted work is never
    /// re-signed.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func storeMailIntentOperation(
        operationID: String,
        idempotencyKey: String,
        canonicalOperation: Data,
        now: Date
    ) throws -> MailIntentRecord {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard MailIntentRecord.isValidOperationID(idempotencyKey), !canonicalOperation.isEmpty else {
            throw NodeMailModeStoreError.invalidMailIntent
        }
        try requireMailIntentJournal()
        return try databasePool.write { database in
            guard try Self.fetchMailIntent(database, operationID: operationID) != nil else {
                throw NodeMailModeStoreError.mailIntentNotFound
            }
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal
                    SET canonical_operation = ?, idempotency_key = ?, updated_at = ?
                    WHERE operation_id = ? AND route = 'node' AND kind NOT IN ('save_draft', 'credential_push')
                      AND (state = 'dispatching' OR (state = 'uncertain' AND canonical_operation IS NULL))
                    """,
                arguments: [canonicalOperation, idempotencyKey, now.timeIntervalSince1970, operationID]
            )
            guard database.changesCount == 1 else { throw NodeMailModeStoreError.generationConflict }
            return try Self.requireMailIntent(database, operationID: operationID)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Journals the key a draft save is (re)signed under, and for a send the
    /// Node draft revision its send will be signed at, before the save
    /// leaves. Only a Node save stage may change it: a `save_draft` intent, or
    /// a send whose own operation was never stored.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func storeMailIntentSaveKey(
        operationID: String,
        idempotencyKey: String,
        sendRevision: String?,
        now: Date
    ) throws -> MailIntentRecord {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard MailIntentRecord.isValidOperationID(idempotencyKey),
              sendRevision.map({ UInt64($0) != nil }) ?? true
        else { throw NodeMailModeStoreError.invalidMailIntent }
        try requireMailIntentJournal()
        return try databasePool.write { database in
            guard let current = try Self.fetchMailIntent(database, operationID: operationID) else {
                throw NodeMailModeStoreError.mailIntentNotFound
            }
            guard sendRevision == nil || current.kind == .send else { throw NodeMailModeStoreError.invalidMailIntent }
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal SET idempotency_key = ?, send_revision = ?, updated_at = ?
                    WHERE operation_id = ? AND route = 'node' AND kind IN ('send', 'save_draft')
                      AND canonical_operation IS NULL AND state IN ('dispatching', 'admitted', 'uncertain')
                    """,
                arguments: [idempotencyKey, sendRevision, now.timeIntervalSince1970, operationID]
            )
            guard database.changesCount == 1 else { throw NodeMailModeStoreError.generationConflict }
            return try Self.requireMailIntent(database, operationID: operationID)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Fails a Node draft-save stage: a `save_draft` intent, or a send whose
    /// own operation was never stored and therefore never left. The same
    /// UPDATE requires `canonical_operation IS NULL`, so a send whose bytes
    /// were stored (it may have been posted) is never failed through here.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func failMailIntentSaveStage(operationID: String, now: Date) throws -> MailIntentRecord {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try requireMailIntentJournal()
        return try databasePool.write { database in
            guard try Self.fetchMailIntent(database, operationID: operationID) != nil else {
                throw NodeMailModeStoreError.mailIntentNotFound
            }
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal SET state = 'failed', updated_at = ?
                    WHERE operation_id = ? AND route = 'node' AND kind IN ('send', 'save_draft')
                      AND canonical_operation IS NULL AND state IN ('dispatching', 'admitted', 'uncertain')
                    """,
                arguments: [now.timeIntervalSince1970, operationID]
            )
            guard database.changesCount == 1 else { throw NodeMailModeStoreError.generationConflict }
            return try Self.requireMailIntent(database, operationID: operationID)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// A row-specific refusal before any dispatch (its draft or message is
    /// gone, or the draft changed since the user approved the send):
    /// `pending` with no route → `failed` with no route. Only an explicit
    /// user action resends it.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func refuseUnroutedMailIntent(operationID: String, now: Date) throws -> MailIntentRecord {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try requireMailIntentJournal()
        return try databasePool.write { database in
            guard try Self.fetchMailIntent(database, operationID: operationID) != nil else {
                throw NodeMailModeStoreError.mailIntentNotFound
            }
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal SET state = 'failed', updated_at = ?,
                        deferral_count = 0, deferral_reason = NULL, first_deferred_at = NULL,
                        deferral_due_at = NULL, next_attempt_at = NULL
                    WHERE operation_id = ? AND state = 'pending' AND route IS NULL AND kind != 'credential_push'
                    """,
                arguments: [now.timeIntervalSince1970, operationID]
            )
            guard database.changesCount == 1 else { throw NodeMailModeStoreError.generationConflict }
            return try Self.requireMailIntent(database, operationID: operationID)
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// A direct dispatch that provably never reached the provider (the vault
    /// locked, the service runtime closed, or the account left fallback
    /// before any provider effect): `dispatching(direct)` → `pending` with
    /// no route, so a later pass dispatches it by the account's mode then.
    /// A `transient` deferral (the network, a temporary sign-in refusal)
    /// stores its reason and run and holds the row until its next attempt;
    /// a passing one (locked, back in node mode) leaves the run and the
    /// reason as they are.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func deferDirectMailIntent(
        operationID: String, now: Date, transient: TransientDirectDeferral? = nil
    ) throws -> MailIntentRecord {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard (transient?.attempts ?? 1) >= 1 else {
            throw NodeMailModeStoreError.invalidMailIntent
        }
        // Retried once: a provably pre-effect deferral must not be stranded
        // in `dispatching(direct)` by a busy database.
        return try Self.retryingOnceWhenBusy {
            try requireMailIntentJournal()
            return try databasePool.write { database in
                guard try Self.fetchMailIntent(database, operationID: operationID) != nil else {
                    throw NodeMailModeStoreError.mailIntentNotFound
                }
                if let transient {
                    try database.execute(
                        sql: """
                            UPDATE mail_intent_journal SET state = 'pending', route = NULL, updated_at = ?,
                                deferral_reason = ?, deferral_count = ?, first_deferred_at = ?,
                                deferral_due_at = ?, next_attempt_at = ?
                            WHERE operation_id = ? AND state = 'dispatching' AND route = 'direct'
                            """,
                        arguments: [now.timeIntervalSince1970, transient.reason.rawValue, transient.attempts,
                                    transient.startedAt.timeIntervalSince1970, transient.nextAttemptAt.timeIntervalSince1970,
                                    transient.nextAttemptAt.timeIntervalSince1970, operationID]
                    )
                } else {
                    try database.execute(
                        sql: """
                            UPDATE mail_intent_journal SET state = 'pending', route = NULL, updated_at = ?
                            WHERE operation_id = ? AND state = 'dispatching' AND route = 'direct'
                            """,
                        arguments: [now.timeIntervalSince1970, operationID]
                    )
                }
                guard database.changesCount == 1 else { throw NodeMailModeStoreError.generationConflict }
                return try Self.requireMailIntent(database, operationID: operationID)
            }
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// A direct dispatch deferred too often or too long for a transient
    /// reason: `dispatching(direct)` → `failed` (nothing was sent), keeping
    /// the reason for the notice. Retried once on a busy database.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func failDeferredDirectMailIntent(operationID: String, reason: DirectDeferralReason, now: Date) throws -> MailIntentRecord {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        return try Self.retryingOnceWhenBusy {
            try requireMailIntentJournal()
            return try databasePool.write { database in
                guard try Self.fetchMailIntent(database, operationID: operationID) != nil else {
                    throw NodeMailModeStoreError.mailIntentNotFound
                }
                try database.execute(
                    sql: """
                        UPDATE mail_intent_journal SET state = 'failed', updated_at = ?,
                            deferral_reason = ?, next_attempt_at = NULL
                        WHERE operation_id = ? AND state = 'dispatching' AND route = 'direct'
                        """,
                    arguments: [now.timeIntervalSince1970, reason.rawValue, operationID]
                )
                guard database.changesCount == 1 else { throw NodeMailModeStoreError.generationConflict }
                return try Self.requireMailIntent(database, operationID: operationID)
            }
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }


    private static func fetchOlderPendingIntent(_ database: Database, sharingTargetWith record: MailIntentRecord) throws -> MailIntentRecord? {
        guard record.messageID != nil || record.draftID != nil else { return nil }
        return try Row.fetchOne(
            database,
            sql: """
                SELECT * FROM mail_intent_journal
                WHERE account_id = ? AND state = 'pending' AND route IS NULL AND kind != 'credential_push'
                  AND operation_id != ?
                  AND ((? IS NOT NULL AND message_id = ?) OR (? IS NOT NULL AND draft_id = ?))
                  AND (created_at < ? OR (created_at = ? AND operation_id < ?))
                ORDER BY created_at, operation_id
                LIMIT 1
                """,
            arguments: [
                record.accountID.rawValue, record.operationID,
                record.messageID?.rawValue, record.messageID?.rawValue, record.draftID?.rawValue, record.draftID?.rawValue,
                record.createdAt.timeIntervalSince1970, record.createdAt.timeIntervalSince1970, record.operationID,
            ]
        ).map(decodeMailIntent)
    }

    private static func retryingOnceWhenBusy<T>(_ body: () throws -> T) throws -> T {
        do {
            return try body()
        } catch let error as DatabaseError where error.resultCode == .SQLITE_BUSY || error.resultCode == .SQLITE_LOCKED {
            return try body()
        }
    }

    #if DEBUG
    private static func clearDirectDeferrals(_ database: Database, operationID: String) throws {
        try database.execute(
            sql: """
                UPDATE mail_intent_journal
                SET deferral_count = 0, deferral_reason = NULL, first_deferred_at = NULL,
                    deferral_due_at = NULL, next_attempt_at = NULL
                WHERE operation_id = ?
                """,
            arguments: [operationID]
        )
    }
    #endif

    /// The user's own request reported this intent's outcome (the router
    /// returned it to the interactive caller), so no later notice repeats it.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func markMailIntentReported(operationID: String) throws {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        try requireMailIntentJournal()
        try databasePool.write { database in
            try database.execute(
                sql: "UPDATE mail_intent_journal SET reported = 1 WHERE operation_id = ?",
                arguments: [operationID]
            )
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// True while a send of `draftID` is queued, in flight, admitted, may
    /// have gone out, or went out: the draft is locked against a second send.
    func mailIntentSendInFlight(draftID: DraftID) throws -> Bool {
        guard try mailIntentJournalStatus() == .available else { return false }
        return try databasePool.read { database in
            try Bool.fetchOne(
                database,
                sql: """
                    SELECT EXISTS (
                        SELECT 1 FROM mail_intent_journal
                        WHERE kind = 'send' AND draft_id = ? AND state != 'failed'
                    )
                    """,
                arguments: [draftID.rawValue]
            ) ?? false
        }
    }

    /// The account's intents in `states`, oldest first.
    func mailIntents(accountID: AccountID, states: Set<MailIntentState>) throws -> [MailIntentRecord] {
        guard !states.isEmpty, try mailIntentJournalStatus() == .available else { return [] }
        let stateValues = states.map(\.rawValue).sorted()
        return try databasePool.read { database in
            try Row.fetchAll(
                database,
                sql: """
                    SELECT * FROM mail_intent_journal
                    WHERE account_id = ? AND state IN (\(Self.placeholders(stateValues.count)))
                    ORDER BY created_at, operation_id
                    """,
                arguments: StatementArguments([accountID.rawValue] + stateValues)
            ).map(Self.decodeMailIntent)
        }
    }

    /// Reconnect: returns the account's route-nil `pending` mail intents (the
    /// only unstarted ones; fallback dispatch always moves a row to
    /// `dispatching(direct)` first) so they are dispatched through the Node.
    /// Their route is fixed only when that dispatch begins, so nothing is
    /// written here, and `dispatching(direct)` or any other state is never
    /// touched. Lifecycle-owned `credential_push` rows are left out.
    func rerouteUnstartedDirectIntents(accountID: AccountID, now: Date) throws -> [MailIntentRecord] {
        guard try mailIntentJournalStatus() == .available else { return [] }
        return try databasePool.read { database in
            try Row.fetchAll(
                database,
                sql: """
                    SELECT * FROM mail_intent_journal
                    WHERE account_id = ? AND state = 'pending' AND route IS NULL
                      AND kind != 'credential_push'
                    ORDER BY created_at, operation_id
                    """,
                arguments: [accountID.rawValue]
            ).map(Self.decodeMailIntent)
        }
    }

    /// Node removal: admitted/uncertain/dispatching(node) become unconfirmedAfterRemoval.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func markNodeIntentsUnconfirmed(accountID: AccountID, now: Date) throws -> Int {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard try mailIntentJournalStatus() == .available else { return 0 }
        return try databasePool.write { database in
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal
                    SET state = 'unconfirmed_after_removal', updated_at = ?
                    WHERE account_id = ? AND route = 'node'
                      AND state IN ('dispatching', 'admitted', 'uncertain')
                    """,
                arguments: [now.timeIntervalSince1970, accountID.rawValue]
            )
            return database.changesCount
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Credential pushes: every `pending` credential_push row of the account except `keeping` moves `pending → failed` (superseded).
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func supersedePendingCredentialPushes(
        accountID: AccountID,
        keeping operationID: String,
        now: Date
    ) throws -> Int {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard try mailIntentJournalStatus() == .available else { return 0 }
        return try databasePool.write { database in
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal SET state = 'failed', updated_at = ?
                    WHERE account_id = ? AND kind = 'credential_push' AND state = 'pending'
                      AND route IS NULL AND operation_id != ?
                    """,
                arguments: [now.timeIntervalSince1970, accountID.rawValue, operationID]
            )
            return database.changesCount
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }

    /// Service start: a `dispatching(node)` intent last written before this
    /// process started (`dispatchedBefore`) was interrupted after its request
    /// may have left, so it becomes `uncertain` and is never replayed
    /// directly. An interrupted `dispatching(direct)` intent is left as it is:
    /// it may have reached the provider, the guard already refuses to resend
    /// it, and `uncertain` is Node-only.
    /// Test seeding only (DEBUG): production writes go through `CoreNodeMirrorStore` (P4-f3).
    func recoverInterruptedMailIntentDispatches(dispatchedBefore cutoff: Date, now: Date) throws -> Int {
        #if DEBUG
        try requireSwiftCoreTableWrites()
        guard try mailIntentJournalStatus() == .available else { return 0 }
        return try databasePool.write { database in
            try database.execute(
                sql: """
                    UPDATE mail_intent_journal SET state = 'uncertain', updated_at = ?
                    WHERE route = 'node' AND state = 'dispatching' AND updated_at < ?
                    """,
                arguments: [now.timeIntervalSince1970, cutoff.timeIntervalSince1970]
            )
            return database.changesCount
        }
        #else
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
        #endif
    }
}

extension SQLiteMailStore {
    /// Throws when the probe cannot read the database; callers fail closed.
    func mailIntentJournalStatus() throws -> NodeModeSchemaStatus {
        try nodeModeSchemaStatus(migration: Self.nodeModeMailIntentJournalMigration)
    }
}

extension SQLiteMailStore {
    static let mailIntentLookupChunk = 500

    func requireBatchOperations() throws {
        guard try nodeModeSchemaStatus(migration: Self.nodeModeMailIntentBatchOperationsMigration) == .available else {
            throw NodeMailModeStoreError.schemaUnavailable
        }
    }

    func requireMailIntentJournal() throws {
        guard try mailIntentJournalStatus() == .available else {
            throw NodeMailModeStoreError.schemaUnavailable
        }
    }

    static func placeholders(_ count: Int) -> String {
        Array(repeating: "?", count: count).joined(separator: ", ")
    }

    static func fetchMailIntent(_ database: Database, operationID: String) throws -> MailIntentRecord? {
        try Row.fetchOne(
            database,
            sql: "SELECT * FROM mail_intent_journal WHERE operation_id = ?",
            arguments: [operationID]
        ).map(decodeMailIntent)
    }

    static func requireMailIntent(_ database: Database, operationID: String) throws -> MailIntentRecord {
        guard let record = try fetchMailIntent(database, operationID: operationID) else {
            throw NodeMailModeStoreError.mailIntentNotFound
        }
        return record
    }

    public static func decodeMailIntent(_ row: Row) throws -> MailIntentRecord {
        guard let kind = MailIntentKind(rawValue: row["kind"]),
              let state = MailIntentState(rawValue: row["state"])
        else { throw NodeMailModeStoreError.invalidMailIntent }
        let rawRoute: String? = row["route"]
        let route = try rawRoute.map { raw -> MailIntentRoute in
            guard let route = MailIntentRoute(rawValue: raw) else { throw NodeMailModeStoreError.invalidMailIntent }
            return route
        }
        let messageID: String? = row["message_id"]
        let draftID: String? = row["draft_id"]
        let idempotencyKey: String? = row["idempotency_key"]
        let contentHash: String? = row["content_hash"]
        let archiveMailbox: String? = row["archive_mailbox"]
        let sendRevision: String? = row["send_revision"]
        let deferralReason: String? = row["deferral_reason"]
        guard deferralReason.map({ DirectDeferralReason(rawValue: $0) != nil }) ?? true else {
            throw NodeMailModeStoreError.invalidMailIntent
        }
        let firstDeferredAt: Double? = row["first_deferred_at"]
        let deferralDueAt: Double? = row["deferral_due_at"]
        let nextAttemptAt: Double? = row["next_attempt_at"]
        // Absent before v81: an older row is an ordinary save.
        let sendLaterBaseRevision: String? = row["send_later_base_revision"]
        let sendLaterCarriesMarkdown: Int? = row["send_later_carries_markdown"]
        return MailIntentRecord(
            operationID: row["operation_id"],
            accountID: AccountID(row["account_id"] as String),
            kind: kind,
            route: route,
            state: state,
            messageID: messageID.map { MessageID($0) },
            draftID: draftID.map { DraftID($0) },
            createdAt: Date(timeIntervalSince1970: row["created_at"]),
            updatedAt: Date(timeIntervalSince1970: row["updated_at"]),
            idempotencyKey: idempotencyKey,
            contentHash: contentHash,
            archiveMailbox: archiveMailbox,
            sendRevision: sendRevision,
            deferralCount: row["deferral_count"] ?? 0,
            deferralReason: deferralReason.flatMap(DirectDeferralReason.init(rawValue:)),
            firstDeferredAt: firstDeferredAt.map { Date(timeIntervalSince1970: $0) },
            deferralDueAt: deferralDueAt.map { Date(timeIntervalSince1970: $0) },
            nextAttemptAt: nextAttemptAt.map { Date(timeIntervalSince1970: $0) },
            sendLaterBaseRevision: sendLaterBaseRevision,
            sendLaterCarriesMarkdown: (sendLaterCarriesMarkdown ?? 0) != 0
        )
    }
}

private extension SQLiteMailStore {
    func stableMessageKeyRow(_ key: StableMessageKey) throws -> (messageID: String, rfcMessageID: String?)? {
        try databasePool.read { database in
            try Row.fetchOne(
                database,
                sql: """
                    SELECT mm.message_id, m.rfc_message_id
                    FROM mailbox_messages mm
                    JOIN messages m ON m.id = mm.message_id
                    WHERE mm.account_id = ? AND mm.mailbox_path = ?
                      AND mm.uid_validity = ? AND mm.uid = ?
                    """,
                arguments: [key.accountID.rawValue, key.mailboxPath, key.uidValidity, key.uid]
            ).map { ($0["message_id"], $0["rfc_message_id"]) }
        }
    }

    /// Trims whitespace and one pair of angle brackets, and lowercases only
    /// the domain (after the last `@`); the local part stays case-sensitive.
    static func normalizedRFCMessageID(_ value: String) -> String? {
        var trimmed = value.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.hasPrefix("<"), trimmed.hasSuffix(">"), trimmed.count >= 2 {
            trimmed = String(trimmed.dropFirst().dropLast())
        }
        guard !trimmed.isEmpty else { return nil }
        guard let at = trimmed.lastIndex(of: "@") else { return trimmed }
        return String(trimmed[..<at]) + "@" + trimmed[trimmed.index(after: at)...].lowercased()
    }
}
#endif
