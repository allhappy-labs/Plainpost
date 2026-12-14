import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

/// The app DB's side of the core's change log (phase 4 plan, decisions 9 and 10; P4-e1).
///
/// - `core_change_acks` keeps, per consumer, the last `core_changes` seq it replayed
///   (`CoreChangeReplayer`). The core's log is trimmed below the lowest of them.
/// - The follow-ups are the Swift halves of a core change: what the app triggers on the moved
///   tables did in the same transaction (`auto_drafts_newer_message`, `_rethreaded`,
///   `_message_deleted`, `_user_draft` and `message_translations_delete_on_soft_delete`), and what
///   the foreign keys from Swift-owned tables to `messages` cascaded. v109 drops those triggers and
///   keys with the moved tables, so each runs on replay instead, after the core committed. They
///   get the messages' and drafts' facts from the core (`MessageOwners`, `Drafts`; P5-r4) and
///   write only the app DB. Each is idempotent: a replay may repeat after a crash.
///
/// v109 is reserved for the store split (decision 4), so the acks table is v110: a pure addition.
///
/// A consumer either **pins** the log (the default: the log is never trimmed past what it has not
/// replayed, so a writer's Swift follow-ups and new-mail queue never miss a change) or **follows**
/// it (`pins_log = 0`, v112): the Mac app beside its service, whose replay is only in-process
/// work (reload signals, a prompt alert drain) the service's own replay already made durable. A
/// follower that isn't running never holds the trim back; when it starts again past a trimmed gap
/// it just replays what is left (P4-f2).
///
/// Each ack also keeps the core file's epoch it belongs to (v114, R4): a seq means nothing in
/// another file's log, so a replay that finds the core on a new epoch (a reset, or a core file that
/// went missing and was created again) starts that consumer over from 0, even when it missed the
/// `StoreReset` event.
extension SQLiteMailStore {
    /// The Swift-owned tables whose rows key on a message ID and went with it through
    /// `ON DELETE CASCADE` (decision 2's list, the ones with a key to `messages`).
    static let messageKeyedSwiftTables = [
        "auto_drafts", "auto_draft_dismissals", "auto_draft_attempts", "message_translations",
        "smart_inbox_classification_cache", "smart_inbox_failure_suppressions", "mac_new_mail_events",
    ]

    func migrateCoreChangeAcks() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v110-core-change-acks") { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS core_change_acks (
                    consumer TEXT PRIMARY KEY NOT NULL,
                    seq INTEGER NOT NULL CHECK (seq >= 0),
                    updated_at REAL NOT NULL
                );
                """)
        }
        migrator.registerMigration("v112-core-change-ack-pins") { database in
            try Self.addColumnIfMissing(
                database: database, table: "core_change_acks", column: "pins_log",
                definition: "INTEGER NOT NULL DEFAULT 1 CHECK (pins_log IN (0, 1))"
            )
        }
        migrator.registerMigration("v114-core-change-ack-epoch") { database in
            try Self.addColumnIfMissing(database: database, table: "core_change_acks", column: "epoch", definition: "TEXT")
        }
        try migrator.migrate(databasePool)
    }

    // MARK: Acknowledged seqs

    /// The last seq `consumer` replayed; 0 before its first replay.
    public func coreChangeAck(consumer: String) throws -> Int64 {
        try databasePool.read { database in
            try Int64.fetchOne(database, sql: "SELECT seq FROM core_change_acks WHERE consumer = ?", arguments: [consumer]) ?? 0
        }
    }

    /// The core file's epoch `consumer`'s seq belongs to; nil before it recorded one.
    public func coreChangeAckEpoch(consumer: String) throws -> String? {
        try databasePool.read { database in
            try String.fetchOne(database, sql: "SELECT epoch FROM core_change_acks WHERE consumer = ?", arguments: [consumer])
        }
    }

    /// Records that `consumer` replayed every change through `seq` (of the core file `epoch`; nil
    /// keeps the recorded one). `pinsLog: false` is a follower, whose seq never holds the trim back.
    public func acknowledgeCoreChanges(
        consumer: String, through seq: Int64, pinsLog: Bool = true, epoch: String? = nil, now: Date = Date()
    ) throws {
        try databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO core_change_acks (consumer, seq, updated_at, pins_log, epoch) VALUES (?, ?, ?, ?, ?)
                    ON CONFLICT(consumer) DO UPDATE SET
                        seq = excluded.seq, updated_at = excluded.updated_at, pins_log = excluded.pins_log,
                        epoch = COALESCE(excluded.epoch, core_change_acks.epoch)
                    """,
                arguments: [consumer, max(0, seq), now.timeIntervalSince1970, pinsLog, epoch]
            )
        }
    }

    /// The core is on another file (`epoch`) than `consumer`'s seq belongs to: `consumer` starts
    /// over at 0 on `epoch`, and every other consumer whose seq isn't of `epoch` goes back to 0 too
    /// (keeping its recorded epoch, so its own replay still sees the change and reloads).
    public func restartCoreChanges(consumer: String, epoch: String, pinsLog: Bool = true, now: Date = Date()) throws {
        try databasePool.write { database in
            try database.execute(
                sql: "UPDATE core_change_acks SET seq = 0, updated_at = ? WHERE consumer <> ? AND (epoch IS NULL OR epoch <> ?)",
                arguments: [now.timeIntervalSince1970, consumer, epoch]
            )
            try database.execute(
                sql: """
                    INSERT INTO core_change_acks (consumer, seq, updated_at, pins_log, epoch) VALUES (?, 0, ?, ?, ?)
                    ON CONFLICT(consumer) DO UPDATE SET
                        seq = 0, updated_at = excluded.updated_at, pins_log = excluded.pins_log, epoch = excluded.epoch
                    """,
                arguments: [consumer, now.timeIntervalSince1970, pinsLog, epoch]
            )
        }
    }

    /// The lowest seq a pinning consumer acknowledged: the log may be trimmed below it plus one.
    /// Followers don't count.
    public func lowestCoreChangeAck() throws -> Int64? {
        try databasePool.read { database in
            try Int64.fetchOne(database, sql: "SELECT MIN(seq) FROM core_change_acks WHERE pins_log = 1")
        }
    }

    /// The writer started the core's file over (StoreReset, decision 11): its seqs begin again
    /// at 1, so every consumer replays from 0, and takes the new file's epoch at its next replay.
    public func resetCoreChangeAcks(now: Date = Date()) throws {
        try databasePool.write { database in
            try database.execute(sql: "UPDATE core_change_acks SET seq = 0, epoch = NULL, updated_at = ?", arguments: [now.timeIntervalSince1970])
        }
    }

    // MARK: Follow-ups (decision 9)

    /// `softDeleted`: `auto_drafts_message_deleted` and
    /// `message_translations_delete_on_soft_delete`. A deleted message keeps no Auto Draft and no
    /// translation.
    public func clearAutoDraftsAndTranslations(ofSoftDeleted messageIDs: [MessageID]) throws {
        guard !messageIDs.isEmpty else { return }
        try databasePool.write { database in
            for chunk in Self.chunks(messageIDs.map(\.rawValue)) {
                let list = chunk.map { _ in "?" }.joined(separator: ", ")
                try database.execute(sql: "DELETE FROM auto_drafts WHERE message_id IN (\(list))", arguments: StatementArguments(chunk))
                try database.execute(sql: "DELETE FROM message_translations WHERE message_id IN (\(list))", arguments: StatementArguments(chunk))
            }
        }
    }

    /// `threadsGainedMessage` (`auto_drafts_newer_message`) and `rethreaded`
    /// (`auto_drafts_message_rethreaded`): a live message in a conversation drops the
    /// conversation's Auto Drafts for other, older messages (any message, when it has no date).
    /// The messages' facts come from the core (`MessageOwners`, P5-r4).
    public func clearAutoDraftsSupersededBy(_ messageIDs: [MessageID]) throws {
        guard !messageIDs.isEmpty else { return }
        let reads = try coreReads()
        let facts = try Self.messageFacts(messageIDs.map(\.rawValue), reads: reads)
        try databasePool.write { database in
            for id in messageIDs {
                try Self.clearAutoDraftsSuperseded(by: facts[id.rawValue], reads: reads, in: database)
            }
        }
    }

    /// The stored messages of `ids` by id (`MessageOwners`, in chunks).
    static func messageFacts(_ ids: [String], reads: CoreReadClient) throws -> [String: CoreAPIV1.MessageOwner] {
        var facts: [String: CoreAPIV1.MessageOwner] = [:]
        for chunk in chunks(ids, size: 1_000) {
            for message in try reads.messageOwners(.init(messageIDs: chunk)).messages { facts[message.id] = message }
        }
        return facts
    }

    /// One message's `clearAutoDraftsSupersededBy`, in `database`'s transaction: `message` is its core row (nil when
    /// it isn't stored), and the other Auto Drafts' messages are read from the core too.
    static func clearAutoDraftsSuperseded(by message: CoreAPIV1.MessageOwner?, reads: CoreReadClient, in database: Database) throws {
        guard let message, !message.isDeleted else { return }
        // The trigger's conversation key: a legacy per-UID thread has none.
        let key: String?
        switch message.threadID {
        case nil: key = "message_" + message.id
        case let thread? where thread.hasPrefix("thr_uid_"): key = nil
        case let thread?: key = thread
        }
        guard let key else { return }
        let others = try String.fetchAll(
            database,
            sql: "SELECT message_id FROM auto_drafts WHERE account_id = ? AND thread_key = ? AND message_id <> ?",
            arguments: [message.accountID, key, message.id]
        )
        guard !others.isEmpty else { return }
        let older: [String]
        if let sentAt = message.sentAt {
            // An undated or unstored message's Auto Draft stays, as the trigger's comparison with NULL left it.
            let facts = try messageFacts(others, reads: reads)
            older = others.filter { facts[$0]?.sentAt.map { $0 <= sentAt } ?? false }
        } else {
            older = others
        }
        for chunk in chunks(older) {
            try database.execute(
                sql: "DELETE FROM auto_drafts WHERE message_id IN (\(chunk.map { _ in "?" }.joined(separator: ", ")))",
                arguments: StatementArguments(chunk)
            )
        }
    }

    /// `rethreaded` with its moves (phase 5 plan, decision 10): the core moved each message to
    /// another thread, so the app DB's thread-keyed caches follow, in one transaction.
    /// - The message's Auto Draft is rekeyed from the old conversation key to the new one.
    /// - A summary whose conversation is gone is dropped: an old thread no `threads` row names
    ///   any more (`ReadThread`), a legacy `thr_uid_` subject group with no such message left, or
    ///   the key of a message that had no thread. A surviving conversation's summary refreshes
    ///   through its version check.
    /// - In each conversation a message joined, only the newest live message keeps its Auto
    ///   Draft, as its arrival would have left it (`auto_drafts_newer_message`): a merged
    ///   conversation doesn't offer one written for an older message.
    ///
    /// The core's facts (the moved messages, which conversations remain, each joined one's newest
    /// live message) are read first (`MessageOwners`, P5-r4); the app DB's changes are one transaction.
    /// Idempotent: a replay may repeat. A move whose message is gone is skipped.
    public func followRethreads(_ moves: [CoreChangeMove]) throws {
        guard !moves.isEmpty else { return }
        let reads = try coreReads()
        let moved = try Self.messageFacts(moves.map(\.message.rawValue), reads: reads)
        var rekeys: [(message: String, key: String)] = []
        var vacated: [(account: String, key: String)] = []
        var joined: [(account: String, thread: String)] = []
        for move in moves {
            guard let message = moved[move.message.rawValue], let account = message.accountID else { continue }
            let from = MailThreading.listGroupKey(threadID: move.from, messageID: move.message.rawValue, subject: message.subject)
            let to = MailThreading.listGroupKey(threadID: move.to, messageID: move.message.rawValue, subject: message.subject)
            rekeys.append((move.message.rawValue, to))
            if from != to, !vacated.contains(where: { $0 == (account, from) }) { vacated.append((account, from)) }
            if !joined.contains(where: { $0 == (account, move.to) }) { joined.append((account, move.to)) }
        }
        let conversations = try reads.messageOwners(.init(conversations:
            vacated.map { .init(key: $0.key, accountID: $0.account) } + joined.map { .init(key: $0.thread, accountID: $0.account) }
        )).conversations
        let gone = zip(vacated, conversations.prefix(vacated.count)).filter { !$0.1.exists }.map(\.0)
        let newest = conversations.dropFirst(vacated.count).compactMap(\.newestLiveMessageID)
        let newestFacts = try Self.messageFacts(newest, reads: reads)
        try databasePool.write { database in
            for (message, key) in rekeys {
                try database.execute(
                    sql: "UPDATE auto_drafts SET thread_key = ? WHERE message_id = ? AND thread_key <> ?",
                    arguments: [key, message, key]
                )
            }
            for (account, key) in gone {
                try database.execute(
                    sql: "DELETE FROM thread_summaries WHERE account_id = ? AND thread_key = ?", arguments: [account, key]
                )
            }
            for id in newest {
                try Self.clearAutoDraftsSuperseded(by: newestFacts[id], reads: reads, in: database)
            }
        }
    }

    /// Whether a conversation key still names a conversation of `account` (`MessageOwners`): a thread with a
    /// `threads` row, a legacy subject group with a `thr_uid_` message, or a threadless message.
    static func conversationExists(_ key: String, account: String, in database: Database) throws -> Bool {
        try coreReads(attachedTo: database).messageOwners(.init(conversations: [.init(key: key, accountID: account)]))
            .conversations.first?.exists ?? false
    }

    /// `draftSaved` (`auto_drafts_user_draft`): a reply the user started (not a background AI
    /// job's `drf_ai_` draft) drops the Auto Drafts of the conversation it answers: the messages of
    /// its account the core says it answers (`Drafts` with `answers`).
    public func clearAutoDraftsAnsweredBy(drafts draftIDs: [DraftID]) throws {
        guard !draftIDs.isEmpty else { return }
        let answered = try coreReads().drafts(.init(ids: draftIDs.map(\.rawValue), answers: true))
            .flatMap { $0.answeredMessageIDs ?? [] }
        guard !answered.isEmpty else { return }
        try databasePool.write { database in
            for chunk in Self.chunks(answered) {
                try database.execute(
                    sql: "DELETE FROM auto_drafts WHERE message_id IN (\(chunk.map { _ in "?" }.joined(separator: ", ")))",
                    arguments: StatementArguments(chunk)
                )
            }
        }
    }

    /// `draftDeleted`: what the drafts key cascaded before v109: the jobs' produced-draft rows of a
    /// draft that is gone (the core says which are still stored).
    public func clearSwiftRows(ofDeletedDrafts draftIDs: [DraftID]) throws {
        guard !draftIDs.isEmpty else { return }
        let stored = Set(try coreReads().drafts(.init(ids: draftIDs.map(\.rawValue))).map(\.id))
        let gone = draftIDs.map(\.rawValue).filter { !stored.contains($0) }
        guard !gone.isEmpty else { return }
        try databasePool.write { database in
            for id in gone {
                try database.execute(sql: "DELETE FROM durable_job_produced_drafts WHERE draft_id = ?", arguments: [id])
            }
        }
    }

    /// `threadsGainedMessage` (messages inserted): a message that comes back with a Smart Inbox classification in
    /// `smart_inbox_classification_cache` gets it again (category, priority, requires-action, confidence), with no AI
    /// call. The cache outlives the core's messages: after a store reset (a schema bump, Reset Mail Storage) or a
    /// resync the messages return with only the rules' category, and since their fingerprints still match the cache an
    /// incremental run would skip them, leaving them unclassified until a paid rerun. A message id names the same
    /// message (the account and its Message-ID, or its mailbox copy), and a removed message's cache row goes with it
    /// (`clearSwiftRows(ofRemoved:)`), so a cache row for an inserted id is that message's own classification.
    public func restoreCachedSmartInboxClassifications(of messageIDs: [MessageID]) throws {
        guard !messageIDs.isEmpty else { return }
        let cached = try databasePool.read { database -> [Row] in
            guard try database.tableExists("smart_inbox_classification_cache") else { return [] }
            var rows: [Row] = []
            for chunk in Self.chunks(messageIDs.map(\.rawValue)) {
                rows += try Row.fetchAll(
                    database,
                    sql: """
                        SELECT message_id, category, priority, requires_action, confidence
                        FROM smart_inbox_classification_cache
                        WHERE message_id IN (\(chunk.map { _ in "?" }.joined(separator: ", ")))
                        """,
                    arguments: StatementArguments(chunk)
                )
            }
            return rows
        }
        guard !cached.isEmpty else { return }
        if let coreMailWriter {
            // One transaction (and one change row) per replayed batch, not one per message.
            let items = cached.map { row in
                CoreAPIV1.ClassificationItem(
                    messageID: row["message_id"], category: row["category"], priority: row["priority"] as String,
                    requiresAction: row["requires_action"] as Bool, confidence: row["confidence"] as Double?
                )
            }
            for start in stride(from: 0, to: items.count, by: CoreAPIV1.setClassificationsItemsMaxItems) {
                try coreMailWriter.setClassifications(Array(items[start ..< min(start + CoreAPIV1.setClassificationsItemsMaxItems, items.count)]))
            }
        } else {
            #if DEBUG
            try requireSwiftCoreTableWrites()
            try databasePool.write { database in
                for row in cached {
                    try database.execute(
                        sql: """
                            UPDATE messages SET smart_category = ?, smart_priority = ?, smart_requires_action = ?,
                                smart_confidence = ? WHERE id = ?
                            """,
                        arguments: [row["category"] as String, row["priority"] as String, row["requires_action"] as Bool,
                                    row["confidence"] as Double?, row["message_id"] as String]
                    )
                }
            }
            #else
            return // a store without the core's writer restores nothing; the replay goes on
            #endif
        }
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    /// `removed`: what `ON DELETE CASCADE` did for a message row that is gone. The rows of
    /// `messageKeyedSwiftTables` for those of `messageIDs` the store no longer holds go too; a
    /// message that only lost one of its copies keeps them.
    public func clearSwiftRows(ofRemoved messageIDs: [MessageID]) throws {
        guard !messageIDs.isEmpty else { return }
        let stored = Set(try Self.messageFacts(messageIDs.map(\.rawValue), reads: coreReads()).keys)
        var gone: [String] = []
        for id in messageIDs.map(\.rawValue) where !stored.contains(id) && !gone.contains(id) { gone.append(id) }
        guard !gone.isEmpty else { return }
        try databasePool.write { database in
            let existing = try Set(String.fetchAll(database, sql: "SELECT name FROM sqlite_master WHERE type = 'table'"))
            for chunk in Self.chunks(gone) {
                let goneList = chunk.map { _ in "?" }.joined(separator: ", ")
                for table in Self.messageKeyedSwiftTables where existing.contains(table) {
                    try database.execute(
                        sql: "DELETE FROM \(table) WHERE message_id IN (\(goneList))", arguments: StatementArguments(chunk)
                    )
                }
            }
        }
    }

    private static func chunks(_ values: [String], size: Int = 400) -> [[String]] {
        stride(from: 0, to: values.count, by: size).map { Array(values[$0 ..< min($0 + size, values.count)]) }
    }
}
