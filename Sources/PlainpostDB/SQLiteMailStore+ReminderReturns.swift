import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

/// Returned reminders: the Node's `reminder_return.v1` and every device's `reminder_seen.v1`. A conversation with a
/// listed live Inbox message and no seen time sits on top of Important. The returns are the core's definitions
/// (phase 6 plan, decision 14; P6-u3: `core_reminder_returns`, written with `DefinitionWrite`, synced by the core);
/// what they name in the mail is the core's to read too (`ReminderReturnMessages`, `ReminderChips`,
/// `ConversationFacts`). The app DB's v95 tables were the one-time import's source until v117 dropped them (CR-10).
extension SQLiteMailStore {
    /// How long after a return its Mac alert still means something.
    public static let reminderAlertWindow: TimeInterval = 600

    package func migrateReminderReturns() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v95-reminder-returns", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS reminder_returns (
                    job_id TEXT PRIMARY KEY,
                    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
                    rfc_message_ids_json TEXT NOT NULL,
                    subject TEXT NOT NULL,
                    sender TEXT NOT NULL,
                    returned_at REAL NOT NULL,
                    seen_at REAL,
                    alert_settled INTEGER NOT NULL DEFAULT 0 CHECK (alert_settled IN (0, 1))
                );
                CREATE TABLE IF NOT EXISTS reminder_return_messages (
                    job_id TEXT NOT NULL REFERENCES reminder_returns(job_id) ON DELETE CASCADE,
                    account_id TEXT NOT NULL,
                    rfc_message_id TEXT NOT NULL,
                    PRIMARY KEY (job_id, rfc_message_id)
                );
                CREATE INDEX IF NOT EXISTS reminder_return_messages_account_rfc
                    ON reminder_return_messages (account_id, rfc_message_id);
                CREATE TABLE IF NOT EXISTS reminder_removed_mailboxes (
                    logical_mailbox_id TEXT PRIMARY KEY
                );
                """)
        }
        try migrator.migrate(databasePool)
    }

    // MARK: - Writes

    /// A reminder that came back, in an account here (`PutReminderReturn`). An existing return keeps its seen time
    /// and alert state.
    public func applyReminderReturn(_ value: ReminderReturn, accountID: AccountID) throws {
        try writeDefinitions([.putReminderReturn(.init(
            jobID: value.jobID, accountID: accountID.rawValue, rfcMessageIDs: Array(Set(value.rfcMessageIDs)).sorted(),
            subject: value.subject, sender: value.sender, returnedAt: value.returnedAt.timeIntervalSince1970
        ))])
        MailStoreChangeSignal.post(scope: .mailbox)
    }

    /// The conversation of `messageID` was opened or acted on: every return in it is seen, and
    /// each queues one `reminder_seen.v1` (the core's `MarkReminderReturnSeen`). The job IDs marked; none is the
    /// usual answer, and only reads.
    @discardableResult
    public func markReminderSeen(forMessageID messageID: MessageID, at date: Date) throws -> [String] {
        let lookups = Self.reminderLookups(try storedReminderReturns(), unseenOnly: true)
        guard !lookups.isEmpty else { return [] }
        let found = try reminderMatches(lookups, conversationOf: messageID).values
            .filter(\.inConversation).map(\.key).sorted()
        guard !found.isEmpty else { return [] }
        let changed = try writeDefinitions(found.map {
            .markReminderReturnSeen(.init(jobID: $0, seenAt: date.timeIntervalSince1970))
        })
        let jobs = zip(found, changed).filter(\.1).map(\.0)
        if !jobs.isEmpty { MailStoreChangeSignal.post(scope: .mailbox) }
        return jobs
    }

    /// Returns ready for a Mac alert: unseen, in their window, with their newest live Inbox
    /// message here. One whose message hasn't mirrored yet waits for a later call; one past its
    /// window, or seen, is settled here and never alerts. The rest stay ready until
    /// `settleReminderAlerts`, so a post that failed is tried again.
    public func newReminderReturns(now: Date) throws -> [NewReminderReturn] {
        let waiting = try storedReminderReturns().filter { !$0.alertSettled }
        guard !waiting.isEmpty else { return [] }
        let cutoff = now.timeIntervalSince1970 - Self.reminderAlertWindow
        let done = waiting.filter { $0.seenAt != nil || $0.returnedAt < cutoff }.map(\.jobID)
        try settleReminderAlerts(jobIDs: done)
        let ready = waiting.filter { $0.seenAt == nil && $0.returnedAt >= cutoff }
            .sorted { ($0.returnedAt, $0.jobID) < ($1.returnedAt, $1.jobID) }
        let matches = try reminderMatches(Self.reminderLookups(ready, unseenOnly: false))
        return ready.compactMap { stored in
            guard let message = matches[stored.jobID]?.liveInbox.first else { return nil }
            return NewReminderReturn(
                value: ReminderReturn(
                    jobID: stored.jobID, mailboxID: "", threadID: "", rfcMessageIDs: stored.rfcMessageIDs,
                    subject: stored.subject, sender: stored.sender,
                    returnedAt: Date(timeIntervalSince1970: stored.returnedAt)
                ),
                accountID: AccountID(stored.accountID), messageID: MessageID(message.messageID),
                senderAddress: message.fromEmail
            )
        }
    }

    /// These returns' alerts are done with: posted, or never to be (`SettleReminderAlerts`).
    public func settleReminderAlerts(jobIDs: [String]) throws {
        guard !jobIDs.isEmpty else { return }
        let size = CoreAPIV1.settleReminderAlertsJobIDsMaxItems
        try writeDefinitions(stride(from: 0, to: jobIDs.count, by: size).map {
            .settleReminderAlerts(.init(jobIDs: Array(jobIDs[$0..<min($0 + size, jobIDs.count)])))
        })
    }

    /// The core's stored returns, by job ID.
    func storedReminderReturns() throws -> [CoreAPIV1.StoredReminderReturn] {
        try definitions([.reminderReturns]).reminderReturns ?? []
    }

    /// Whether any return is unseen: the lists show the reminder chip only then.
    public func hasUnseenReminderReturns() throws -> Bool {
        try storedReminderReturns().contains { $0.seenAt == nil }
    }

    // MARK: - Reads

    /// Live Inbox messages a return names, unseen.
    public func returnedReminderMessageIDs(accountID: AccountID?) throws -> Set<MessageID> {
        let lookups = Self.reminderLookups(try storedReminderReturns(), unseenOnly: true)
            .filter { accountID == nil || $0.accountID == accountID?.rawValue }
        return Set(try reminderMatches(lookups).values.flatMap { $0.liveInbox.map { MessageID($0.messageID) } })
    }

    /// The conversation `m` belongs to, as the list groups rows.
    static let conversationKeySQL = """
        CASE
            WHEN m.thread_id IS NULL THEN 'message_' || m.id
            WHEN m.thread_id LIKE 'thr_uid_%'
                THEN 'legacy_subject_' || plainpost_normalized_subject(m.subject)
            ELSE m.thread_id
        END
        """

    /// `messageID`'s conversation key; nil for a message not stored here.
    public func conversationKey(forMessageID messageID: MessageID) throws -> String? {
        try conversationFacts(messageID, accounts: []).conversationKey
    }

    /// Whether the newest live message of `messageID`'s conversation as the list groups it
    /// (any folder, by sent time) is from the account's own address. Aliases don't count, and an
    /// unsent draft isn't a message.
    public func newestLiveMessageIsFromAccount(_ messageID: MessageID) throws -> Bool {
        let accounts = try registryAccounts().map { CoreAPIV1.TriageAccount(accountID: $0.accountID, address: $0.email) }
        return try conversationFacts(messageID, accounts: accounts).newestLiveFromAccount
    }

    private func conversationFacts(
        _ messageID: MessageID, accounts: [CoreAPIV1.TriageAccount]
    ) throws -> CoreAPIV1.ConversationFactsResult {
        guard case .conversationFactsResult(let result) = try coreReads().call(.conversationFacts(.init(
            messageID: messageID.rawValue, accounts: accounts
        ))) else { throw CoreReadClient.ReadError.unexpectedResult }
        return result
    }

    /// Whether `messageID`'s conversation has an unseen return naming one of its live Inbox messages.
    public func isReturnedReminder(_ messageID: MessageID) throws -> Bool {
        try reminderChips([messageID])[messageID] != nil
    }

    /// `ReminderChips` for these messages; empty, without asking the core, when no return is unseen.
    private func reminderChips(_ ids: [MessageID]) throws -> [MessageID: Date] {
        guard !ids.isEmpty else { return [:] }
        guard try hasUnseenReminderReturns() else { return [:] }
        let context = try reminderChipContext()
        let client = try coreReads()
        var times: [MessageID: Date] = [:]
        let raw = ids.map(\.rawValue)
        for start in stride(from: 0, to: raw.count, by: CoreAPIV1.reminderChipsMessageIDsMaxItems) {
            let chunk = Array(raw[start..<min(start + CoreAPIV1.reminderChipsMessageIDsMaxItems, raw.count)])
            guard case .reminderChipsResult(let result) = try client.call(.reminderChips(.init(
                messageIDs: chunk, triage: context
            ))) else { throw CoreReadClient.ReadError.unexpectedResult }
            for chip in result.chips {
                times[MessageID(chip.messageID)] = Date(timeIntervalSince1970: chip.returnedAt)
            }
        }
        return times
    }

    // MARK: - Lookups (the core's, P5-T2a)

    /// The core's stored returns as its lookups take them: each job's account and Message-IDs, unseen only when
    /// `unseenOnly`.
    static func reminderLookups(
        _ returns: [CoreAPIV1.StoredReminderReturn], unseenOnly: Bool
    ) -> [CoreAPIV1.ReminderReturnLookup] {
        returns.filter { !unseenOnly || $0.seenAt == nil }.compactMap { stored in
            let ids = Array(Set(stored.rfcMessageIDs)).sorted()
            return ids.isEmpty ? nil : .init(key: stored.jobID, accountID: stored.accountID, rfcMessageIDs: ids)
        }
    }

    /// `ReminderReturnMessages` for these returns, in bounded batches, by job ID.
    private func reminderMatches(
        _ lookups: [CoreAPIV1.ReminderReturnLookup], conversationOf messageID: MessageID? = nil
    ) throws -> [String: CoreAPIV1.ReminderReturnMatch] {
        guard !lookups.isEmpty else { return [:] }
        let client = try coreReads()
        var matches: [String: CoreAPIV1.ReminderReturnMatch] = [:]
        for start in stride(from: 0, to: lookups.count, by: CoreAPIV1.reminderReturnMessagesReturnsMaxItems) {
            let batch = Array(lookups[start..<min(start + CoreAPIV1.reminderReturnMessagesReturnsMaxItems, lookups.count)])
            guard case .reminderReturnMessagesResult(let result) = try client.call(.reminderReturnMessages(.init(
                returns: batch, conversationOf: messageID?.rawValue
            ))) else { throw CoreReadClient.ReadError.unexpectedResult }
            for match in result.returns { matches[match.key] = match }
        }
        return matches
    }
}
