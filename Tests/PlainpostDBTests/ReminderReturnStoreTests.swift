import XCTest
import GRDB
import PlainpostTestSupport
import PlainpostCoreTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes

/// Fixture records: the Node's side comes with Tasks 2-3.
final class ReminderReturnStoreTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private var store: SQLiteMailStore!
    private let a = AccountID("a")
    private let logicalA = String(repeating: "a", count: 43)
    private let logicalB = String(repeating: "b", count: 43)

    override func setUpWithError() throws {
        let url = SQLiteTestFiles.databaseURL("reminder-returns")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccounts([("a", "A", "me@a.test"), ("b", "B", "me@b.test")])
        try bindSource(account: "a", logical: logicalA)
    }

    private func bindSource(account: String, logical: String) throws {
        try store.databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT OR REPLACE INTO account_mail_sources(account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
                    VALUES (?, 'node_backed', 'node', 'node-1', ?, 'pi', 1, 0)
                    """,
                arguments: [account, logical]
            )
        }
    }

    private func insert(
        _ id: String, account: String = "a", thread: String? = nil, rfc: String? = nil, from: String = "ada@x.test",
        category: SmartCategory = .personal, sentAt: Double = 100, folder: String = "INBOX", seen: Bool = false
    ) throws {
        try store.databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category, is_seen, is_deleted,
                        sent_at, to_emails, cc_emails, mailbox_path, rfc_message_id)
                    VALUES (?, ?, ?, ?, 'Plans', '', ?, ?, 0, ?, 'me@a.test', '', ?, ?)
                    """,
                arguments: [id, account, thread, from, category.rawValue, seen, sentAt, folder, rfc ?? "<\(id)@x.test>"]
            )
            let uid = try Int.fetchOne(database, sql: "SELECT COUNT(*) + 1 FROM mailbox_messages") ?? 1
            try database.execute(
                sql: "INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, ?, 1, ?, ?)",
                arguments: [account, folder, uid, id]
            )
        }
    }

    private func value(_ job: String, _ ids: [String], at offset: TimeInterval = 0, mailbox: String? = nil) -> ReminderReturn {
        ReminderReturn(
            jobID: job, mailboxID: mailbox ?? logicalA, threadID: "t", rfcMessageIDs: ids.map { "<\($0)@x.test>" },
            subject: "Plans", sender: "Ada", returnedAt: now.addingTimeInterval(offset)
        )
    }

    private func important() throws -> [String] {
        try store.mailboxListMessages(inMailboxPath: "INBOX", accountFilter: .all, limit: 500, query: "", split: .important).map(\.id.rawValue)
    }

    private func remoteReturn(_ value: ReminderReturn, revision: Int64) throws {
        try store.applyRemoteUserRecords(kind: ReminderReturnRecordV1.kind, [
            UserRecordRemote(recordID: value.jobID, revision: revision, payload: try ReminderReturnRecordV1.encode(value), deleted: false)
        ])
    }

    /// Another device's seen record as the core's sync applies it (P6-u3: `MarkReminderReturnSeen`; parking and
    /// ordering across kinds are the core's sync, its Go tests).
    private func remoteSeen(_ job: String) throws {
        try store.writeDefinitions([.markReminderReturnSeen(.init(jobID: job, seenAt: now.timeIntervalSince1970))])
    }

    // MARK: Placement

    // MARK: Newest message is mine (Remind Me's mode group)

    func testNewestIsMineReadsTheNewestLiveMessageOfTheConversation() throws {
        try insert("in1", thread: "t", from: "ada@x.test", sentAt: 100)
        try insert("me1", thread: "t", from: "ME@a.test", sentAt: 200, folder: "Sent")
        XCTAssertTrue(try store.newestLiveMessageIsFromAccount(MessageID("in1")), "any folder, ignoring case")
        try insert("in2", thread: "t", from: "ada@x.test", sentAt: 300)
        XCTAssertFalse(try store.newestLiveMessageIsFromAccount(MessageID("in1")))
    }

    func testNewestIsMineIgnoresAliasesDeletedMailAndDrafts() throws {
        try insert("alias", thread: "t1", from: "me+alias@a.test", sentAt: 100)
        XCTAssertFalse(try store.newestLiveMessageIsFromAccount(MessageID("alias")), "aliases don't count")

        try insert("me", thread: "t2", from: "me@a.test", sentAt: 100, folder: "Sent")
        try insert("gone", thread: "t2", from: "ada@x.test", sentAt: 200)
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET is_deleted = 1 WHERE id = 'gone'") }
        XCTAssertTrue(try store.newestLiveMessageIsFromAccount(MessageID("me")), "a deleted message isn't live")

        try insert("them", thread: "t3", from: "ada@x.test", sentAt: 100)
        try insert("draft", thread: "t3", from: "me@a.test", sentAt: 200, folder: "Drafts")
        XCTAssertFalse(try store.newestLiveMessageIsFromAccount(MessageID("them")), "an unsent draft isn't your message")
    }

    /// Legacy `thr_uid_` threads are one per message; the list groups them by subject.
    func testNewestIsMineReadsALegacyConversationAsTheListGroupsIt() throws {
        try insert("them", thread: "thr_uid_1", from: "ada@x.test", sentAt: 100)
        try insert("me", thread: "thr_uid_2", from: "me@a.test", sentAt: 200, folder: "Sent")
        XCTAssertEqual(try store.conversationKey(forMessageID: MessageID("them")), try store.conversationKey(forMessageID: MessageID("me")))
        XCTAssertTrue(try store.newestLiveMessageIsFromAccount(MessageID("them")))
        try insert("other-account", account: "b", thread: "thr_uid_3", from: "ada@x.test", sentAt: 300)
        XCTAssertTrue(try store.newestLiveMessageIsFromAccount(MessageID("them")), "scoped to the account")
    }

    func testConversationKeyIsTheListsGrouping() throws {
        try insert("t", thread: "t9")
        try insert("solo")
        XCTAssertEqual(try store.conversationKey(forMessageID: MessageID("t")), "t9")
        XCTAssertEqual(try store.conversationKey(forMessageID: MessageID("solo")), "message_solo")
        XCTAssertNil(try store.conversationKey(forMessageID: MessageID("unknown")))
    }

    func testNewestIsMineWithoutAThreadReadsTheMessageItself() throws {
        try insert("solo", from: "me@a.test")
        XCTAssertTrue(try store.newestLiveMessageIsFromAccount(MessageID("solo")))
        XCTAssertFalse(try store.newestLiveMessageIsFromAccount(MessageID("unknown")))
    }

    func testReturnedReminderIsImportantEvenWhenANewsletter() throws {
        try insert("m1", category: .newsletter)
        XCTAssertEqual(try store.inboxSplitAssignments(messageIDs: [MessageID("m1")])[MessageID("m1")], InboxSplitID("newsletters"))
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        XCTAssertEqual(try store.inboxSplitAssignments(messageIDs: [MessageID("m1")])[MessageID("m1")], .important)
        XCTAssertEqual(try important(), ["m1"])
    }

    func testReturnedReminderBeatsSenderOverride() throws {
        try insert("m1", from: "pinned@vip.test")
        try store.setSenderSplitOverride(address: "pinned@vip.test", target: .split(InboxSplitID("newsletters")), now: now)
        XCTAssertEqual(try important(), [])
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        XCTAssertEqual(try important(), ["m1"])
        XCTAssertEqual(try store.mailboxListMessages(inMailboxPath: "INBOX", accountFilter: .all, limit: 50, query: "", split: InboxSplitID("newsletters")).count, 0)
    }

    func testTheChipShowsOnStarredAndContactLists() throws {
        try insert("m1")
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET is_flagged = 1 WHERE id = 'm1'") }
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        XCTAssertEqual(try store.flaggedListMessages(accountFilter: .all, limit: 10).first?.returnedReminderAt != nil, true, "Starred")
        XCTAssertEqual(try store.conversationsWith(address: "ada@x.test", accountIDs: [a], limit: 10).first?.returnedReminderAt != nil, true, "contact")
    }

    func testImportantListsReturnedRemindersFirst() throws {
        for index in 0..<250 { try insert(String(format: "n%03d", index), sentAt: 1_000 + Double(index)) }
        try insert("old", sentAt: 1)
        try insert("older", sentAt: 0)
        try store.applyReminderReturn(value("j1", ["older"], at: 10), accountID: a)
        try store.applyReminderReturn(value("j2", ["old"], at: 0), accountID: a)
        let page = try store.mailboxListMessages(inMailboxPath: "INBOX", accountFilter: .all, limit: 200, query: "", split: .important)
        XCTAssertEqual(page.count, 200)
        XCTAssertEqual(Array(page.prefix(3).map(\.id.rawValue)), ["older", "old", "n249"], "past the 200-row page, newest return first")
        XCTAssertEqual(page[0].returnedReminderAt, now.addingTimeInterval(10))
        XCTAssertNil(page[2].returnedReminderAt)
    }

    func testRegardlessReplyKeepsTheConversationOnTop() throws {
        try insert("m1", thread: "t1", sentAt: 1)
        try insert("reply", thread: "t1", sentAt: 3, seen: false)
        try insert("n", sentAt: 2)
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        let page = try store.mailboxListMessages(inMailboxPath: "INBOX", accountFilter: .all, limit: 50, query: "", split: .important)
        XCTAssertEqual(page.map(\.id.rawValue), ["reply", "m1", "n"])
        XCTAssertEqual(try store.returnedReminderMessageIDs(accountID: a), [MessageID("m1")])
        XCTAssertNotNil(page[0].returnedReminderAt, "the row is its newest message")
    }

    func testSeenClearsPlacementAndChip() throws {
        try insert("m1", category: .newsletter)
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        XCTAssertTrue(try store.isReturnedReminder(MessageID("m1")))
        XCTAssertEqual(try store.markReminderSeen(forMessageID: MessageID("m1"), at: now), ["j1"])
        XCTAssertFalse(try store.isReturnedReminder(MessageID("m1")))
        XCTAssertEqual(try important(), [])
        XCTAssertEqual(try store.returnedReminderMessageIDs(accountID: nil), [])
    }

    func testSeenRecordFromAnotherDeviceClearsTag() throws {
        try insert("m1")
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        XCTAssertTrue(try store.isReturnedReminder(MessageID("m1")))
        try remoteSeen("j1")
        XCTAssertFalse(try store.isReturnedReminder(MessageID("m1")))
    }

    func testOpeningQueuesOneSeenRecordPerJob() throws {
        try insert("m1", thread: "t1", sentAt: 1)
        try insert("m2", thread: "t1", sentAt: 2)
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        try store.applyReminderReturn(value("j2", ["m2"]), accountID: a)
        // Opening a conversation names its newest message: both returns in it are seen.
        XCTAssertEqual(Set(try store.markReminderSeen(forMessageID: MessageID("m2"), at: now)), ["j1", "j2"])
        // Queued for the Node in the core's outbox (P6-u3).
        let pending = try store.coreUserRecordOutbox(kind: ReminderSeenRecordV1.kind)
        XCTAssertEqual(Set(pending.map(\.recordID)), ["j1", "j2"])
        XCTAssertEqual(pending.first.flatMap { try? ReminderSeenRecordV1.decode($0.payload ?? Data()).seenAt }, now)
        XCTAssertEqual(try store.markReminderSeen(forMessageID: MessageID("m2"), at: now), [], "once")
        XCTAssertEqual(try store.coreUserRecordOutbox(kind: ReminderSeenRecordV1.kind).count, 2)
        XCTAssertEqual(try store.markReminderSeen(forMessageID: MessageID("nothing"), at: now), [])
    }

    func testReturnMatchesMovedCopyByRFCMessageID() throws {
        try insert("new-local-id", rfc: "<m1@x.test>")
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        XCTAssertTrue(try store.isReturnedReminder(MessageID("new-local-id")))
    }

    func testAMessageOutOfTheInboxOrInAnotherAccountIsNotReturned() throws {
        try insert("gone", folder: "Archive")
        try insert("elsewhere", account: "b", rfc: "<m9@x.test>")
        try store.applyReminderReturn(value("j1", ["gone", "m9"]), accountID: a)
        XCTAssertEqual(try store.returnedReminderMessageIDs(accountID: nil), [])
        XCTAssertEqual(try store.inboxSplitAssignments(messageIDs: [MessageID("elsewhere")])[MessageID("elsewhere")], .important, "personal mail anyway")
        XCTAssertEqual(try store.mailboxListMessages(inMailboxPath: "INBOX", accountFilter: .all, limit: 50, query: "", split: .important).first?.returnedReminderAt, nil)
    }

    func testUnreadCountsFollowReturnedPlacement() throws {
        try insert("m1", category: .newsletter)
        var counts = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
        XCTAssertEqual(counts[.important], 0)
        XCTAssertEqual(counts[InboxSplitID("newsletters")], 1)
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        counts = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
        XCTAssertEqual(counts[.important], 1)
        XCTAssertEqual(counts[InboxSplitID("newsletters")], 0)
        XCTAssertEqual(try store.inboxSplitMessageCount(accountFilter: .all, query: "", split: .important), 1)
    }

    func testATombstoneRemovesTheReturn() throws {
        try insert("m1", category: .newsletter)
        try remoteReturn(value("j1", ["m1"]), revision: 1)
        try store.applyRemoteUserRecords(kind: ReminderReturnRecordV1.kind, [
            UserRecordRemote(recordID: "j1", revision: 2, payload: nil, deleted: true)
        ])
        XCTAssertFalse(try store.isReturnedReminder(MessageID("m1")))
        // CR-10: the app DB's reminder_return_messages is gone; the core's definitions hold the returns.
        XCTAssertEqual(try store.definitions([.reminderReturns]).reminderReturns?.count, 0)
    }

    func testASeenTombstoneDoesNotBringTheTagBack() throws {
        try insert("m1")
        try remoteReturn(value("j1", ["m1"]), revision: 1)
        try remoteSeen("j1")
        try store.applyRemoteUserRecords(kind: ReminderSeenRecordV1.kind, [
            UserRecordRemote(recordID: "j1", revision: 3, payload: nil, deleted: true)
        ])
        XCTAssertFalse(try store.isReturnedReminder(MessageID("m1")))
    }

    // CR-10: the app DB's accounts/reminder_returns cascade is gone; account deletion's removal of returns is
    // testDeletingAnAccountThroughItsPlanRemovesItsReturns.

    func testNothingOfAReturnIsEverUploaded() throws {
        try insert("m1")
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: ReminderReturnRecordV1.kind), [])
        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: ReminderSeenRecordV1.kind), [])
    }

    // MARK: Notifications

    func testNewReturnsAreTakenOnceAndWaitForTheirMessage() throws {
        try store.applyReminderReturn(value("j1", ["m1"], at: -60), accountID: a)
        XCTAssertEqual(try store.newReminderReturns(now: now), [], "the mirror hasn't brought it yet")
        try insert("m1", sentAt: 1)
        let taken = try store.newReminderReturns(now: now)
        XCTAssertEqual(taken.map(\.value.jobID), ["j1"])
        XCTAssertEqual(taken.first?.messageID, MessageID("m1"))
        XCTAssertEqual(taken.first?.accountID, a)
        XCTAssertEqual(taken.first?.senderAddress, "ada@x.test")
        XCTAssertEqual(try store.newReminderReturns(now: now).count, 1, "until its alert is settled")
        try store.settleReminderAlerts(jobIDs: ["j1"])
        XCTAssertEqual(try store.newReminderReturns(now: now), [], "once")
    }

    func testAReturnSeenOrPastItsWindowIsNeverTaken() throws {
        try insert("m1")
        try insert("m2")
        try store.applyReminderReturn(value("j1", ["m1"], at: -60), accountID: a)
        try store.applyReminderReturn(value("j2", ["m2"], at: -601), accountID: a)
        _ = try store.markReminderSeen(forMessageID: MessageID("m1"), at: now)
        XCTAssertEqual(try store.newReminderReturns(now: now), [])
    }

    // MARK: Account deletion

    private func parkedPayloads() throws -> [String] {
        try store.databasePool.read {
            try String.fetchAll($0, sql: "SELECT undecodable_payload FROM user_record_remote WHERE undecodable_payload IS NOT NULL")
        }
    }

    func testDeletingAnAccountThroughItsPlanRemovesItsReturns() throws {
        try insert("m1")
        try store.applyReminderReturn(value("j1", ["m1"]), accountID: a)
        try store.deleteAccountData(accountID: a)
        XCTAssertEqual(try store.definitions([.reminderReturns]).reminderReturns?.count, 0)
    }

    // MARK: Every list's chip, one subquery

    func testEveryListSaysItIsAReturnedReminderButOnlyImportantPinsIt() throws {
        try insert("old", sentAt: 1)
        try insert("new", sentAt: 2)
        try store.applyReminderReturn(value("j1", ["old"]), accountID: a)
        let lists: [[MailboxListMessage]] = [
            try store.mailboxListMessages(inMailboxPath: "INBOX", accountFilter: .all, limit: 50, query: ""),
            try store.folderListMessages(accountID: a, mailboxPath: "INBOX", limit: 50),
        ]
        for list in lists {
            XCTAssertEqual(list.map(\.id.rawValue), ["new", "old"], "by date: no pin outside Important")
            XCTAssertEqual(list.map { $0.returnedReminderAt != nil }, [false, true])
        }
    }
}
