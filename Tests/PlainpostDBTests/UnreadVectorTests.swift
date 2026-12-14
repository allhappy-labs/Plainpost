import Foundation
import GRDB
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
import XCTest
import PlainpostNodeSeeding

/// Reads Protocol/unread-v1: which rows count toward a folder's unread number and the badge.
/// Each case runs the pure `FolderUnread.countsTowardUnread` and the store's own SQL
/// (`folderUnreadCounts`, from `localFolderUnreadCounts`) over the same rows, and both must
/// give the vector's counts. The Go twins are TestVectorUnreadCounts
/// (Services/PlainpostGo/internal/node/unread) and TestVectorLiveUnreadCounts (the Node's SQL).
///
/// A case describes the Node's rows; `deviceRows` turns them into what this device holds for
/// them, as the mirror writes it: a confirmed removal leaves no membership (the tombstone
/// removes them), a retired epoch's memberships never reach the device (the Node projects only
/// active ones; a Direct account's UIDVALIDITY change drops the old epoch's memberships,
/// which `seed` does), a bulk mail move under way is the device's
/// `node_bulk_hidden` row, and other queued Node moves (rules, snooze) leave nothing here. A
/// membership keeps the spelling the case gives it; INBOX in any case is the listed INBOX
/// (RFC 3501 §5.1), every other path matches exactly. direct-rule-hold.json adds a Direct
/// account's rule holds, which only the app has. A case's conversation is the device's thread, so the
/// Inbox's unread conversations (`UnreadCounts`, the badge's unit) group as the Node's keys do.
final class UnreadVectorTests: XCTestCase {
    private struct Folder: Decodable {
        let path: String
        let role: String
        let epoch: Int?
        let active: Bool?

        var epochNumber: Int { epoch ?? 1 }
        var isActive: Bool { active ?? true }
    }

    /// One membership: a bare path, or `{path, epoch}`.
    private struct Place: Decodable {
        let path: String
        let epoch: Int?

        private enum CodingKeys: String, CodingKey { case path, epoch }

        init(from decoder: Decoder) throws {
            if let path = try? decoder.singleValueContainer().decode(String.self) {
                self.path = path
                epoch = nil
                return
            }
            let container = try decoder.container(keyedBy: CodingKeys.self)
            path = try container.decode(String.self, forKey: .path)
            epoch = try container.decode(Int.self, forKey: .epoch)
        }
    }

    /// A place resolved to a listed folder epoch, spelled as the case spells it.
    private struct Membership {
        let path: String
        let folder: String
        let epoch: Int
    }

    private struct Move: Decodable {
        let source: String
        let state: String
    }

    private struct RuleHold: Decodable {
        let action: String
        let released: Bool
    }

    private struct Message: Decodable {
        let id: String
        let `in`: [Place]
        let seen: Bool
        let deleted: Bool?
        let flagged: Bool?
        let removal: String?
        let moves: [Move]?
        let ruleHold: RuleHold?
        let conversation: String?

        var bulkMoveUnderWay: Bool {
            (moves ?? []).contains { $0.source == "bulk_mail" && ($0.state == "pending" || $0.state == "running") }
        }
        var heldOutOfInbox: Bool { ruleHold.map { !$0.released } ?? false }
        var removalConfirmed: Bool { removal == "confirmed" }
    }

    private struct Input: Decodable {
        let folders: [Folder]
        let messages: [Message]
    }

    private struct Expect: Decodable, Equatable {
        let unread: [String: Int]
        let conversations: [String: Int]
        let badge: Int
    }

    private struct CaseError: Error, CustomStringConvertible {
        let description: String
    }

    private var store: SQLiteMailStore!
    private var uid = 0

    override func setUpWithError() throws {
        let url = SQLiteTestFiles.databaseURL("unread-vectors")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
    }

    func testVectorUnreadCounts() throws {
        let run = try ProtocolVectors.forEachCase(family: "unread-v1", file: "unread-v1.json", check)
        XCTAssertEqual(run.ran, 31)
        XCTAssertEqual(run.skipped, 0)
    }

    func testVectorUnreadDirectRuleHold() throws {
        let run = try ProtocolVectors.forEachCase(family: "unread-v1", file: "direct-rule-hold.json", check)
        XCTAssertEqual(run.ran, 6)
        XCTAssertEqual(run.skipped, 0)
    }

    /// INBOX in any case is one folder, keyed INBOX; any other path is its own (RFC 3501 §5.1).
    func testOnlyInboxIgnoresCase() {
        let rows = [
            FolderUnreadRow(messageID: MessageID("a"), mailboxPath: "Inbox", isSeen: false),
            FolderUnreadRow(messageID: MessageID("b"), mailboxPath: "INBOX", isSeen: false, isHeldOutOfInboxByRule: true),
            FolderUnreadRow(messageID: MessageID("c"), mailboxPath: "inbox", isSeen: false),
            FolderUnreadRow(messageID: MessageID("d"), mailboxPath: "Work", isSeen: false),
            FolderUnreadRow(messageID: MessageID("e"), mailboxPath: "WORK", isSeen: true),
        ]
        XCTAssertEqual(FolderUnread.counts(rows), ["INBOX": 2, "Work": 1, "WORK": 0])
        XCTAssertEqual(FolderUnread.folderKey("iNbOx"), "INBOX")
        XCTAssertEqual(FolderUnread.folderKey("Inbox/Sub"), "Inbox/Sub")
    }

    // MARK: - One case

    private func check(_ vector: ProtocolVectorCase) throws {
        let input = try vector.decodeInput(Input.self)
        let expect = try vector.decodeExpect(Expect.self)
        let keys = input.folders.map { "\($0.path)\u{0}\($0.epochNumber)" }
        guard Set(keys).count == keys.count else { throw CaseError(description: "a folder epoch is listed twice") }
        let memberships = try Dictionary(uniqueKeysWithValues: input.messages.map { ($0.id, try resolve($0, input)) })
        // The badge's folders, and the expected counts, by the folder each path names.
        let roles = Dictionary(input.folders.filter(\.isActive).map { (FolderUnread.folderKey($0.path), $0.role) },
                               uniquingKeysWith: { first, _ in first })
        let expected = Dictionary(expect.unread.map { (FolderUnread.folderKey($0.key), $0.value) }, uniquingKeysWith: +)

        let rows = deviceRows(vector.id, input, memberships)
        let predicate = FolderUnread.counts(rows)
        try vector.expectEqual(listed(predicate, as: expected), expected, "FolderUnread.counts")
        try vector.expectEqual(inboxMessages(predicate, roles: roles), inboxMessages(expected, roles: roles), "FolderUnread inbox")

        let accountID = try seed(vector.id, input, memberships)
        let stored = try store.folderUnreadCounts(accountID: accountID)
        try vector.expectEqual(stored, predicate, "SQL vs FolderUnread.counts")
        try vector.expectEqual(listed(stored, as: expected), expected, "folderUnreadCounts")

        // The Inbox counts conversations (each case conversation is the device's thread): the badge.
        let conversations = try store.mailboxUnreadConversationCounts(inMailboxPath: "INBOX", accountID: accountID, query: "").total
        try vector.expectEqual(conversations, expect.conversations.values.reduce(0, +), "Inbox unread conversations")
        try vector.expectEqual(conversations, expect.badge, "badge")
    }

    /// A message's places as listed folder epochs: a bare path names the folder's only listed
    /// epoch; INBOX in any case names the listed INBOX.
    private func resolve(_ message: Message, _ input: Input) throws -> [Membership] {
        try message.in.map { place in
            let folders = input.folders.filter {
                $0.path == place.path || (FolderUnread.folderKey($0.path) == "INBOX" && FolderUnread.folderKey(place.path) == "INBOX")
            }
            guard let folder = folders.first else {
                throw CaseError(description: "message \(message.id) is in \(place.path), which the case doesn't list")
            }
            if let epoch = place.epoch {
                guard folders.contains(where: { $0.epochNumber == epoch }) else {
                    throw CaseError(description: "message \(message.id) is in \(place.path) epoch \(epoch), which the case doesn't list")
                }
                return Membership(path: place.path, folder: folder.path, epoch: epoch)
            }
            guard folders.count == 1 else { throw CaseError(description: "\(place.path) is listed at several epochs: name one") }
            return Membership(path: place.path, folder: folder.path, epoch: folder.epochNumber)
        }
    }

    private func isActive(_ membership: Membership, _ input: Input) -> Bool {
        input.folders.contains { $0.path == membership.folder && $0.epochNumber == membership.epoch && $0.isActive }
    }

    /// `counts` over the folders `expect` lists. A folder without memberships here (empty, or only
    /// confirmed-removed mail) has no row on this device and reads as 0; a retired folder isn't
    /// listed by the Node, and nothing of it reaches the device. A count for a folder `expect`
    /// doesn't list is kept, so it fails the comparison.
    private func listed(_ counts: [String: Int], as expected: [String: Int]) -> [String: Int] {
        var result = counts.filter { expected[$0.key] != nil || $0.value != 0 }
        for path in expected.keys where result[path] == nil { result[path] = 0 }
        return result
    }

    /// The inbox folders' unread messages, summed.
    private func inboxMessages(_ counts: [String: Int], roles: [String: String]) -> Int {
        counts.filter { roles[$0.key] == "inbox" }.values.reduce(0, +)
    }

    /// What the device holds for the case's Node rows (see the class comment).
    private func deviceRows(_ caseID: String, _ input: Input, _ memberships: [String: [Membership]]) -> [FolderUnreadRow] {
        input.messages.flatMap { message -> [FolderUnreadRow] in
            guard !message.removalConfirmed else { return [] }
            return (memberships[message.id] ?? []).filter { isActive($0, input) }.map { membership in
                FolderUnreadRow(
                    messageID: MessageID("\(caseID)/\(message.id)"), mailboxPath: membership.path,
                    isSeen: message.seen, isDeleted: message.deleted ?? false,
                    isHiddenByNodeBulkJob: message.bulkMoveUnderWay, isHeldOutOfInboxByRule: message.heldOutOfInbox
                )
            }
        }
    }

    /// Writes the case into the store under an account of its own, as `deviceRows` describes it.
    /// Each folder epoch is a mailbox generation, in ascending order: the next one drops the
    /// earlier epoch's memberships (a UIDVALIDITY change). A retired
    /// epoch with no successor (a folder the Node no longer lists) never reaches the device.
    private func seed(_ caseID: String, _ input: Input, _ memberships: [String: [Membership]]) throws -> AccountID {
        let accountID = AccountID("acc-\(caseID)")
        try store.seedTestAccount(accountID.rawValue, displayName: "A", email: "\(caseID)@example.test")
        func reachesDevice(_ membership: Membership) -> Bool {
            isActive(membership, input)
                || input.folders.contains { $0.path == membership.folder && $0.epochNumber > membership.epoch }
        }
        for epoch in Set(input.folders.map(\.epochNumber)).sorted() {
            try store.databasePool.write { database in
                // A new UIDVALIDITY drops the folder's earlier epoch's memberships, as the core's sync does.
                for folder in input.folders where folder.epochNumber == epoch {
                    try database.execute(
                        sql: "DELETE FROM mailbox_messages WHERE account_id = ? AND mailbox_path = ? AND uid_validity != ?",
                        arguments: [accountID.rawValue, folder.path, epoch]
                    )
                }
                for message in input.messages where !message.removalConfirmed {
                    for membership in memberships[message.id] ?? [] where membership.epoch == epoch && reachesDevice(membership) {
                        uid += 1
                        try database.execute(
                            sql: "INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES (?, ?, ?, ?, ?, ?)",
                            arguments: [accountID.rawValue, membership.path, epoch, uid, "\(caseID)/\(message.id)",
                                        (message.flagged ?? false) ? "\\Flagged" : ""]
                        )
                    }
                }
            }
        }
        var hidden: [NodeBulkHiddenRow] = []
        try store.databasePool.write { database in
            for message in input.messages {
                let id = "\(caseID)/\(message.id)"
                try database.execute(
                    sql: """
                        INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                            is_seen, is_flagged, is_deleted, sent_at, mailbox_path)
                        VALUES (?, ?, ?, 'x@example.com', ?, '', 'personal', ?, ?, ?, ?, ?)
                        """,
                    arguments: [id, accountID.rawValue, message.conversation.map { "\(caseID)/conversation/\($0)" } ?? id,
                                message.id, message.seen, message.flagged ?? false,
                                (message.deleted ?? false) || message.removalConfirmed, Double(uid),
                                message.in.first?.path ?? "INBOX"]
                )
                if let hold = message.ruleHold {
                    try database.execute(
                        sql: """
                            INSERT INTO mail_rule_message_actions(message_id, account_id, action, source_rule_ids_json, created_at, released_at)
                            VALUES (?, ?, ?, '["rule"]', 0, ?)
                            """,
                        arguments: [id, accountID.rawValue, hold.action, hold.released ? 1.0 : nil]
                    )
                }
                if message.bulkMoveUnderWay { hidden.append(NodeBulkHiddenRow(messageID: MessageID(id), conversationKey: "c-\(id)")) }
            }
        }
        if !hidden.isEmpty {
            try store.hideForNodeBulkJob(NodeBulkHiddenJob(
                jobID: "bm-\(caseID)", accountID: accountID, mailboxPath: "INBOX", payload: Data("{}".utf8),
                dueAt: Date(timeIntervalSince1970: 1_800_000_000), scheduled: true, rows: hidden
            ))
        }
        return accountID
    }
}
