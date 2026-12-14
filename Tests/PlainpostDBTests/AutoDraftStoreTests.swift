import Foundation
import GRDB
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
import XCTest
import PlainpostCoreTestSupport

/// Who gets an Auto Draft, and how a saved one goes stale (v103).
final class AutoDraftStoreTests: XCTestCase {
    private let now = Date()

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("auto-drafts")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccount("acc", displayName: "Me", email: "me@x.example")
        return store
    }

    private func insert(
        _ id: String, thread: String? = "t1", from: String = "anna@x.example", category: String = "personal",
        requiresAction: Bool = true, box: String = "INBOX", age: TimeInterval = 3_600, unsubscribe: Bool = false,
        rfc: String? = nil, subject: String = "S", in store: SQLiteMailStore
    ) throws {
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category,
                    smart_requires_action, mailbox_path, sent_at, list_unsubscribe_json, rfc_message_id)
                VALUES (?, 'acc', ?, ?, ?, '', 'Body', ?, ?, ?, ?, ?, ?)
                """, arguments: [
                    id, thread, from, subject, category, requiresAction, box, now.addingTimeInterval(-age).timeIntervalSince1970,
                    unsubscribe ? #"{"oneClick":true}"# : nil, rfc,
                ])
        }
    }

    private func draft(_ id: String, key: String = "t1") -> AutoDraft {
        AutoDraft(
            messageID: MessageID(id), accountID: AccountID("acc"), threadKey: key,
            replies: [AutoDraftReply(label: "Yes", body: "Works."), AutoDraftReply(label: "No", body: "Can't.")],
            providerID: "foundation", modelID: "m", createdAt: now
        )
    }

    private func userDraft(thread: String?, inReplyTo: String? = nil, id: String = "drf_user") -> Draft {
        Draft(
            id: DraftID(id), accountID: AccountID("acc"), from: EmailAddress("me@x.example"), to: [EmailAddress("anna@x.example")],
            cc: [], bcc: [], subject: "Re: S", bodyPlain: "Hello", createdBy: "local-user", aiGenerated: false,
            sourceThreadID: thread.map { ThreadID($0) }, inReplyTo: inReplyTo
        )
    }

    private let actor = Actor(id: "local-user", kind: .user, displayName: "Me", permissions: .guiUser)

    // MARK: Candidates

    func testV103() throws {
        let store = try makeStore()
        let tables = try store.databasePool.read { database in
            try String.fetchAll(database, sql: "SELECT name FROM sqlite_master WHERE type = 'table' AND name LIKE 'auto_draft%' ORDER BY name")
        }
        XCTAssertEqual(tables, ["auto_draft_attempts", "auto_draft_dismissals", "auto_draft_usage", "auto_drafts"])
        let applied = try store.databasePool.read { database in
            try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM grdb_migrations WHERE identifier = 'v103-auto-drafts')")
        }
        XCTAssertEqual(applied, true)
    }

    /// 30 messages, each failing at most one fact; the query must agree with the pure policy and
    /// with what the fixture says by hand.
    func testCandidatesMatchPureEligibility() throws {
        let store = try makeStore()
        var eligible: Set<String> = []
        for index in 0..<10 {
            try insert("ok\(index)", thread: "ok\(index)", age: 3_600 + Double(index), in: store)
            eligible.insert("ok\(index)")
        }
        try insert("noThread", thread: nil, in: store); eligible.insert("noThread")
        try insert("archived", thread: "a", box: "Archive", in: store)
        try insert("own", thread: "b", from: "ME@x.example", in: store)
        try insert("news", thread: "c", category: "newsletter", in: store)
        try insert("fyi", thread: "d", requiresAction: false, in: store)
        try insert("old", thread: "e", age: AutoDraftEligibility.window + 60, in: store)
        try insert("list", thread: "f", unsubscribe: true, in: store)
        try insert("older", thread: "g", age: 7_200, in: store)
        try insert("newer", thread: "g", age: 3_600, in: store); eligible.insert("newer")
        try insert("repliedTo", thread: "h", age: 7_200, in: store)
        try insert("myReply", thread: "h", from: "me@x.example", box: "Sent", age: 3_600, in: store)
        try insert("drafted", thread: "i", in: store)
        _ = try store.createDraft(userDraft(thread: "i"), actor: actor)
        try insert("dismissed", thread: "j", in: store)
        try store.dismissAutoDraft(messageID: MessageID("dismissed"), now: now)
        try insert("muted", thread: "k", from: "loud@x.example", in: store)
        try store.saveMailRule(TestMailRules.mute(.sender(address: "loud@x.example"), now: now))
        try insert("hasOne", thread: "l", in: store)
        try store.saveAutoDraft(draft("hasOne", key: "l"))
        try insert("tried", thread: "m", in: store)
        XCTAssertTrue(try store.beginAutoDraftAttempt(messageID: MessageID("tried"), jobID: "job", now: now))
        try insert("sentFolderOnly", thread: "n", box: "Sent", in: store)
        try insert("trashed", thread: "o", box: "Trash", in: store)
        try insert("splitPinned", thread: "p", from: "pinned@x.example", in: store)
        try store.setSenderSplitOverride(address: "pinned@x.example", target: .split(InboxSplitID("notifications")), now: now)

        try insert("spam", thread: "q", box: "Junk", in: store)

        let found = Set(try store.autoDraftCandidates(now: now, limit: 100).map(\.rawValue))
        XCTAssertEqual(found, eligible)

        let all = try store.databasePool.read { try String.fetchAll($0, sql: "SELECT id FROM messages") }
        XCTAssertGreaterThanOrEqual(all.count, 30)
        for id in all where !["hasOne", "tried"].contains(id) {
            let facts = try XCTUnwrap(try store.autoDraftFacts(messageID: MessageID(id), now: now), id)
            XCTAssertEqual(AutoDraftEligibility.isEligible(facts, now: now), eligible.contains(id), id)
        }
    }

    func testCandidatesAreNewestFirstAndLimited() throws {
        let store = try makeStore()
        try insert("a", thread: "a", age: 300, in: store)
        try insert("b", thread: "b", age: 100, in: store)
        try insert("c", thread: "c", age: 200, in: store)
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 2).map(\.rawValue), ["b", "c"])
    }

    /// A split the user set to also show in Important is Important mail: it's listed there.
    func testSplitAlsoShownInImportantCounts() throws {
        let store = try makeStore()
        var split = try XCTUnwrap(try store.inboxSplits().first { $0.id == InboxSplitID("newsletters") })
        split.alsoShowInImportant = true
        try store.saveInboxSplit(split)
        try insert("news", thread: "n", category: "newsletter", in: store)
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10).map(\.rawValue), ["news"])
    }

    /// A conversation thread muted by its root: every message of it is muted.
    func testThreadMuteCounts() throws {
        let store = try makeStore()
        try insert("root", thread: "t1", age: 7_200, rfc: "<root@x>", in: store)
        try insert("reply", thread: "t1", age: 3_600, rfc: "<reply@x>", in: store)
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10).map(\.rawValue), ["reply"])
        let rule = TestMailRules.mute(.thread(rootMessageID: "<root@x>", subject: "S", accountID: AccountID("acc")), now: now)
        try store.saveMailRule(rule)
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10), [])
    }

    func testTheSameConversationKeyGroupsLegacyThreads() throws {
        let store = try makeStore()
        try insert("uid1", thread: "thr_uid_1", age: 7_200, subject: "Plan", in: store)
        try insert("uid2", thread: "thr_uid_2", age: 3_600, subject: "Re: Plan", in: store)
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10).map(\.rawValue), ["uid2"])
    }

    // MARK: Lifecycle

    func testNewerMessageDeletesStaleAutoDraft() throws {
        let store = try makeStore()
        try insert("m1", age: 7_200, in: store)
        try store.saveAutoDraft(draft("m1"))
        XCTAssertEqual(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc"))?.messageID, MessageID("m1"))
        XCTAssertEqual(try store.autoDraftThreadKeys(accountFilter: .all), ["t1"])

        try insert("m0", age: 9_000, in: store)
        try store.clearAutoDraftsSupersededBy([MessageID("m0")]) // threadsGainedMessage, replayed (P4-f3)
        XCTAssertNotNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")), "an older copy arriving late isn't newer")

        try insert("m2", age: 60, in: store)
        try store.clearAutoDraftsSupersededBy([MessageID("m2")]) // threadsGainedMessage, replayed (P4-f3)
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
        XCTAssertEqual(try store.autoDraftThreadKeys(accountFilter: .all), [])
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10).map(\.rawValue), ["m2"], "the new message is evaluated afresh")
    }

    func testNewerMessageThroughTheIncomingPathDeletesAutoDraft() throws {
        let store = try makeStore()
        try insert("m1", age: 7_200, in: store)
        try store.saveAutoDraft(draft("m1"))
        let incoming = MessageSummary(
            id: MessageID("m2"), threadID: ThreadID("t1"), from: EmailAddress("anna@x.example"), subject: "S", preview: "",
            smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false, body: "New", sentAt: now
        )
        _ = try store.commitIncomingMessage(
            incoming, metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: AccountID("acc"), mailboxPath: "INBOX", uidValidity: 1, uid: 2, notificationEligible: false
        )
        try store.clearAutoDraftsSupersededBy([MessageID("m2")]) // threadsGainedMessage, replayed (P4-f3)
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
    }

    func testAMessageMovedIntoTheThreadOrDeletedDropsTheDraft() throws {
        let store = try makeStore()
        try insert("m1", age: 7_200, in: store)
        try insert("other", thread: "t9", age: 60, in: store)
        try store.saveAutoDraft(draft("m1"))
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET thread_id = 't1' WHERE id = 'other'") }
        try store.clearAutoDraftsSupersededBy([MessageID("other")]) // rethreaded, replayed (P4-f3)
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))

        try store.saveAutoDraft(draft("m1"))
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET is_deleted = 1 WHERE id = 'other'") }
        try store.clearAutoDraftsAndTranslations(ofSoftDeleted: [MessageID("other")]) // softDeleted, replayed
        try store.saveAutoDraft(draft("m1"))
        XCTAssertNotNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET is_deleted = 1 WHERE id = 'm1'") }
        try store.clearAutoDraftsAndTranslations(ofSoftDeleted: [MessageID("m1")]) // softDeleted, replayed
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
    }

    /// On the split store no Swift trigger writes into the core's tables (P4-f3): the Auto Drafts
    /// follow-ups are the change log's (`CoreChangeReplayerTests`), and the core's own triggers need
    /// no app function.
    func testNoSwiftTriggerReachesTheCoresTables() throws {
        let store = try makeStore()
        let (temp, core) = try store.databasePool.write { database in
            (try String.fetchAll(database, sql: "SELECT name FROM sqlite_temp_master WHERE type = 'trigger'"),
             try String.fetchAll(database, sql: "SELECT sql FROM core.sqlite_master WHERE type = 'trigger' AND sql IS NOT NULL"))
        }
        XCTAssertEqual(temp, [])
        XCTAssertFalse(core.isEmpty)
        XCTAssertFalse(core.joined().contains("plainpost_"))
    }

    /// Moved out of the Inbox: no card or marker; moved back, both return.
    func testAMovedConversationHidesItsDraft() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try store.saveAutoDraft(draft("m1"))
        XCTAssertNotNil(try store.autoDraft(messageID: MessageID("m1")))
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET mailbox_path = 'Archive' WHERE id = 'm1'") }
        XCTAssertNil(try store.autoDraft(messageID: MessageID("m1")))
        XCTAssertEqual(try store.autoDraftThreadKeys(accountFilter: .all), [])
        try store.databasePool.write { try $0.execute(sql: "UPDATE messages SET mailbox_path = 'INBOX' WHERE id = 'm1'") }
        XCTAssertNotNil(try store.autoDraft(messageID: MessageID("m1")))
    }

    /// The trigger leaves a legacy thread's row: the marker checks it's still the last message.
    func testLegacyThreadMarkerGoesWhenANewerMessageArrives() throws {
        let store = try makeStore()
        try insert("uid1", thread: "thr_uid_1", age: 7_200, subject: "Plan", in: store)
        try store.saveAutoDraft(draft("uid1", key: "legacy_subject_plan"))
        XCTAssertEqual(try store.autoDraftThreadKeys(accountFilter: .all), ["thr_uid_1"])
        try insert("uid2", thread: "thr_uid_2", age: 60, subject: "Re: Plan", in: store)
        XCTAssertEqual(try store.autoDraftThreadKeys(accountFilter: .all), [])
    }

    func testTrashAndSpamStayOutOfThePromptConversation() throws {
        let store = try makeStore()
        try insert("kept", age: 7_200, in: store)
        try insert("binned", box: "Trash", age: 3_600, in: store)
        try insert("junked", box: "Junk", age: 1_800, in: store)
        XCTAssertEqual(
            try store.promptConversation(threadKey: "t1", accountID: AccountID("acc")).map(\.id.rawValue), ["kept"]
        )
    }

    func testNoTextIsNoCandidateUntilTextArrives() throws {
        let store = try makeStore()
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category,
                    smart_requires_action, mailbox_path, sent_at)
                VALUES ('blank', 'acc', 'tb', 'a@x.example', 'S', '', '', 'personal', 1, 'INBOX', ?)
                """, arguments: [now.timeIntervalSince1970 - 60])
        }
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10), [])
        try store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET body_html = '<p>Hello</p>' WHERE id = 'blank'") }
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10), [MessageID("blank")])
    }

    func testHTMLWithNoReadableTextIsNoCandidateUntilItsContentChanges() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET body_text = '', preview = '', body_html = '<img src=\"x\">' WHERE id = 'm1'") }
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10), [], "nothing to answer: queueing it again on each store change bills nothing but never ends")
        try store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET body_html = '<div>Friday works?</div>' WHERE id = 'm1'") }
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10), [MessageID("m1")])
    }

    func testUserDraftDeletesAutoDraft() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try store.saveAutoDraft(draft("m1"))
        _ = try store.createDraft(userDraft(thread: "other"), actor: actor)
        try store.clearAutoDraftsAnsweredBy(drafts: [userDraft(thread: "other").id]) // draftSaved, replayed (P4-f3)
        XCTAssertNotNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")), "another thread's draft leaves it")
        _ = try store.createDraft(userDraft(thread: "t1", id: "drf_user2"), actor: actor)
        try store.clearAutoDraftsAnsweredBy(drafts: [DraftID("drf_user2")])
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
    }

    /// A reply to a message with no thread names it by Message-ID.
    func testUserDraftToAThreadlessMessageDeletesAutoDraft() throws {
        let store = try makeStore()
        try insert("m1", thread: nil, rfc: "<m1@x>", in: store)
        try store.saveAutoDraft(draft("m1", key: "message_m1"))
        let reply = try store.createDraft(userDraft(thread: nil, inReplyTo: "<m1@x>"), actor: actor)
        try store.clearAutoDraftsAnsweredBy(drafts: [reply.id]) // draftSaved, replayed (P4-f3)
        XCTAssertNil(try store.autoDraft(threadKey: "message_m1", accountID: AccountID("acc")))
        XCTAssertEqual(try store.autoDraftFacts(messageID: MessageID("m1"), now: now)?.hasUserReplyDraft, true)
    }

    /// A background AI job's draft isn't the user's.
    func testAIJobDraftLeavesAutoDraft() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try store.saveAutoDraft(draft("m1"))
        _ = try store.createDraft(userDraft(thread: "t1", id: "drf_ai_job"), actor: actor)
        XCTAssertNotNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
        XCTAssertEqual(try store.autoDraftFacts(messageID: MessageID("m1"), now: now)?.hasUserReplyDraft, false)
    }

    func testSentReplyDeletesAutoDraft() throws {
        let store = try makeStore()
        try insert("m1", age: 7_200, in: store)
        try store.saveAutoDraft(draft("m1"))
        // From another device: the sent copy syncs in.
        try insert("sent", from: "me@x.example", box: "Sent", age: 60, in: store)
        try store.clearAutoDraftsSupersededBy([MessageID("sent")]) // threadsGainedMessage, replayed (P4-f3)
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10), [], "nothing is left to answer")
    }

    func testDismissedNeverCandidate() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try store.saveAutoDraft(draft("m1"))
        try store.dismissAutoDraft(messageID: MessageID("m1"), now: now)
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10), [])
    }

    /// Edit used it: the composer has it now, and closing that composer doesn't bring it back.
    func testConsumedIsGoneAndNeverACandidateAgain() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        XCTAssertTrue(try store.beginAutoDraftAttempt(messageID: MessageID("m1"), jobID: "j1", now: now))
        try store.saveAutoDraft(draft("m1"))
        try store.consumeAutoDraft(messageID: MessageID("m1"))
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10), [])
    }

    func testRepliesRoundTripVerbatim() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let replies = [AutoDraftReply(label: "  Sí ", body: "  Dear **Anna**,\n\n— ok 🙂  \n"), AutoDraftReply(label: "No", body: "x")]
        try store.saveAutoDraft(AutoDraft(
            messageID: MessageID("m1"), accountID: AccountID("acc"), threadKey: "t1", replies: replies,
            providerID: "openrouter", modelID: "m/x", createdAt: now
        ))
        let read = try XCTUnwrap(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
        XCTAssertEqual(read.replies, replies)
        XCTAssertEqual(read.providerID, "openrouter")
        XCTAssertEqual(read.modelID, "m/x")
    }

    func testThreadKeysFollowTheAccountFilter() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try store.saveAutoDraft(draft("m1"))
        XCTAssertEqual(try store.autoDraftThreadKeys(accountFilter: .accounts([AccountID("acc")])), ["t1"])
        XCTAssertEqual(try store.autoDraftThreadKeys(accountFilter: .accounts([AccountID("other")])), [])
    }

    /// What the change log's follow-ups do (P4-f3: no Swift trigger on the core's tables any more).
    func testDeletingTheMessageCascades() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try store.saveAutoDraft(draft("m1"))
        try store.dismissAutoDraft(messageID: MessageID("m1"), now: now)
        try store.databasePool.write { try $0.execute(sql: "DELETE FROM messages WHERE id = 'm1'") }
        try store.clearSwiftRows(ofRemoved: [MessageID("m1")]) // removed, replayed (P4-f3)
        let left = try store.databasePool.read { database in
            try Int.fetchOne(database, sql: """
                SELECT (SELECT COUNT(*) FROM auto_drafts) + (SELECT COUNT(*) FROM auto_draft_dismissals)
                """)
        }
        XCTAssertEqual(left, 0)
    }

    func testDeleteAllLeavesDismissals() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try insert("m2", thread: "t2", in: store)
        try store.saveAutoDraft(draft("m1"))
        try store.dismissAutoDraft(messageID: MessageID("m2"), now: now)
        try store.deleteAllAutoDrafts()
        XCTAssertEqual(try store.autoDraftThreadKeys(accountFilter: .all), [])
        XCTAssertEqual(try store.autoDraftFacts(messageID: MessageID("m2"), now: now)?.dismissed, true)
    }

    // MARK: Budget and attempts

    func testBudgetCountsUpToTheCapPerDay() throws {
        let store = try makeStore()
        XCTAssertEqual(try store.autoDraftUsage(day: "2026-10-30"), 0)
        XCTAssertTrue(try store.consumeAutoDraftBudget(day: "2026-10-30", cap: 2))
        XCTAssertTrue(try store.consumeAutoDraftBudget(day: "2026-10-30", cap: 2))
        XCTAssertFalse(try store.consumeAutoDraftBudget(day: "2026-10-30", cap: 2))
        XCTAssertEqual(try store.autoDraftUsage(day: "2026-10-30"), 2, "a refused call isn't an attempt")
        XCTAssertFalse(try store.consumeAutoDraftBudget(day: "2026-10-31", cap: 0))
        XCTAssertTrue(try store.consumeAutoDraftBudget(day: "2026-10-31", cap: 1))
        XCTAssertEqual(try store.autoDraftUsage(day: "2026-10-31"), 1)
    }

    func testSkippedIsNotDeferred() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try store.skipAutoDrafts(messageIDs: [MessageID("m1")], now: now)
        XCTAssertEqual(try store.autoDraftCandidates(now: now, limit: 10), [])
        XCTAssertEqual(try store.autoDraftCandidates(now: now.addingTimeInterval(86_400), limit: 10), [])
    }

    func testAttemptBelongsToItsJob() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        XCTAssertTrue(try store.beginAutoDraftAttempt(messageID: MessageID("m1"), jobID: "j1", now: now))
        XCTAssertTrue(try store.beginAutoDraftAttempt(messageID: MessageID("m1"), jobID: "j1", now: now), "that job's retry")
        XCTAssertFalse(try store.beginAutoDraftAttempt(messageID: MessageID("m1"), jobID: "j2", now: now))
    }
}
