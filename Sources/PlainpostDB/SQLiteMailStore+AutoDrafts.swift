import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

/// Auto Drafts (v103), local to this device. A saved draft goes away in the same transaction as
/// what makes it stale, through triggers, so every write path counts: new mail and the Node mirror
/// (`messages`), and the composer and agents (`drafts`).
extension SQLiteMailStore {
    /// `auto-draft:<messageID>`, the jobs' idempotency key.
    public static let autoDraftJobKeyPrefix = "auto-draft:"

    package func migrateAutoDrafts() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v103-auto-drafts", foreignKeyChecks: .immediate) { database in
            // The list group key as `MailThreading.listGroupKey` makes it, except a legacy
            // per-UID thread's: that needs an app function, and a trigger on `messages` must work on
            // any connection. Such a draft goes off the card anyway, as it asks about the last message.
            let newKey = """
                CASE
                    WHEN NEW.thread_id IS NULL THEN 'message_' || NEW.id
                    WHEN NEW.thread_id LIKE 'thr_uid_%' THEN NULL
                    ELSE NEW.thread_id
                END
                """
            let dropOlderDrafts = """
                DELETE FROM auto_drafts
                WHERE account_id = NEW.account_id AND thread_key = \(newKey) AND message_id <> NEW.id
                  AND (NEW.sent_at IS NULL OR (SELECT m.sent_at FROM messages m WHERE m.id = auto_drafts.message_id) <= NEW.sent_at);
                """
            try database.execute(sql: """
                CREATE TABLE auto_drafts (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL,
                    thread_key TEXT NOT NULL,
                    replies_json TEXT NOT NULL,
                    provider_id TEXT NOT NULL,
                    model_id TEXT NOT NULL,
                    created_at REAL NOT NULL
                );
                CREATE INDEX auto_drafts_thread ON auto_drafts(account_id, thread_key);
                CREATE TABLE auto_draft_dismissals (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    dismissed_at REAL NOT NULL
                );
                CREATE TABLE auto_draft_attempts (
                    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
                    job_id TEXT NOT NULL,
                    attempted_at REAL NOT NULL
                );
                CREATE TABLE auto_draft_usage (day TEXT PRIMARY KEY, count INTEGER NOT NULL);
                CREATE TRIGGER auto_drafts_newer_message
                AFTER INSERT ON messages WHEN NEW.is_deleted = 0
                BEGIN
                    \(dropOlderDrafts)
                END;
                CREATE TRIGGER auto_drafts_message_rethreaded
                AFTER UPDATE OF thread_id ON messages
                WHEN NEW.is_deleted = 0 AND NEW.thread_id IS NOT OLD.thread_id
                BEGIN
                    \(dropOlderDrafts)
                END;
                CREATE TRIGGER auto_drafts_message_deleted
                AFTER UPDATE OF is_deleted ON messages WHEN NEW.is_deleted = 1
                BEGIN
                    DELETE FROM auto_drafts WHERE message_id = NEW.id;
                END;
                CREATE TRIGGER auto_drafts_user_draft
                AFTER INSERT ON drafts WHEN \(Self.userReplyDraftPredicate(alias: "NEW"))
                BEGIN
                    DELETE FROM auto_drafts WHERE message_id IN (
                        SELECT m.id FROM messages m
                        WHERE m.account_id = NEW.owner_account_id
                          AND (m.thread_id = \(Self.sourceThreadSQL(alias: "NEW")) OR m.rfc_message_id = \(Self.inReplyToSQL(alias: "NEW")))
                    );
                END;
                """)
        }
        try migrator.migrate(databasePool)
    }

    private static func sourceThreadSQL(alias: String) -> String {
        "COALESCE(json_extract(\(alias).payload_json, '$.sourceThreadID.rawValue'), json_extract(\(alias).payload_json, '$.sourceThreadID'))"
    }

    private static func inReplyToSQL(alias: String) -> String {
        "json_extract(\(alias).payload_json, '$.inReplyTo')"
    }

    /// The user's own: a background AI job's draft (`drf_ai_<job>`) isn't an answer they started.
    private static func userReplyDraftPredicate(alias: String) -> String {
        "substr(\(alias).id, 1, 7) <> 'drf_ai_'"
    }

    // MARK: Who gets one

    /// The messages to write an Auto Draft for, newest first: eligible, with no draft and no
    /// earlier attempt. The core narrows to the few that could qualify (P5-r6); the saved drafts and
    /// attempts are this app DB's; `AutoDraftEligibility` decides. A message with nothing readable (HTML
    /// that's only an image) waits for its content to change, so a store change doesn't queue it again.
    public func autoDraftCandidates(now: Date, limit: Int) throws -> [MessageID] {
        let candidates = try coreReads().autoDraftCandidates(since: now.timeIntervalSince1970 - AutoDraftEligibility.window)
        guard !candidates.isEmpty else { return [] }
        let covered: Set<String> = try databasePool.read { database in
            Set(try String.fetchAll(
                database, sql: "SELECT message_id FROM auto_drafts UNION SELECT message_id FROM auto_draft_attempts"
            ))
        }
        var found: [MessageID] = []
        for id in candidates where found.count < limit && !covered.contains(id.rawValue) {
            guard let facts = try autoDraftFacts(messageID: id, now: now), AutoDraftEligibility.isEligible(facts, now: now),
                  let message = try messageSummary(id: id),
                  !message.promptText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { continue }
            found.append(id)
        }
        return found
    }

    /// The conversation as a prompt may send it.
    public func promptConversation(threadKey: String, accountID: AccountID) throws -> [MessageSummary] {
        try conversationMessages(conversationKey: threadKey, accountID: accountID)
            .filter { !isExcludedFromPrompts($0.id) }
    }

    public func isExcludedFromPrompts(_ id: MessageID) -> Bool {
        (try? messageIsInTrashOrSpam(id)) ?? false
    }

    /// Nil when the message is gone or has no account. The core answers the stored facts (P5-r6); the
    /// account's address, the dismissal, the split and the mute rules are this app DB's.
    public func autoDraftFacts(messageID: MessageID, now: Date) throws -> AutoDraftFacts? {
        guard let stored = try coreReads().autoDraftFacts(messageID: messageID), let account = stored.accountID,
              let message = try messageSummary(id: messageID) else { return nil }
        let accountID = AccountID(account)
        let conversation = try conversationMessages(
            conversationKey: MailThreading.listGroupKey(for: message), accountID: accountID
        )
        let muted = try CoreMailRulePolicy(store: self).index(rules: try mailRules(effectiveFor: accountID), lookups: [
            .muteSender(address: message.from.rawValue), .muteThreadMatching(messages: conversation, accountID: accountID),
        ]).answers.contains { $0.ruleID != nil }
        let newest = conversation.max { lhs, rhs in
            (lhs.sentAt ?? .distantPast, lhs.id.rawValue) < (rhs.sentAt ?? .distantPast, rhs.id.rawValue)
        }
        return try databasePool.read { database in
            let accountEmail = try Self.registryAccounts(in: database).first { $0.accountID == account }?.email
            let dismissed = try Bool.fetchOne(
                database, sql: "SELECT EXISTS(SELECT 1 FROM auto_draft_dismissals d WHERE d.message_id = ?)",
                arguments: [messageID.rawValue]
            ) ?? false
            let split = try Self.inboxSplitAssignments(
                messageIDs: [messageID], triage: Self.coreTriageContext(in: database, now: now, timeZone: .current),
                client: coreReads()
            )[messageID]
            return AutoDraftFacts(
                inbox: stored.inInbox, newestInThread: newest?.id == messageID,
                fromSelf: accountEmail.map { Self.equalIgnoringASCIICase(stored.fromEmail, $0) } ?? false,
                splitIsImportant: split?.shownInImportant ?? false, requiresAction: stored.requiresAction,
                hasListUnsubscribe: stored.hasListUnsubscribe, receivedAt: message.sentAt ?? .distantPast,
                hasUserReplyDraft: stored.hasUserReplyDraft, dismissed: dismissed, muted: muted
            )
        }
    }

    /// The message's account column, whichever folder it's in.
    public func autoDraftAccountID(messageID: MessageID) throws -> AccountID? {
        try coreReads().autoDraftFacts(messageID: messageID)?.accountID.map { AccountID($0) }
    }

    /// SQLite's `= … COLLATE NOCASE`: equal once ASCII letters are folded.
    static func equalIgnoringASCIICase(_ lhs: String, _ rhs: String) -> Bool {
        func folded(_ text: String) -> [UInt8] { text.utf8.map { (65...90).contains($0) ? $0 + 32 : $0 } }
        return folded(lhs) == folded(rhs)
    }

    // MARK: Saved drafts

    public func saveAutoDraft(_ draft: AutoDraft) throws {
        let json = String(decoding: try JSONEncoder().encode(draft.replies), as: UTF8.self)
        try databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT OR REPLACE INTO auto_drafts(message_id, account_id, thread_key, replies_json, provider_id, model_id, created_at)
                    VALUES (?, ?, ?, ?, ?, ?, ?)
                    """,
                arguments: [
                    draft.messageID.rawValue, draft.accountID.rawValue, draft.threadKey, json,
                    draft.providerID, draft.modelID, draft.createdAt.timeIntervalSince1970,
                ]
            )
        }
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    public func autoDraft(threadKey: String, accountID: AccountID) throws -> AutoDraft? {
        try databasePool.read { database in
            guard let row = try Row.fetchOne(
                database,
                sql: """
                    SELECT message_id, replies_json, provider_id, model_id, created_at FROM auto_drafts
                    WHERE account_id = ? AND thread_key = ? ORDER BY created_at DESC LIMIT 1
                    """,
                arguments: [accountID.rawValue, threadKey]
            ) else { return nil }
            let json: String = row["replies_json"]
            return AutoDraft(
                messageID: MessageID(row["message_id"] as String), accountID: accountID, threadKey: threadKey,
                replies: try JSONDecoder().decode([AutoDraftReply].self, from: Data(json.utf8)),
                providerID: row["provider_id"], modelID: row["model_id"],
                createdAt: Date(timeIntervalSince1970: row["created_at"])
            )
        }
    }

    /// The message's Auto Draft: the card asks about the conversation's last message, so it can
    /// never offer one written for another. Only while the message is in the Inbox.
    public func autoDraft(messageID: MessageID) throws -> AutoDraft? {
        let found: CoreAPIV1.AutoDraftRow? = try databasePool.read { database in
            try Row.fetchOne(
                database, sql: "SELECT thread_key, account_id FROM auto_drafts WHERE message_id = ?",
                arguments: [messageID.rawValue]
            ).map { .init(messageID: messageID.rawValue, accountID: $0["account_id"], threadKey: $0["thread_key"]) }
        }
        guard let found, try !coreReads().autoDraftMarkers(drafts: [found]).isEmpty else { return nil }
        return try autoDraft(threadKey: found.threadKey, accountID: AccountID(found.accountID))
    }

    /// What rows look themselves up by (`MessageRowModel.threadID ?? id`), for their marker: drafts
    /// of Inbox messages, and of a legacy thread only while its message is still the last.
    public func autoDraftThreadKeys(accountFilter: MailboxAccountFilter) throws -> Set<String> {
        let drafts: [CoreAPIV1.AutoDraftRow] = try databasePool.read { database in
            let filter = accountFilter.sql(column: "account_id")
            return try Row.fetchAll(
                database,
                sql: "SELECT message_id, account_id, thread_key FROM auto_drafts WHERE 1 = 1 \(filter.clause)",
                arguments: StatementArguments(filter.values)
            ).map { .init(messageID: $0["message_id"], accountID: $0["account_id"], threadKey: $0["thread_key"]) }
        }
        let client = try coreReads()
        var keys: Set<String> = []
        for start in stride(from: 0, to: drafts.count, by: CoreAPIV1.autoDraftMarkersDraftsMaxItems) {
            let batch = Array(drafts[start ..< min(start + CoreAPIV1.autoDraftMarkersDraftsMaxItems, drafts.count)])
            keys.formUnion(try client.autoDraftMarkers(drafts: batch).filter { !$0.superseded }.map(\.rowKey))
        }
        return keys
    }

    /// Edit used it: the composer has the text now.
    public func consumeAutoDraft(messageID: MessageID) throws {
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM auto_drafts WHERE message_id = ?", arguments: [messageID.rawValue])
        }
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    public func dismissAutoDraft(messageID: MessageID, now: Date) throws {
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM auto_drafts WHERE message_id = ?", arguments: [messageID.rawValue])
            try database.execute(
                sql: "INSERT OR REPLACE INTO auto_draft_dismissals(message_id, dismissed_at) VALUES (?, ?)",
                arguments: [messageID.rawValue, now.timeIntervalSince1970]
            )
        }
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    /// Auto Drafts or AI went off: what's written goes too.
    public func deleteAllAutoDrafts() throws {
        try databasePool.write { try $0.execute(sql: "DELETE FROM auto_drafts") }
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    // MARK: Attempts and the daily cap

    /// Claims the message for a job, before its provider call. Terminal jobs are pruned within
    /// the hour and the window is 48: this is what stops a later pass paying for the same message.
    /// True for that job (its retry included), false when another job claimed it.
    public func beginAutoDraftAttempt(messageID: MessageID, jobID: String, now: Date) throws -> Bool {
        try databasePool.write { database in
            try database.execute(
                sql: "INSERT OR IGNORE INTO auto_draft_attempts(message_id, job_id, attempted_at) VALUES (?, ?, ?)",
                arguments: [messageID.rawValue, jobID, now.timeIntervalSince1970]
            )
            return try String.fetchOne(
                database, sql: "SELECT job_id FROM auto_draft_attempts WHERE message_id = ?", arguments: [messageID.rawValue]
            ) == jobID
        }
    }

    /// Over the cap: skipped, not deferred to tomorrow.
    public func skipAutoDrafts(messageIDs: [MessageID], now: Date) throws {
        guard !messageIDs.isEmpty else { return }
        try databasePool.write { database in
            for id in messageIDs {
                try database.execute(
                    sql: "INSERT OR IGNORE INTO auto_draft_attempts(message_id, job_id, attempted_at) VALUES (?, '', ?)",
                    arguments: [id.rawValue, now.timeIntervalSince1970]
                )
            }
        }
    }

    /// Counts one provider call; false (and no count) at the cap. Older days are dropped.
    public func consumeAutoDraftBudget(day: String, cap: Int) throws -> Bool {
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM auto_draft_usage WHERE day <> ?", arguments: [day])
            let used = try Int.fetchOne(database, sql: "SELECT count FROM auto_draft_usage WHERE day = ?", arguments: [day]) ?? 0
            guard used < cap else { return false }
            try database.execute(
                sql: """
                    INSERT INTO auto_draft_usage(day, count) VALUES (?, 1)
                    ON CONFLICT(day) DO UPDATE SET count = count + 1
                    """,
                arguments: [day]
            )
            return true
        }
    }

    public func autoDraftUsage(day: String) throws -> Int {
        try databasePool.read { database in
            try Int.fetchOne(database, sql: "SELECT count FROM auto_draft_usage WHERE day = ?", arguments: [day]) ?? 0
        }
    }

    /// The messages whose job hasn't finished.
    public func queuedAutoDraftMessageIDs() throws -> Set<MessageID> {
        try databasePool.read { database in
            Set(try String.fetchAll(
                database,
                sql: "SELECT idempotency_key FROM durable_jobs WHERE idempotency_key LIKE ? AND state IN ('queued', 'paused', 'running')",
                arguments: [Self.autoDraftJobKeyPrefix + "%"]
            ).map { MessageID(String($0.dropFirst(Self.autoDraftJobKeyPrefix.count))) })
        }
    }

    /// Jobs still waiting to make their call, which the cap counts ahead. A running one has made
    /// its call, or counted it: it's in today's usage.
    public func unfinishedAutoDraftJobCount() throws -> Int {
        try databasePool.read { database in
            try Int.fetchOne(
                database,
                sql: "SELECT COUNT(*) FROM durable_jobs WHERE idempotency_key LIKE ? AND state IN ('queued', 'paused')",
                arguments: [Self.autoDraftJobKeyPrefix + "%"]
            ) ?? 0
        }
    }
}
