import XCTest
import GRDB
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

final class InboxSplitStoreTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private var store: SQLiteMailStore!

    override func setUpWithError() throws {
        let url = SQLiteTestFiles.databaseURL("inbox-splits")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccounts([("a", "A", "Me@A.test"), ("b", "B", "me@b.test"), ("c", "C", "me@c.test")])
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO mail_labels(id, title, normalized_title, description, smart_inbox_enabled, created_at, updated_at)
                VALUES ('trips', 'Trips', 'trips', 'Travel plans', 1, 0, 0);
                """)
        }
    }

    // MARK: - Schema and CRUD

    func testMigrationSeedsTheThreeDefaults() throws {
        XCTAssertEqual(try store.inboxSplits(), InboxSplitCatalog.defaults)
        XCTAssertEqual(try store.senderSplitOverrides(), [])
        XCTAssertEqual(try tabs().map(\.rawValue), ["important", "notifications", "newsletters", "updates"])
        XCTAssertEqual(try store.inboxSplitTitles()[.important], "Important")
        XCTAssertEqual(try store.inboxSplitTitles()[InboxSplitID("updates")], "Updates")
    }

    func testMoveRewritesOnlyTheMovedSplit() throws {
        let later = now.addingTimeInterval(60)
        try store.moveInboxSplit(id: InboxSplitID("updates"), toIndex: 0, now: later)
        let splits = try store.inboxSplits()
        XCTAssertEqual(splits.map(\.id.rawValue), ["updates", "notifications", "newsletters"])
        XCTAssertEqual(splits.filter { $0.updatedAt == later }.map(\.id.rawValue), ["updates"])
        XCTAssertEqual(splits.dropFirst().map(\.position), [1, 2])

        try store.moveInboxSplit(id: InboxSplitID("updates"), toIndex: 1, now: later)
        let moved = try store.inboxSplits()
        XCTAssertEqual(moved.map(\.id.rawValue), ["notifications", "updates", "newsletters"])
        XCTAssertEqual(moved.map(\.position), [1, 1.5, 2])

        try store.moveInboxSplit(id: InboxSplitID("notifications"), toIndex: 9, now: later)
        XCTAssertEqual(try store.inboxSplits().map(\.id.rawValue), ["updates", "newsletters", "notifications"])
    }

    func testApplyingChoicesSavesAndDeletes() throws {
        try store.applyInboxSplitChoices(
            Set(["notifications", "updates", "receipts", "label.trips"].map { InboxSplitID($0) }), now: now
        )
        XCTAssertEqual(try tabs().map(\.rawValue), [
            "important", "label.trips", "notifications", "receipts", "updates"
        ])
        try store.deleteInboxSplit(id: InboxSplitID("receipts"))
        XCTAssertFalse(try store.inboxSplits().contains { $0.id.rawValue == "receipts" })
        XCTAssertThrowsError(try store.saveInboxSplit(InboxSplit(
            id: .important, title: "Important", source: .category([.personal]),
            position: 0, alsoShowInImportant: false, updatedAt: now
        )))
    }

    func testOverrideCRUDNormalizesAddress() throws {
        try store.setSenderSplitOverride(address: "Anna <Anna@X.com>", target: .split(InboxSplitID("updates")), now: now)
        let stored = try XCTUnwrap(try store.senderSplitOverride(address: "anna@x.com"))
        XCTAssertEqual(stored, SenderSplitOverride(address: "anna@x.com", target: .split(InboxSplitID("updates")), updatedAt: now))
        try store.setSenderSplitOverride(address: "anna@x.com", target: .important, now: now)
        XCTAssertEqual(try store.senderSplitOverrides().map(\.target), [.important])
        try store.clearSenderSplitOverride(address: "ANNA@x.com")
        XCTAssertNil(try store.senderSplitOverride(address: "anna@x.com"))
    }

    func testOverrideRejectsImplausibleAddresses() throws {
        for address in ["", "   ", "anna", "anna@", "@x.com", "an na@x.com", "anna@x"] {
            XCTAssertThrowsError(
                try store.setSenderSplitOverride(address: address, target: .important, now: now), address
            )
        }
        XCTAssertEqual(try store.senderSplitOverrides(), [])
    }

    // MARK: - Membership

    func testSplitListsAreDisjointAndCoverTheInbox() throws {
        let categories = SmartCategory.allCases
        try insert((0..<250).map { index in
            Mail(
                id: String(format: "m%03d", index), thread: "t\(index % 90)",
                from: "sender\(index % 7)@example.com", category: categories[index % 90 % categories.count],
                seen: index % 3 == 0, sentAt: Double(index)
            )
        } + [Mail(id: "elsewhere", from: "x@example.com", category: .newsletter, sentAt: 999, inbox: false)])

        let inboxCount = try store.mailboxListMessageCount(inMailboxPath: "INBOX", accountFilter: .all, query: "")
        XCTAssertEqual(inboxCount, 250)
        var seen = Set<String>()
        for tab in try tabs() {
            let rows = try store.mailboxListMessages(
                inMailboxPath: "INBOX", accountFilter: .all, limit: 1_000, query: "", split: tab
            )
            XCTAssertEqual(
                try store.mailboxListMessageCount(inMailboxPath: "INBOX", accountFilter: .all, query: "", split: tab),
                rows.count
            )
            XCTAssertTrue(seen.isDisjoint(with: rows.map(\.id.rawValue)), "\(tab)")
            seen.formUnion(rows.map(\.id.rawValue))
        }
        XCTAssertEqual(seen.count, inboxCount)
        XCTAssertFalse(seen.contains("elsewhere"))
        // The split's first page is the split's newest mail, not a filtered Inbox page.
        let newsletters = try store.mailboxListMessages(
            inMailboxPath: "INBOX", accountFilter: .all, limit: 5, query: "", split: InboxSplitID("newsletters")
        )
        XCTAssertEqual(newsletters.count, 5)
        XCTAssertTrue(newsletters.allSatisfy { $0.smartCategory == .newsletter })
        XCTAssertEqual(newsletters.map(\.sentAt), newsletters.map(\.sentAt).sorted { ($0 ?? .distantPast) > ($1 ?? .distantPast) })
    }

    func testCountsAreUnreadConversationsByNewestMessage() throws {
        try insert([
            // Newest message is a newsletter and read; an older one is unread: counts under Newsletters.
            Mail(id: "t1-old", thread: "t1", category: .personal, seen: false, sentAt: 1),
            Mail(id: "t1-new", thread: "t1", category: .newsletter, seen: true, sentAt: 2),
            // Two unread notifications in one conversation count once.
            Mail(id: "t2-a", thread: "t2", category: .notification, sentAt: 3),
            Mail(id: "t2-b", thread: "t2", category: .notification, sentAt: 4),
            // Read conversation doesn't count.
            Mail(id: "t3", thread: "t3", category: .receipt, seen: true, sentAt: 5),
            // No thread: its own conversation.
            Mail(id: "solo", category: .personal, sentAt: 6)
        ])
        let counts = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
        XCTAssertEqual(counts, [
            .all: 3,
            .important: 1,
            InboxSplitID("notifications"): 1,
            InboxSplitID("newsletters"): 1,
            InboxSplitID("updates"): 0
        ])
        XCTAssertEqual(try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "solo")[.important], 0)
        try assertListsAgreeWithBadges()
    }

    func testMixedThreadListsWholeUnderItsNewestMessagesTab() throws {
        try insert([
            Mail(id: "t1-old", thread: "t1", category: .personal, seen: false, sentAt: 1),
            Mail(id: "t1-mid", thread: "t1", category: .notification, seen: true, sentAt: 2),
            Mail(id: "t1-new", thread: "t1", category: .newsletter, seen: true, sentAt: 3),
            Mail(id: "t2-old", thread: "t2", category: .newsletter, sentAt: 4),
            Mail(id: "t2-new", thread: "t2", category: .personal, seen: true, sentAt: 5),
            Mail(id: "solo", category: .personal, sentAt: 6)
        ])
        XCTAssertEqual(try ids("newsletters"), ["t1-new", "t1-mid", "t1-old"])
        XCTAssertEqual(try ids(.important), ["solo", "t2-new", "t2-old"])
        XCTAssertEqual(try ids("notifications"), [])
        try assertListsAgreeWithBadges()

        // "Also show in Important" takes the whole conversation along.
        var newsletters = try XCTUnwrap(try store.inboxSplits().first { $0.id.rawValue == "newsletters" })
        newsletters.alsoShowInImportant = true
        try store.saveInboxSplit(newsletters)
        XCTAssertEqual(try ids(.important), ["solo", "t2-new", "t2-old", "t1-new", "t1-mid", "t1-old"])
        try assertListsAgreeWithBadges()
    }

    func testLegacyInboxWithoutMembershipsSplitsByConversation() throws {
        try insert([
            Mail(id: "t1-old", thread: "t1", category: .personal, sentAt: 1),
            Mail(id: "t1-new", thread: "t1", category: .newsletter, seen: true, sentAt: 2),
            Mail(id: "n1", category: .notification, sentAt: 3),
            Mail(id: "sent", from: "me@a.test", category: .personal, sentAt: 4, inbox: false),
            Mail(id: "b1", account: "b", category: .personal, sentAt: 5)
        ], legacy: true)
        XCTAssertEqual(try ids("newsletters"), ["t1-new", "t1-old"])
        XCTAssertEqual(try ids("notifications"), ["n1"])
        XCTAssertEqual(try ids(.important), ["b1"])
        XCTAssertEqual(
            try store.mailboxListMessages(
                inMailboxPath: "INBOX", accountFilter: .accounts([AccountID("a")]), limit: 10, query: "",
                split: .important
            ).map(\.id.rawValue),
            []
        )
        XCTAssertEqual(
            try store.mailboxListMessageCount(
                inMailboxPath: "INBOX", accountFilter: .accounts([AccountID("b")]), query: "", split: .important
            ),
            1
        )
        try assertListsAgreeWithBadges()
    }

    func testWrittenInConversationIsImportantEvenWhenANewsletter() throws {
        try insert([
            Mail(id: "news-1", thread: "t1", from: "paper@news.test", category: .newsletter, sentAt: 1),
            // The user's reply (account a's address, other case), filed elsewhere.
            Mail(id: "reply", thread: "t1", from: "me@a.test", category: .personal, seen: true, sentAt: 2, inbox: false),
            Mail(id: "news-2", thread: "t1", from: "paper@news.test", category: .newsletter, sentAt: 3),
            // Same thread id in another account: the reply in account a doesn't count there.
            Mail(id: "news-b", account: "b", thread: "t1", from: "paper@news.test", category: .newsletter, sentAt: 0.5),
            // A deleted reply doesn't count.
            Mail(id: "news-3", thread: "t2", from: "paper@news.test", category: .newsletter, sentAt: 5),
            Mail(id: "gone", thread: "t2", from: "me@a.test", category: .personal, sentAt: 6, inbox: false, deleted: true)
        ])
        // news-b's own split is Newsletters (the reply is account a's), but it shares
        // conversation t1, so it lists with the conversation under its newest message's tab.
        XCTAssertEqual(try store.inboxSplitAssignments(messageIDs: [MessageID("news-b")])[MessageID("news-b")], InboxSplitID("newsletters"))
        XCTAssertEqual(try ids(.important), ["news-2", "news-1", "news-b"])
        XCTAssertEqual(try ids("newsletters"), ["news-3"])
        let counts = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
        XCTAssertEqual(counts[.important], 1)
        XCTAssertEqual(counts[InboxSplitID("newsletters")], 1)
    }

    func testOverrideMovesExistingMailAtOnce() throws {
        try insert([
            Mail(id: "n1", from: "Alerts@Shop.test", category: .notification, sentAt: 1),
            Mail(id: "n2", account: "b", from: "alerts@shop.test", category: .notification, sentAt: 2),
            Mail(id: "p1", from: "friend@x.test", category: .personal, sentAt: 3)
        ])
        XCTAssertEqual(try ids("notifications"), ["n2", "n1"])
        try store.setSenderSplitOverride(address: "alerts@shop.test", target: .important, now: now)
        XCTAssertEqual(try ids(.important), ["p1", "n2", "n1"])
        XCTAssertEqual(try ids("notifications"), [])
        try store.setSenderSplitOverride(address: "friend@x.test", target: .split(InboxSplitID("updates")), now: now)
        XCTAssertEqual(try ids("updates"), ["p1"])
        XCTAssertEqual(try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")[InboxSplitID("updates")], 1)
    }

    func testOverrideToDeletedSplitListsUnderClassifierSplit() throws {
        try insert([
            Mail(id: "r1", from: "shop@x.test", category: .receipt, sentAt: 1),
            Mail(id: "p1", from: "shop@x.test", category: .personal, sentAt: 2)
        ])
        try store.applyInboxSplitChoices(Set(["notifications", "newsletters", "updates", "receipts"].map { InboxSplitID($0) }), now: now)
        try store.setSenderSplitOverride(address: "shop@x.test", target: .split(InboxSplitID("receipts")), now: now)
        XCTAssertEqual(try ids("receipts"), ["p1", "r1"])
        try store.deleteInboxSplit(id: InboxSplitID("receipts"))
        XCTAssertEqual(try ids("updates"), ["r1"])
        XCTAssertEqual(try ids(.important), ["p1"])
        let counts = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
        XCTAssertNil(counts[InboxSplitID("receipts")])
        XCTAssertEqual(counts.filter { $0.key != .all }.values.reduce(0, +), 2)
        XCTAssertEqual(counts[.all], 2, "All counts each unread conversation once")
    }

    func testAlsoShowInImportantListsInBoth() throws {
        try insert([
            Mail(id: "n1", category: .newsletter, sentAt: 1),
            Mail(id: "p1", category: .personal, sentAt: 2)
        ])
        var newsletters = try XCTUnwrap(try store.inboxSplits().first { $0.id.rawValue == "newsletters" })
        newsletters.alsoShowInImportant = true
        try store.saveInboxSplit(newsletters)
        XCTAssertEqual(try ids(.important), ["p1", "n1"])
        XCTAssertEqual(try ids("newsletters"), ["n1"])
        let counts = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
        XCTAssertEqual(counts[.important], 2)
        XCTAssertEqual(counts[InboxSplitID("newsletters")], 1)
    }

    func testFilterCriteria() throws {
        try insert([
            Mail(id: "sender", from: "Boss@Work.test", category: .personal, sentAt: 1),
            Mail(id: "domain", from: "someone@work.test", category: .personal, sentAt: 2),
            Mail(id: "subdomain", from: "someone@mail.work.test", category: .personal, sentAt: 3),
            Mail(id: "to", category: .personal, sentAt: 4, to: "team@list.test\nme@a.test"),
            Mail(id: "cc", category: .personal, sentAt: 5, cc: "TEAM@list.test"),
            Mail(id: "substring", category: .personal, sentAt: 6, to: "ateam@list.test\nteam@list.testing"),
            Mail(id: "subject", category: .personal, sentAt: 7, subject: "Quarterly 100%_Budget review"),
            Mail(id: "label", category: .personal, sentAt: 8),
            Mail(id: "query", from: "carol@query.test", category: .personal, sentAt: 9)
        ])
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO message_label_assignments(message_id, label_id, source_kind, created_at)
                VALUES ('label', 'trips', 'smartInbox', 0)
                """)
            try SQLiteMailSearchSchema.rebuild(database)
        }
        let cases: [(InboxSplitFilterField, String, [String])] = [
            (.sender, "boss@work.test", ["sender"]),
            (.domain, "work.test", ["domain", "sender"]),
            (.recipient, "team@list.test", ["cc", "to"]),
            (.subjectContains, "100%_budget", ["subject"]),
            (.label, "trips", ["label"]),
            (.query, "from:carol", ["query"])
        ]
        for (field, value, expected) in cases {
            try replaceSplits(with: filterSplit(InboxSplitFilterCriterion(field: field, value: value)))
            XCTAssertEqual(try ids("f").sorted(), expected, "\(field)")
        }
    }

    func testUnparsableQuerySplitMatchesNothingAndListStillLoads() throws {
        try insert([
            Mail(id: "n1", category: .newsletter, sentAt: 1),
            Mail(id: "p1", category: .personal, sentAt: 2)
        ])
        try replaceSplits(with: InboxSplit(
            id: InboxSplitID("f"), title: "Broken",
            source: .filter([InboxSplitFilterCriterion(field: .query, value: "from:(")]),
            position: 0.5, alsoShowInImportant: false, updatedAt: now
        ), keepDefaults: true)
        XCTAssertEqual(try ids("f"), [])
        XCTAssertEqual(try ids(.important), ["p1"])
        XCTAssertEqual(try ids("newsletters"), ["n1"])
        XCTAssertEqual(try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")[InboxSplitID("f")], 0)
    }

    func testRuleSkipInboxStillExcludesFromEverySplit() throws {
        try insert([
            Mail(id: "skipped", category: .newsletter, sentAt: 1),
            Mail(id: "kept", category: .newsletter, sentAt: 2)
        ])
        try store.setSenderSplitOverride(address: "someone@example.com", target: .important, now: now)
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO mail_rule_message_actions(message_id, account_id, action, source_rule_ids_json, created_at)
                VALUES ('skipped', 'a', 'skipInbox', '[]', 0)
                """)
        }
        for tab in try tabs() {
            XCTAssertFalse(try ids(tab).contains("skipped"), "\(tab)")
        }
        XCTAssertEqual(try ids(.important), ["kept"])
        let counts = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
        XCTAssertEqual(counts.filter { $0.key != .all }.values.reduce(0, +), 1)
        XCTAssertEqual(counts[.all], 1, "a skipped message isn't in All either")
    }

    func testAccountFilterAppliesToSplitCounts() throws {
        try insert([
            Mail(id: "a1", account: "a", category: .newsletter, sentAt: 1),
            Mail(id: "b1", account: "b", category: .newsletter, sentAt: 2),
            Mail(id: "b2", account: "b", category: .personal, sentAt: 3)
        ])
        let onlyA = try store.inboxSplitUnreadConversationCounts(accountFilter: .accounts([AccountID("a")]), query: "")
        XCTAssertEqual(onlyA[InboxSplitID("newsletters")], 1)
        XCTAssertEqual(onlyA[.important], 0)
        let onlyB = try store.inboxSplitUnreadConversationCounts(accountFilter: .accounts([AccountID("b")]), query: "")
        XCTAssertEqual(onlyB[InboxSplitID("newsletters")], 1)
        XCTAssertEqual(onlyB[.important], 1)
        XCTAssertEqual(
            try store.mailboxListMessages(
                inMailboxPath: "INBOX", accountFilter: .accounts([AccountID("b")]), limit: 10, query: "",
                split: InboxSplitID("newsletters")
            ).map(\.id.rawValue),
            ["b1"]
        )
    }

    func testSplitCountsStayFastOnALargeInbox() throws {
        let categories = SmartCategory.allCases.map(\.rawValue)
        try store.databasePool.write { database in
            try database.execute(
                sql: """
                    WITH RECURSIVE fixture(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM fixture WHERE n < 19999)
                    INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                        is_seen, sent_at, to_emails, cc_emails)
                    SELECT printf('big%05d', n), char(97 + n % 3), printf('bt%05d', n / 3),
                        CASE WHEN n % 50 = 0 THEN 'me@' || char(97 + n % 3) || '.test'
                             ELSE printf('sender%d@d%d.test', n % 400, n % 40) END,
                        printf('Subject %d', n), '', json_extract(?, '$[' || (n % 13) || ']'),
                        n % 4 = 0, n, 'me@x.test', ''
                    FROM fixture;
                    INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id)
                    SELECT account_id, 'INBOX', 1, CAST(substr(id, 4) AS INTEGER), id FROM messages WHERE id LIKE 'big%';
                    INSERT INTO message_label_assignments(message_id, label_id, source_kind, created_at)
                    SELECT id, 'trips', 'smartInbox', 0 FROM messages WHERE id LIKE 'big%' AND CAST(substr(id, 4) AS INTEGER) % 11 = 0;
                    """,
                arguments: [String(decoding: try JSONEncoder().encode(categories), as: UTF8.self)]
            )
            try SQLiteMailSearchSchema.rebuild(database)
        }
        try store.applyInboxSplitChoices(
            Set(["notifications", "newsletters", "updates", "label.trips"].map { InboxSplitID($0) }), now: now
        )
        try store.saveInboxSplit(InboxSplit(
            id: InboxSplitID("q"), title: "Query",
            source: .filter([InboxSplitFilterCriterion(field: .query, value: "from:sender77")]),
            position: 0.1, alsoShowInImportant: false, updatedAt: now
        ))
        for index in 0..<20 {
            try store.setSenderSplitOverride(address: "sender\(index)@d\(index % 40).test", target: .important, now: now)
        }

        let tabs = try tabs()
        var counts: [InboxSplitID: Int] = [:]
        // The 1 s budget is wall-clock, so another process's load failed it (0.96 to 1.5 s at load 9 to 45) in ordinary
        // gates. It is checked only when asked (`Scripts/test-perf-budgets.sh`, PLAINPOST_PERF_BUDGETS=1): what it
        // guards, every lookup by an index and no scan, is held in every run by the Go twin's query-plan check
        // (core/store/sqlite's TestSplitCountsStayFastOnALargeInbox: same SQL, same SQLite). Without it the counts
        // and first pages at this size still run once and are checked.
        let checksBudget = ProcessInfo.processInfo.environment["PLAINPOST_PERF_BUDGETS"] == "1"
        // The best of three, so a moment of another process's load doesn't fail it.
        var fastest = Double.infinity
        for _ in 0..<(checksBudget ? 3 : 1) {
            let start = Date()
            counts = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
            for tab in tabs {
                _ = try store.mailboxListMessages(inMailboxPath: "INBOX", accountFilter: .all, limit: 200, query: "", split: tab)
            }
            fastest = min(fastest, Date().timeIntervalSince(start))
        }
        print("split counts and first pages through the core: \(fastest) s (best of \(checksBudget ? 3 : 1))")
        XCTAssertEqual(Set(counts.keys), Set(tabs).union([.all]))
        XCTAssertGreaterThan(counts[InboxSplitID("q")] ?? 0, 0)
        if checksBudget {
            // The work is SQLite's, so a debug build gets the same budget. Above it, add a
            // covering index rather than raising the budget.
            XCTAssertLessThan(fastest, 1.0, "split counts and first pages took \(fastest) s")
        }
        // Through the core (P5-T2a): its plans are core/store/sqlite's TestSplitCountsStayFastOnALargeInbox's to hold
        // (every lookup by index, no scan), the same SQL on the same SQLite.
    }

    // MARK: - Fixtures

    private struct Mail {
        var id: String
        var account = "a"
        var thread: String?
        var from = "someone@example.com"
        var category: SmartCategory
        var rawCategory: String?
        var seen = false
        var sentAt: Double
        var inbox = true
        var deleted = false
        var to = "me@a.test"
        var cc = ""
        var subject = "Hello"

        init(
            id: String, account: String = "a", thread: String? = nil, from: String = "someone@example.com",
            category: SmartCategory, rawCategory: String? = nil, seen: Bool = false, sentAt: Double,
            inbox: Bool = true, deleted: Bool = false,
            to: String = "me@a.test", cc: String = "", subject: String = "Hello"
        ) {
            self.id = id
            self.account = account
            self.thread = thread
            self.from = from
            self.category = category
            self.rawCategory = rawCategory
            self.seen = seen
            self.sentAt = sentAt
            self.inbox = inbox
            self.deleted = deleted
            self.to = to
            self.cc = cc
            self.subject = subject
        }
    }

    /// `legacy` stores the folder on the message only, as stores from before memberships did.
    private func insert(_ mails: [Mail], legacy: Bool = false) throws {
        try store.databasePool.write { database in
            for (index, mail) in mails.enumerated() {
                try database.execute(
                    sql: """
                        INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                            is_seen, is_deleted, sent_at, to_emails, cc_emails, mailbox_path)
                        VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?)
                        """,
                    arguments: [
                        mail.id, mail.account, mail.thread, mail.from, mail.subject,
                        mail.rawCategory ?? mail.category.rawValue,
                        mail.seen, mail.deleted, mail.sentAt, mail.to, mail.cc, mail.inbox ? "INBOX" : "Sent"
                    ]
                )
                guard !legacy else { continue }
                try database.execute(
                    sql: "INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, ?, 1, ?, ?)",
                    arguments: [mail.account, mail.inbox ? "INBOX" : "Sent", index + 1, mail.id]
                )
            }
        }
    }

    /// Every tab's list, grouped into conversations as the Inbox shows them, has as many
    /// unread conversations as its badge, and as many messages as its count.
    private func assertListsAgreeWithBadges(file: StaticString = #filePath, line: UInt = #line) throws {
        let counts = try store.inboxSplitUnreadConversationCounts(accountFilter: .all, query: "")
        for tab in try tabs() {
            let rows = try store.mailboxListMessages(
                inMailboxPath: "INBOX", accountFilter: .all, limit: 1_000, query: "", split: tab
            )
            let unread = Set(rows.filter { !$0.isSeen }.map { $0.threadID?.rawValue ?? "message_\($0.id.rawValue)" })
            XCTAssertEqual(unread.count, counts[tab], "\(tab)", file: file, line: line)
            XCTAssertEqual(
                try store.mailboxListMessageCount(inMailboxPath: "INBOX", accountFilter: .all, query: "", split: tab),
                rows.count, "\(tab)", file: file, line: line
            )
        }
    }

    private func ids(_ split: String) throws -> [String] {
        try ids(InboxSplitID(split))
    }

    private func ids(_ split: InboxSplitID) throws -> [String] {
        try store.mailboxListMessages(
            inMailboxPath: "INBOX", accountFilter: .all, limit: 1_000, query: "", split: split
        ).map(\.id.rawValue)
    }

    /// Validated as a save validates it, through the core (`ValidateInboxSplit`).
    private func filterSplit(_ criterion: InboxSplitFilterCriterion) throws -> InboxSplit {
        try store.validatedInboxSplit(InboxSplit(
            id: InboxSplitID("f"), title: "Filter", source: .filter([criterion]),
            position: 0.5, alsoShowInImportant: false, updatedAt: now
        ))
    }

    /// Important, then the readable splits by position and id.
    private func tabs() throws -> [InboxSplitID] {
        [.important] + (try store.inboxSplits()).map(\.id)
    }

    private func replaceSplits(with split: InboxSplit, keepDefaults: Bool = false) throws {
        for existing in try store.inboxSplits() where !keepDefaults || existing.id == split.id {
            try store.deleteInboxSplit(id: existing.id)
        }
        try store.saveInboxSplit(split)
    }
}
