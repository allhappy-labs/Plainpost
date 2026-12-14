import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

/// Built-in labels and what Auto Done may act on (v102).
final class AutoLabelStoreTests: XCTestCase {
    private let account = AccountID("acc")
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("auto-labels")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccount("acc", displayName: "Me", email: "me@x.example")
        return store
    }

    private func insert(
        _ id: String, thread: String? = "t1", from: String = "promo@x.example", path: String = "INBOX", sentAt: Date? = nil,
        label: String? = "builtin.marketing", in store: SQLiteMailStore
    ) throws {
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category, mailbox_path, sent_at)
                VALUES (?, 'acc', ?, ?, 'S', '', '', 'personal', ?, ?)
                """, arguments: [id, thread, from, path, (sentAt ?? Date().addingTimeInterval(60)).timeIntervalSince1970])
            if let label {
                try database.execute(sql: """
                    INSERT INTO message_label_assignments(message_id, label_id, source_kind, source_id, created_at)
                    VALUES (?, ?, 'smartInbox', '', 0)
                    """, arguments: [id, label])
            }
        }
    }

    /// An account that marks a folder \Trash: that folder is Trash, and its unmarked "Trash" is an ordinary folder.
    /// One that marks none: "Trash" is Trash by name. Junk by special use or path either way (P5-r3 fixed the SQL's
    /// `'\\\\Trash'` literal, which never matched, so a marked Trash was never seen).
    func testTrashOrSpamFollowsTheAccountsMarkedTrash() throws {
        let store = try makeStore()
        try store.seedTestAccount("plain", displayName: "P", email: "p@x.example")
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO mailboxes(id, account_id, name, path, special_use, is_selectable) VALUES
                    ('acc-deleted', 'acc', 'Deleted Messages', 'Deleted Messages', '\\Trash', 1),
                    ('acc-trash', 'acc', 'Trash', 'Trash', NULL, 1),
                    ('acc-junk', 'acc', 'Bulk', 'Bulk', '\\Junk', 1),
                    ('plain-trash', 'plain', 'Trash', 'Trash', NULL, 1)
                """)
        }
        try insert("marked", path: "Deleted Messages", label: nil, in: store)
        try insert("legacy", path: "Trash", label: nil, in: store)
        try insert("junk", path: "Bulk", label: nil, in: store)
        try insert("inbox", path: "INBOX", label: nil, in: store)
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category, mailbox_path)
                VALUES ('plain-trash', 'plain', NULL, 'a@x.example', 'S', '', '', 'personal', 'Trash')
                """)
        }
        XCTAssertTrue(try store.messageIsInTrashOrSpam(MessageID("marked")))
        XCTAssertFalse(try store.messageIsInTrashOrSpam(MessageID("legacy")), "an unmarked Trash beside a marked one is ordinary")
        XCTAssertTrue(try store.messageIsInTrashOrSpam(MessageID("junk")))
        XCTAssertFalse(try store.messageIsInTrashOrSpam(MessageID("inbox")))
        XCTAssertTrue(try store.messageIsInTrashOrSpam(MessageID("plain-trash")), "no marked Trash: the name decides")
        XCTAssertFalse(try store.messageIsInTrashOrSpam(MessageID("missing")))
    }

    private func turnOnAutoDone(_ id: String = "builtin.marketing", in store: SQLiteMailStore) throws {
        try store.setMailLabelAutoDone(id: id, isEnabled: true)
    }

    private func candidates(_ store: SQLiteMailStore) throws -> [String] {
        try store.autoDoneCandidates(limit: 50).map(\.messageID.rawValue).sorted()
    }

    func testV102SeedsFourBuiltIns() throws {
        let store = try makeStore()
        let labels = try store.mailLabels(effectiveFor: nil)
        XCTAssertEqual(labels.map(\.id).sorted(), ["builtin.marketing", "builtin.news", "builtin.pitch", "builtin.social"])
        XCTAssertEqual(labels.map(\.title).sorted(), ["Marketing", "News", "Pitch", "Social"])
        for label in labels {
            XCTAssertTrue(label.isSmartInboxEnabled, label.id)
            XCTAssertFalse(label.autoDone, "nothing leaves the Inbox without a choice")
            XCTAssertEqual(label.scope, .allAccounts)
        }
        XCTAssertEqual(
            try store.mailLabel(id: "builtin.pitch")?.description,
            "Cold outreach from people you don't know: sales pitches, meeting requests, recruiting."
        )
        XCTAssertEqual(try store.userRecordPendingChanges(kind: MailLabelRecordV1.kind), [], "seeds aren't edits")
    }

    func testSeedSkipsExistingSameTitle() throws {
        let url = SQLiteTestFiles.databaseURL("auto-labels")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path, coreStore: .none)
        try store.migrate()
        // As before v102, with labels of the user's named like two built-ins.
        try store.databasePool.write { database in
            try database.execute(sql: "DELETE FROM mail_labels")
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier = 'v102-auto-labels'")
            try database.execute(sql: "DROP TABLE auto_done_log")
            try database.execute(sql: "DROP TRIGGER mail_labels_auto_done_on")
            try database.execute(sql: "DROP TRIGGER mail_labels_auto_done_added")
            try database.execute(sql: "ALTER TABLE mail_labels DROP COLUMN auto_done_since")
            try database.execute(sql: "ALTER TABLE mail_labels DROP COLUMN auto_done")
            try database.execute(sql: """
                INSERT INTO mail_labels(id, title, normalized_title, description, smart_inbox_enabled, scope_account_id, created_at, updated_at)
                VALUES ('mine', 'marketing', 'marketing', '', 0, NULL, 0, 0),
                       ('mine2', 'NEWS', 'news', '', 0, NULL, 0, 0)
                """)
        }
        try store.migrate()
        // An app DB without a core (the migration's own rows): read them directly.
        let ids = try store.databasePool.read { try String.fetchAll($0, sql: "SELECT id FROM mail_labels ORDER BY id") }
        XCTAssertEqual(ids, ["builtin.pitch", "builtin.social", "mine", "mine2"])
    }

    func testSeedStopsAtTheSmartInboxLimit() throws {
        let url = SQLiteTestFiles.databaseURL("auto-labels")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path, coreStore: .none)
        try store.migrate()
        try store.databasePool.write { database in
            try database.execute(sql: "DELETE FROM mail_labels")
            try database.execute(sql: "DELETE FROM grdb_migrations WHERE identifier = 'v102-auto-labels'")
            try database.execute(sql: "DROP TABLE auto_done_log")
            try database.execute(sql: "DROP TRIGGER mail_labels_auto_done_on")
            try database.execute(sql: "DROP TRIGGER mail_labels_auto_done_added")
            try database.execute(sql: "ALTER TABLE mail_labels DROP COLUMN auto_done_since")
            try database.execute(sql: "ALTER TABLE mail_labels DROP COLUMN auto_done")
            for index in 0..<22 {
                try database.execute(sql: """
                    INSERT INTO mail_labels(id, title, normalized_title, description, smart_inbox_enabled, scope_account_id, created_at, updated_at)
                    VALUES (?, ?, ?, 'd', 1, NULL, 0, 0)
                    """, arguments: ["l\(index)", "L\(index)", "l\(index)"])
            }
        }
        try store.migrate()
        XCTAssertEqual(try store.databasePool.read {
            try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM mail_labels WHERE id LIKE 'builtin.%'")
        }, 2)
    }

    func testCandidatesRespectWrittenInOverrideExclusionAndLog() throws {
        let store = try makeStore()
        try turnOnAutoDone(in: store)
        try insert("plain", thread: "t-plain", in: store)
        XCTAssertEqual(try candidates(store), ["plain"])

        // Not in the Inbox; no label with Auto Done; a user's own label isn't the pass's.
        try insert("in-done", thread: "t2", path: "Archive", in: store)
        try insert("other-label", thread: "t3", label: "builtin.news", in: store)
        try insert("user-labelled", thread: "t4", label: nil, in: store)
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO message_label_assignments(message_id, label_id, source_kind, source_id, created_at)
                VALUES ('user-labelled', 'builtin.marketing', 'user', '', 0)
                """)
        }

        // A conversation the user has written in.
        try insert("written", thread: "t5", in: store)
        try insert("my-reply", thread: "t5", from: "ME@x.example", label: nil, in: store)

        // A sender pinned Always Important.
        try insert("pinned", thread: "t6", from: "boss@x.example", in: store)
        try store.setSenderSplitOverride(address: "boss@x.example", target: .important, now: now)

        // The user took the label off.
        try insert("excluded", thread: "t7", in: store)
        try store.databasePool.write { database in
            try database.execute(sql: "INSERT INTO message_label_exclusions(message_id, label_id, created_at) VALUES ('excluded', 'builtin.marketing', 0)")
        }

        // Done once already.
        try insert("logged", thread: "t8", in: store)
        try store.recordAutoDone(messageID: MessageID("logged"), labelID: "builtin.marketing", accountID: account, now: now)

        // Deleted.
        try insert("deleted", thread: "t9", in: store)
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET is_deleted = 1 WHERE id = 'deleted'") }

        XCTAssertEqual(try candidates(store), ["plain"])
    }

    /// Footer: "New mail with this label is marked Done." Turning it on doesn't sweep the Inbox.
    func testMailFromBeforeAutoDoneWasTurnedOnStays() throws {
        let store = try makeStore()
        try insert("old", thread: "t1", sentAt: Date().addingTimeInterval(-3_600), in: store)
        try turnOnAutoDone(in: store)
        try insert("new", thread: "t2", in: store)
        XCTAssertEqual(try candidates(store), ["new"])
    }

    /// A pulled label with Auto Done starts from when this device heard, too.
    func testAutoDoneArrivingBySyncStartsNow() throws {
        let store = try makeStore()
        try insert("old", thread: "t1", sentAt: Date().addingTimeInterval(-3_600), in: store)
        var label = try XCTUnwrap(try store.mailLabel(id: "builtin.marketing"))
        label.autoDone = true
        try store.saveMailLabel(label)
        XCTAssertEqual(try candidates(store), [])
    }

    /// The user moved the conversation back: its next message stays with it.
    func testAConversationMovedBackIsLeftAlone() throws {
        let store = try makeStore()
        try turnOnAutoDone(in: store)
        try insert("first", thread: "t1", in: store)
        try store.recordAutoDone(messageID: MessageID("first"), labelID: "builtin.marketing", accountID: account, now: now)
        try insert("second", thread: "t1", in: store)
        XCTAssertEqual(try candidates(store), [], "first is back in the Inbox")

        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET mailbox_path = 'Archive' WHERE id = 'first'") }
        XCTAssertEqual(try candidates(store), ["second"], "first is still Done: the new one follows")
    }

    func testTurningSmartInboxOffClearsAutoDone() throws {
        let store = try makeStore()
        try turnOnAutoDone(in: store)
        XCTAssertEqual(try store.mailLabel(id: "builtin.marketing")?.autoDone, true)
        try store.setMailLabelSmartInboxEnabled(id: "builtin.marketing", isEnabled: false)
        XCTAssertEqual(try store.mailLabel(id: "builtin.marketing")?.autoDone, false)
    }

    func testAutoDoneNeedsSmartInbox() throws {
        let store = try makeStore()
        try store.setMailLabelSmartInboxEnabled(id: "builtin.marketing", isEnabled: false)
        XCTAssertThrowsError(try store.setMailLabelAutoDone(id: "builtin.marketing", isEnabled: true))
        XCTAssertThrowsError(try MailLabelDefinition.validated(
            title: "T", description: "", isSmartInboxEnabled: false, autoDone: true, scope: .allAccounts
        )) { XCTAssertEqual($0 as? MailLabelValidationError, .autoDoneNeedsSmartInbox) }
    }

    func testRecordAutoDoneIsIdempotent() throws {
        let store = try makeStore()
        try store.recordAutoDone(messageID: MessageID("m"), labelID: "builtin.news", accountID: account, now: now)
        try store.recordAutoDone(messageID: MessageID("m"), labelID: "builtin.pitch", accountID: account, now: now)
        XCTAssertEqual(try store.autoDoneLogged([MessageID("m"), MessageID("x")]), [MessageID("m")])
    }
}
