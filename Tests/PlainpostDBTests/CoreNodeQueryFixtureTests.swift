import CryptoKit
import Foundation
import GRDB
import PlainpostCore
@testable import PlainpostDB
import PlainpostNodeSeeding
import PlainpostOperations
import PlainpostProtocolTypes
import XCTest

/// The Node reads' query fixture (P6-q; phase 6 plan decision 6): the reads of `SQLiteMailStore+NodeClientReads` the
/// apps' UI, the service and the operation runtime make (status line, bulk coordinator, runtime, projection source,
/// scope, new-mail delivery, provider search, send journal, approved-send and operation lookups).
///
/// Two modes, one case list (as `CoreOutboxQueryFixtureTests`):
/// - **Capture** (`PLAINPOST_CORE_NODE_FIXTURE` names the testdata directory): the seed rows go into an unsplit app DB
///   (`coreStore: .none`), so every read runs the Swift SQL over the tables in `main`, as the store did before P6-q.
///   It writes `query-fixture-node-expected.json`: `api` (what the store's functions answered) and `requests` (the
///   core-api-v1 Node read requests with the answers today's Swift reads give them, for ffi's
///   `TestNodeReadsMatchSwiftStoreThroughTheABI`).
/// - **Replay** (every run on macOS): the seed rows go into a split store's core file, every read goes through the
///   test reader core, and each `api` case must answer what the capture recorded.
///
/// Regenerate (only from a commit whose reads still run over the attach, i.e. before P6-q's switch):
///
///     PLAINPOST_CORE_NODE_FIXTURE="$PWD/Services/PlainpostGo/core/store/sqlite/testdata" \
///       Scripts/swift-test-isolated.sh --filter CoreNodeQueryFixtureTests
final class CoreNodeQueryFixtureTests: XCTestCase {
    private static let testdata = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent("Services/PlainpostGo/core/store/sqlite/testdata")

    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    static func op(_ n: Int) -> String { String(format: "00000000-0000-4000-8000-%012d", n) }

    func testNodeReadsAnswerAsTheFixtureRecorded() throws {
        let capture = ProcessInfo.processInfo.environment["PLAINPOST_CORE_NODE_FIXTURE"].flatMap { $0.isEmpty ? nil : $0 }
        let testdata = capture.map(URL.init(fileURLWithPath:)) ?? Self.testdata
        let expectedURL = testdata.appendingPathComponent("query-fixture-node-expected.json")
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
            try String(contentsOf: testdata.appendingPathComponent("query-fixture-node-\($0).sql"), encoding: .utf8)
        }
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("core-node-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let path = directory.appendingPathComponent("app.sqlite").path
        let store: SQLiteMailStore
        if capture != nil {
            store = try SQLiteMailStore(path: path, coreStore: .none)
            try store.migrate()
            try CoreOutboxQueryFixtureTests.execute(path: path, sql: seeds[0])
        } else {
            store = try SQLiteMailStore(path: path)
            try store.migrate()
            try CoreOutboxQueryFixtureTests.execute(path: try XCTUnwrap(store.coreStorePath), sql: seeds[0])
            // The app DB has no accounts since v117 (CR-10): the seed's accounts are the core's registry rows.
            try CoreOutboxQueryFixtureTests.execute(
                path: try XCTUnwrap(store.coreStorePath), sql: CoreOutboxQueryFixtureTests.registrySQL(fromAppSeed: seeds[1]))
        }
        if capture != nil {
            try CoreOutboxQueryFixtureTests.execute(path: path, sql: seeds[1])
        } else {
            try CoreOutboxQueryFixtureTests.execute(path: path, sql: CoreOutboxQueryFixtureTests.appSeedWithoutDroppedTables(seeds[1]))
        }

        let api = Self.apiCases(store: store)
        if let capture {
            let requests = try Self.requestCases(store: store)
            let data = try JSONSerialization.data(
                withJSONObject: ["api": api, "requests": requests], options: [.prettyPrinted, .sortedKeys]
            )
            try data.write(to: URL(fileURLWithPath: capture).appendingPathComponent("query-fixture-node-expected.json"))
            return
        }
        let recorded = try XCTUnwrap(expected?["api"] as? [[String: Any]])
        XCTAssertEqual(api.count, recorded.count, "the case list changed: regenerate the fixture")
        for (got, want) in zip(api, recorded) {
            XCTAssertEqual(got["name"] as? String, want["name"] as? String)
            XCTAssertEqual(
                try Self.canonical(got["answer"] ?? NSNull()), try Self.canonical(want["answer"] ?? NSNull()),
                "\(got["name"] ?? "?")"
            )
        }
    }

    // MARK: The store's functions

    private static func apiCases(store: SQLiteMailStore) -> [[String: Any]] {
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
        let a1 = AccountID("acc-n1"), a2 = AccountID("acc-n2")

        // Mail intents.
        for n in [1, 9, 16, 17, 99] {
            add("mailIntent-\(n)") { try store.mailIntent(operationID: op(n)).map(recordJSON) }
        }
        add("pendingDirectDeferrals") {
            try store.pendingDirectDeferrals().map { ["accountID": $0.accountID.rawValue, "accountName": $0.accountName, "reason": $0.reason.rawValue] }
        }
        for (after, afterID, limit) in [(0.0, "", 50), (21.0, op(7), 50), (21.0, "", 50), (0.0, "", 2), (0.0, "", 0)] {
            add("unreportedSendOutcomes-\(after)-\(afterID)-\(limit)") {
                try store.unreportedSendOutcomes(after: Date(timeIntervalSince1970: after), afterOperationID: afterID, limit: limit)
                    .map(recordJSON)
            }
        }
        for account in ["acc-n1", "acc-n2", "acc-x"] {
            add("latestSendIntents-\(account)") {
                try store.latestSendIntents(accountID: AccountID(account))
                    .map { ["draft": $0.key.rawValue, "intent": recordJSON($0.value)] }
                    .sorted { ($0["draft"] as! String) < ($1["draft"] as! String) }
            }
        }
        for (states, after) in [([MailIntentState.failed, .unconfirmed], 20.0), ([.admitted], 0.0), ([], 0.0),
                                ([.failed], 30.25)] {
            add("sendIntents-\(states.map(\.rawValue).sorted())-\(after)") {
                try store.sendIntents(states: Set(states), updatedAfter: Date(timeIntervalSince1970: after)).map(recordJSON)
            }
        }
        for ids in [["m1", "m2", "m3", "m4", "m1", "zz"], [], ["m6", "m7"]] {
            add("mailIntentsWaitingForNode-\(ids.joined(separator: ","))") {
                try store.mailIntentsWaitingForNode(messageIDs: ids.map { MessageID($0) }).map(\.rawValue).sorted()
            }
        }
        for operation in [op(17), op(6), "op-other", "nope"] {
            add("sendRequestID-\(operation)") { try store.sendRequestID(deliveryOperationID: operation)?.rawValue }
        }
        for status in [SendRequestStatus.approved, .sent, .denied, .pending] {
            add("sendRequestIDs-\(status.rawValue)") { try store.sendRequestIDs(status: status).map(\.rawValue) }
        }

        // Mirror links.
        for (node, account) in [("n-005", a1), ("n-001", a1), ("n-001", a2), ("N-020", a2), ("n-020", a2), ("nope", a1)] {
            add("mirroredMessageID-\(node)-\(account.rawValue)") {
                try store.mirroredMessageID(forNodeMessageID: node, accountID: account)?.rawValue
            }
            add("messageID-\(node)-\(account.rawValue)") {
                try store.messageID(forNodeMessageID: node, accountID: account)?.rawValue
            }
        }
        for message in ["m1", "m4", "m6", "zz"] {
            add("nodeMessageID-\(message)") { try store.nodeMessageID(for: MessageID(message)) }
        }
        for (account, after, limit) in [(a1, "", 50), (a1, "n-002", 2), (a1, "", 0), (a2, "", 50), (AccountID("acc-x"), "", 50),
                                        (a2, "a", 1)] {
            add("mirroredNodeMessageIDs-\(account.rawValue)-\(after)-\(limit)") {
                try store.mirroredNodeMessageIDs(accountID: account, after: after, limit: limit)
            }
        }
        for account in ["acc-n1", "acc-n2", "acc-n3", "acc-d", "acc-x"] {
            add("nodeMirrorLastPassSucceededAt-\(account)") {
                try store.nodeMirrorLastPassSucceededAt(accountID: AccountID(account))?.timeIntervalSince1970
            }
        }

        // Node bulk jobs.
        add("pendingNodeBulkJobs") { try store.pendingNodeBulkJobs().map(jobJSON) }
        for job in ["job-1", "job-2", "job-0", "nope"] {
            add("nodeBulkRowsStillInMailbox-\(job)") { try store.nodeBulkRowsStillInMailbox(jobID: job).map(rowJSON) }
        }
        add("nodeMessageIDs") {
            let ids = try store.nodeMessageIDs(for: ["m1", "m2", "m5", "m6", "zz", "m1"].map { MessageID($0) })
            return Dictionary(uniqueKeysWithValues: ids.map { ($0.key.rawValue, $0.value) })
        }
        add("nodeMessageIDs-empty") { try store.nodeMessageIDs(for: []).count }
        add("accountIDs") {
            let ids = try store.accountIDs(ofMessages: ["m1", "b4", "m6", "zz"].map { MessageID($0) })
            return Dictionary(uniqueKeysWithValues: ids.map { ($0.key.rawValue, $0.value.rawValue) })
        }

        // Node send intents.
        for account in ["acc-n1", "acc-n2", "acc-n3", "acc-x"] {
            add("unresolvedNodeSends-\(account)") {
                try store.unresolvedNodeSends(accountID: AccountID(account)).map { String(decoding: $0, as: UTF8.self) }
            }
        }
        return cases
    }

    // MARK: The core requests

    private static func requestCases(store: SQLiteMailStore) throws -> [[String: Any]] {
        var cases: [[String: Any]] = []
        func add(_ name: String, _ request: [String: Any], _ result: [String: Any]) {
            cases.append(["name": name, "request": request, "result": result])
        }
        let a1 = AccountID("acc-n1")

        // NodeClientStatus: node_client_status is core-only (none here); the accounts' counts and the passes are the
        // supervisor's waitingIntentCount, the deferral and the unreported-outcome reads, counted.
        let (accounts, passes, deferredRows, waitingRows) = try store.databasePool.read { database in
            let accounts = try Row.fetchAll(database, sql: """
                SELECT s.account_id, s.mode, s.node_id, s.generation,
                  (SELECT COUNT(*) FROM mail_intent_journal j WHERE j.account_id = s.account_id
                     AND j.state IN ('pending', 'dispatching', 'admitted', 'uncertain') AND j.kind != 'credential_push') AS waiting,
                  (SELECT COUNT(*) FROM mail_intent_journal j WHERE j.account_id = s.account_id
                     AND j.state = 'pending' AND j.route IS NULL AND j.kind != 'credential_push'
                     AND j.deferral_count > 0 AND j.deferral_reason IS NOT NULL) AS deferred,
                  (SELECT COUNT(*) FROM mail_intent_journal j WHERE j.account_id = s.account_id AND j.kind = 'send'
                     AND j.reported = 0 AND j.state IN ('failed', 'unconfirmed', 'unconfirmed_after_removal')) AS unreported
                FROM account_mail_sources s WHERE s.kind = 'node_backed' ORDER BY s.account_id
                """).map { row -> [String: Any] in
                ["accountID": row["account_id"] as String, "mode": row["mode"] as String, "nodeID": row["node_id"] as String,
                 "generation": row["generation"] as Int64, "waitingIntentCount": row["waiting"] as Int64,
                 "deferredIntentCount": row["deferred"] as Int64, "unreportedSendOutcomeCount": row["unreported"] as Int64]
            }
            let passes = try Row.fetchAll(database, sql: """
                SELECT b.account_id, p.last_succeeded_at FROM node_mirror_account_bootstrap b
                JOIN node_mirror_pass_state p ON p.node_id = b.node_id ORDER BY b.account_id
                """).map { ["accountID": $0["account_id"] as String, "lastSucceededAt": $0["last_succeeded_at"] as Double] }
            let deferred = try Row.fetchAll(database, sql: """
                SELECT j.* FROM mail_intent_journal j
                JOIN account_mail_sources s ON s.account_id = j.account_id
                WHERE j.state = 'pending' AND j.route IS NULL AND j.kind != 'credential_push'
                  AND j.deferral_count > 0 AND j.deferral_reason IS NOT NULL
                  AND s.kind = 'node_backed' AND s.mode = 'fallback'
                ORDER BY j.updated_at DESC, j.operation_id DESC
                """).map(SQLiteMailStore.decodeMailIntent)
            let waiting = try Row.fetchAll(database, sql: """
                SELECT * FROM mail_intent_journal WHERE route = 'node' AND state IN ('admitted', 'uncertain')
                  AND message_id IN ('m1', 'm2', 'm3', 'm4', 'zz') ORDER BY message_id, operation_id
                """).map(SQLiteMailStore.decodeMailIntent)
            return (accounts, passes, deferred, waiting)
        }
        // No node_client_status row here: each Node an account names is unknown (never noNode, which is "no
        // Node-backed account"), and so is the device.
        var nodeCounts: [String: Int] = [:]
        for account in accounts { nodeCounts[account["nodeID"] as! String, default: 0] += 1 }
        let nodes: [[String: Any]] = nodeCounts.keys.sorted().map {
            ["nodeID": $0, "state": "unknown", "nodeBackedAccountCount": nodeCounts[$0]!]
        }
        add("nodeClientStatus", ["kind": "NodeClientStatus"],
            ["kind": "NodeClientStatusResult", "state": accounts.isEmpty ? "noNode" : "unknown", "nodes": nodes,
             "accounts": accounts, "mirrorPasses": passes])
        for account in ["acc-n2", "acc-n3"] {
            add("nodeClientStatus mirrorPassOf \(account)", ["kind": "NodeClientStatus", "mirrorPassOf": account],
                ["kind": "NodeClientStatusResult", "mirrorPasses": passes.filter { $0["accountID"] as? String == account }])
        }

        // NodeMessageLinks.
        func link(_ account: AccountID, _ node: String, _ message: MessageID) -> [String: Any] {
            ["accountID": account.rawValue, "nodeMessageID": node, "messageID": message.rawValue]
        }
        let nodeKeys = ["n-005", "n-001", "nope", "n-005", "n-003"]
        let byNode = try Set(nodeKeys).sorted().compactMap { node in
            try store.messageID(forNodeMessageID: node, accountID: a1).map { link(a1, node, $0) }
        }
        add("nodeMessageLinks-nodeMessages", ["kind": "NodeMessageLinks", "nodeMessages": ["accountID": "acc-n1", "nodeMessageIDs": nodeKeys]],
            ["kind": "NodeMessageLinksResult", "links": byNode])
        add("nodeMessageLinks-nodeMessages-empty", ["kind": "NodeMessageLinks", "nodeMessages": ["accountID": "acc-n1", "nodeMessageIDs": [String]()]],
            ["kind": "NodeMessageLinksResult", "links": [Any]()])
        let messageKeys = ["m4", "m1", "m2", "zz", "m6", "m1"]
        let byMessage = try Set(messageKeys).sorted().compactMap { message -> [String: Any]? in
            guard let node = try store.nodeMessageID(for: MessageID(message)) else { return nil }
            let account = try store.databasePool.read { database in
                try String.fetchOne(database, sql: "SELECT account_id FROM node_mirror_message_links WHERE message_id = ? AND node_message_id = ?",
                                    arguments: [message, node])
            }
            return link(AccountID(try XCTUnwrap(account)), node, MessageID(message))
        }
        add("nodeMessageLinks-messageIDs", ["kind": "NodeMessageLinks", "messageIDs": messageKeys],
            ["kind": "NodeMessageLinksResult", "links": byMessage])
        for (account, after, limit) in [(a1, "", 50), (a1, "n-002", 2), (AccountID("acc-n2"), "", 1000)] {
            let page = try store.mirroredNodeMessageIDs(accountID: account, after: after, limit: limit).map { node in
                link(account, node, try XCTUnwrap(store.messageID(forNodeMessageID: node, accountID: account)))
            }
            add("nodeMessageLinks-page-\(account.rawValue)-\(after)-\(limit)",
                ["kind": "NodeMessageLinks", "page": ["accountID": account.rawValue, "after": after, "limit": limit]],
                ["kind": "NodeMessageLinksResult", "links": page])
        }

        // MailIntents.
        func intents(_ records: [MailIntentRecord]) -> [String: Any] { ["kind": "MailIntentsResult", "intents": records.map(recordJSON)] }
        let operations = [op(17), op(1), op(99), op(9), op(1), op(16)]
        add("mailIntents-operationIDs", ["kind": "MailIntents", "operationIDs": operations],
            intents(try Set(operations).sorted().compactMap { try store.mailIntent(operationID: $0) }))
        add("mailIntents-waitingForNode", ["kind": "MailIntents", "waitingForNode": ["m4", "m1", "m2", "m3", "zz", "m1"]],
            intents(waitingRows))
        for (after, afterID, limit) in [(0.0, "", 50), (21.0, op(7), 50), (0.0, "", 2)] {
            add("mailIntents-unreportedSends-\(after)-\(afterID)-\(limit)",
                ["kind": "MailIntents", "unreportedSends": ["after": after, "afterOperationID": afterID, "limit": limit]],
                intents(try store.unreportedSendOutcomes(after: Date(timeIntervalSince1970: after), afterOperationID: afterID, limit: limit)))
        }
        for account in ["acc-n1", "acc-n2", "acc-x"] {
            let latest = try store.latestSendIntents(accountID: AccountID(account)).sorted { $0.key.rawValue < $1.key.rawValue }.map(\.value)
            add("mailIntents-latestSendsOf-\(account)", ["kind": "MailIntents", "latestSendsOf": account], intents(latest))
        }
        for (states, after) in [([MailIntentState.failed, .unconfirmed], 20.0), ([.admitted, .admitted], 0.0)] {
            add("mailIntents-sends-\(states.map(\.rawValue))-\(after)",
                ["kind": "MailIntents", "sends": ["states": states.map(\.rawValue), "updatedAfter": after]],
                intents(try store.sendIntents(states: Set(states), updatedAfter: Date(timeIntervalSince1970: after))))
        }
        add("mailIntents-deferredInFallback", ["kind": "MailIntents", "deferredInFallback": true], intents(deferredRows))

        // NodeBulkJobs.
        add("nodeBulkJobs-pending", ["kind": "NodeBulkJobs", "pending": true],
            ["kind": "NodeBulkJobsResult", "jobs": try store.pendingNodeBulkJobs().map(jobJSON)])
        let pending = try store.pendingNodeBulkJobs()
        for job in ["job-1", "job-2", "nope"] {
            let jobs = try pending.filter { $0.jobID == job }.map { found -> [String: Any] in
                var out = jobJSON(found)
                out["rows"] = try store.nodeBulkRowsStillInMailbox(jobID: job).map(rowJSON)
                return out
            }
            add("nodeBulkJobs-stillInMailbox-\(job)", ["kind": "NodeBulkJobs", "stillInMailbox": job],
                ["kind": "NodeBulkJobsResult", "jobs": jobs])
        }

        // NodeSendIntents: the rows as stored (unresolvedNodeSends checks them in Swift).
        for account in ["acc-n1", "acc-n2", "acc-n3", "acc-x"] {
            let rows = try store.databasePool.read { database in
                try Row.fetchAll(database, sql: """
                    SELECT idempotency_key, canonical_operation, canonical_operation_sha256, state, source_generation, created_at
                    FROM node_send_intents WHERE account_id = ? AND state IN ('reserved', 'pending', 'uncertain')
                    ORDER BY created_at, idempotency_key
                    """, arguments: [account]).map { row -> [String: Any] in
                    var out: [String: Any] = [
                        "idempotencyKey": row["idempotency_key"] as String,
                        "canonicalOperationSha256": (row["canonical_operation_sha256"] as Data).base64EncodedString(),
                        "state": row["state"] as String, "sourceGeneration": row["source_generation"] as Int64,
                        "createdAt": row["created_at"] as Double,
                    ]
                    if let operation = row["canonical_operation"] as Data? { out["canonicalOperation"] = operation.base64EncodedString() }
                    return out
                }
            }
            add("nodeSendIntents-\(account)", ["kind": "NodeSendIntents", "accountID": account],
                ["kind": "NodeSendIntentsResult", "intents": rows])
        }

        // SendRequestIDs.
        for operation in [op(17), "nope"] {
            add("sendRequestIDs-delivery-\(operation)", ["kind": "SendRequestIDs", "deliveryOperationID": operation],
                ["kind": "SendRequestIDsResult", "ids": try [store.sendRequestID(deliveryOperationID: operation)].compactMap { $0?.rawValue }])
        }
        for status in [SendRequestStatus.approved, .denied] {
            add("sendRequestIDs-status-\(status.rawValue)", ["kind": "SendRequestIDs", "status": status.rawValue],
                ["kind": "SendRequestIDsResult", "ids": try store.sendRequestIDs(status: status).map(\.rawValue)])
        }
        return cases
    }

    // MARK: Helpers

    /// A record as core-api-v1's `mailIntentRecord` (absent members left out).
    static func recordJSON(_ r: MailIntentRecord) -> [String: Any] {
        var out: [String: Any] = [
            "operationID": r.operationID, "accountID": r.accountID.rawValue, "kind": r.kind.rawValue, "state": r.state.rawValue,
            "createdAt": r.createdAt.timeIntervalSince1970, "updatedAt": r.updatedAt.timeIntervalSince1970,
            "idempotencyKey": r.idempotencyKey, "deferralCount": r.deferralCount,
            "sendLaterCarriesMarkdown": r.sendLaterCarriesMarkdown,
        ]
        out["route"] = r.route?.rawValue
        out["messageID"] = r.messageID?.rawValue
        out["draftID"] = r.draftID?.rawValue
        out["contentHash"] = r.contentHash
        out["archiveMailbox"] = r.archiveMailbox
        out["sendRevision"] = r.sendRevision
        out["deferralReason"] = r.deferralReason?.rawValue
        out["firstDeferredAt"] = r.firstDeferredAt?.timeIntervalSince1970
        out["deferralDueAt"] = r.deferralDueAt?.timeIntervalSince1970
        out["nextAttemptAt"] = r.nextAttemptAt?.timeIntervalSince1970
        out["sendLaterBaseRevision"] = r.sendLaterBaseRevision
        return out
    }

    static func jobJSON(_ job: NodeBulkHiddenJob) -> [String: Any] {
        ["jobID": job.jobID, "accountID": job.accountID.rawValue, "mailboxPath": job.mailboxPath,
         "payload": job.payload.base64EncodedString(), "dueAt": job.dueAt.timeIntervalSince1970,
         "createdAt": job.createdAt.timeIntervalSince1970, "scheduled": job.scheduled, "rows": job.rows.map(rowJSON)]
    }

    static func rowJSON(_ row: NodeBulkHiddenRow) -> [String: Any] {
        ["messageID": row.messageID.rawValue, "conversationKey": row.conversationKey]
    }

    /// An error as the fixture records it: its type and description, so a different error fails the replay.
    private static func describe(_ error: Error) -> String {
        if let plainpost = error as? PlainpostError { return "PlainpostError: \(plainpost)" }
        return "\(type(of: error)): \(error)"
    }

    private static func canonical(_ value: Any) throws -> String {
        String(decoding: try JSONSerialization.data(withJSONObject: ["v": value], options: [.sortedKeys]), as: UTF8.self)
    }
}
