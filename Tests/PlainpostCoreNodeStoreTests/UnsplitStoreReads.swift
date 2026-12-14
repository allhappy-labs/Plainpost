import Foundation
import GRDB
@testable import PlainpostCore
@testable import PlainpostDB

/// Reads of an unsplit store's own app-DB mail tables (`coreStore: .none`), the tables these tests seed and
/// `CoreTransplant` copies the core's rows back into. Since P5-r1 the store's message reads go to its core, and
/// an unsplit store has none (phase 5 plan, decision 5: they throw `noCoreReader`). Counts the core computes
/// (`FolderUnreadCounts`) are read through `CoreTransplant.reads` instead, so the core's own logic is what's checked.
extension SQLiteMailStore {
    func unsplitMessages() throws -> [MessageSummary] {
        try databasePool.read { database in
            try Row.fetchAll(database, sql: """
                SELECT id, thread_id, from_email, from_display_name, subject, preview,
                    \(SQLiteMailStore.messageBodyColumnsSQL(database)),
                    smart_category, labels_json, is_seen, is_flagged, mailbox_path, is_deleted, sent_at, rfc_message_id,
                    in_reply_to, references_json, reply_to_email, to_emails, cc_emails, bcc_emails, list_unsubscribe_json
                FROM messages ORDER BY id
                """).map(decodeMessage)
        }
    }

    func unsplitMessage(id: MessageID) throws -> MessageSummary? {
        try unsplitMessages().first { $0.id == id }
    }

    func unsplitMailboxPaths(accountID: AccountID) throws -> [String] {
        try databasePool.read { database in
            try String.fetchAll(database, sql: "SELECT path FROM mailboxes WHERE account_id = ? ORDER BY id",
                                arguments: [accountID.rawValue])
        }
    }

    func unsplitAttachmentPayloads(messageID: MessageID) throws -> [Data] {
        try databasePool.read { database in
            try Data.fetchAll(database, sql: """
                SELECT payload FROM incoming_message_attachments WHERE message_id = ? ORDER BY ordinal, part_path
                """, arguments: [messageID.rawValue])
        }
    }
}
