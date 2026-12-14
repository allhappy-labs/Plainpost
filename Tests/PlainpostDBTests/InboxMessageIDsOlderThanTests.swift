import XCTest
import GRDB
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostNodeSeeding

/// Get Me To Zero's selection (spec §5.8): the Inbox conversations whose newest Inbox message
/// is older than the cutoff, in every split, under the account scope, as the Inbox lists them.
final class InboxMessageIDsOlderThanTests: XCTestCase {
    private let day: Double = 86_400
    private let now: Double = 1_800_000_000
    private var store: SQLiteMailStore!
    private var uid = 0

    override func setUpWithError() throws {
        let url = SQLiteTestFiles.databaseURL("inbox-older-than")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccounts([("a", "A", "me@a.test"), ("b", "B", "me@b.test")])
    }

    private func insert(
        _ id: String, account: String = "a", thread: String? = nil, category: SmartCategory = .personal,
        seen: Bool = true, flagged: Bool = false, daysAgo: Double, inbox: Bool = true
    ) throws {
        uid += 1
        let path = inbox ? "INBOX" : "Archive"
        try store.databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                        is_seen, is_flagged, is_deleted, sent_at, mailbox_path)
                    VALUES (?, ?, ?, 'x@example.com', ?, '', ?, ?, ?, 0, ?, ?)
                    """,
                arguments: [id, account, thread, id, category.rawValue, seen, flagged, now - daysAgo * day, path]
            )
            try database.execute(
                sql: "INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES (?, ?, 1, ?, ?, ?)",
                arguments: [account, path, uid, id, flagged ? "\\Flagged" : ""]
            )
        }
    }

    private var cutoff: Date { Date(timeIntervalSince1970: now - 7 * day) }

    private func select(
        keepUnread: Bool = false, keepStarred: Bool = false, accountFilter: MailboxAccountFilter = .all
    ) throws -> InboxOlderThanSelection {
        try store.inboxMessageIDs(olderThan: cutoff, keepUnread: keepUnread, keepStarred: keepStarred, accountFilter: accountFilter)
    }

    /// What Done takes along with a row: the other Inbox messages of its conversation.
    func testInboxConversationSiblings() throws {
        try insert("older", thread: "t", daysAgo: 3)
        try insert("newest", thread: "t", daysAgo: 1)
        try insert("archived", thread: "t", daysAgo: 2, inbox: false)
        try insert("other-account", account: "b", thread: "t", daysAgo: 1)
        try insert("alone", daysAgo: 1)
        let ids = ["newest", "older", "alone", "archived", "missing"].map { MessageID($0) }
        let found = try store.conversationSiblings(of: ids, in: .mailbox("INBOX", requireMember: true))
        XCTAssertEqual(found[MessageID("newest")]?.map(\.id.rawValue), ["older"])
        XCTAssertEqual(found[MessageID("older")]?.map(\.id.rawValue), ["newest"])
        XCTAssertNil(found[MessageID("alone")])
        XCTAssertNil(found[MessageID("archived")], "a list row shown from elsewhere takes nothing")
        XCTAssertNil(found[MessageID("missing")])
        // The reader shows the whole conversation: Done there takes the Inbox's messages.
        XCTAssertEqual(
            Set(try store.conversationSiblings(of: [MessageID("archived")], in: .mailbox("INBOX", requireMember: false))[MessageID("archived")]?.map(\.id.rawValue) ?? []),
            ["newest", "older"]
        )
    }

    private func addCopy(_ id: String, account: String = "a", in path: String) throws {
        uid += 1
        try store.databasePool.write { database in
            try database.execute(
                sql: "INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id) VALUES (?, ?, 1, ?, ?)",
                arguments: [account, path, uid, id]
            )
        }
    }

    private func moveOnly(_ id: String, to path: String) throws {
        try store.databasePool.write { database in
            try database.execute(sql: "DELETE FROM mailbox_messages WHERE message_id = ?", arguments: [id])
            try database.execute(sql: "UPDATE messages SET mailbox_path = ? WHERE id = ?", arguments: [path, id])
        }
        try addCopy(id, in: path)
    }

    /// Trash, Spam and Move from a folder's reader take the conversation's copies in that folder.
    func testConversationSiblingsInAFolder() throws {
        try insert("filed", thread: "t", daysAgo: 3)
        try insert("filed2", thread: "t", daysAgo: 2)
        try insert("still-in", thread: "t", daysAgo: 1)
        try moveOnly("filed", to: "Projects")
        try moveOnly("filed2", to: "projects")
        let found = try store.conversationSiblings(of: [MessageID("filed")], in: .mailbox("Projects", requireMember: true))
        XCTAssertEqual(found[MessageID("filed")]?.map(\.id.rawValue), ["filed2"])
        XCTAssertNil(
            try store.conversationSiblings(of: [MessageID("still-in")], in: .mailbox("Projects", requireMember: true))[MessageID("still-in")],
            "a row outside the folder takes nothing from it"
        )
    }

    /// A list that isn't one mailbox (Starred): each row takes those where it is itself.
    func testConversationSiblingsInTheRowsOwnMailbox() throws {
        try insert("in-1", thread: "t", daysAgo: 3)
        try insert("in-2", thread: "t", daysAgo: 2)
        try insert("filed-1", thread: "u", daysAgo: 3)
        try insert("filed-2", thread: "u", daysAgo: 2)
        try insert("elsewhere", thread: "u", daysAgo: 1)
        try moveOnly("filed-1", to: "Projects")
        try moveOnly("filed-2", to: "Projects")
        let found = try store.conversationSiblings(of: [MessageID("in-1"), MessageID("filed-1")], in: .ownMailbox)
        XCTAssertEqual(found[MessageID("in-1")]?.map(\.id.rawValue), ["in-2"])
        XCTAssertEqual(found[MessageID("filed-1")]?.map(\.id.rawValue), ["filed-2"])
        // A Node mirror moves memberships and leaves the message's own path behind.
        try store.databasePool.write { database in
            try database.execute(sql: "UPDATE messages SET mailbox_path = 'INBOX' WHERE id = 'filed-1'")
        }
        let mirrored = try store.conversationSiblings(of: [MessageID("filed-1")], in: .ownMailbox)
        XCTAssertEqual(mirrored[MessageID("filed-1")]?.map(\.id.rawValue), ["filed-2"])
    }

    /// Not Done: the Done messages only. Mail that is still in the Inbox, and sent mail filed in
    /// the archive (Gmail's All Mail), stay; Trash from the Done view takes the sent mail too.
    func testConversationSiblingsDone() throws {
        let paths = [DoneMailboxPaths(accountID: AccountID("a"), archive: "Archive", excluded: ["INBOX", "Junk", "Trash"], sent: "Sent")]
        try insert("row", thread: "t", daysAgo: 1, inbox: false)
        try insert("older", thread: "t", daysAgo: 3, inbox: false)
        try insert("my-reply", thread: "t", daysAgo: 2, inbox: false)
        try addCopy("my-reply", in: "Sent")
        try insert("other-account", account: "b", thread: "t", daysAgo: 1, inbox: false)
        let notDone = try store.conversationSiblings(of: [MessageID("row")], in: .done(paths, includingSent: false))
        XCTAssertEqual(notDone[MessageID("row")]?.map(\.id.rawValue), ["older"])
        let trash = try store.conversationSiblings(of: [MessageID("row")], in: .done(paths, includingSent: true))
        XCTAssertEqual(trash[MessageID("row")]?.map(\.id.rawValue), ["my-reply", "older"])
    }

    /// The Sync Node acts on the copy `membership(for:)` picks: a sibling whose picked copy is
    /// another folder can't be taken along from this one (the service would refuse it).
    func testConversationSiblingsLeaveOutANodeMessagesOtherCopy() throws {
        let direct = try store.mailSource(accountID: AccountID("a"))
        try store.replaceMailSource(direct.nodeBacked(
            nodeID: "30000000-0000-4000-8000-000000000802",
            logicalMailboxID: String(repeating: "B", count: 42) + "A",
            providerIdentity: "me@a.test"
        ), expectedGeneration: direct.generation)
        try insert("row", thread: "t", daysAgo: 1)
        try moveOnly("row", to: "Projects")
        try insert("single", thread: "t", daysAgo: 2)
        try moveOnly("single", to: "Projects")
        try insert("two-copies", thread: "t", daysAgo: 3)
        try addCopy("two-copies", in: "Projects")
        let found = try store.conversationSiblings(of: [MessageID("row")], in: .mailbox("Projects", requireMember: false))
        XCTAssertEqual(found[MessageID("row")]?.map(\.id.rawValue), ["single"])
        let inbox = try store.conversationSiblings(of: [MessageID("row")], in: .mailbox("INBOX", requireMember: false))
        XCTAssertEqual(inbox[MessageID("row")]?.map(\.id.rawValue), ["two-copies"])
    }

    /// Each sibling says which copy was matched: a Starred row in Archive whose sibling is in
    /// Archive and the Inbox names the Archive copy, not the Inbox one.
    func testConversationSiblingsNameTheMatchedCopy() throws {
        try insert("row", thread: "t", daysAgo: 1, inbox: false)
        try insert("both", thread: "t", daysAgo: 2, inbox: false)
        try addCopy("both", in: "INBOX")
        let own = try store.conversationSiblings(of: [MessageID("row")], in: .ownMailbox)[MessageID("row")]
        XCTAssertEqual(own, [ConversationSibling(id: MessageID("both"), mailboxPath: "Archive")])
        XCTAssertEqual(
            try store.actionMembership(for: MessageID("both"), shownIn: own?.first?.mailboxPath).mailboxPath, "Archive"
        )
    }

    /// A Done sibling in Archive and Sent, last synced from Sent: Trash from the Done view names
    /// the Archive copy, so the Sent copy stays.
    func testADoneSiblingNamesItsArchiveCopy() throws {
        let paths = [DoneMailboxPaths(accountID: AccountID("a"), archive: "Archive", excluded: ["INBOX"], sent: "Sent")]
        try insert("row", thread: "t", daysAgo: 1, inbox: false)
        try insert("mine", thread: "t", daysAgo: 2, inbox: false)
        try addCopy("mine", in: "Sent")
        try store.databasePool.write { database in
            try database.execute(sql: "UPDATE messages SET mailbox_path = 'Sent' WHERE id = 'mine'")
        }
        let found = try store.conversationSiblings(of: [MessageID("row")], in: .done(paths, includingSent: true))
        XCTAssertEqual(found[MessageID("row")], [ConversationSibling(id: MessageID("mine"), mailboxPath: "Archive")])
    }

    /// A folder's spelling of its path is what the copy lookup needs.
    func testConversationSiblingsNameTheCopysOwnSpelling() throws {
        try insert("row", thread: "t", daysAgo: 1)
        try insert("other", thread: "t", daysAgo: 2)
        try moveOnly("row", to: "Projects")
        try moveOnly("other", to: "projects")
        let found = try store.conversationSiblings(of: [MessageID("row")], in: .mailbox("Projects", requireMember: true))
        XCTAssertEqual(found[MessageID("row")]?.first?.mailboxPath, "projects")
    }

    /// Legacy threads group by subject, so outside the Inbox they act per message: an empty
    /// subject would otherwise tie unrelated mail together.
    func testLegacyThreadsActPerMessageOutsideTheInbox() throws {
        for (id, thread) in [("a1", "thr_uid_1"), ("b1", "thr_uid_2")] {
            try insert(id, thread: thread, daysAgo: 1)
            try moveOnly(id, to: "Projects")
            try store.databasePool.write { database in
                try database.execute(sql: "UPDATE messages SET subject = '' WHERE id = ?", arguments: [id])
            }
        }
        XCTAssertTrue(try store.conversationSiblings(of: [MessageID("a1")], in: .mailbox("Projects", requireMember: false)).isEmpty)
        XCTAssertTrue(try store.conversationSiblings(of: [MessageID("a1")], in: .ownMailbox).isEmpty)
        // The Inbox still groups them, as its list does.
        try insert("c1", thread: "thr_uid_3", daysAgo: 1)
        try insert("c2", thread: "thr_uid_4", daysAgo: 2)
        try store.databasePool.write { database in
            try database.execute(sql: "UPDATE messages SET subject = 'Same' WHERE id IN ('c1', 'c2')")
        }
        XCTAssertEqual(
            try store.conversationSiblings(of: [MessageID("c1")], in: .mailbox("INBOX", requireMember: true))[MessageID("c1")]?.map(\.id.rawValue),
            ["c2"]
        )
    }

    /// Spam never takes Sent copies or the user's own mail, whatever copies it asked for.
    func testSpamLeavesOutSentCopiesAndOwnMail() throws {
        let leftOut = ConversationLeftOut(folders: [AccountID("a"): ["Sent"]], ownAddresses: ["me@a.test"])
        try insert("row", thread: "t", daysAgo: 1)
        try insert("theirs", thread: "t", daysAgo: 2)
        try insert("filed-sent", thread: "t", daysAgo: 3)
        try addCopy("filed-sent", in: "Sent")
        try insert("from-me", thread: "t", daysAgo: 4)
        try store.databasePool.write { database in
            try database.execute(sql: "UPDATE messages SET from_email = 'ME@a.test' WHERE id = 'from-me'")
        }
        for copies in [ConversationCopies.mailbox("INBOX", requireMember: true), .ownMailbox] {
            let found = try store.conversationSiblings(of: [MessageID("row")], in: copies, leavingOut: leftOut)
            XCTAssertEqual(found[MessageID("row")]?.map(\.id.rawValue), ["theirs"], "\(copies)")
        }
        // A Sent folder's reader takes nothing.
        try insert("sent-1", thread: "s", daysAgo: 1)
        try insert("sent-2", thread: "s", daysAgo: 2)
        try moveOnly("sent-1", to: "Sent")
        try moveOnly("sent-2", to: "Sent")
        XCTAssertTrue(try store.conversationSiblings(of: [MessageID("sent-1")], in: .mailbox("Sent", requireMember: false), leavingOut: leftOut).isEmpty)
    }

    /// A draft in the thread is never taken along, by its folder or its flag, and a Drafts
    /// folder's reader takes nothing.
    func testDraftsAreNeverTakenAlong() throws {
        let leftOut = ConversationLeftOut(folders: [AccountID("a"): ["Drafts"]])
        try insert("row", thread: "t", daysAgo: 1)
        try insert("theirs", thread: "t", daysAgo: 2)
        try insert("flagged-draft", thread: "t", daysAgo: 3)
        try store.databasePool.write { database in
            try database.execute(sql: "UPDATE mailbox_messages SET flags = '\\Draft' WHERE message_id = 'flagged-draft'")
        }
        try insert("draft", thread: "t", daysAgo: 4)
        try addCopy("draft", in: "Drafts")
        let found = try store.conversationSiblings(of: [MessageID("row")], in: .mailbox("INBOX", requireMember: true), leavingOut: leftOut)
        XCTAssertEqual(found[MessageID("row")]?.map(\.id.rawValue), ["theirs"])
        try insert("d1", thread: "d", daysAgo: 1)
        try insert("d2", thread: "d", daysAgo: 2)
        try moveOnly("d1", to: "Drafts")
        try moveOnly("d2", to: "Drafts")
        XCTAssertTrue(try store.conversationSiblings(of: [MessageID("d1")], in: .mailbox("Drafts", requireMember: false), leavingOut: leftOut).isEmpty)
    }

    func testOlderThanCutoffOnly() throws {
        try insert("old", daysAgo: 30)
        try insert("week", daysAgo: 8)
        try insert("new", daysAgo: 2)
        try insert("archived", daysAgo: 30, inbox: false)
        // A conversation with a reply inside the week stays whole.
        try insert("thread-old", thread: "t1", daysAgo: 20)
        try insert("thread-new", thread: "t1", daysAgo: 1)
        // An old conversation goes whole, every Inbox message of it.
        try insert("pair-1", thread: "t2", daysAgo: 40)
        try insert("pair-2", thread: "t2", daysAgo: 10)

        let selection = try select()
        XCTAssertEqual(selection.messageIDs.map(\.rawValue), ["week", "pair-2", "old", "pair-1"], "newest first")
        XCTAssertEqual(selection.conversationCount, 3)
        XCTAssertEqual(selection.conversationKeys[MessageID("pair-1")], selection.conversationKeys[MessageID("pair-2")],
                       "a conversation's messages share its key")
    }

    func testKeepUnreadAndKeepStarred() throws {
        try insert("read", daysAgo: 30)
        try insert("unread", seen: false, daysAgo: 30)
        try insert("starred", flagged: true, daysAgo: 30)
        // Any unread or starred message keeps its conversation.
        try insert("t-read", thread: "t", daysAgo: 30)
        try insert("t-unread", thread: "t", seen: false, daysAgo: 31)

        XCTAssertEqual(Set(try select().messageIDs.map(\.rawValue)), ["read", "unread", "starred", "t-read", "t-unread"])
        XCTAssertEqual(Set(try select(keepUnread: true).messageIDs.map(\.rawValue)), ["read", "starred"])
        XCTAssertEqual(Set(try select(keepStarred: true).messageIDs.map(\.rawValue)), ["read", "unread", "t-read", "t-unread"])
        let both = try select(keepUnread: true, keepStarred: true)
        XCTAssertEqual(both.messageIDs.map(\.rawValue), ["read"])
        XCTAssertEqual(both.conversationCount, 1)
    }

    func testSpansAllSplitsInAccountScope() throws {
        try insert("person", category: .personal, daysAgo: 30)
        try insert("news", category: .newsletter, daysAgo: 30)
        try insert("receipt", category: .receipt, daysAgo: 30)
        try insert("alert", category: .notification, daysAgo: 30)
        try insert("other-account", account: "b", category: .newsletter, daysAgo: 30)

        XCTAssertEqual(Set(try select(accountFilter: .accounts([AccountID("a")])).messageIDs.map(\.rawValue)),
                       ["person", "news", "receipt", "alert"])
        XCTAssertEqual(try select().messageIDs.count, 5)
        XCTAssertEqual(try select(accountFilter: .accounts([AccountID("b")])).messageIDs.map(\.rawValue), ["other-account"])
    }

    func testRuleSkippedMailExcluded() throws {
        try insert("kept", daysAgo: 30)
        try insert("skipped", daysAgo: 30)
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO mail_rule_message_actions(message_id, account_id, action, source_rule_ids_json, created_at)
                VALUES ('skipped', 'a', 'skipInbox', '[]', 0)
                """)
        }
        XCTAssertEqual(try select().messageIDs.map(\.rawValue), ["kept"])
    }

    func testEmptyInboxSelectsNothing() throws {
        let selection = try select()
        XCTAssertEqual(selection, InboxOlderThanSelection(messageIDs: [], conversationCount: 0, conversationKeys: [:]))
    }
}
