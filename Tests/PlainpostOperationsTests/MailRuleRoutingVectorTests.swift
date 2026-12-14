import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperationRuntime
import PlainpostCoreBridge
import PlainpostNodeSeeding
import PlainpostCoreTestSupport

/// The Swift readers of Protocol/mail-rules-v1's routing-v1.json, new-mail-v1.json, location-v1.json and apply-v1.json
/// (CR-9, #82; core-account-registry design §3). Swift has no routing of its own: each case seeds a device store with the account's source and its
/// Node's last read capabilities, and asks the core through the store (`mailRuleRoutes`, core-api-v1
/// `MailRuleRoutes`), as MailRulesViewModel and Block do. A new-mail case also saves its rules and the message, and
/// checks what this device does with them: the alert the Mac's awaiting-rules pass silences
/// (`MailRuleNotificationPolicy`, through the core's evaluator) and, on a device route, the actions the core's
/// evaluation records. The sync pass that records them is the core's (Go `TestVectorNewMailPass`,
/// `core/engine/device` rules_route_test.go).
final class MailRuleRoutingVectorTests: XCTestCase {
    private struct RouteAccount: Decodable {
        let source: String
        let mode: String?
        let nodeCapabilities: [String]?
    }

    private struct RouteExpect: Decodable, Equatable {
        let route: String
        let reason: String?
    }

    override func setUp() {
        super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    func testRoutingVectors() throws {
        struct Input: Decodable { let pass: String; let account: RouteAccount }
        let run = try ProtocolVectors.forEachCase(family: "mail-rules-v1", file: "routing-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let pass = try XCTUnwrap(MailRulePass(rawValue: input.pass), vector.id)
            let store = try VectorStore(accountID: AccountID("acc_vector"), account: input.account)
            if input.account.source == "unknown" { try store.makeSourceUnreadable() }
            try vector.expectEqual(try store.route(pass), try vector.decodeExpect(RouteExpect.self))
        }
        XCTAssertGreaterThan(run.ran, 10)
    }

    func testNewMailVectors() throws {
        struct Message: Decodable { let from: String; let to: [String]; let cc: [String]; let subject: String }
        struct Input: Decodable {
            let account: RouteAccount
            let accountID: String
            let rules: [ProtocolJSON]
            let message: Message
        }
        struct Expect: Decodable {
            let route: String
            let applies: Bool
            let recorded: [String]
            let suppressed: Bool
        }
        let run = try ProtocolVectors.forEachCase(family: "mail-rules-v1", file: "new-mail-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            let store = try VectorStore(accountID: AccountID(input.accountID), account: input.account)
            let rules = try input.rules.map { try MailRuleRecordV1.decode($0.data()) }
            for labelID in Set(rules.flatMap(\.labelIDs)) {
                try store.store.saveMailLabel(try MailLabelDefinition.validated(
                    id: labelID, title: labelID, description: "", isSmartInboxEnabled: false, scope: .allAccounts
                ))
            }
            for rule in rules { try store.store.saveMailRule(rule) }
            let message = try store.commit(MessageSummary(
                id: MessageID("vector-message"), threadID: nil, from: EmailAddress(input.message.from),
                subject: input.message.subject, preview: "", smartCategory: .personal, labels: [], isSeen: false,
                mailboxPath: "INBOX", isDeleted: false, body: "",
                to: input.message.to.map { EmailAddress($0) }, cc: input.message.cc.map { EmailAddress($0) }
            ))

            // The alert: silenced by the matching rules on every route. Read before an unknown case's source is made
            // unreadable: the app's account reads are the core registry's (CR-10), which one unreadable row fails.
            let suppressed = try MailRuleNotificationPolicy.evaluate(
                messageIDs: [message.id], accountID: store.accountID, store: store.store
            )
            try vector.expectEqual(suppressed.contains(message.id), expect.suppressed, "suppressed")

            // What this device records: the core's evaluation of the account's rules, only on a device route.
            let outcome = try XCTUnwrap(XCTUnwrap(MailRuleEvaluation.undegraded).evaluate(
                try store.store.mailRules(effectiveFor: store.accountID).filter(\.isEnabled),
                against: [MailRuleCandidateMessage(message: message, accountID: store.accountID)]
            ).first)

            if input.account.source == "unknown" { try store.makeSourceUnreadable() }
            let route = try store.route(.newMail)
            try vector.expectEqual(route.route, expect.route, "route")
            let applies = route.route == "device" && !outcome.matchedRuleIDs.isEmpty
            try vector.expectEqual(applies, expect.applies, "applies")
            try vector.expectEqual(applies ? outcome.actions.map(\.rawValue).sorted() : [], expect.recorded, "recorded")
        }
        XCTAssertGreaterThan(run.ran, 5)
    }

    /// location-v1 (#82): the scope's accounts seeded as routing-v1's, the answer read from the core's `MailRuleRoutes`
    /// `location` (`mailRuleLocation`), as Rules & Labels reads it for its note.
    func testLocationVectors() throws {
        struct Input: Decodable { let pass: String; let accounts: [RouteAccount] }
        let run = try ProtocolVectors.forEachCase(family: "mail-rules-v1", file: "location-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let pass = try XCTUnwrap(MailRulePass(rawValue: input.pass), vector.id)
            let accounts = input.accounts.enumerated().map { (AccountID("acc_vector_\($0.offset)"), $0.element) }
            let store = try VectorStore(accounts: accounts)
            for (id, account) in accounts where account.source == "unknown" { try store.makeSourceUnreadable(id) }
            let got: RouteExpect
            switch try store.store.mailRuleLocation(accounts.map(\.0), pass: pass) {
            case .device: got = RouteExpect(route: "device", reason: nil)
            case .node: got = RouteExpect(route: "node", reason: nil)
            case .nodeAndDevice: got = RouteExpect(route: "nodeAndDevice", reason: nil)
            case .none(let reason): got = RouteExpect(route: "none", reason: reason)
            }
            try vector.expectEqual(got, try vector.decodeExpect(RouteExpect.self))
        }
        XCTAssertEqual(run.ran, 12)
    }

    // MARK: apply-v1 (#82)

    private struct ApplyAccount: Decodable {
        let accountID: String
        let source: String
        let junkFolder: Bool
        let mode: String?
        let nodeID: String?
        let nodeCapabilities: [String]?
    }

    private struct ApplyMessage: Decodable {
        let id: String
        let accountID: String
        let from: String
        let subject: String
        let inInbox: Bool
        let seen: Bool
        let held: [String]?
    }

    private struct ApplyStep: Decodable {
        let `do`: String
        let atSeconds: Int?
        let nodeAccounts: Bool?
        let undoSeconds: Int?
        let stale: Bool?
        let run: String?
        let accountID: String?
        let nodeID: String?
    }

    private struct ApplyItem: Codable, Equatable {
        let messageID: String
        let state: String
        let actions: [String]
        let labelIDs: [String]
    }

    private struct ApplyOutbox: Codable, Equatable {
        let run: String
        let nodeID: String
        let change: String
        let held: Bool
    }

    private struct ApplySkipped: Codable, Equatable {
        let accountID: String
        let reason: String
    }

    private struct ApplyResult: Codable, Equatable {
        var outcome: String?
        var refusal: String?
        var run: String?
        var runState: String?
        var items: [ApplyItem]?
        var skipped: [ApplySkipped]?
        var restored: Int?
        var alreadyMoved: Int?
        var mayHaveMoved: Int?
        var outbox: [ApplyOutbox]?
    }

    /// apply-v1 (#82): the accounts, mail and rule seeded in the store's core file as Go's reader seeds them, each
    /// step through the store's production calls (`applyMailRuleToExistingOutcome`, `cancelMailRuleRun`: the core's
    /// `ApplyRuleToExisting` and `CancelRuleRun` over the C ABI), each outcome read back from the core's tables. The
    /// case's clock is this one's, moved by `atSeconds` (the Undo window's end and Undo's `now`; the hold is read
    /// against it). A crash part way and the Node's acknowledgement are the engine's (Go only): those cases are
    /// pending for Swift.
    func testApplyVectors() throws {
        struct Input: Decodable {
            let accounts: [ApplyAccount]
            let messages: [ApplyMessage]
            let rule: ProtocolJSON
            let steps: [ApplyStep]
        }
        struct Expect: Decodable { let steps: [ApplyResult] }
        let run = try ProtocolVectors.forEachCase(family: "mail-rules-v1", file: "apply-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            try vector.expectEqual(input.steps.count, expect.steps.count, "steps")
            let store = try ApplyVectorStore(accounts: input.accounts, messages: input.messages)
            let original = try MailRuleRecordV1.decode(input.rule.data())
            try store.store.storeCoreMailRule(original)
            var current = original
            var names: [String: String] = [:], ids: [String: String] = [:]
            func name(_ id: String) -> String {
                if let known = names[id] { return known }
                let next = "r\(names.count + 1)"
                names[id] = next
                ids[next] = id
                return next
            }
            let start = Date()
            for (index, step) in input.steps.enumerated() {
                let at = start.addingTimeInterval(TimeInterval(step.atSeconds ?? 0))
                var got = ApplyResult()
                var runID: String?
                switch step.do {
                case "apply":
                    let availableAt = (step.undoSeconds ?? 0) > 0 ? at.addingTimeInterval(TimeInterval(step.undoSeconds ?? 0)) : nil
                    do {
                        let outcome = try store.store.applyMailRuleToExistingOutcome(
                            step.stale == true ? original : current, nodeAccounts: step.nodeAccounts ?? false,
                            availableAt: availableAt
                        )
                        got.outcome = outcome.existing ? "existing" : "started"
                        runID = outcome.run.id
                        got.skipped = outcome.skipped.map { ApplySkipped(accountID: $0.accountID.rawValue, reason: $0.reason) }
                    } catch let refusal as MailRuleRunRefusal {
                        got.outcome = "refused"
                        switch refusal {
                        case .ruleChanged: got.refusal = "ruleChanged"
                        case .differentNodes: got.refusal = "differentNodes"
                        case .nodeUnnamed: got.refusal = "nodeUnnamed"
                        case .other(let value): got.refusal = value
                        }
                    }
                case "undo":
                    runID = try XCTUnwrap(ids[try XCTUnwrap(step.run)], vector.id)
                    let cancelled = try store.store.cancelMailRuleRun(runID: runID!, now: at)
                    got.restored = cancelled.restored
                    got.alreadyMoved = cancelled.alreadyMoved
                    got.mayHaveMoved = cancelled.mayHaveMoved
                case "editRule":
                    current.updatedAt = Date(timeIntervalSince1970: current.updatedAt.timeIntervalSince1970.rounded(.down) + 1)
                    try store.store.storeCoreMailRule(current)
                case "moveToNode":
                    try store.moveToNode(try XCTUnwrap(step.accountID), nodeID: try XCTUnwrap(step.nodeID))
                default:
                    throw PlainpostError.validationFailed("\(vector.id): step \(step.do) isn't one Swift drives")
                }
                if let runID {
                    got.run = name(runID)
                    (got.runState, got.items) = try store.run(runID)
                }
                got.outbox = try store.outbox(at: at).map {
                    ApplyOutbox(run: name($0.recordID), nodeID: $0.nodeID, change: $0.change, held: $0.held)
                }
                let want = expect.steps[index]
                // Only what the case states is compared, as the Go reader's (`compareApplyResult`).
                func compare<T: Equatable>(_ field: String, _ got: T?, _ want: T?) throws {
                    guard let want else { return }
                    try vector.expectEqual(got, want, "step \(index) \(field)")
                }
                try compare("outcome", got.outcome, want.outcome)
                try compare("refusal", got.refusal, want.refusal)
                try compare("run", got.run, want.run)
                try compare("runState", got.runState, want.runState)
                try compare("items", got.items, want.items)
                try compare("skipped", got.skipped, want.skipped)
                try compare("restored", got.restored, want.restored)
                try compare("alreadyMoved", got.alreadyMoved, want.alreadyMoved)
                try compare("mayHaveMoved", got.mayHaveMoved, want.mayHaveMoved)
                try vector.expectEqual(got.outbox ?? [], want.outbox ?? [], "step \(index) outbox")
            }
        }
        XCTAssertEqual(run.ran, 17)
    }

    /// A device store whose core file holds apply-v1's accounts and mail, written as Go's reader writes them
    /// (`seedApplyVector`): its sources, folders, messages and the rule actions some already hold.
    private final class ApplyVectorStore {
        let store: SQLiteMailStore
        private let url: URL

        init(accounts: [ApplyAccount], messages: [ApplyMessage]) throws {
            url = SQLiteTestFiles.databaseURL("plainpost-rule-apply-vectors")
            store = try SQLiteMailStore(path: url.path)
            try store.migrate()
            try store.databasePool.write { database in
                try database.execute(sql: """
                    INSERT INTO core.mail_labels (id, title, normalized_title, created_at, updated_at)
                    VALUES ('lbl_news', 'News', 'news', 0, 0)
                    """)
                for account in accounts {
                    let id = account.accountID
                    try database.execute(sql: """
                        INSERT INTO core.mailboxes (id, account_id, name, path, special_use)
                        VALUES (?, ?, 'Inbox', 'INBOX', '\\Inbox'), (?, ?, 'Archive', 'Archive', '\\Archive')
                        """, arguments: [id + "/inbox", id, id + "/archive", id])
                    if account.junkFolder {
                        try database.execute(sql: """
                            INSERT INTO core.mailboxes (id, account_id, name, path, special_use)
                            VALUES (?, ?, 'Junk', 'Junk', '\\Junk')
                            """, arguments: [id + "/junk", id])
                    }
                    switch account.source {
                    case "direct":
                        try database.execute(sql: """
                            INSERT INTO core.account_mail_sources (account_id, kind, generation, mode_changed_at)
                            VALUES (?, 'direct', 1, 0)
                            """, arguments: [id])
                    case "unknown":
                        try database.execute(sql: """
                            INSERT INTO core.account_mail_sources (account_id, kind, generation, mode_changed_at)
                            VALUES (?, 'direct', 'unreadable', 0)
                            """, arguments: [id])
                    case "nodeBacked":
                        try database.execute(sql: """
                            INSERT INTO core.account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id,
                                provider_identity, generation, mode_changed_at)
                            VALUES (?, 'node_backed', ?, ?, ?, 'imap:me', 1, 0)
                            """, arguments: [id, account.mode, account.nodeID, String(repeating: String(id.last!), count: 43)])
                    default:
                        throw PlainpostError.validationFailed("unknown source \(account.source)")
                    }
                }
                for (index, message) in messages.enumerated() {
                    let path = message.inInbox ? "INBOX" : "Archive"
                    try database.execute(sql: """
                        INSERT INTO core.messages (id, account_id, thread_id, from_email, subject, preview, smart_category,
                            mailbox_path, sent_at, rfc_message_id, is_seen)
                        VALUES (?, ?, ?, ?, ?, '', 'primary', ?, ?, ?, ?)
                        """, arguments: [message.id, message.accountID, "t-" + message.id, message.from, message.subject, path,
                                         100 + index, "<\(message.id)@example.test>", message.seen])
                    try database.execute(sql: """
                        INSERT INTO core.mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
                        VALUES (?, ?, 1, ?, ?)
                        """, arguments: [message.accountID, path, index + 1, message.id])
                    for action in message.held ?? [] {
                        try database.execute(sql: """
                            INSERT INTO core.mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
                            VALUES (?, ?, ?, '["earlier"]', 0)
                            """, arguments: [message.id, message.accountID, action])
                    }
                }
            }
            for account in accounts where account.source == "nodeBacked" {
                if let capabilities = account.nodeCapabilities, let nodeID = account.nodeID {
                    try store.seedNodeFeatures(nodeID: nodeID, capabilities)
                }
            }
        }

        deinit {
            let auditLogURL = store.auditLogURL
            FileManager.default.removeSQLiteDatabase(at: url)
            try? FileManager.default.removeItem(at: auditLogURL)
        }

        /// The account moved to a Node that runs rules, as Go's reader moves it (`moveAccountToNode`).
        func moveToNode(_ accountID: String, nodeID: String) throws {
            try store.databasePool.write { database in
                try database.execute(sql: """
                    UPDATE core.account_mail_sources SET kind = 'node_backed', mode = 'node', node_id = ?,
                        logical_mailbox_id = ?, provider_identity = 'imap:me', generation = generation + 1
                    WHERE account_id = ?
                    """, arguments: [nodeID, String(repeating: "z", count: 43), accountID])
            }
            try store.seedNodeFeatures(nodeID: nodeID, ["mail.v1", "rules.v1"])
        }

        /// The run's state and its items by message: a device item (an account the run fenced) with the run's
        /// labels, which a device item that ran carries on its message.
        func run(_ runID: String) throws -> (String, [ApplyItem]) {
            try store.databasePool.read { database in
                let run = try XCTUnwrap(Row.fetchOne(database, sql: """
                    SELECT rule_id, state, fences_json, label_ids_json FROM core.core_mail_rule_runs WHERE id = ?
                    """, arguments: [runID]))
                let fences = try JSONSerialization.jsonObject(with: Data((run["fences_json"] as String).utf8)) as? [String: Any] ?? [:]
                let labels = try JSONDecoder().decode([String].self, from: Data((run["label_ids_json"] as String).utf8))
                var items: [ApplyItem] = []
                for row in try Row.fetchAll(database, sql: """
                    SELECT message_id, account_id, actions_json, state FROM core.mail_rule_run_items WHERE run_id = ?
                    """, arguments: [runID]) {
                    let messageID: String = row["message_id"]
                    let state: String = row["state"]
                    let device = fences[row["account_id"] as String] != nil
                    if device, ["enqueued", "completed"].contains(state), !labels.isEmpty {
                        let assigned = try String.fetchAll(database, sql: """
                            SELECT label_id FROM core.message_label_assignments
                            WHERE message_id = ? AND source_kind = 'rule' AND source_id = ? ORDER BY label_id
                            """, arguments: [messageID, run["rule_id"] as String])
                        XCTAssertEqual(assigned, labels.sorted(), "\(messageID)'s rule labels")
                    }
                    items.append(ApplyItem(
                        messageID: messageID, state: state,
                        actions: try JSONDecoder().decode([String].self, from: Data((row["actions_json"] as String).utf8)).sorted(),
                        labelIDs: device ? labels : []
                    ))
                }
                return (run["state"], items.sorted { $0.messageID < $1.messageID })
            }
        }

        /// The core's `mail_rule_apply.v1` outbox at `at`: each change, and whether its window still holds it.
        func outbox(at: Date) throws -> [(recordID: String, nodeID: String, change: String, held: Bool)] {
            try store.databasePool.read { database in
                try Row.fetchAll(database, sql: """
                    SELECT record_id, node_id, payload IS NULL AS deleted, available_at FROM core.core_user_record_outbox
                    WHERE kind = ? ORDER BY record_id
                    """, arguments: [MailRuleApplyRecordV1.kind]).map { row in
                    let available: Double? = row["available_at"]
                    return (row["record_id"], row["node_id"], (row["deleted"] as Bool) ? "delete" : "put",
                            available.map { at.timeIntervalSince1970 < $0 } ?? false)
                }
            }
        }
    }

    /// One device store holding one account with the case's source.
    private final class VectorStore {
        let store: SQLiteMailStore
        let accountID: AccountID
        private let url: URL

        convenience init(accountID: AccountID, account: RouteAccount) throws {
            try self.init(accounts: [(accountID, account)])
        }

        /// The accounts in one store, each with its source (routing-v1's), their Nodes distinct.
        init(accounts: [(AccountID, RouteAccount)]) throws {
            accountID = accounts[0].0
            url = SQLiteTestFiles.databaseURL("plainpost-rule-routing-vectors")
            store = try SQLiteMailStore(path: url.path)
            try store.migrate()
            for (index, (accountID, account)) in accounts.enumerated() {
                try add(accountID, account, index: index)
            }
        }

        private func add(_ accountID: AccountID, _ account: RouteAccount, index: Int) throws {
            let direct = try AccountMailSource(
                accountID: accountID, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
            try store.cacheAccountSetup(
                account: Account(
                    id: accountID, displayName: "Vector", email: EmailAddress(index == 0 ? "me@example.com" : "me\(index)@example.com"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com"
                ),
                inbox: Mailbox(
                    id: MailboxID("\(accountID.rawValue)-inbox"), accountID: accountID,
                    name: "Inbox", path: "INBOX", specialUse: "\\Inbox"
                ),
                source: direct
            )
            switch account.source {
            case "direct":
                break
            case "nodeBacked":
                let nodeID = index == 0 ? "a5be1f45-6473-4d29-bc58-18b63f13b1ea" : String(format: "a5be1f45-6473-4d29-bc58-18b63f13b1%02x", index)
                var source = direct.nodeBacked(
                    nodeID: nodeID, logicalMailboxID: String(repeating: ["A", "B", "C", "D"][index % 4], count: 42) + "A",
                    providerIdentity: "me@example.com"
                )
                try store.replaceMailSource(source, expectedGeneration: direct.generation)
                if account.mode == "fallback" {
                    let generation = source.generation
                    source = source.withMode(.fallback)
                    try store.replaceMailSource(source, expectedGeneration: generation)
                } else if account.mode != "node" {
                    throw PlainpostError.validationFailed("unknown mode \(account.mode ?? "nil")")
                }
                try store.seedNodeFeatures(nodeID: nodeID, account.nodeCapabilities)
            case "unknown":
                // Made unreadable once the case's rules and message are in (`makeSourceUnreadable`): the core routes
                // a rule write by its account's source (#76), so it refuses one while the row can't be read.
                break
            default:
                throw PlainpostError.validationFailed("unknown source \(account.source)")
            }
        }

        /// A source row the core can't read (its generation isn't a number): never taken for Direct.
        func makeSourceUnreadable(_ accountID: AccountID? = nil) throws {
            try store.databasePool.write { database in
                try database.execute(
                    sql: "UPDATE core.account_mail_sources SET generation = 'unreadable' WHERE account_id = ?",
                    arguments: [(accountID ?? self.accountID).rawValue]
                )
            }
        }

        deinit {
            let auditLogURL = store.auditLogURL
            FileManager.default.removeSQLiteDatabase(at: url)
            try? FileManager.default.removeItem(at: auditLogURL)
        }

        func route(_ pass: MailRulePass) throws -> RouteExpect {
            switch try XCTUnwrap(store.mailRuleRoutes([accountID], pass: pass)[accountID]) {
            case .device: RouteExpect(route: "device", reason: nil)
            case .node: RouteExpect(route: "node", reason: nil)
            case .none(let reason): RouteExpect(route: "none", reason: reason)
            }
        }

        /// The message as IMAP sync commits new Inbox mail.
        func commit(_ message: MessageSummary) throws -> MessageSummary {
            _ = try store.commitIncomingMessage(
                message,
                metadata: IncomingMessageSearchMetadata(to: message.to, cc: message.cc, bcc: [], attachments: [], messageIdentifiers: []),
                accountID: accountID, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
            )
            return message
        }
    }
}
