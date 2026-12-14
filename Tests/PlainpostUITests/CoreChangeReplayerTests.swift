import Foundation
import GRDB
import PlainpostCore
import PlainpostCoreBridge
@testable import PlainpostDB
import PlainpostProtocolTypes
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

/// The core's change log replayed into the app (phase 4 plan, decisions 9 and 10; P4-e1), on
/// macOS and the iOS simulator.
///
/// - Each Swift follow-up does what the app trigger (or foreign-key cascade) it replaces did: the
///   same write against two app DBs, one with the trigger and one without it plus the follow-up,
///   leaves the same rows.
/// - `CoreChangeReplayer` against a real core: acknowledged seq, signal scopes, MailboxChanged,
///   trim below the lowest consumer, StoreReset; and the follow-ups reading the core's rows
///   through the attach in a store-split app DB.
final class CoreChangeReplayerTests: XCTestCase {
    private var directories: [URL] = []
    private var worlds: [CoreStoreTestWorld] = []

    override func tearDown() {
        for world in worlds { world.removeFiles() }
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        worlds = []
        directories = []
    }

    private func path() throws -> String {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-replay-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        return directory.appendingPathComponent("app.sqlite").path
    }

    private func makeStore(coreStorePath: String? = nil) throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: try path(), coreStorePath: coreStorePath)
        try store.migrate()
        return store
    }

    /// A split test store: its moved tables are in its own core file, read through the test reader core, as the
    /// follow-ups read them in production (P5-r4).
    private func makeSplitStore() throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: try path())
        try store.migrate()
        return store
    }

    /// `sql` on `store`'s app DB with its core file attached: the moved tables' rows land in the core file.
    private static func execute(_ sql: String, on store: SQLiteMailStore, foreignKeys: Bool = true) throws {
        guard let core = store.coreStorePath else { return try CoreStoreTestWorld.execute(sql, path: store.databasePool.path, foreignKeys: foreignKeys) }
        let quoted = core.replacingOccurrences(of: "'", with: "''")
        try CoreStoreTestWorld.execute("ATTACH DATABASE '\(quoted)' AS core; " + sql, path: store.databasePool.path, foreignKeys: foreignKeys)
    }

    // MARK: Follow-ups against the triggers they replace

    private static func message(_ id: String, thread: String?, sentAt: Double?, rfc: String? = nil) -> String {
        let thread = thread.map { "'\($0)'" } ?? "NULL"
        let sent = sentAt.map { "\($0)" } ?? "NULL"
        let rfc = rfc.map { "'\($0)'" } ?? "NULL"
        return """
            INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, sent_at, rfc_message_id)
            VALUES ('\(id)', 'acc', \(thread), 'a@example.com', 'Plans', 'p', 'primary', \(sent), \(rfc));
            """
    }

    private static func autoDraft(_ messageID: String, key: String, account: String = "acc") -> String {
        "INSERT INTO auto_drafts (message_id, account_id, thread_key, replies_json, provider_id, model_id, created_at) VALUES ('\(messageID)', '\(account)', '\(key)', '[]', 'p', 'm', 0);"
    }

    private static func translation(_ messageID: String) -> String {
        """
        INSERT INTO message_translations (message_id, target_language_id, source_fingerprint, provider_id, model_id,
            contract_version, body_kind, translated_body, created_at, updated_at)
        VALUES ('\(messageID)', 'de', 'f', 'p', 'm', 'v1', 'plain', 'Hallo', 0, 0);
        """
    }

    private static func snapshot(_ store: SQLiteMailStore) throws -> [String] {
        try store.databasePool.read { database in
            try String.fetchAll(database, sql: "SELECT 'draft ' || message_id || ' ' || thread_key FROM auto_drafts ORDER BY 1")
                + String.fetchAll(database, sql: "SELECT 'translation ' || message_id FROM message_translations ORDER BY 1")
                + String.fetchAll(database, sql: "SELECT 'dismissal ' || message_id FROM auto_draft_dismissals ORDER BY 1")
                + String.fetchAll(database, sql: "SELECT 'produced ' || job_id || ' ' || draft_id FROM durable_job_produced_drafts ORDER BY 1")
        }
    }

    /// Runs `change` on an app DB with `trigger` and on one without it followed by `followUp`, and
    /// checks both end alike and that the trigger changed something.
    private func assertFollowUpMatchesTrigger(
        _ trigger: String?, seed: String, change: String, foreignKeysOffForChange: Bool = false,
        followUp: (SQLiteMailStore) throws -> Void, file: StaticString = #filePath, line: UInt = #line
    ) throws {
        let withTrigger = try makeStore()
        try CoreStoreTestWorld.execute(seed, path: withTrigger.databasePool.path)
        let before = try Self.snapshot(withTrigger)
        try CoreStoreTestWorld.execute(change, path: withTrigger.databasePool.path)
        let expected = try Self.snapshot(withTrigger)
        XCTAssertNotEqual(expected, before, "the trigger changed nothing", file: file, line: line)

        // The side without the trigger is a split store, as the replay finds it after v109 (no app trigger on the
        // moved tables): its follow-up reads the core's facts.
        let withoutTrigger = try makeSplitStore()
        if let trigger {
            try withoutTrigger.databasePool.write { try $0.execute(sql: "DROP TRIGGER IF EXISTS \(trigger)") }
        }
        try Self.execute(seed, on: withoutTrigger)
        try Self.execute(change, on: withoutTrigger, foreignKeys: !foreignKeysOffForChange)
        XCTAssertEqual(try Self.snapshot(withoutTrigger), before, "the change alone did the follow-up's work", file: file, line: line)
        try followUp(withoutTrigger)
        XCTAssertEqual(try Self.snapshot(withoutTrigger), expected, file: file, line: line)
        try followUp(withoutTrigger) // idempotent: a replay may repeat
        XCTAssertEqual(try Self.snapshot(withoutTrigger), expected, file: file, line: line)
    }

    func testThreadsGainedMessageDoesWhatAutoDraftsNewerMessageDid() throws {
        try assertFollowUpMatchesTrigger(
            "auto_drafts_newer_message",
            seed: Self.message("old", thread: "thr_1", sentAt: 100) + Self.message("other", thread: "thr_2", sentAt: 100)
                + Self.message("later", thread: "thr_1", sentAt: 900)
                + Self.autoDraft("old", key: "thr_1") + Self.autoDraft("other", key: "thr_2") + Self.autoDraft("later", key: "thr_1"),
            change: Self.message("new", thread: "thr_1", sentAt: 500),
            followUp: { try $0.clearAutoDraftsSupersededBy([MessageID("new")]) }
        )
    }

    /// After a store reset (or a resync) a message comes back with only the rules' category; its cached Smart Inbox
    /// classification is written back when the replay sees it inserted, with no AI call, so it doesn't look
    /// unclassified and an incremental run (which skips cache hits) has nothing to redo. A message with no cache row
    /// keeps what the sync wrote.
    func testThreadsGainedMessageRestoresTheCachedSmartInboxClassification() throws {
        let store = try makeSplitStore()
        try Self.execute(Self.message("back", thread: "thr_1", sentAt: 100) + Self.message("fresh", thread: "thr_2", sentAt: 200),
                         on: store)
        try CoreStoreTestWorld.execute("""
            INSERT INTO smart_inbox_classification_cache (
                message_id, source_fingerprint, category, priority, requires_action, confidence, label_matches_json,
                catalog_fingerprint, provider_id, model_id, classified_at, updated_at
            ) VALUES ('back', 'fp', 'finance', 'high', 1, 0.91, '[]', 'cat', 'anthropic', 'haiku', 1, 1);
            """, path: store.databasePool.path)
        let log = ScriptedLog(entries: [
            CoreChangeEntry(seq: 1, kind: CoreChangeKind.threadsGainedMessage, ids: ["back", "fresh"], created: Date()),
        ])
        let writer = CoreChangeReplayer(store: store, log: log, consumer: "ios", trimsLog: false, postSignal: { _ in })
        XCTAssertEqual(try writer.replay().replayed, 1)

        let state = try CoreStoreTestWorld.coreStrings("""
            SELECT id || ' ' || smart_category || ' ' || smart_priority || ' ' || smart_requires_action || ' '
                || coalesce(smart_confidence, '-') FROM messages ORDER BY id
            """, path: try XCTUnwrap(store.coreStorePath))
        XCTAssertEqual(state, ["back finance high 1 0.91", "fresh primary normal 0 -"])
        // The cache row stays a hit: an incremental run still skips the message (no paid rerun).
        XCTAssertEqual(try CoreStoreTestWorld.strings(store, "SELECT source_fingerprint FROM smart_inbox_classification_cache"), ["fp"])

        // The user's own category wins: a manual recategorize updates the cache row, so the next restore (another
        // reset) brings the user's choice back, not the Smart Inbox's.
        try store.recategorize([MessageCategoryUpdate(messageID: MessageID("back"), category: .personal)], actor: PlainpostFixtures.guiUser)
        XCTAssertEqual(try CoreStoreTestWorld.strings(store, "SELECT category FROM smart_inbox_classification_cache"), ["personal"])
        try Self.execute("UPDATE messages SET smart_category = 'primary', smart_priority = 'normal', smart_requires_action = 0, smart_confidence = NULL WHERE id = 'back';", on: store)
        try store.acknowledgeCoreChanges(consumer: "ios", through: 0)
        XCTAssertEqual(try writer.replay().replayed, 1)
        XCTAssertEqual(try CoreStoreTestWorld.coreStrings("""
            SELECT smart_category || ' ' || smart_priority || ' ' || smart_requires_action || ' ' || smart_confidence
            FROM messages WHERE id = 'back'
            """, path: try XCTUnwrap(store.coreStorePath)), ["personal high 1 0.91"])
    }

    func testRethreadedDoesWhatAutoDraftsMessageRethreadedDid() throws {
        try assertFollowUpMatchesTrigger(
            "auto_drafts_message_rethreaded",
            seed: Self.message("old", thread: "thr_1", sentAt: 100) + Self.message("moving", thread: "thr_9", sentAt: 300)
                + Self.message("legacy", thread: "thr_uid_1", sentAt: 50)
                + Self.autoDraft("old", key: "thr_1") + Self.autoDraft("legacy", key: "thr_uid_1"),
            change: "UPDATE messages SET thread_id = 'thr_1' WHERE id = 'moving';",
            followUp: { try $0.clearAutoDraftsSupersededBy([MessageID("moving")]) }
        )
    }

    func testSoftDeletedDoesWhatAutoDraftsMessageDeletedDid() throws {
        try assertFollowUpMatchesTrigger(
            "auto_drafts_message_deleted",
            seed: Self.message("gone", thread: "thr_1", sentAt: 100) + Self.message("kept", thread: "thr_2", sentAt: 100)
                + Self.autoDraft("gone", key: "thr_1") + Self.autoDraft("kept", key: "thr_2"),
            change: "UPDATE messages SET is_deleted = 1 WHERE id = 'gone';",
            followUp: { try $0.clearAutoDraftsAndTranslations(ofSoftDeleted: [MessageID("gone")]) }
        )
    }

    func testSoftDeletedDoesWhatTheTranslationTriggerDid() throws {
        try assertFollowUpMatchesTrigger(
            "message_translations_delete_on_soft_delete",
            seed: Self.message("gone", thread: "thr_1", sentAt: 100) + Self.message("kept", thread: "thr_2", sentAt: 100)
                + Self.translation("gone") + Self.translation("kept"),
            change: "UPDATE messages SET is_deleted = 1 WHERE id = 'gone';",
            followUp: { try $0.clearAutoDraftsAndTranslations(ofSoftDeleted: [MessageID("gone")]) }
        )
    }

    func testDraftSavedDoesWhatAutoDraftsUserDraftDid() throws {
        try assertFollowUpMatchesTrigger(
            "auto_drafts_user_draft",
            seed: Self.message("asked", thread: "thr_1", sentAt: 100, rfc: "<asked@x>")
                + Self.message("replied", thread: "thr_3", sentAt: 100, rfc: "<replied@x>")
                + Self.message("other", thread: "thr_2", sentAt: 100)
                + Self.autoDraft("asked", key: "thr_1") + Self.autoDraft("replied", key: "thr_3") + Self.autoDraft("other", key: "thr_2")
                + """
                INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind)
                VALUES ('drf_ai_job', '{"sourceThreadID":"thr_2"}', 'acc', 'account');
                """,
            change: """
                INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind)
                VALUES ('drf_1', '{"sourceThreadID":{"rawValue":"thr_1"}}', 'acc', 'account'),
                       ('drf_2', '{"inReplyTo":"<replied@x>"}', 'acc', 'account');
                """,
            followUp: { try $0.clearAutoDraftsAnsweredBy(drafts: [DraftID("drf_1"), DraftID("drf_2"), DraftID("drf_ai_job")]) }
        )
    }

    /// `draftDeleted` (P4-f3: no TEMP trigger does it any more): a deleted draft's produced-draft rows go,
    /// as the drafts key cascaded before v109.
    func testDraftDeletedDoesWhatTheDraftsKeyDid() throws {
        let job = { (id: String) in """
            INSERT INTO durable_jobs (
                id, kind, payload_json, state, priority, available_at, attempt, max_attempts,
                cancellation_requested, idempotency_key, created_at, updated_at, owner_account_id, ownership_kind
            ) VALUES ('\(id)', 'ai-operation', '{}', 'succeeded', 0, 1, 0, 1, 0, '\(id)', 1, 1, NULL, 'shared');
            """ }
        try assertFollowUpMatchesTrigger(
            nil,
            seed: """
                INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind)
                VALUES ('drf_gone', '{}', 'acc', 'account'), ('drf_kept', '{}', 'acc', 'account');
                """ + job("job_1") + job("job_2") + """
                INSERT INTO durable_job_produced_drafts (job_id, draft_id) VALUES ('job_1', 'drf_gone'), ('job_2', 'drf_kept');
                """,
            change: "DELETE FROM drafts WHERE id = 'drf_gone';",
            foreignKeysOffForChange: true, // the side without the cascade: the row goes, its children stay
            followUp: { try $0.clearSwiftRows(ofDeletedDrafts: [DraftID("drf_gone"), DraftID("drf_kept")]) }
        )
    }

    func testRemovedDoesWhatTheMessageCascadeDid() throws {
        try assertFollowUpMatchesTrigger(
            nil,
            seed: Self.message("gone", thread: "thr_1", sentAt: 100) + Self.message("kept", thread: "thr_2", sentAt: 100)
                + Self.autoDraft("gone", key: "thr_1") + Self.autoDraft("kept", key: "thr_2")
                + Self.translation("gone") + Self.translation("kept")
                + "INSERT INTO auto_draft_dismissals (message_id, dismissed_at) VALUES ('gone', 0), ('kept', 0);",
            change: "DELETE FROM messages WHERE id = 'gone';",
            foreignKeysOffForChange: true, // the side without the cascade: the row goes, its children stay
            followUp: { try $0.clearSwiftRows(ofRemoved: [MessageID("gone"), MessageID("kept")]) }
        )
    }

    // MARK: The header rule's moves (phase 5 plan, decision 10)

    private static func summary(_ key: String, account: String = "acc") -> String {
        """
        INSERT INTO thread_summaries (account_id, thread_key, version, text, provider_id, model_id, created_at)
        VALUES ('\(account)', '\(key)', 'v1', 'One line', 'p', 'm', 0);
        """
    }

    private static func summaries(_ store: SQLiteMailStore) throws -> [String] {
        try store.databasePool.read { database in
            try String.fetchAll(database, sql: "SELECT 'summary ' || account_id || ' ' || thread_key FROM thread_summaries ORDER BY 1")
        }
    }

    /// An app DB as the replay finds it after v109: no app trigger on `messages` (the core's moves
    /// must not be followed by them), and an account the summaries belong to.
    private func makeFollowUpStore() throws -> SQLiteMailStore {
        let store = try makeSplitStore()
        try store.databasePool.write { database in
            for trigger in ["auto_drafts_newer_message", "auto_drafts_message_rethreaded", "auto_drafts_message_deleted"] {
                try database.execute(sql: "DROP TRIGGER IF EXISTS \(trigger)")
            }
        }
        try store.seedTestAccount("acc", displayName: "A", email: "a@example.com")
        return store
    }

    private static func thread(_ id: String) -> String {
        "INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES ('\(id)', 'acc', 'plans', 'a@example.com');"
    }

    /// A merge (the core joined thread A into B): a2's Auto Draft follows it into B, where b2 is
    /// newer, so only b2's is left; A's summary goes with A, B's stays. Then the other way round:
    /// a moved message newer than B's keeps its draft and B's older one goes.
    func testRethreadedMovesFollowAMergeIntoTheSurvivingConversation() throws {
        for (a2Sent, expected) in [
            (300.0, ["draft b2 thr_B", "summary acc thr_B"]),
            (500.0, ["draft a2 thr_B", "summary acc thr_B"]),
        ] {
            let store = try makeFollowUpStore()
            try Self.execute(
                Self.message("a1", thread: "thr_A", sentAt: 100) + Self.message("a2", thread: "thr_A", sentAt: a2Sent)
                    + Self.message("b1", thread: "thr_B", sentAt: 200) + Self.message("b2", thread: "thr_B", sentAt: 400)
                    + Self.thread("thr_A") + Self.thread("thr_B")
                    + Self.autoDraft("a2", key: "thr_A") + Self.autoDraft("b2", key: "thr_B")
                    + Self.summary("thr_A") + Self.summary("thr_B"), on: store)
            // The core's ID-change transaction: A's messages are B's now, and A's row went with its last one.
            try Self.execute(
                "UPDATE messages SET thread_id = 'thr_B' WHERE thread_id = 'thr_A'; DELETE FROM threads WHERE id = 'thr_A';", on: store)
            let moves = ["a1", "a2"].map { CoreChangeMove(message: MessageID($0), from: "thr_A", to: "thr_B") }
            try store.followRethreads(moves)
            try store.clearAutoDraftsSupersededBy(moves.map(\.message))
            XCTAssertEqual(try Self.snapshot(store) + Self.summaries(store), expected, "a2 sent at \(a2Sent)")
            try store.followRethreads(moves) // idempotent: a replay may repeat
            XCTAssertEqual(try Self.snapshot(store) + Self.summaries(store), expected, "a2 sent at \(a2Sent), again")
        }
    }

    /// A split (part of A left it): A still names a conversation, so its summary and its other
    /// message's draft stay.
    func testRethreadedMovesKeepTheSummaryOfAConversationThatSurvives() throws {
        let store = try makeFollowUpStore()
        try Self.execute(
            Self.message("a1", thread: "thr_A", sentAt: 100) + Self.message("a2", thread: "thr_A", sentAt: 300)
                + Self.thread("thr_A") + Self.autoDraft("a1", key: "thr_A") + Self.summary("thr_A"), on: store)
        try Self.execute("UPDATE messages SET thread_id = 'thr_C' WHERE id = 'a2';" + Self.thread("thr_C"), on: store)
        try store.followRethreads([CoreChangeMove(message: MessageID("a2"), from: "thr_A", to: "thr_C")])
        XCTAssertEqual(try Self.snapshot(store) + Self.summaries(store), ["draft a1 thr_A", "summary acc thr_A"])
    }

    /// Legacy per-UID threads and a threadless message get header IDs: their conversation keys
    /// (`legacy_subject_…`, `message_…`) name nothing any more, so those summaries go and the
    /// drafts take the new keys. A legacy group with a member left keeps its summary.
    func testRethreadedMovesRetireLegacyAndThreadlessKeys() throws {
        let store = try makeFollowUpStore()
        let legacy = { (id: String, thread: String, subject: String, sent: Int) in
            """
            INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, sent_at)
            VALUES ('\(id)', 'acc', '\(thread)', 'ann@example.com', '\(subject)', 'p', 'primary', \(sent));
            """
        }
        try Self.execute(
            legacy("l1", "thr_uid_1", "Invoice", 100) + legacy("l2", "thr_uid_2", "RE: invoice", 200)
                + legacy("k1", "thr_uid_3", "Lunch", 100) + legacy("k2", "thr_uid_4", "Re: lunch", 200)
                + Self.message("n", thread: nil, sentAt: 300)
                + Self.autoDraft("l2", key: "legacy_subject_invoice") + Self.autoDraft("n", key: "message_n")
                + Self.summary("legacy_subject_invoice") + Self.summary("legacy_subject_lunch") + Self.summary("message_n"), on: store)
        // The pass moved Ann's invoice messages and n; one lunch message is still legacy (its group survives).
        try Self.execute(
            """
            UPDATE messages SET thread_id = 'thr_F' WHERE id IN ('l1', 'l2');
            UPDATE messages SET thread_id = 'thr_L' WHERE id = 'k1';
            UPDATE messages SET thread_id = 'thr_N' WHERE id = 'n';
            """ + Self.thread("thr_F") + Self.thread("thr_L") + Self.thread("thr_N"), on: store)
        try store.followRethreads([
            CoreChangeMove(message: MessageID("l1"), from: "thr_uid_1", to: "thr_F"),
            CoreChangeMove(message: MessageID("l2"), from: "thr_uid_2", to: "thr_F"),
            CoreChangeMove(message: MessageID("k1"), from: "thr_uid_3", to: "thr_L"),
            CoreChangeMove(message: MessageID("n"), from: nil, to: "thr_N"),
        ])
        XCTAssertEqual(
            try Self.snapshot(store) + Self.summaries(store),
            ["draft l2 thr_F", "draft n thr_N", "summary acc legacy_subject_lunch"]
        )
    }

    /// End to end: an app DB from before the split (a broken chain under the formula's IDs, legacy
    /// per-UID threads, a threadless message, their Auto Drafts and summaries) goes through
    /// ImportPending into a real core's file; the account's first sync runs the existing-rows
    /// pass, the moves reach Swift through `ChangesSince` with their detail, and the replay rekeys
    /// the Auto Drafts and drops the summaries whose conversations are gone.
    func testReplayFollowsTheCoresMovesOfAnImportPendingCopy() async throws {
        let world = try CoreStoreTestWorld()
        worlds.append(world)
        let account = CoreStoreTestWorld.accountID
        // The IDs Swift's `MailThreading.threadID` gave before the split (gone in P5-h2): thr_ + hex FNV-1a 64
        // of "<account>|<References[0] ?? In-Reply-To ?? Message-ID ?? fallback|<sender>|<subject>>".
        let formula = { (rfc: String?, inReplyTo: String?, references: [String], subject: String, sender: String) in
            let root = references.first ?? inReplyTo ?? rfc
            let identity = root ?? "fallback|\(sender.lowercased())|\(MailThreading.normalizedSubject(subject))"
            let hash = "\(account.rawValue)|\(identity)".utf8.reduce(UInt64(14695981039346656037)) { partial, byte in
                (partial ^ UInt64(byte)) &* 1099511628211
            }
            return "thr_\(String(hash, radix: 16))"
        }
        let chain = formula("<a@x>", nil, [], "Plans", "ann@example.com") // b's formula, and the chain's thread
        let broken = formula("<c@x>", "<b@x>", [], "Re: Plans", "carol@example.com") // c names only b
        let fallback = formula(nil, nil, [], "Invoice", "ann@example.com")
        let threadless = formula("<n@x>", nil, [], "Hello", "nina@example.com")
        let row = { (id: String, thread: String?, from: String, subject: String, sent: Int, rfc: String?, irt: String?, refs: String) in
            """
            INSERT INTO messages (id, account_id, thread_id, from_email, subject, preview, smart_category, sent_at,
                rfc_message_id, in_reply_to, references_json)
            VALUES ('\(id)', '\(account.rawValue)', \(thread.map { "'\($0)'" } ?? "NULL"), '\(from)', '\(subject)', 'p', 'personal', \(sent),
                \(rfc.map { "'\($0)'" } ?? "NULL"), \(irt.map { "'\($0)'" } ?? "NULL"), '\(refs)');
            """
        }
        let threadRow = { (id: String) in
            "INSERT INTO threads (id, account_id, subject_normalized, participant_emails) VALUES ('\(id)', '\(account.rawValue)', 's', 'x@example.com');"
        }
        let path = try path()
        do {
            let legacy = try SQLiteMailStore(path: path, coreStore: .none) // an app DB before the split
            try legacy.migrate()
        }
        let seed = "INSERT INTO accounts (id, display_name, email, imap_host, smtp_host) VALUES ('\(account.rawValue)', 'Core', '\(CoreStoreTestWorld.email)', 'imap', 'smtp');"
            + row("msg_b", chain, "bob@example.com", "Re: Plans", 100, "<b@x>", "<a@x>", #"["<a@x>"]"#)
            + row("msg_c", broken, "carol@example.com", "Re: Plans", 200, "<c@x>", "<b@x>", "[]")
            + row("msg_l1", "thr_uid_1", "ann@example.com", "Invoice", 300, nil, nil, "[]")
            + row("msg_l2", "thr_uid_2", "ann@example.com", "RE: invoice", 400, nil, nil, "[]")
            + row("msg_n", nil, "nina@example.com", "Hello", 500, "<n@x>", nil, "[]")
            + threadRow(chain) + threadRow(broken) + threadRow("thr_uid_1") + threadRow("thr_uid_2")
            + Self.autoDraft("msg_c", key: broken, account: account.rawValue)
            + Self.autoDraft("msg_l2", key: "legacy_subject_invoice", account: account.rawValue)
        try CoreStoreTestWorld.execute(seed, path: path)
        // ImportPending copies the rows into the core's file (the writer core made it), then v109 splits.
        let store = try SQLiteMailStore(path: path, coreStore: .file(world.corePath, writable: true))
        try store.migrate()
        guard case .split = store.storeSplitOutcome else { return XCTFail("\(store.storeSplitOutcome)") }
        // v117 (CR-10) recreates the summaries empty after the split; these are ones written again since.
        try CoreStoreTestWorld.execute(
            [broken, "legacy_subject_invoice", "message_msg_n", chain].map { Self.summary($0, account: account.rawValue) }.joined(),
            path: path)
        XCTAssertEqual(try CoreStoreTestWorld.scalar("SELECT count(*) FROM messages WHERE thread_id LIKE 'thr\\_uid\\_%' ESCAPE '\\'", path: world.corePath), 2)

        try await world.sync(messages: 3) // the account's first sync runs the existing-rows pass first

        let moves = try world.client.changes(since: 0, limit: 10_000).compactMap(\.move)
        XCTAssertEqual(Set(moves.map(\.message.rawValue)), ["msg_c", "msg_l1", "msg_l2", "msg_n"])
        XCTAssertEqual(moves.first { $0.message.rawValue == "msg_c" }, CoreChangeMove(message: MessageID("msg_c"), from: broken, to: chain))
        XCTAssertEqual(moves.first { $0.message.rawValue == "msg_n" }, CoreChangeMove(message: MessageID("msg_n"), from: nil, to: threadless))

        let replayer = CoreChangeReplayer(store: store, log: world.client, consumer: "ios", trimsLog: false, postSignal: { _ in })
        try replayer.replay()
        XCTAssertEqual(try Self.snapshot(store), ["draft msg_c \(chain)", "draft msg_l2 \(fallback)"])
        XCTAssertEqual(try Self.summaries(store), ["summary \(account.rawValue) \(chain)"])
    }

    // MARK: Replay against a real core

    private final class SeqBox: @unchecked Sendable {
        private let lock = NSLock()
        private var value: Int64 = 0
        var newest: Int64 { lock.withLock { value } }
        func note(_ seq: Int64) { lock.withLock { value = max(value, seq) } }
    }

    private final class Recorder: @unchecked Sendable {
        private let lock = NSLock()
        private var _signals: [MailStoreChangeScope] = []
        private var _batches: [[CoreChangeEntry]] = []
        var signals: [MailStoreChangeScope] { lock.withLock { _signals } }
        var batches: [[CoreChangeEntry]] { lock.withLock { _batches } }
        func signal(_ scope: MailStoreChangeScope) { lock.withLock { _signals.append(scope) } }
        func changes(_ batch: [CoreChangeEntry]) { lock.withLock { _batches.append(batch) } }
    }

    func testReplayFollowsTheCoresLogAcknowledgesAndTrims() async throws {
        let world = try CoreStoreTestWorld()
        worlds.append(world)
        let announced = SeqBox()
        let listener = Task {
            for await envelope in world.core.events {
                if case .mailboxChanged(let changed) = envelope.event { announced.note(Int64(changed.seq)) }
            }
        }
        defer { listener.cancel() }
        try await world.sync(messages: 25)

        let store = try makeStore(coreStorePath: world.corePath)
        // A second pinning consumer that hasn't replayed yet holds the trim back (the Mac app is a follower,
        // which doesn't: MacCoreChangeFollowerTests).
        try store.acknowledgeCoreChanges(consumer: "other", through: 0)
        let recorder = Recorder()
        let replayer = CoreChangeReplayer(
            store: store, log: world.client, consumer: "ios", trimsLog: true, batchSize: 2,
            onChanges: recorder.changes, postSignal: recorder.signal
        )
        let logged = try world.client.changes(since: 0, limit: 10_000)
        let last = try XCTUnwrap(logged.last?.seq)

        // The MailboxChanged events the sync sent drive the replay: the newest names the log's last seq.
        let deadline = ContinuousClock.now + .seconds(10)
        while announced.newest < last, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(20)) }
        XCTAssertEqual(announced.newest, last)
        XCTAssertEqual(try replayer.mailboxChanged(seq: 0).replayed, 0, "a seq at or below the acknowledged one replays nothing")
        let replay = try replayer.mailboxChanged(seq: announced.newest)
        XCTAssertEqual(replay.replayed, logged.count)
        XCTAssertEqual(replay.acknowledgedSeq, last)
        XCTAssertEqual(replay.scopes, [.mailbox])
        XCTAssertEqual(recorder.signals, [.mailbox], "one signal per scope, not per change")
        XCTAssertEqual(recorder.batches.flatMap { $0 }, logged)
        let gained = Set(logged.filter { $0.kind == CoreChangeKind.threadsGainedMessage }.flatMap(\.ids))
        XCTAssertEqual(gained.count, 25)
        XCTAssertEqual(try store.coreChangeAck(consumer: "ios"), last)
        XCTAssertEqual(try world.client.changes(since: 0, limit: 10_000).count, logged.count, "the other consumer is still at 0")

        // Nothing new: nothing replays, nothing is signalled.
        XCTAssertEqual(try replayer.mailboxChanged(seq: last).replayed, 0)
        XCTAssertEqual(try replayer.replay().replayed, 0)
        XCTAssertEqual(recorder.signals, [.mailbox])

        // The other consumer catches up; the log is trimmed through the lowest acknowledged seq.
        let other = CoreChangeReplayer(store: store, log: world.client, consumer: "other", trimsLog: true, postSignal: { _ in })
        XCTAssertEqual(try other.replay().replayed, logged.count)
        XCTAssertEqual(try world.client.changes(since: 0, limit: 10_000), [])

        // StoreReset: every consumer starts again from 0, and everything reloads.
        try replayer.storeReset()
        XCTAssertEqual(try store.coreChangeAck(consumer: "ios"), 0)
        XCTAssertEqual(try store.coreChangeAck(consumer: "other"), 0)
        XCTAssertEqual(recorder.signals.last, .all)
    }

    func testChangeKindsMapToSignalScopes() {
        for kind in [CoreChangeKind.mailboxChanged, CoreChangeKind.removed, CoreChangeKind.softDeleted, CoreChangeKind.rethreaded,
                     CoreChangeKind.threadsGainedMessage, CoreChangeKind.newMail, CoreChangeKind.newMailSuppressed,
                     CoreChangeKind.draftSaved, CoreChangeKind.mirroredNewMail, "mailbox"] {
            XCTAssertEqual(CoreChangeReplayer.scope(of: kind), .mailbox, kind)
        }
        XCTAssertEqual(CoreChangeReplayer.scope(of: "accounts"), .accounts)
        XCTAssertEqual(CoreChangeReplayer.scope(of: "operations"), .operations)
        XCTAssertEqual(CoreChangeReplayer.scope(of: "somethingNew"), .all)
    }

    /// A change log of entries a test writes (the Node mirror's changes, P6-m, which a Direct sync never logs).
    private struct ScriptedLog: CoreChangeLog {
        let entries: [CoreChangeEntry]
        func changes(since seq: Int64, limit: Int) throws -> [CoreChangeEntry] {
            Array(entries.filter { $0.seq > seq }.prefix(limit))
        }
        func trimChanges(below seq: Int64) throws {}
    }

    /// The core's inbox for Swift's record kinds grew (`userRecordsChanged`, P6-u4): no reload of anything (the
    /// consumers reload what they change), only the in-process word the runtime's pump follows.
    func testUserRecordsChangedReloadsNothingAndWakesThePump() throws {
        let store = try makeStore()
        let log = ScriptedLog(entries: [
            CoreChangeEntry(seq: 1, kind: CoreChangeKind.userRecordsChanged, ids: ["template.v1"], created: Date()),
        ])
        let posted = expectation(forNotification: CoreChangeKind.userRecordsChangedNotification, object: nil)
        let scopes = SignalRecorder()
        let replayer = CoreChangeReplayer(store: store, log: log, consumer: "ios", trimsLog: false, runsFollowUps: false,
                                          pinsLog: false, postSignal: { scopes.record($0) })
        let replay = try replayer.replay()
        XCTAssertEqual(replay.replayed, 1)
        XCTAssertEqual(replay.scopes, [])
        XCTAssertEqual(scopes.all, [])
        wait(for: [posted], timeout: 1)
    }

    private final class SignalRecorder: @unchecked Sendable {
        private let lock = NSLock()
        private var values: [MailStoreChangeScope] = []
        func record(_ scope: MailStoreChangeScope) { lock.withLock { values.append(scope) } }
        var all: [MailStoreChangeScope] { lock.withLock { values } }
    }

    /// The Node mirror's `mirroredNewMail` (P6-h0): the writer's replay queues the same new-mail alerts a Direct
    /// sync's `newMail` does, once; a follower's replay doesn't queue them again.
    func testMirroredNewMailQueuesItsAlertsInTheWritersReplay() async throws {
        let world = try CoreStoreTestWorld()
        worlds.append(world)
        try await world.sync(messages: 3)
        let path = try path()
        try CoreStoreTestWorld.splitAppDatabase(at: path)
        // The stand-in split keeps the app DB's `accounts` table (v117 never runs on it), which the alert queue keys
        // on; a store on a read-only core attach has no writer to register the account through (CR-10).
        try CoreStoreTestWorld.execute(
            "INSERT INTO accounts (id, display_name, email, imap_host, smtp_host) VALUES ('\(CoreStoreTestWorld.accountID.rawValue)', 'Core', '\(CoreStoreTestWorld.email)', 'imap.example.com', 'smtp.example.com')",
            path: path)
        let store = try SQLiteMailStore(path: path, coreStorePath: world.corePath)
        let ids = Set(try world.client.changes(since: 0, limit: 10_000)
            .filter { $0.kind == CoreChangeKind.threadsGainedMessage }.flatMap(\.ids)).sorted()
        XCTAssertEqual(ids.count, 3)
        let fresh = try XCTUnwrap(ids.first)
        let now = Date().timeIntervalSince1970
        try world.execute("UPDATE mailbox_messages SET internal_date = \(now - 60) WHERE message_id = '\(fresh)'")
        try world.execute("UPDATE mailbox_messages SET internal_date = \(now - 86_400) WHERE message_id != '\(fresh)'")
        let log = ScriptedLog(entries: [CoreChangeEntry(seq: 1, kind: CoreChangeKind.mirroredNewMail, ids: ids, created: Date())])

        let follower = CoreChangeReplayer(store: store, log: log, consumer: "mac-app", trimsLog: false, runsFollowUps: false,
                                          pinsLog: false, postSignal: { _ in })
        XCTAssertEqual(try follower.replay().scopes, [.mailbox])
        XCTAssertEqual(try Self.alerts(store), [], "a follower queues nothing")

        let writer = CoreChangeReplayer(store: store, log: log, consumer: "ios", trimsLog: false, postSignal: { _ in })
        XCTAssertEqual(try writer.replay().replayed, 1)
        XCTAssertEqual(try Self.alerts(store), [fresh], "only the arrival inside the alert window")
        // Replayed again from 0 (a new epoch): the queue keeps one alert per message.
        try store.acknowledgeCoreChanges(consumer: "ios", through: 0)
        try writer.replay()
        XCTAssertEqual(try Self.alerts(store), [fresh])
    }

    private static func alerts(_ store: SQLiteMailStore) throws -> [String] {
        try CoreStoreTestWorld.strings(store, "SELECT message_id FROM mac_new_mail_events ORDER BY message_id")
    }

    /// After the store split, the follow-ups read the core's messages through the core (nothing attached, P6-f).
    func testFollowUpsReadTheCoresMessagesThroughTheCore() async throws {
        let world = try CoreStoreTestWorld()
        worlds.append(world)
        try await world.sync(messages: 8)
        let path = try path()
        try CoreStoreTestWorld.splitAppDatabase(at: path)
        let store = try SQLiteMailStore(path: path, coreStorePath: world.corePath)
        let ordered = try CoreStoreTestWorld.coreStrings("SELECT id FROM messages WHERE sent_at IS NOT NULL ORDER BY sent_at, id", path: world.corePath)
        let oldest = try XCTUnwrap(ordered.first)
        let newestID = try XCTUnwrap(ordered.last)
        let key = try CoreStoreTestWorld.coreStrings(
            "SELECT thread_id FROM messages WHERE id = ? AND thread_id IS NOT NULL", [newestID], path: world.corePath).first
            ?? "message_\(newestID)"
        try CoreStoreTestWorld.execute(Self.autoDraft(oldest, key: key, account: CoreStoreTestWorld.accountID.rawValue) + Self.autoDraft("gone", key: "x")
                                       + Self.translation(newestID) + Self.translation("gone"), path: path)

        try store.clearSwiftRows(ofRemoved: [MessageID("gone"), MessageID(newestID)])
        XCTAssertEqual(try Self.snapshot(store), ["draft \(oldest) \(key)", "translation \(newestID)"])
        try store.clearAutoDraftsSupersededBy([MessageID(newestID)])
        XCTAssertEqual(try Self.snapshot(store), ["translation \(newestID)"])
        try store.clearAutoDraftsAndTranslations(ofSoftDeleted: [MessageID(newestID)])
        XCTAssertEqual(try Self.snapshot(store), [])
    }
}
