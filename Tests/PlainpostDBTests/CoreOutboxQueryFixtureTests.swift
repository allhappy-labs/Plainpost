import Foundation
import GRDB
import PlainpostCore
@testable import PlainpostDB
import PlainpostOperations
import PlainpostProtocolTypes
import SQLite3
import XCTest

/// The outbox and ownership query fixture (P5-r4): drafts, send requests, Direct send intents, audit, operation and
/// artifact ownership, account deletion's plan and the change log's follow-ups.
///
/// Two modes, one case list:
/// - **Capture** (`PLAINPOST_CORE_OUTBOX_FIXTURE` names the testdata directory): the seed rows go into an unsplit app
///   DB (`coreStore: .none`), so every read below runs the Swift SQL over the tables in `main`, as the store did before
///   P5-r4. It writes `query-fixture-outbox-expected.json`: `api` (what the store's functions answered) and `requests`
///   (the core-api-v1 outbox requests with the answers today's Swift SQL gives them, for
///   `Services/PlainpostGo/core/store/sqlite/query_outbox_test.go` and the ABI test).
/// - **Replay** (every run on macOS): the seed rows go into a split store's core file, every read goes through the
///   test reader core, and each `api` case must answer what the capture recorded.
///
/// Regenerate (only from a commit whose reads still run over the attach, i.e. before P5-r4's switch):
///
///     PLAINPOST_CORE_OUTBOX_FIXTURE="$PWD/Services/PlainpostGo/core/store/sqlite/testdata" \
///       Scripts/swift-test-isolated.sh --filter CoreOutboxQueryFixtureTests
final class CoreOutboxQueryFixtureTests: XCTestCase {
    private static let testdata = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent("Services/PlainpostGo/core/store/sqlite/testdata")

    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    /// Deletion checks a core table's ownership descriptors only from the core's facts (R5): the core's tables are
    /// exactly the moved ones in the list, the app DB's none, and a core table the facts leave out is an error, not
    /// a read over the attach.
    func testAccountDeletionChecksCoreDescriptorsOnlyFromTheCoresFacts() throws {
        let moved = Set(SQLiteMailStore.movedToCore)
        let core = LocalAccountDeletion.ownershipDescriptorTables.filter { $0.check == .core }.map(\.table)
        let app = LocalAccountDeletion.ownershipDescriptorTables.filter { $0.check == .appDatabase }.map(\.table)
        XCTAssertEqual(core, ["drafts", "send_requests", "mail_rule_run_items"])
        XCTAssertTrue(core.allSatisfy(moved.contains))
        XCTAssertEqual(app.filter(moved.contains), [], "an app-DB check of a core table would read it over the attach")

        let issue = CoreAPIV1.DescriptorIssue(table: "drafts", ambiguous: true, invalid: false)
        XCTAssertEqual(try LocalAccountDeletion.coreDescriptorIssue("drafts", in: ["drafts": issue]), issue)
        XCTAssertThrowsError(try LocalAccountDeletion.coreDescriptorIssue("send_requests", in: ["drafts": issue])) { error in
            XCTAssertTrue("\(error)".contains("send_requests"), "\(error)")
        }
    }

    func testOutboxReadsAnswerAsTheFixtureRecorded() throws {
        let capture = ProcessInfo.processInfo.environment["PLAINPOST_CORE_OUTBOX_FIXTURE"].flatMap { $0.isEmpty ? nil : $0 }
        let testdata = capture.map(URL.init(fileURLWithPath:)) ?? Self.testdata
        let expectedURL = testdata.appendingPathComponent("query-fixture-outbox-expected.json")
        let expected: [String: Any]?
        if capture == nil {
            guard let data = try? Data(contentsOf: expectedURL) else {
                throw XCTSkip("the fixture isn't readable here (the iOS simulator can't read the repository)")
            }
            expected = try JSONSerialization.jsonObject(with: data) as? [String: Any]
        } else {
            expected = nil
        }
        let seeds = try ["seed", "app"].map {
            try String(contentsOf: testdata.appendingPathComponent("query-fixture-outbox-\($0).sql"), encoding: .utf8)
        }
        func makeStore() throws -> SQLiteMailStore {
            let directory = FileManager.default.temporaryDirectory
                .appendingPathComponent("core-outbox-\(UUID().uuidString.prefix(8))", isDirectory: true)
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            directories.append(directory)
            let path = directory.appendingPathComponent("app.sqlite").path
            if capture != nil {
                let store = try SQLiteMailStore(path: path, coreStore: .none)
                try store.migrate()
                try Self.execute(path: path, sql: seeds[0])
                try Self.execute(path: path, sql: seeds[1])
                return store
            }
            let store = try SQLiteMailStore(path: path)
            try store.migrate()
            try Self.execute(path: try XCTUnwrap(store.coreStorePath), sql: seeds[0])
            // The app DB has no account, rule or deletion-intent table since v117 (CR-10): the accounts are the
            // core's registry rows, the rules its definitions (below); the deletion intents fed only cases the
            // replay retires.
            try Self.execute(path: path, sql: Self.appSeedWithoutDroppedTables(seeds[1]))
            try Self.execute(path: try XCTUnwrap(store.coreStorePath), sql: Self.registrySQL(fromAppSeed: seeds[1]))
            // The app seed's rules are the core's definitions since P6-u3: the same two, as `mail_rule.v1` records.
            try Self.execute(path: try XCTUnwrap(store.coreStorePath), sql: try Self.coreRulesSQL())
            return store
        }

        let store = try makeStore()
        let api = try Self.apiCases(store: store, makeStore: makeStore)
        if let capture {
            let requests = try Self.requestCases(store: store)
            let data = try JSONSerialization.data(
                withJSONObject: ["api": api, "requests": requests], options: [.prettyPrinted, .sortedKeys]
            )
            try data.write(to: URL(fileURLWithPath: capture).appendingPathComponent("query-fixture-outbox-expected.json"))
            return
        }
        let recorded = try XCTUnwrap(expected?["api"] as? [[String: Any]]).filter { entry in
            !Self.retiredCases.contains { (entry["name"] as? String ?? "").hasPrefix($0) }
        }
        XCTAssertEqual(api.count, recorded.count, "the case list changed: regenerate the fixture")
        for (got, want) in zip(api, recorded) {
            XCTAssertEqual(got["name"] as? String, want["name"] as? String)
            // v117 dropped the rules' label actions (CR-10): a follow-up's dump has no such table to keep.
            var wanted = want["answer"] ?? NSNull()
            if var dump = wanted as? [String: Any] {
                for table in Self.droppedFollowUpTables { dump[table] = nil }
                wanted = dump
            }
            // #82: a deletion plan has no rule-run part since the core's PurgeAccountMail fixes its runs' counts.
            if let plan = wanted as? String, let range = plan.range(of: ", ruleRunSurgeries: [") {
                wanted = String(plan[..<range.lowerBound]) + ")"
            }
            XCTAssertEqual(
                try Self.canonical(Self.comparable(got["answer"] ?? NSNull())),
                try Self.canonical(Self.comparable(wanted)),
                "\(got["name"] ?? "?")"
            )
        }
    }

    /// Cases the capture recorded whose function is gone: the iPhone's deletion intents (CR-10: the core records its
    /// deletions).
    private static let retiredCases = ["pendingDirectDeletionGeneration-"]

    /// App-DB tables a follow-up's recorded dump keeps that v117 dropped.
    private static let droppedFollowUpTables = ["mail_rule_label_actions"]

    /// The app seed without its statements for the tables v117 dropped.
    static func appSeedWithoutDroppedTables(_ sql: String) -> String {
        let dropped = ["accounts", "mail_rules", "mail_rule_label_actions", "account_deletion_intents"]
            + SQLiteMailStore.tablesDroppedWithMailRuleRuns
        return sql.components(separatedBy: ";\n").filter { statement in
            let body = statement.split(separator: "\n").filter { !$0.hasPrefix("--") }.joined(separator: "\n")
            return !dropped.contains { body.contains("INSERT INTO \($0) (") }
        }.joined(separator: ";\n")
    }

    /// The app seed's `accounts` rows (`(id, display_name, email, username, sent_mailbox, imap_host, imap_port,
    /// smtp_host, smtp_port)`), as the core's registry rows.
    static func registrySQL(fromAppSeed sql: String) throws -> String {
        let tuple = try NSRegularExpression(pattern:
            #"\('([^']*)', '([^']*)', '([^']*)', '([^']*)', '([^']*)', '([^']*)', (\d+), '([^']*)', (\d+)\)"#)
        guard let start = sql.range(of: "INSERT INTO accounts (") else { return "" }
        let statement = String(sql[start.lowerBound...].prefix { $0 != ";" })
        return tuple.matches(in: statement, range: NSRange(statement.startIndex..., in: statement)).map { match in
            let field = { (index: Int) in String(statement[Range(match.range(at: index), in: statement)!]) }
            let smtpPort = Int(field(9)) ?? 465
            return """
                INSERT INTO core_accounts (account_id, scope, email, display_name, username, auth_kind, auth_state, imap_host,
                    imap_port, imap_security, smtp_host, smtp_port, smtp_security, sent_mailbox, origin, created_at, updated_at)
                VALUES ('\(field(1))', 'personal', '\(field(3))', '\(field(2))', '\(field(4))', 'password', 'ok', '\(field(6))',
                    \(field(7)), 'ssl', '\(field(8))', \(smtpPort), '\(smtpPort == 587 ? "startTLS" : "implicitTLS")',
                    \(field(5) == "Sent" ? "NULL" : "'\(field(5))'"), 'device', 0, 0);
                """
        }.joined(separator: "\n")
    }

    /// A deletion plan the way the store asks for one: live means the core's registry has the account (CR-10).
    private static func plan(_ store: SQLiteMailStore, _ account: String, live: Bool, database: Database) throws -> String {
        if live, try !SQLiteMailStore.registryHasAccount(account, in: database) {
            throw PlainpostError.notFound("Account not found.")
        }
        return String(describing: try LocalAccountDeletion.makePlan(accountID: AccountID(account), database: database))
    }

    // MARK: The store's functions

    private static func apiCases(store: SQLiteMailStore, makeStore: () throws -> SQLiteMailStore) throws -> [[String: Any]] {
        var cases: [[String: Any]] = []
        func add(_ name: String, _ answer: () throws -> Any?) {
            var entry: [String: Any] = ["name": name]
            do {
                entry["answer"] = try answer() ?? NSNull()
            } catch {
                entry["answer"] = ["error": describe(error)]
            }
            cases.append(entry)
        }
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        func json<T: Encodable>(_ value: T) throws -> Any {
            try JSONSerialization.jsonObject(with: encoder.encode(value), options: [.fragmentsAllowed])
        }

        // Drafts and send requests.
        for id in ["drf_dev_1", "drf_dev_5", "drf_ai_j1", "drf_leg_1", "nope"] {
            add("draft-\(id)") { try json(store.draft(id: DraftID(id))) }
        }
        for (prefix, creator, account, limit) in [
            ("drf_dev_", "device", "acc-a", 50), ("drf_dev_", "device", "acc-a", 2), ("drf_dev_", "device", "acc-b", 0),
            ("drf_", "web", "acc-a", 50), ("drf_dev_", "web", "acc-a", 50), ("drf_leg_", "legacy", "acc-a", 50),
            ("drf_dev_", "device", "acc-a", 5000),
        ] {
            add("drafts-\(prefix)-\(creator)-\(account)-\(limit)") {
                try store.drafts(requiredIDPrefix: prefix, requiredCreatorID: creator, accountID: AccountID(account), limit: limit)
                    .map(\.id.rawValue)
            }
        }
        for (prefix, creator) in [("drf_dev_", "device"), ("drf_", "device"), ("drf_ai_", "local-operation-agent"),
                                  ("drf_leg_", "legacy"), ("drf_dev_", "nobody")] {
            add("replyDraftThreads-\(prefix)-\(creator)") {
                try store.replyDraftThreads(requiredIDPrefix: prefix, requiredCreatorID: creator)
                    .map { "\($0.draftID) \($0.threadID)" }.sorted()
            }
        }
        for id in ["req_1", "req_2", "nope"] {
            add("sendRequest-\(id)") { try json(store.sendRequest(id: SendRequestID(id))) }
            add("sendRequestInTransaction-\(id)") {
                try store.databasePool.read { database in
                    try store.sendRequest(id: SendRequestID(id), database: database).map { try json($0) }
                }
            }
        }
        add("approvalQueueRequests") { store.approvalQueueRequests.map(\.id.rawValue) }

        // Direct send intents.
        func intentJSON(_ intent: DirectSendIntent) -> [String: Any] {
            ["draftID": intent.draftID.rawValue, "contentHash": intent.contentHash, "accountID": intent.accountID.rawValue,
             "sourceGeneration": intent.sourceGeneration.map { $0 as Any } ?? NSNull(), "state": intent.state.rawValue,
             "updatedAt": intent.updatedAt.map { $0.timeIntervalSince1970 as Any } ?? NSNull()]
        }
        for (draft, hash) in [("drf_dev_1", "h1"), ("drf_dev_1", "h0"), ("drf_dev_6", "h6"), ("drf_dev_1", "nope")] {
            add("directSendIntent-\(draft)-\(hash)") {
                try store.directSendIntent(draftID: DraftID(draft), contentHash: hash).map(intentJSON)
            }
            add("directSendState-\(draft)-\(hash)") {
                try store.directSendState(draftID: DraftID(draft), contentHash: hash)?.rawValue
            }
        }
        for account in ["acc-a", "acc-b", "acc-c"] {
            add("uncertainDirectSendIntents-\(account)") {
                try store.uncertainDirectSendIntents(accountID: AccountID(account)).map(intentJSON)
                    .sorted { "\($0["draftID"]!)\($0["contentHash"]!)" < "\($1["draftID"]!)\($1["contentHash"]!)" }
            }
        }
        for (account, generation, implicit, fallback) in [
            ("acc-a", Int64?(3), false, false), ("acc-a", Int64?(2), false, false), ("acc-c", nil, true, false),
            ("acc-c", nil, false, false), ("acc-b", Int64?(5), false, true), ("acc-b", Int64?(5), false, false),
            ("acc-a", nil, true, false),
        ] {
            add("requireUnchangedDirectSendSource-\(account)-\(generation.map(String.init) ?? "nil")-\(implicit)-\(fallback)") {
                let intent = DirectSendIntent(draftID: DraftID("d"), contentHash: "h", accountID: AccountID(account),
                                              sourceGeneration: generation, state: .reserved)
                try store.requireUnchangedDirectSendSource(intent, allowImplicitDirectSource: implicit, allowNodeFallback: fallback)
                return "ok"
            }
        }

        // Ownership.
        func ownership(_ value: SQLiteMailStore.OwnershipClassification?) -> Any {
            guard let value else { return NSNull() }
            return ["kind": value.kind.rawValue, "owner": value.owner.map { $0 as Any } ?? NSNull()]
        }
        for (message, explicit) in [("a1", nil), ("s1", nil), ("s1", "acc-b"), ("s1", "acc-c"), ("b2", nil), ("b3", nil),
                                    ("b3", "acc-a"), ("n1", nil), ("n2", nil), ("nope", nil), ("x2", "acc-a"),
                                    ("a1", "acc-zz")] as [(String, String?)] {
            add("operationAccountID-\(message)-\(explicit ?? "nil")") {
                try store.operationAccountID(forMessageID: MessageID(message), explicitAccountID: explicit.map { AccountID($0) }).rawValue
            }
        }
        for (action, type, target) in [
            ("x", "mail_label", "lab-a"), ("x", "mail_label", "lab-g"), ("x", "mail_label", "nope"),
            ("x", "message_label_assignment", "a1:lab-a:rule:r-a"), ("x", "message_label_assignment", "b1:lab-a:rule:r-global"),
            ("x", "message_label_assignment", "b1:lab-g:rule:r-global"), ("x", "message_label_assignment", "a1:lab-g:rule:r-a"),
            ("x", "message_label_assignment", "nope:lab-g:rule:r-a"), ("x", "message_label_assignment", "a1:lab-g"),
            ("x", "message", "a1"), ("x", "message", "s1"), ("x", "message", "b2"), ("x", "message", "n1"),
            ("x", "draft", "drf_dev_1"), ("x", "draft", "drf_leg_1"), ("x", "draft", "nope"),
            ("x", "send_request", "req_2"), ("x", "send_request", "nope"), ("x", "account", "acc-zz"),
            ("search.maintenance.failed", "mail_search", "s"), ("x", "smart_inbox_reclassification", "job-x"),
        ] {
            add("auditOwnership-\(type)-\(target)") {
                try store.databasePool.read { database -> Any in
                    ownership(try SQLiteMailStore.auditOwnership(action: action, targetType: type, targetID: target, database: database))
                }
            }
        }
        func ai(_ operation: PlainpostAIOperationKind, _ record: String, _ reference: PlainpostAIConversationReferenceKind? = nil,
                account: String? = nil, scope: MailRetrievalScope? = nil, key: String? = nil) -> PlainpostAIOperationInput {
            PlainpostAIOperationInput(operation: operation, recordID: record, conversationReferenceKind: reference,
                                      accountID: account.map { AccountID($0) }, providerID: "p", retrievalScope: scope,
                                      activeConversationKey: key, enqueueOnly: false)
        }
        let operations: [(String, PlainpostOperationKind, String, Bool)] = try [
            ("summarize-thread", .aiOperation, encode(ai(.summarizeThread, "thr_a1", .thread, account: "acc-a")), false),
            ("summarize-thread-other", .aiOperation, encode(ai(.summarizeThread, "thr_a1", .thread, account: "acc-b")), false),
            ("summarize-thread-missing", .aiOperation, encode(ai(.summarizeThread, "thr_nope", .thread, account: "acc-a")), false),
            ("summarize-thread-missing-migration", .aiOperation, encode(ai(.summarizeThread, "thr_nope", .thread, account: "acc-a")), true),
            ("translate-message", .aiOperation, encode(ai(.translateMessage, "s1", account: "acc-b")), false),
            ("translate-message-legacy", .aiOperation, encode(ai(.translateMessage, "a1")), true),
            ("summarize-legacy-thread", .aiOperation, encode(PlainpostAIOperationInput(
                operation: .summarizeThread, recordID: "thr_b1", conversationReferenceKind: nil, accountID: nil,
                providerID: "p", enqueueOnly: false)), true),
            ("rewrite-draft", .aiOperation, encode(ai(.rewriteDraft, "drf_dev_5", account: "acc-b")), false),
            ("rewrite-draft-missing", .aiOperation, encode(ai(.rewriteDraft, "drf_nope", account: "acc-a")), false),
            ("draft-reply-message", .aiOperation, encode(ai(.draftReply, "a6", .message, account: "acc-a")), false),
            ("ask-active-thread", .aiOperation, encode(ai(.answerMailboxQuestion, "q", account: "acc-a",
                                                          scope: .activeConversation, key: "thr_a1")), false),
            ("ask-active-legacy", .aiOperation, encode(ai(.answerMailboxQuestion, "q", scope: .activeConversation,
                                                          key: "legacy_subject_old topic")), false),
            ("ask-active-legacy-other", .aiOperation, encode(ai(.answerMailboxQuestion, "q", account: "acc-a",
                                                                scope: .activeConversation, key: "legacy_subject_old topic")), false),
            ("ask-active-message", .aiOperation, encode(ai(.answerMailboxQuestion, "q", account: "acc-a",
                                                           scope: .activeConversation, key: "message_a6")), false),
            ("ask-active-shared-thread", .aiOperation, encode(ai(.answerMailboxQuestion, "q",
                                                                 scope: .activeConversation, key: "thr_a2")), false),
            ("ask-active-shared-thread-b", .aiOperation, encode(ai(.answerMailboxQuestion, "q", account: "acc-b",
                                                                   scope: .activeConversation, key: "thr_a2")), false),
            ("approved-delivery", .approvedDelivery, encode(PlainpostApprovalDecisionInput(
                requestID: SendRequestID("req_2"), actorID: "u")), false),
            ("deny-missing", .denySend, encode(PlainpostApprovalDecisionInput(requestID: SendRequestID("nope"), actorID: "u")), false),
        ]
        for (name, kind, payload, migration) in operations {
            add("operationOwnership-\(name)") {
                try store.databasePool.read { database -> Any in
                    ownership(try SQLiteMailStore.operationOwnership(
                        kind: kind, payloadJSON: payload, database: database,
                        resolutionMode: migration ? .migration(explicit: .account("acc-a")) : .runtime
                    ))
                }
            }
        }
        for (kind, record) in [
            ("summarizeThread", "thr_a1"), ("summarizeThread", "legacy_subject_old topic"), ("summarizeThread", "message_a6"),
            ("summarizeThread", "thr_a2"), ("translateMessage", "s1"), ("translateMessage", "a1"), ("rewriteDraft", "drf_dev_5"),
            ("rewriteDraft", "drf_leg_1"), ("inbox-sync", "acc-a"), ("answerMailboxQuestion", "acc-zz"), ("autoDraft", "a1"),
        ] {
            add("artifactRecordOwnership-\(kind)-\(record)") {
                try store.databasePool.read { database -> Any in
                    ownership(try SQLiteMailStore.artifactRecordOwnership(kind: kind, recordID: record, database: database))
                }
            }
        }
        for (message, account) in [("s1", "acc-a"), ("s1", "acc-b"), ("b1", "acc-b"), ("x1", "acc-a"), ("nope", "acc-a")] {
            add("canonicalMailboxFlagMembership-\(message)-\(account)") {
                try store.databasePool.read { database in
                    let m = try SQLiteMailStore.canonicalMailboxFlagMembership(
                        messageID: MessageID(message), accountID: AccountID(account), database: database)
                    return "\(m.accountID.rawValue) \(m.mailboxPath) \(m.uidValidity) \(m.uid) \(m.messageID.rawValue)"
                }
            }
        }
        for (key, account) in [("thr_a1", "acc-a"), ("thr_old", "acc-a"), ("message_a6", "acc-a"), ("message_a1", "acc-a"),
                               ("message_nope", "acc-a"), ("legacy_subject_old topic", "acc-c"),
                               ("legacy_subject_old topic", "acc-a"), ("legacy_subject_gone", "acc-c")] {
            add("conversationExists-\(key)-\(account)") {
                try store.databasePool.read { database in
                    try SQLiteMailStore.conversationExists(key, account: account, in: database)
                }
            }
        }

        // Account deletion's plan.
        for account in ["acc-a", "acc-b", "acc-c", "acc-d", "acc-e", "acc-zz"] {
            add("makePlan-\(account)") {
                try store.databasePool.read { database in
                    try Self.plan(store, account, live: account != "acc-zz", database: database)
                }
            }
        }
        add("makePlan-acc-zz-live") {
            try store.databasePool.read { database in
                try Self.plan(store, "acc-zz", live: true, database: database)
            }
        }

        // The change log's follow-ups, each on a store of its own; the answer is what the app DB keeps.
        let followUps: [(String, (SQLiteMailStore) throws -> Void)] = [
            ("followRethreads", { try $0.followRethreads([
                CoreChangeMove(message: MessageID("a4"), from: "thr_old", to: "thr_a2"),
                CoreChangeMove(message: MessageID("a6"), from: nil, to: "thr_a1"),
                CoreChangeMove(message: MessageID("c2"), from: "thr_uid_x", to: "thr_uid_c2"),
                CoreChangeMove(message: MessageID("a5"), from: "thr_b1", to: "thr_a2"),
                CoreChangeMove(message: MessageID("ghost"), from: "thr_a1", to: "thr_a2"),
            ]) }),
            ("followRethreads-message-key", { try $0.followRethreads([
                CoreChangeMove(message: MessageID("a5"), from: nil, to: "thr_a2"),
            ]) }),
            ("clearAutoDraftsSupersededBy", { try $0.clearAutoDraftsSupersededBy(
                [MessageID("a5"), MessageID("a3"), MessageID("a6"), MessageID("ghost")]) }),
            ("clearAutoDraftsSupersededBy-undated", { try $0.clearAutoDraftsSupersededBy([MessageID("a4")]) }),
            ("clearAutoDraftsSupersededBy-thread", { try $0.clearAutoDraftsSupersededBy([MessageID("a2")]) }),
            ("clearAutoDraftsAnsweredBy", { try $0.clearAutoDraftsAnsweredBy(drafts: [
                DraftID("drf_dev_1"), DraftID("drf_dev_2"), DraftID("drf_ai_j1"), DraftID("nope"),
            ]) }),
            ("clearAutoDraftsAnsweredBy-legacy", { try $0.clearAutoDraftsAnsweredBy(drafts: [DraftID("drf_dev_7")]) }),
            ("clearSwiftRows-drafts", { store in
                try Self.execute(path: store.databasePool.path, sql: """
                    INSERT INTO durable_jobs (id, kind, payload_json, state, available_at, idempotency_key, created_at, updated_at)
                    VALUES ('job-1', 'aiOperation', '{}', 'completed', 0, 'k1', 0, 0),
                           ('job-2', 'aiOperation', '{}', 'completed', 0, 'k2', 0, 0);
                    INSERT INTO durable_job_produced_drafts (job_id, draft_id) VALUES ('job-1', 'drf_dev_1'), ('job-2', 'drf_gone');
                    """)
                try store.clearSwiftRows(ofDeletedDrafts: [DraftID("drf_dev_1"), DraftID("drf_gone")])
            }),
            ("clearSwiftRows-messages", { try $0.clearSwiftRows(ofRemoved: [MessageID("a1"), MessageID("ghost")]) }),
            ("clearSwiftRows-labels", { try $0.clearSwiftRows(ofDeletedLabels: ["lab-a", "lab-gone"]) }),
        ]
        for (name, run) in followUps {
            add("followUp-\(name)") {
                let fresh = try makeStore()
                try run(fresh)
                return try fresh.databasePool.read { database in
                    var kept: [String: Any] = [:]
                    for (table, columns) in [
                        ("auto_drafts", "message_id, account_id, thread_key"), ("thread_summaries", "account_id, thread_key"),
                        ("durable_job_produced_drafts", "job_id, draft_id"), ("mail_rule_label_actions", "rule_id, label_id"),
                    ] where try SQLiteMailStore.tableExists(database, schema: "main", table) {
                        kept[table] = try String.fetchAll(
                            database, sql: "SELECT \(columns.split(separator: ",").map { "COALESCE(\($0), '-')" }.joined(separator: " || ' ' || ")) FROM main.\(table) ORDER BY 1"
                        )
                    }
                    return kept
                }
            }
        }
        // Blocked: an ambiguous draft blocks every account's deletion.
        add("makePlan-acc-a-ambiguous") {
            let fresh = try makeStore()
            try Self.execute(path: fresh.coreStorePath ?? fresh.databasePool.path, sql: """
                INSERT INTO drafts (id, payload_json, owner_account_id, ownership_kind) VALUES ('drf_amb', '{}', NULL, 'ambiguous');
                """)
            return try fresh.databasePool.read { database in
                try Self.plan(fresh, "acc-a", live: true, database: database)
            }
        }
        return cases
    }

    // MARK: The outbox requests, answered by today's Swift SQL

    /// Each case is a core-api-v1 request and the result its answer must equal, computed with the SQL the Swift store
    /// ran before P5-r4 (copied from the functions named on each section).
    private static func requestCases(store: SQLiteMailStore) throws -> [[String: Any]] {
        let replyThreadCases = [("drf_dev_", "device"), ("drf_", "device"), ("drf_leg_", "legacy"), ("drf_", "nobody")]
        let replyThreads = try replyThreadCases.map { prefix, creator in
            try store.replyDraftThreads(requiredIDPrefix: prefix, requiredCreatorID: creator)
        }
        return try store.databasePool.read { database in
            var cases: [[String: Any]] = []
            func add(_ name: String, _ request: [String: Any], _ result: [String: Any]) {
                cases.append(["name": name, "request": request, "result": result])
            }
            func opt(_ value: (any DatabaseValueConvertible)?) -> Any {
                guard let value else { return NSNull() }
                switch value.databaseValue.storage {
                case .null: return NSNull()
                case .int64(let int): return int
                case .double(let double): return double
                case .string(let string): return string
                case .blob: return NSNull()
                }
            }
            func compact(_ object: [String: Any]) -> [String: Any] { object.filter { !($0.value is NSNull) } }
            func draftRow(_ row: Row) -> [String: Any] {
                compact(["id": row["id"] as String, "payloadJSON": row["payload_json"] as String,
                         "ownerAccountID": opt(row["owner_account_id"] as String?), "ownershipKind": row["ownership_kind"] as String])
            }

            // Drafts: `readDraft` by id; `drafts(requiredIDPrefix:…)`; LocalAccountDeletion's `ownedDraftIDs`;
            // `clearAutoDraftsAnsweredBy`'s messages.
            let draftColumns = "id, payload_json, owner_account_id, ownership_kind"
            for ids in [["drf_dev_5", "drf_dev_1", "nope", "drf_dev_1"], [String]()] {
                let rows = try Row.fetchAll(database, sql: "SELECT \(draftColumns) FROM drafts WHERE id IN (SELECT value FROM json_each(?)) ORDER BY id",
                                            arguments: [try jsonText(ids)])
                add("drafts-ids-\(ids.count)", ["kind": "Drafts", "ids": ids],
                    ["kind": "DraftsResult", "drafts": rows.map(draftRow)])
            }
            let answered = """
                SELECT m.id FROM drafts d JOIN messages m ON m.account_id = d.owner_account_id
                WHERE d.id = ? AND substr(d.id, 1, 7) <> 'drf_ai_'
                  AND (m.thread_id = COALESCE(json_extract(d.payload_json, '$.sourceThreadID.rawValue'), json_extract(d.payload_json, '$.sourceThreadID'))
                       OR m.rfc_message_id = json_extract(d.payload_json, '$.inReplyTo'))
                ORDER BY m.id
                """
            let answeringIDs = ["drf_ai_j1", "drf_dev_1", "drf_dev_2", "drf_dev_6", "drf_dev_7", "drf_leg_1", "drf_leg_2", "nope"]
            let answering = try Row.fetchAll(database, sql: "SELECT \(draftColumns) FROM drafts WHERE id IN (SELECT value FROM json_each(?)) ORDER BY id",
                                             arguments: [try jsonText(answeringIDs)]).map { row -> [String: Any] in
                var out = draftRow(row)
                out["answeredMessageIDs"] = try String.fetchAll(database, sql: answered, arguments: [row["id"] as String])
                return out
            }
            add("drafts-answers", ["kind": "Drafts", "ids": answeringIDs, "answers": true],
                ["kind": "DraftsResult", "drafts": answering])
            for (prefix, creator, account, limit) in [("drf_dev_", "device", "acc-a", 50), ("drf_dev_", "device", "acc-a", 2),
                                                      ("drf_", "web", "acc-a", 1000), ("drf_leg_", "legacy", "acc-a", 50),
                                                      ("drf_x", "device", "acc-a", 1)] {
                let rows = try Row.fetchAll(database, sql: """
                    SELECT \(draftColumns) FROM drafts
                    WHERE substr(id, 1, ?) = ?
                      AND json_extract(payload_json, '$.createdBy') = ?
                      AND COALESCE(json_extract(payload_json, '$.accountID.rawValue'), json_extract(payload_json, '$.accountID')) = ?
                    ORDER BY id LIMIT ?
                    """, arguments: [prefix.utf8.count, prefix, creator, account, limit])
                add("drafts-scope-\(prefix)-\(creator)-\(limit)",
                    ["kind": "Drafts", "scope": ["idPrefix": prefix, "createdBy": creator, "accountID": account, "limit": limit]],
                    ["kind": "DraftsResult", "drafts": rows.map(draftRow)])
            }
            for account in ["acc-a", "acc-b", "acc-zz"] {
                let rows = try Row.fetchAll(database, sql: """
                    SELECT \(draftColumns) FROM drafts WHERE ownership_kind = 'account' AND owner_account_id = ? ORDER BY id
                    """, arguments: [account])
                add("drafts-owned-\(account)", ["kind": "Drafts", "ownedBy": account], ["kind": "DraftsResult", "drafts": rows.map(draftRow)])
            }

            // ReplyDraftThreads: `replyDraftThreads`.
            for ((prefix, creator), found) in zip(replyThreadCases, replyThreads) {
                let threads = found
                    .sorted { $0.draftID < $1.draftID }
                    .map { ["draftID": $0.draftID, "threadID": $0.threadID] }
                add("replyDraftThreads-\(prefix)-\(creator)", ["kind": "ReplyDraftThreads", "idPrefix": prefix, "createdBy": creator],
                    ["kind": "ReplyDraftThreadsResult", "threads": threads])
            }

            // SendRequests: `readSendRequest(s)`, LocalAccountDeletion's `ownedSendRequestIDs`.
            let requestColumns = "id, payload_json, owner_account_id, ownership_kind"
            add("sendRequests-all", ["kind": "SendRequests", "all": true], ["kind": "SendRequestsResult", "sendRequests":
                try Row.fetchAll(database, sql: "SELECT \(requestColumns) FROM send_requests ORDER BY id").map(draftRow)])
            add("sendRequests-ids", ["kind": "SendRequests", "ids": ["req_2", "nope", "req_1"]], ["kind": "SendRequestsResult", "sendRequests":
                try Row.fetchAll(database, sql: "SELECT \(requestColumns) FROM send_requests WHERE id IN ('req_2', 'nope', 'req_1') ORDER BY id").map(draftRow)])
            add("sendRequests-owned", ["kind": "SendRequests", "ownedBy": "acc-a"], ["kind": "SendRequestsResult", "sendRequests":
                try Row.fetchAll(database, sql: "SELECT \(requestColumns) FROM send_requests WHERE ownership_kind = 'account' AND owner_account_id = 'acc-a' ORDER BY id").map(draftRow)])

            // DirectSendIntents: `directSendIntent`, `directSendState`, `uncertainDirectSendIntents`.
            func intentRow(_ row: Row) -> [String: Any] {
                compact(["draftID": row["draft_id"] as String, "contentHash": row["content_hash"] as String,
                         "accountID": row["account_id"] as String, "sourceGeneration": opt(row["source_generation"] as Int64?),
                         "state": row["state"] as String, "updatedAt": row["updated_at"] as Double])
            }
            let intentColumns = "draft_id, content_hash, account_id, source_generation, state, updated_at"
            for (draft, hash) in [("drf_dev_1", "h1"), ("drf_dev_6", "h6"), ("drf_dev_1", "nope")] {
                add("directSendIntents-\(draft)-\(hash)", ["kind": "DirectSendIntents", "draftID": draft, "contentHash": hash],
                    ["kind": "DirectSendIntentsResult", "intents": try Row.fetchAll(database, sql: "SELECT \(intentColumns) FROM direct_send_intents WHERE draft_id = ? AND content_hash = ?", arguments: [draft, hash]).map(intentRow)])
            }
            for account in ["acc-a", "acc-b", "acc-c"] {
                add("directSendIntents-unsettled-\(account)", ["kind": "DirectSendIntents", "unsettledAccountID": account],
                    ["kind": "DirectSendIntentsResult", "intents": try Row.fetchAll(database, sql: "SELECT \(intentColumns) FROM direct_send_intents WHERE account_id = ? AND state IN ('submitting', 'uncertain') ORDER BY draft_id, content_hash", arguments: [account]).map(intentRow)])
            }

            // MessageOwners: `messageRelationOwnership`, `canonicalMailboxFlagMembership`, the follow-ups' message
            // facts, `relationalOperationOwnership(in: "threads")`, `auditOwnership`'s labels,
            // `requiredConversationOwnerAccountID`, `conversationExists`, `followRethreads`' newest live message.
            func messageOwner(_ id: String) throws -> [String: Any]? {
                guard let row = try Row.fetchOne(database, sql: """
                    SELECT m.id, m.account_id, m.thread_id, (SELECT t.account_id FROM threads t WHERE t.id = m.thread_id) AS thread_account_id,
                           m.mailbox_path, m.subject, m.rfc_message_id, m.sent_at, m.is_deleted
                    FROM messages m WHERE m.id = ?
                    """, arguments: [id]) else { return nil }
                let memberships = try Row.fetchAll(database, sql: """
                    SELECT account_id, mailbox_path, uid_validity, uid FROM mailbox_messages WHERE message_id = ?
                    ORDER BY account_id, mailbox_path COLLATE BINARY, uid_validity, uid
                    """, arguments: [id]).map { ["accountID": $0["account_id"] as String, "mailboxPath": $0["mailbox_path"] as String,
                                                 "uidValidity": $0["uid_validity"] as Int64, "uid": $0["uid"] as Int64] }
                return compact([
                    "id": row["id"] as String, "accountID": opt(row["account_id"] as String?), "threadID": opt(row["thread_id"] as String?),
                    "threadAccountID": opt(row["thread_account_id"] as String?), "mailboxPath": row["mailbox_path"] as String,
                    "subject": row["subject"] as String, "rfcMessageID": opt(row["rfc_message_id"] as String?),
                    "sentAt": opt(row["sent_at"] as Double?), "isDeleted": (row["is_deleted"] as Bool), "memberships": memberships,
                ])
            }
            let messageIDs = ["b2", "a1", "s1", "a3", "a4", "a6", "n1", "n2", "x1", "y1", "nope", "a1"]
            var firsts: [String] = []
            for id in messageIDs where !firsts.contains(id) { firsts.append(id) }
            let threadIDs = ["thr_b1", "thr_a1", "thr_nope", "thr_uid_c1"]
            let labelIDs = ["lab-g", "lab-a", "nope"]
            let conversations: [(String, String?)] = [
                ("thr_a1", "acc-a"), ("thr_a2", nil), ("thr_a2", "acc-b"), ("thr_old", "acc-a"), ("b3", nil),
                ("legacy_subject_old topic", "acc-c"), ("legacy_subject_old topic", nil), ("legacy_subject_gone", "acc-c"),
                ("message_a6", "acc-a"), ("message_a1", "acc-a"), ("thr_uid_c2", "acc-c"), ("thr_b1", "acc-a"),
            ]
            let accountExpression = SQLiteMailStore.smartInboxMessageAccountExpression(messageAlias: "m")
            func owners(_ key: String) throws -> [String] {
                if key.hasPrefix("message_") { return [] }
                if key.hasPrefix("legacy_subject_") {
                    let normalized = String(key.dropFirst("legacy_subject_".count))
                    let rows = try Row.fetchAll(database, sql: "SELECT DISTINCT \(accountExpression) account_id, subject FROM messages m")
                    return Set(rows.compactMap { row -> String? in
                        guard MailThreading.normalizedSubject(row["subject"] as String) == normalized else { return nil }
                        return row["account_id"]
                    }).sorted()
                }
                return Set(try String.fetchAll(database, sql: """
                    SELECT account_id FROM threads WHERE id = ? AND account_id IS NOT NULL
                    UNION
                    SELECT \(accountExpression) FROM messages m
                    WHERE (m.thread_id = ? OR m.id = ?) AND \(accountExpression) IS NOT NULL
                    """, arguments: [key, key, key])).sorted()
            }
            add("messageOwners", [
                "kind": "MessageOwners", "messageIDs": messageIDs, "threadIDs": threadIDs, "labelIDs": labelIDs,
                "conversations": conversations.map { compact(["key": $0.0, "accountID": opt($0.1)]) },
            ], [
                "kind": "MessageOwnersResult",
                "messages": try firsts.compactMap(messageOwner),
                "threads": try threadIDs.compactMap { id in
                    try String.fetchOne(database, sql: "SELECT account_id FROM threads WHERE id = ?", arguments: [id]).map { ["id": id, "accountID": $0] }
                },
                "labels": try labelIDs.compactMap { id in
                    try Row.fetchOne(database, sql: "SELECT id, scope_account_id FROM mail_labels WHERE id = ?", arguments: [id])
                        .map { compact(["id": $0["id"] as String, "scopeAccountID": opt($0["scope_account_id"] as String?)]) }
                },
                "conversations": try conversations.map { key, account -> [String: Any] in
                    let newest = try account.flatMap { account in
                        try String.fetchOne(database, sql: """
                            SELECT id FROM messages WHERE thread_id = ? AND account_id = ? AND is_deleted = 0
                            ORDER BY sent_at IS NULL, sent_at DESC, id DESC LIMIT 1
                            """, arguments: [key, account])
                    }
                    return compact([
                        "key": key, "accountID": opt(account), "owners": try owners(key),
                        "exists": try SQLiteMailStore.conversationExists(key, account: account ?? "", in: database),
                        "newestLiveMessageID": opt(newest),
                    ])
                },
            ])
            add("messageOwners-empty", ["kind": "MessageOwners"],
                ["kind": "MessageOwnersResult", "messages": [Any](), "threads": [Any](), "labels": [Any](), "conversations": [Any]()])

            // AccountDeletionFacts: LocalAccountDeletion's `makePlan` and `makeRuleRunSurgeries`.
            for account in ["acc-a", "acc-b", "acc-c", "acc-d", "acc-e", "acc-zz"] {
                var facts: [String: Any] = ["kind": "AccountDeletionFactsResult"]
                facts["descriptorIssues"] = try ["drafts", "send_requests", "mail_rule_run_items"].map { table -> [String: Any] in
                    ["table": table,
                     "ambiguous": try Bool.fetchOne(database, sql: "SELECT EXISTS(SELECT 1 FROM \(table) WHERE ownership_kind = 'ambiguous')")!,
                     "invalid": try Bool.fetchOne(database, sql: """
                        SELECT EXISTS(SELECT 1 FROM \(table) WHERE NOT (
                            (ownership_kind = 'account' AND owner_account_id IS NOT NULL)
                            OR (ownership_kind IN ('global', 'shared', 'ambiguous') AND owner_account_id IS NULL)))
                        """)!]
                }
                facts["mailboxIDs"] = try String.fetchAll(database, sql: "SELECT id FROM mailboxes WHERE account_id = ? ORDER BY id", arguments: [account])
                facts["threadIDs"] = try String.fetchAll(database, sql: "SELECT id FROM threads WHERE account_id = ? ORDER BY id", arguments: [account])
                facts["labelIDs"] = try String.fetchAll(database, sql: "SELECT id FROM mail_labels WHERE scope_account_id = ? ORDER BY id", arguments: [account])
                facts["drafts"] = try Row.fetchAll(database, sql: "SELECT \(draftColumns) FROM drafts WHERE ownership_kind = 'account' AND owner_account_id = ? ORDER BY id", arguments: [account]).map(draftRow)
                facts["sendRequests"] = try Row.fetchAll(database, sql: "SELECT \(requestColumns) FROM send_requests WHERE ownership_kind = 'account' AND owner_account_id = ? ORDER BY id", arguments: [account]).map(draftRow)
                facts["orphanMembership"] = try Bool.fetchOne(database, sql: """
                    SELECT EXISTS(SELECT 1 FROM mailbox_messages memberships LEFT JOIN messages ON messages.id = memberships.message_id
                                  WHERE memberships.account_id = ? AND messages.id IS NULL)
                    """, arguments: [account])!
                let candidates = try String.fetchAll(database, sql: """
                    SELECT DISTINCT messages.id FROM messages
                    WHERE messages.account_id = ? OR messages.thread_id IN (SELECT id FROM threads WHERE account_id = ?)
                       OR EXISTS (SELECT 1 FROM mailbox_messages memberships WHERE memberships.message_id = messages.id AND memberships.account_id = ?)
                    ORDER BY messages.id
                    """, arguments: [account, account, account])
                let candidateRows = try candidates.compactMap(messageOwner)
                facts["messages"] = candidateRows
                let retainedAccounts = Set(candidateRows.compactMap { $0["accountID"] as? String }.filter { !$0.isEmpty && $0 != account }).sorted()
                facts["retainedMailboxes"] = try retainedAccounts.map { owner -> [String: Any] in
                    ["accountID": owner, "mailboxes": try Row.fetchAll(database, sql: "SELECT id, path FROM mailboxes WHERE account_id = ? ORDER BY path COLLATE BINARY, id", arguments: [owner])
                        .map { ["id": $0["id"] as String, "path": $0["path"] as String] }]
                }
                facts["ruleRunItems"] = try Row.fetchAll(database, sql: """
                    SELECT run_id, ordinal, message_id, account_id, actions_json, job_ids_json, state, error_message, owner_account_id, ownership_kind
                    FROM mail_rule_run_items
                    WHERE run_id IN (SELECT DISTINCT run_id FROM mail_rule_run_items WHERE owner_account_id = ?)
                    ORDER BY run_id, ordinal
                    """, arguments: [account]).map { row in
                    compact(["runID": row["run_id"] as String, "ordinal": row["ordinal"] as Int64, "messageID": row["message_id"] as String,
                             "accountID": row["account_id"] as String, "actionsJSON": row["actions_json"] as String,
                             "jobIDsJSON": row["job_ids_json"] as String, "state": row["state"] as String,
                             "errorMessage": opt(row["error_message"] as String?), "ownerAccountID": opt(row["owner_account_id"] as String?),
                             "ownershipKind": row["ownership_kind"] as String])
                }
                add("accountDeletionFacts-\(account)", ["kind": "AccountDeletionFacts", "accountID": account], facts)
            }
            return cases
        }
    }

    // MARK: Helpers

    private static func encode<T: Encodable>(_ value: T) throws -> String {
        String(decoding: try JSONEncoder().encode(value), as: UTF8.self)
    }

    private static func jsonText(_ values: [String]) throws -> String {
        String(decoding: try JSONEncoder().encode(values), as: UTF8.self)
    }

    /// An error as the fixture records it: its type and description, so a different error fails the replay.
    private static func describe(_ error: Error) -> String {
        if let plainpost = error as? PlainpostError { return "PlainpostError: \(plainpost)" }
        return "\(type(of: error)): \(error)"
    }

    /// An answer as the replay compares it. An error's words are Foundation's and differ by platform in case only
    /// (a `DecodingError` reads "Expected value of type String" on macOS, where the fixture was recorded, and
    /// "expected value of type String" on iOS), so an error answer compares case-insensitively; every other answer,
    /// and the error's type, exactly.
    private static func comparable(_ answer: Any) -> Any {
        guard let entry = answer as? [String: Any], entry.count == 1, let error = entry["error"] as? String,
              let typeEnd = error.range(of: ": ") else { return answer }
        return ["error": error[..<typeEnd.upperBound] + error[typeEnd.upperBound...].lowercased()]
    }

    private static func canonical(_ value: Any) throws -> String {
        String(decoding: try JSONSerialization.data(withJSONObject: ["v": value], options: [.sortedKeys]), as: UTF8.self)
    }

    /// The app seed's rules (`r-global` for every account, `r-a` for acc-a; `r-global` labels with lab-a and `r-a`
    /// with lab-gone) in the core's `core_mail_rules` (P6-u3).
    static func coreRulesSQL() throws -> String {
        var statements: [String] = []
        for (id, name, account, label) in [("r-global", "Global", nil, "lab-a"), ("r-a", "Mine", Optional("acc-a"), "lab-gone")] {
            let rule = try MailRule.validated(
                id: id, name: name, scope: account.map { .account(AccountID($0)) } ?? .allAccounts,
                conditions: [.init(field: .subject, operator: .contains, value: "x")], actions: [], labelIDs: [label],
                createdAt: Date(timeIntervalSince1970: 0), updatedAt: Date(timeIntervalSince1970: 0)
            )
            let record = String(decoding: try MailRuleRecordV1.encode(rule), as: UTF8.self)
            statements.append("""
                INSERT INTO core_mail_rules (id, record_json, scope_account_id, updated_at)
                VALUES ('\(id)', '\(record)', \(account.map { "'\($0)'" } ?? "NULL"), '1970-01-01T00:00:00Z');
                """)
        }
        return statements.joined(separator: "\n")
    }

    static func execute(path: String, sql: String) throws {
        var handle: OpaquePointer?
        guard sqlite3_open_v2(path, &handle, SQLITE_OPEN_READWRITE, nil) == SQLITE_OK, let db = handle else {
            throw NSError(domain: "sqlite", code: 1, userInfo: [NSLocalizedDescriptionKey: "open \(path)"])
        }
        defer { sqlite3_close(db) }
        sqlite3_busy_timeout(db, 5_000)
        var message: UnsafeMutablePointer<CChar>?
        guard sqlite3_exec(db, sql, nil, nil, &message) == SQLITE_OK else {
            let text = message.map { String(cString: $0) } ?? "unknown"
            sqlite3_free(message)
            throw NSError(domain: "sqlite", code: 2, userInfo: [NSLocalizedDescriptionKey: text])
        }
    }
}
