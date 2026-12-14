import Foundation
import GRDB
import PlainpostCore
@testable import PlainpostDB

/// The suggestion tests' corpus (from the Swift service's tests, which P5-S2b deleted): search documents written
/// straight into a test store's core file, searched through the core (`CoreMailSearchService` on the store's reader
/// core), with a fixed clock and snippet nonce.
struct Task5SearchDocument {
    let id: String
    var threadID: String? = nil
    var accountID = "a1"
    var mailboxIDs = "mb-inbox"
    var mailboxNames = "Inbox"
    var senderEmail = "sender@example.com"
    var senderDisplayName: String? = "Sender"
    var to = "recipient@example.com"
    var cc = ""
    var bcc = ""
    var subject = ""
    var preview = ""
    var body = ""
    var sortDate: Double = 0
    var isSeen = true
    var hasAttachments = false
    var hasDocuments = false
}

final class Task5SearchFixture: @unchecked Sendable {
    let directory: URL
    let store: SQLiteMailStore
    let service: CoreMailSearchService

    init() throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-task5-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
        service = CoreMailSearchService(
            store: store,
            now: { Date(timeIntervalSince1970: 2_000_000_000) },
            timeZone: { TimeZone(identifier: "UTC")! },
            snippetMarkerNonce: { "task5" }
        )
    }

    deinit {
        try? FileManager.default.removeItem(at: directory)
    }

    func insertProjection(_ documents: [Task5SearchDocument]) throws {
        try store.databasePool.write { database in
            for document in documents {
                try database.execute(
                    sql: """
                        INSERT INTO mail_search_documents (
                            message_id, thread_id, account_id, sent_at, sort_date,
                            sender, sender_email, sender_display_name, to_value, cc_value, bcc_value,
                            subject, preview, body_text, filenames, identifiers, labels,
                            mailbox_ids, mailbox_names, is_seen, is_flagged, is_delegated, is_deleted,
                            is_trash, is_inbox, is_sent, has_attachments, has_documents
                        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', '', ?, ?, ?, 0, 0, 0, 0, 1, 0, ?, ?)
                        """,
                    arguments: [
                        document.id, document.threadID, document.accountID,
                        document.sortDate, document.sortDate,
                        [document.senderDisplayName, document.senderEmail].compactMap { $0 }.joined(separator: " "),
                        document.senderEmail, document.senderDisplayName,
                        document.to, document.cc, document.bcc,
                        document.subject, document.preview, document.body,
                        document.mailboxIDs, document.mailboxNames, document.isSeen,
                        document.hasAttachments, document.hasDocuments,
                    ]
                )
            }
        }
    }
}
