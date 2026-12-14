import Foundation

/// The search benchmark's synthetic dataset (P5-S2b moved it here from `Sources/PlainpostSearchBenchmark`): one model
/// and its SQL, shared by the benchmark (`PlainpostSearchBenchmark`, G1) and the timing test (`CoreSearchTimingTests`,
/// G2), so both time the same mail. The SQL fills the core's file (`core-mail.sqlite`): the pinned baseline's copy
/// (P5-0, decision 17) is the same but for the app DB's `accounts` insert, which the core has no table for and
/// search never read. Rows go straight into the file over a plain SQLite connection, outside the core: a developer
/// tool's dataset, never an app's mail (the write boundary scans neither this target nor its callers' SQL).
public enum MailSearchBenchmarkDatasetCoverage: String, Codable, CaseIterable, Hashable, Sendable {
    case attachments
    case mailStates
    case commonAndRareTerms
    case dateDistribution
    case multiMessageThreads
}

public struct MailSearchBenchmarkDatasetSample: Equatable, Sendable {
    public let index: Int
    public let threadIndex: Int
    public let accountIndex: Int
    public let subject: String
    public let body: String
    public let attachmentFilename: String?
    public let labels: [String]
    public let mailboxPath: String
    public let sentAt: TimeInterval
    public let messageIdentifier: String
}

public struct MailSearchBenchmarkDataset: Sendable {
    public static let supportedMessageCounts = [10_000, 50_000, 100_000]
    public static let fixedAnchor = Date(timeIntervalSince1970: 1_767_225_600) // 2026-01-01 UTC

    public let messageCount: Int
    public let seed: UInt64
    public let threadCount: Int
    public let accounts: [String]
    public let mailboxes: [String]
    public let coverage: Set<MailSearchBenchmarkDatasetCoverage>

    public init(messageCount: Int) {
        self.messageCount = messageCount
        seed = 0x4550_4953_5459_4E22 ^ UInt64(messageCount)
        threadCount = (messageCount + 4) / 5
        accounts = ["account-0", "account-1"]
        mailboxes = accounts.flatMap { account in
            ["\(account)-inbox", "\(account)-sent", "\(account)-archive", "\(account)-trash"]
        }
        coverage = Set(MailSearchBenchmarkDatasetCoverage.allCases)
    }

    public func sample(at index: Int) -> MailSearchBenchmarkDatasetSample {
        precondition(index >= 0 && index < messageCount)
        let rare = index % 997 == 0
        let mailboxPath: String
        switch index % 20 {
        case 0: mailboxPath = "Trash"
        case 1 ... 4: mailboxPath = "Sent"
        case 5 ... 8: mailboxPath = "Archive"
        default: mailboxPath = "INBOX"
        }
        let labels: [String]
        if index % 17 == 0 {
            labels = ["flagged"]
        } else if index % 29 == 0 {
            labels = ["delegated"]
        } else {
            labels = []
        }
        return MailSearchBenchmarkDatasetSample(
            index: index,
            threadIndex: index / 5,
            accountIndex: index % accounts.count,
            subject: rare
                ? "Nebula rare\(String(format: "%08d", index)) quarterly project"
                : (index % 10 == 0 ? "Quarterly project update" : "Team schedule discussion"),
            body: rare
                ? "Deterministic rare token rare\(String(format: "%08d", index)) in the project archive."
                : (index % 10 == 0
                    ? "Common project notes, milestones, budget, participants, and a deterministic message body."
                    : "Common local mail notes, schedule, participants, and a deterministic message body."),
            attachmentFilename: index % 11 == 0
                ? (index % 22 == 0 ? "forecast-\(index).pdf" : "notes-\(index).txt")
                : nil,
            labels: labels,
            mailboxPath: mailboxPath,
            sentAt: Self.fixedAnchor.timeIntervalSince1970 - Double(index * 600),
            messageIdentifier: "<benchmark-\(String(seed, radix: 16))-\(String(format: "%08d", index))@example.com>"
        )
    }

    /// The benchmark's workloads (`paged_message` is two pages of 25 on `message_common`'s query), as the pinned
    /// baseline timed them.
    public static let workloads: [(name: String, query: String, conversations: Bool)] = [
        ("structured", "is:unread in:inbox", false),
        ("message_common", "project", false),
        ("message_rare", "rare00000000", false),
        ("message_phrase", "\"quarterly project\"", false),
        ("message_fielded", "from:sender017@example.com project", false),
        ("conversation_common", "project", true),
    ]

    /// The dataset as SQL for an empty core file the writer core made.
    public var coreFileSQL: String {
        let messageCount = messageCount
        let threadCount = threadCount
        let anchor = Self.fixedAnchor.timeIntervalSince1970
        let seedHex = String(seed, radix: 16)
        // The script writes each message's bodies in its row, as the generator always did, and moves them to
        // message_bodies at the end (core schema 25, ST-8): the two columns exist only while it runs.
        return """
        ALTER TABLE messages ADD COLUMN body_text TEXT NOT NULL DEFAULT '';
        ALTER TABLE messages ADD COLUMN body_html TEXT;

        INSERT INTO mailboxes(id, account_id, name, path, special_use) VALUES
            ('account-0-inbox', 'account-0', 'Inbox', 'INBOX', '\\Inbox'),
            ('account-0-sent', 'account-0', 'Sent', 'Sent', '\\Sent'),
            ('account-0-archive', 'account-0', 'Archive', 'Archive', '\\Archive'),
            ('account-0-trash', 'account-0', 'Trash', 'Trash', '\\Trash'),
            ('account-1-inbox', 'account-1', 'Inbox', 'INBOX', '\\Inbox'),
            ('account-1-sent', 'account-1', 'Sent', 'Sent', '\\Sent'),
            ('account-1-archive', 'account-1', 'Archive', 'Archive', '\\Archive'),
            ('account-1-trash', 'account-1', 'Trash', 'Trash', '\\Trash');

        WITH RECURSIVE generated(value) AS (
            SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < \(threadCount)
        )
        INSERT INTO threads(id, account_id, subject_normalized, participant_emails)
        SELECT
            printf('thread-%08d', value),
            printf('account-%d', value % 2),
            printf('benchmark project thread %08d', value),
            printf('sender%03d@example.com\\nperson%03d@example.com', value % 211, value % 97)
        FROM generated;

        WITH RECURSIVE generated(value) AS (
            SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < \(messageCount)
        )
        INSERT INTO messages (
            id, account_id, thread_id, from_email, from_display_name, subject, preview,
            body_text, body_html, smart_category, labels_json, is_seen, mailbox_path,
            is_deleted, sent_at, rfc_message_id, in_reply_to, references_json,
            reply_to_email, to_emails, cc_emails
        )
        SELECT
            printf('message-%08d', value),
            printf('account-%d', value % 2),
            printf('thread-%08d', value / 5),
            printf('sender%03d@example.com', value % 211),
            printf('Sender %03d', value % 211),
            CASE
                WHEN value % 997 = 0 THEN printf('Nebula rare%08d quarterly project', value)
                WHEN value % 10 = 0 THEN 'Quarterly project update'
                ELSE 'Team schedule discussion'
            END,
            printf('Project preview %08d with deterministic milestones and budget.', value),
            CASE
                WHEN value % 997 = 0 THEN printf('Deterministic rare token rare%08d in the project archive.', value)
                WHEN value % 10 = 0
                    THEN 'Common project notes, milestones, budget, participants, and a deterministic message body.'
                ELSE 'Common local mail notes, schedule, participants, and a deterministic message body.'
            END,
            CASE WHEN value % 13 = 0
                 THEN printf('<p>Project HTML body %08d with a quarterly milestone.</p>', value)
                 ELSE NULL END,
            CASE value % 4 WHEN 0 THEN 'personal' WHEN 1 THEN 'work' WHEN 2 THEN 'newsletter' ELSE 'transaction' END,
            CASE WHEN value % 17 = 0 THEN '["flagged"]'
                 WHEN value % 29 = 0 THEN '["delegated"]' ELSE '[]' END,
            CASE WHEN value % 3 = 0 THEN 0 ELSE 1 END,
            CASE WHEN value % 20 = 0 THEN 'Trash'
                 WHEN value % 20 BETWEEN 1 AND 4 THEN 'Sent'
                 WHEN value % 20 BETWEEN 5 AND 8 THEN 'Archive' ELSE 'INBOX' END,
            0,
            \(anchor) - value * 600,
            printf('<benchmark-\(seedHex)-%08d@example.com>', value),
            CASE WHEN value % 5 = 0 THEN NULL ELSE printf('<benchmark-\(seedHex)-%08d@example.com>', value - 1) END,
            '[]',
            NULL,
            printf('person%03d@example.com', value % 97),
            CASE WHEN value % 7 = 0 THEN printf('copy%03d@example.com', value % 43) ELSE '' END
        FROM generated;

        WITH RECURSIVE generated(value) AS (
            SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < \(messageCount)
        )
        INSERT INTO mailbox_messages (
            account_id, mailbox_path, uid_validity, uid, message_id,
            flags, mod_sequence, internal_date, byte_size
        )
        SELECT
            printf('account-%d', value % 2),
            CASE WHEN value % 20 = 0 THEN 'Trash'
                 WHEN value % 20 BETWEEN 1 AND 4 THEN 'Sent'
                 WHEN value % 20 BETWEEN 5 AND 8 THEN 'Archive' ELSE 'INBOX' END,
            1,
            value + 1,
            printf('message-%08d', value),
            trim((CASE WHEN value % 3 != 0 THEN '\\Seen ' ELSE '' END) ||
                 (CASE WHEN value % 17 = 0 THEN '\\Flagged' ELSE '' END)),
            value + 1,
            \(anchor) - value * 600,
            512 + (value % 4096)
        FROM generated;

        WITH RECURSIVE generated(value) AS (
            SELECT 0 UNION ALL SELECT value + 1 FROM generated WHERE value + 1 < \(messageCount)
        )
        INSERT INTO mail_search_documents (
            message_id, thread_id, account_id, sent_at, sort_date,
            sender, sender_email, sender_display_name, to_value, cc_value, bcc_value,
            subject, preview, body_text, filenames, identifiers, labels,
            mailbox_ids, mailbox_names, is_seen, is_flagged, is_delegated, is_deleted,
            is_trash, is_inbox, is_sent, has_attachments, has_documents
        )
        SELECT
            m.id, m.thread_id, m.account_id, m.sent_at, m.sent_at,
            trim(m.from_display_name || ' ' || m.from_email), m.from_email, m.from_display_name,
            m.to_emails, m.cc_emails, '', m.subject, m.preview, m.body_text,
            CASE WHEN value % 11 = 0
                 THEN CASE WHEN value % 22 = 0 THEN printf('forecast-%d.pdf', value)
                           ELSE printf('notes-%d.txt', value) END
                 ELSE '' END,
            m.rfc_message_id,
            CASE WHEN value % 17 = 0 THEN 'flagged'
                 WHEN value % 29 = 0 THEN 'delegated' ELSE '' END,
            printf('account-%d-%s', value % 2,
                CASE WHEN value % 20 = 0 THEN 'trash'
                     WHEN value % 20 BETWEEN 1 AND 4 THEN 'sent'
                     WHEN value % 20 BETWEEN 5 AND 8 THEN 'archive' ELSE 'inbox' END),
            CASE WHEN value % 20 = 0 THEN 'Trash'
                 WHEN value % 20 BETWEEN 1 AND 4 THEN 'Sent'
                 WHEN value % 20 BETWEEN 5 AND 8 THEN 'Archive' ELSE 'Inbox' END,
            m.is_seen,
            CASE WHEN value % 17 = 0 THEN 1 ELSE 0 END,
            CASE WHEN value % 29 = 0 THEN 1 ELSE 0 END,
            0,
            CASE WHEN value % 20 = 0 THEN 1 ELSE 0 END,
            CASE WHEN value % 20 >= 9 THEN 1 ELSE 0 END,
            CASE WHEN value % 20 BETWEEN 1 AND 4 THEN 1 ELSE 0 END,
            CASE WHEN value % 11 = 0 THEN 1 ELSE 0 END,
            CASE WHEN value % 22 = 0 THEN 1 ELSE 0 END
        FROM generated
        JOIN messages m ON m.id = printf('message-%08d', value);

        INSERT INTO message_bodies (message_id, body_text, body_html)
        SELECT id, body_text, body_html FROM messages WHERE body_text <> '' OR body_html IS NOT NULL;
        ALTER TABLE messages DROP COLUMN body_html;
        ALTER TABLE messages DROP COLUMN body_text;

        PRAGMA optimize;
        """
    }

    /// One row checking a loaded file: its counts and whether each coverage the dataset promises is there
    /// (`messages`, `threads`, `mailboxes`, `projections`, `fts_rows`, then a 0/1 column per coverage case).
    public static let checkSQL = """
        SELECT
            (SELECT count(*) FROM messages) AS messages,
            (SELECT count(*) FROM threads) AS threads,
            (SELECT count(*) FROM mailboxes) AS mailboxes,
            (SELECT count(DISTINCT account_id) FROM messages) AS accounts,
            (SELECT count(*) FROM mail_search_documents) AS projections,
            (SELECT count(*) FROM mail_search_fts) AS fts_rows,
            EXISTS(SELECT 1 FROM mail_search_documents WHERE filenames <> '') AS attachments,
            (EXISTS(
                SELECT 1 FROM mail_search_documents
                WHERE is_seen = 0 OR is_flagged = 1 OR is_delegated = 1
                   OR is_trash = 1 OR is_inbox = 1 OR is_sent = 1
            ) AND EXISTS(SELECT 1 FROM mail_search_documents WHERE is_seen = 1)) AS mailStates,
            (EXISTS(SELECT 1 FROM mail_search_documents WHERE subject LIKE '%project%')
               AND EXISTS(SELECT 1 FROM mail_search_documents WHERE subject NOT LIKE '%project%')
               AND EXISTS(SELECT 1 FROM mail_search_documents WHERE subject LIKE 'Nebula rare%')) AS commonAndRareTerms,
            (SELECT min(sent_at) < max(sent_at) FROM mail_search_documents) AS dateDistribution,
            EXISTS(SELECT 1 FROM mail_search_documents GROUP BY thread_id HAVING count(*) > 1) AS multiMessageThreads
        """

    /// A sampled message as stored, for checking the SQL against `sample(at:)`: subject, body, mailbox path, sent
    /// date, Message-ID and filenames of `message-%08d`.
    public static let sampleSQL = """
        SELECT m.subject, (SELECT body_text FROM message_bodies WHERE message_id = m.id) AS body_text,
            m.mailbox_path, m.sent_at, m.rfc_message_id, d.filenames
        FROM messages m
        JOIN mail_search_documents d ON d.message_id = m.id
        WHERE m.id = ?
        """

    public static func messageID(at index: Int) -> String { String(format: "message-%08d", index) }
}
