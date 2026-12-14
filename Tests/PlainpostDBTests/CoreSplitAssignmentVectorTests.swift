import Foundation
import GRDB
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB

/// Protocol/smart-inbox-rules-v1's split-assignment-v1.json through the core (plan decision 15, P5-T2a): the Swift
/// reader of the split plan now that the core owns it, on macOS and the iOS simulator. Each case is stored as the app
/// stores it: the splits' payloads in `inbox_splits` exactly as the fixture spells them (so one this build can't
/// read is left out by `triageContext()`, the host's half of "an unreadable split is absent"), the sender overrides,
/// the account, and the message in the core file (with its labels, a written-in reply, and an unseen reminder return
/// as the case says). The store then asks its reader core: `SplitAssignments` for the message's split and whether
/// Important shows it, `SplitCounts` for the tabs in order (and All's count after them). Go reads the same file over the plan and over the store's
/// SQL (core/policy/triage, core/store/sqlite).
final class CoreSplitAssignmentVectorTests: XCTestCase {
    private static let family = "smart-inbox-rules-v1"
    private static let file = "split-assignment-v1.json"

    private struct Override: Decodable {
        let address: String
        let target: String
    }

    private struct Message: Decodable {
        let sender: String
        let to: [String]
        let cc: [String]
        let subject: String
        let category: String
        let labelIDs: [String]
        let writtenIn: Bool
        let returnedReminder: Bool
    }

    private struct Input: Decodable {
        let splits: [ProtocolJSON]
        let overrides: [Override]
        let message: Message
    }

    func testVectorSmartInboxSplitAssignmentThroughTheCore() throws {
        var unreadable = 0
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: Self.file) { vector in
            // A stored split is a validated `inbox_split.v1` record since P6-u3 (decision 14): a case whose split only
            // an unvalidated payload could hold has nothing to store (the inline context's readers still run it:
            // CoreSmartInboxRulesVectorTests and the Go core).
            if Self.notStorable.contains(vector.id) { return }
            let input = try vector.decodeInput(Input.self)
            let store = try makeStore()
            try seed(input, in: store)
            // The app DB's splits reach the core by the one-time import (P6-u3): one this build can't read is left out.
            unreadable += input.splits.count - (try store.inboxSplits()).count
            let assignment = try XCTUnwrap(
                store.inboxSplitAssignmentDetails(messageIDs: [MessageID("m")])[MessageID("m")], vector.id
            )
            guard case .splitCountsResult(let counts) = try store.coreReads().call(.splitCounts(.init(
                accounts: .init(all: true, ids: []), triage: store.coreTriageContext()
            ))) else { throw CoreReadClient.ReadError.unexpectedResult }
            // The plan's tabs: SplitCounts answers the All tab's count after them, which isn't a plan tab.
            XCTAssertEqual(counts.counts.last?.splitID, "all", vector.id)
            try SwiftCapturedVectors.check(.object([
                "tabs": .array(counts.counts.dropLast().map { .string($0.splitID) }),
                "assignment": .string(assignment.split.rawValue),
                "shownInImportant": .bool(assignment.shownInImportant),
            ]), vector, family: Self.family, file: Self.file)
        }
        XCTAssertGreaterThan(result.ran, 30)
        XCTAssertGreaterThan(unreadable, 0, "a case's unreadable split was left out by the host")
    }

    /// The cases an app-DB payload could hold and a record can't (an empty filter).
    static let notStorable: Set<String> = ["assign-empty-filter"]

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("split-vectors")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    private func seed(_ input: Input, in store: SQLiteMailStore) throws {
        let message = input.message
        try store.seedTestAccount("acc", displayName: "Me", email: "me@example.test")
        try store.databasePool.write { database in
            try database.execute(sql: "DELETE FROM inbox_splits")
            for split in input.splits {
                guard case .object(var members) = split, case .string(let id)? = members["id"] else {
                    throw ProtocolVectorError.failed(caseID: "", underlying: "a split without an id")
                }
                let position: Double
                switch members["position"] {
                case .integer(let value)?: position = Double(value)
                case .number(let value)?: position = value
                default: position = 0
                }
                // Stored as the app writes a payload (with its update time), as the fixture spells the rest.
                members["updatedAt"] = .number(0)
                try database.execute(
                    sql: "INSERT INTO inbox_splits(id, payload_json, position, updated_at) VALUES (?, ?, ?, 0)",
                    arguments: [id, String(decoding: try ProtocolJSON.object(members).data(), as: UTF8.self), position]
                )
            }
            for (index, override) in input.overrides.enumerated() {
                try database.execute(
                    sql: "INSERT INTO sender_split_overrides(address, record_id, target_split_id, updated_at) VALUES (?, ?, ?, 0)",
                    arguments: [EmailAddress.normalized(override.address), "s_\(index)", override.target]
                )
            }
            try database.execute(
                sql: """
                    INSERT INTO messages(id, account_id, thread_id, rfc_message_id, from_email, subject, preview,
                        smart_category, is_seen, is_deleted, sent_at, to_emails, cc_emails, mailbox_path)
                    VALUES ('m', 'acc', 't1', '<m@x.test>', ?, ?, '', ?, 0, 0, 10, ?, ?, 'INBOX')
                    """,
                arguments: [
                    message.sender, message.subject, message.category, message.to.joined(separator: "\n"),
                    message.cc.joined(separator: "\n"),
                ]
            )
            try database.execute(sql: """
                INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id)
                VALUES ('acc', 'INBOX', 1, 1, 'm')
                """)
            for label in message.labelIDs {
                try database.execute(
                    sql: """
                        INSERT OR IGNORE INTO mail_labels(id, title, normalized_title, smart_inbox_enabled, created_at, updated_at)
                        VALUES (?, ?, ?, 1, 0, 0)
                        """,
                    arguments: [label, label, label]
                )
                try database.execute(
                    sql: "INSERT INTO message_label_assignments(message_id, label_id, source_kind, created_at) VALUES ('m', ?, 'smartInbox', 0)",
                    arguments: [label]
                )
            }
            if message.writtenIn {
                // An earlier reply from the account's own address in the same thread, outside the Inbox.
                try database.execute(sql: """
                    INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                        is_seen, is_deleted, sent_at, to_emails, cc_emails, mailbox_path)
                    VALUES ('own', 'acc', 't1', 'me@example.test', 'Re', '', 'personal', 1, 0, 5, '', '', 'Sent');
                    INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id)
                    VALUES ('acc', 'Sent', 1, 2, 'own');
                    """)
            }
        }
        if message.returnedReminder {
            try store.applyReminderReturn(ReminderReturn(
                jobID: "j1", mailboxID: "", threadID: "", rfcMessageIDs: ["<m@x.test>"], subject: "", sender: "",
                returnedAt: Date(timeIntervalSince1970: 20)
            ), accountID: AccountID("acc"))
        }
    }
}
