import Foundation
import SQLite3
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostCoreBridge
import PlainpostCoreTestSupport
import PlainpostNodeSeeding
import GRDB

final class MailRuleProcessorTests: XCTestCase {
    override func setUp() {
        super.setUp()
        // Rules evaluate in the Go core, as in the apps.
        PlainpostCoreRuntime.startForTesting()
    }

    func testPureNotificationPolicyFindsSuppressionWithoutApplyingRuleActions() throws {
        let fixture = try MailRuleProcessorFixture()
        try fixture.saveRule(
            id: "quiet-travel",
            actions: [.markAsRead, .suppressNotification],
            labelIDs: ["travel"]
        )
        let jobsBefore = try fixture.store.jobs(limit: 100)
        let assignmentsBefore = try fixture.store.labelAssignments(for: fixture.message.id)

        let suppressed = try MailRuleNotificationPolicy.evaluate(
            messageIDs: [fixture.message.id],
            accountID: fixture.account.id,
            store: fixture.store
        )

        XCTAssertEqual(suppressed, [fixture.message.id])
        XCTAssertEqual(try fixture.store.jobs(limit: 100), jobsBefore)
        XCTAssertEqual(
            try fixture.store.labelAssignments(for: fixture.message.id),
            assignmentsBefore
        )
        XCTAssertFalse(try fixture.store.hasMailRuleAction(
            .markAsRead,
            messageID: fixture.message.id
        ))
        XCTAssertFalse(try fixture.store.hasMailRuleAction(
            .suppressNotification,
            messageID: fixture.message.id
        ))
    }

    func testEvaluatorExposesMatchingRuleWithoutRequiringEnumActions() throws {
        let fixture = try MailRuleProcessorFixture()
        let rule = try fixture.rule(id: "travel-rule", labelIDs: ["travel"])

        XCTAssertTrue(try MailRuleEvaluation.installed.matches(
            message: fixture.message,
            accountID: fixture.account.id,
            rule: rule
        ))
    }

    func testNewMailAppliesMultipleLabelsAndKeepsTwoRuleOwnersIndependent() throws {
        let fixture = try MailRuleProcessorFixture()
        try fixture.saveRule(id: "r1", labelIDs: ["travel", "vip"])
        try fixture.saveRule(id: "r2", labelIDs: ["travel"])

        try fixture.applyEveryRuleHere()

        let assignments = try fixture.store.labelAssignments(for: fixture.message.id)
        XCTAssertEqual(
            Set(assignments.filter { $0.labelID == "travel" }.map(\.source)),
            [.rule(ruleID: "r1"), .rule(ruleID: "r2")]
        )
        XCTAssertEqual(
            Set(assignments.filter { $0.labelID == "vip" }.map(\.source)),
            [.rule(ruleID: "r1")]
        )

        try fixture.store.deleteMailRule(id: "r1")

        XCTAssertEqual(
            try fixture.store.labelAssignments(for: fixture.message.id).map(\.source),
            [.rule(ruleID: "r2")]
        )
        XCTAssertEqual(
            try XCTUnwrap(fixture.store.messages.first { $0.id == fixture.message.id }).labels,
            ["Travel"]
        )
        XCTAssertEqual(
            Set(fixture.store.auditEntries.filter {
                $0.action == "mail_rule.label_assignment_removed"
            }.map(\.targetID)),
            [
                "processor-message:travel:rule:r1",
                "processor-message:vip:rule:r1",
            ]
        )
    }

    func testApplyExistingIncludesLabelOnlyRule() throws {
        let fixture = try MailRuleProcessorFixture()
        let rule = try fixture.rule(id: "existing-travel", labelIDs: ["travel"])
        try fixture.store.saveMailRule(rule)

        let preview = try fixture.processor.previewExisting(rule: rule)
        let run = try fixture.processor.applyExisting(rule: try XCTUnwrap(fixture.store.mailRule(id: rule.id)))

        XCTAssertEqual(preview.matches.map(\.messageID), [fixture.message.id])
        XCTAssertEqual(run.messageIDs, [fixture.message.id])
        XCTAssertEqual(run.totalItemCount, 1)
        XCTAssertEqual(run.enqueuedItemCount, 1)
        XCTAssertEqual(run.failedItemCount, 0)
        XCTAssertEqual(
            try fixture.store.labelAssignments(for: fixture.message.id).map(\.source),
            [.rule(ruleID: rule.id)]
        )
    }

    private static let nodeID = "a5be1f45-6473-4d29-bc58-18b63f13b1ea"

    /// Makes the fixture account a Sync Node account, as switching it to a Node does.
    private func moveToNode(_ fixture: MailRuleProcessorFixture) throws {
        let nodeBacked = try fixture.store.mailSource(accountID: fixture.account.id).nodeBacked(
            nodeID: Self.nodeID,
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "me@example.com"
        )
        _ = try fixture.store.replaceMailSource(nodeBacked, expectedGeneration: 0)
        try fixture.setNodeFeatures(Self.nodeID, ["rules.v1"])
    }

    /// A Sync Node account's mail is its Node's to move (D8; #82 in the core): Block's existing mail makes its
    /// matches the run's node items and one `mail_rule_apply.v1` request in the core's outbox, held until the Undo
    /// window ends; nothing moves here, and Undo inside the window withdraws the request before it leaves.
    func testNodeAccountMatchesBecomeOneHeldRequestAndUndoWithdrawsIt() throws {
        let fixture = try MailRuleProcessorFixture()
        try moveToNode(fixture)
        let rule = try fixture.rule(id: "block", actions: [.moveToJunk, .suppressNotification], labelIDs: [])
        try fixture.store.saveMailRule(rule)
        let stored = try XCTUnwrap(fixture.store.mailRule(id: rule.id))

        XCTAssertTrue(try fixture.processor.previewExisting(rule: stored).matches.isEmpty)
        XCTAssertEqual(try fixture.processor.previewExisting(rule: stored, includingNodeAccounts: true).junkCount, 1,
                       "the Node decides Junk folders for its own accounts")
        let deadline = Date().addingTimeInterval(600)
        let run = try fixture.processor.applyExisting(rule: stored, includingNodeAccounts: true, availableAt: deadline)
        XCTAssertEqual(run.messageIDs, [fixture.message.id])
        XCTAssertTrue(try fixture.store.mailboxListMessageIDs(inMailboxPath: "INBOX").contains(fixture.message.id), "nothing is hidden here")
        let request = try XCTUnwrap(fixture.store.coreUserRecordOutbox(kind: MailRuleApplyRecordV1.kind).first)
        XCTAssertEqual(request.recordID, run.id)
        let payload = try XCTUnwrap(request.payload.flatMap { try JSONSerialization.jsonObject(with: $0) as? [String: Any] })
        XCTAssertEqual(payload["kind"] as? String, "mail_rule_apply.v1")
        XCTAssertEqual(payload["runID"] as? String, run.id)
        XCTAssertEqual(payload["ruleID"] as? String, rule.id)

        XCTAssertEqual(try fixture.store.cancelMailRuleRun(runID: run.id), MailRuleRunCancellation(restored: 1, alreadyMoved: 0))
        XCTAssertTrue(try fixture.store.coreUserRecordOutbox(kind: MailRuleApplyRecordV1.kind).isEmpty, "withdrawn: the Node never hears of it")
    }

    /// One request goes to one Node: matches on accounts of two different Sync Nodes are refused (the core's
    /// `differentNodes`), and nothing is written.
    func testMatchesOnTwoSyncNodesAreRefused() throws {
        let fixture = try MailRuleProcessorFixture()
        try moveToNode(fixture)
        let other = Account(id: AccountID("processor-other"), displayName: "Other", email: EmailAddress("me@other.example"), imapHost: "i", smtpHost: "s")
        try fixture.store.cacheAccounts([fixture.account, other])
        let otherMessage = MessageSummary(
            id: MessageID("processor-other-message"), threadID: nil, from: EmailAddress("sender@example.com"),
            subject: "Hi", preview: "Hi", smartCategory: .travel
        )
        _ = try fixture.store.commitIncomingMessage(
            otherMessage,
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: other.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        let source = try fixture.store.mailSource(accountID: other.id)
        _ = try fixture.store.replaceMailSource(source.nodeBacked(
            nodeID: "0b6e2c6e-5f39-4a43-9a52-3f7b1b2c0001", logicalMailboxID: String(repeating: "B", count: 42) + "A",
            providerIdentity: "me@other.example"
        ), expectedGeneration: source.generation)
        try fixture.setNodeFeatures("0b6e2c6e-5f39-4a43-9a52-3f7b1b2c0001", ["rules.v1"])
        let rule = try MailRule.validated(
            id: "block", name: "block", scope: .allAccounts,
            conditions: [.init(field: .from, operator: .domainIs, value: "example.com")], actions: [.moveToJunk]
        )
        try fixture.store.saveMailRule(rule)
        let stored = try XCTUnwrap(fixture.store.mailRule(id: rule.id))
        XCTAssertEqual(try fixture.processor.previewExisting(rule: stored, includingNodeAccounts: true).nodeAccountIDs,
                       [fixture.account.id, other.id])

        XCTAssertThrowsError(try fixture.processor.applyExisting(
            rule: stored, includingNodeAccounts: true, availableAt: Date().addingTimeInterval(8)
        )) { XCTAssertEqual($0 as? MailRuleRunRefusal, .differentNodes) }
        XCTAssertTrue(try fixture.store.coreUserRecordOutbox(kind: MailRuleApplyRecordV1.kind).isEmpty)
    }

    func testEditingRuleRemovesOnlyThatRulesOwnershipForRemovedLabels() throws {
        let fixture = try MailRuleProcessorFixture()
        try fixture.saveRule(id: "r1", labelIDs: ["travel", "vip"])
        try fixture.saveRule(id: "r2", labelIDs: ["vip"])
        try fixture.applyEveryRuleHere()

        try fixture.saveRule(id: "r1", labelIDs: ["travel"])

        let assignments = try fixture.store.labelAssignments(for: fixture.message.id)
        XCTAssertEqual(
            Set(assignments.filter { $0.labelID == "travel" }.map(\.source)),
            [.rule(ruleID: "r1")]
        )
        XCTAssertEqual(
            Set(assignments.filter { $0.labelID == "vip" }.map(\.source)),
            [.rule(ruleID: "r2")]
        )
        XCTAssertEqual(
            try XCTUnwrap(fixture.store.messages.first { $0.id == fixture.message.id }).labels,
            ["Travel", "VIP"]
        )
        XCTAssertEqual(
            fixture.store.auditEntries.filter {
                $0.action == "mail_rule.label_assignment_removed"
            }.map(\.targetID),
            ["processor-message:vip:rule:r1"]
        )
    }

    func testRuleLabelReplacementSkipsMissingReferenceAndAppliesOtherLabels() throws {
        let fixture = try MailRuleProcessorFixture()

        try fixture.store.replaceRuleLabels(
            ruleID: "stale-rule",
            labelIDs: ["deleted-label", "travel"],
            on: fixture.message.id,
            actor: fixture.actor
        )

        XCTAssertEqual(
            try fixture.store.labelAssignments(for: fixture.message.id).map(\.labelID),
            ["travel"]
        )
    }

    func testRuleEditCleanupRollsBackWhenRemovalAuditFails() throws {
        let fixture = try MailRuleProcessorFixture()
        try fixture.saveRule(id: "r1", labelIDs: ["travel"])
        try fixture.applyEveryRuleHere()
        try fixture.failAudit(action: "mail_rule.label_assignment_removed")

        XCTAssertThrowsError(try fixture.saveRule(
            id: "r1",
            actions: [.markAsRead],
            labelIDs: []
        ))

        XCTAssertEqual(try fixture.store.mailRule(id: "r1")?.labelIDs, ["travel"])
        XCTAssertEqual(
            try fixture.store.labelAssignments(for: fixture.message.id).map(\.source),
            [.rule(ruleID: "r1")]
        )
    }

    func testRuleDeletionCleanupRollsBackWhenRemovalAuditFails() throws {
        let fixture = try MailRuleProcessorFixture()
        try fixture.saveRule(id: "r1", labelIDs: ["travel"])
        try fixture.applyEveryRuleHere()
        try fixture.failAudit(action: "mail_rule.label_assignment_removed")

        XCTAssertThrowsError(try fixture.store.deleteMailRule(id: "r1"))

        XCTAssertNotNil(try fixture.store.mailRule(id: "r1"))
        XCTAssertEqual(
            try fixture.store.labelAssignments(for: fixture.message.id).map(\.source),
            [.rule(ruleID: "r1")]
        )
    }

    /// The mail core didn't start (no evaluator) or fails: the Mac's awaiting-rules alerts read as if no rule
    /// matched (nothing silenced), and rules are paused. Alerts never go down with the core. (The new-mail pass
    /// itself is the core's, CR-9: Services/PlainpostGo core/engine/device.)
    func testWithoutAWorkingCoreNewMailIsNotSuppressedAndRulesArePaused() throws {
        for evaluator in [nil, FailingRuleEvaluator()] as [(any MailRuleEvaluating)?] {
            let fixture = try MailRuleProcessorFixture()
            try fixture.saveRule(
                id: "quiet-travel",
                actions: [.markAsRead, .suppressNotification, .skipInbox],
                labelIDs: ["travel"]
            )
            MailRuleEvaluation.resetForTesting()
            defer { PlainpostCoreRuntime.startForTesting() }
            let label = evaluator == nil ? "no core" : "a failing core"

            XCTAssertEqual(try MailRuleNotificationPolicy.evaluate(
                messageIDs: [fixture.message.id], accountID: fixture.account.id, store: fixture.store,
                evaluator: evaluator ?? MailRuleEvaluation.installed
            ), [], label)
            XCTAssertTrue(MailRuleEvaluation.availability.isPaused, label)

            // Once the core answers, the same rule suppresses again.
            PlainpostCoreRuntime.startForTesting()
            XCTAssertEqual(try MailRuleNotificationPolicy.evaluate(
                messageIDs: [fixture.message.id], accountID: fixture.account.id, store: fixture.store
            ), [fixture.message.id], label)
            XCTAssertEqual(MailRuleEvaluation.availability, .available, label)
        }
    }

    func testPreviewCountsJunkMovesOnlyForInboxMailOfAccountsWithAJunkFolder() throws {
        let fixture = try MailRuleProcessorFixture()
        let rule = try fixture.rule(id: "block", actions: [.moveToJunk, .suppressNotification], labelIDs: [])

        XCTAssertTrue(try fixture.processor.previewExisting(rule: rule).matches.isEmpty, "no Junk folder yet")

        try fixture.store.cacheMailboxes([
            Mailbox(id: MailboxID("p-junk"), accountID: fixture.account.id, name: "Junk", path: "Junk", specialUse: "\\Junk"),
        ])
        let preview = try fixture.processor.previewExisting(rule: rule)
        XCTAssertEqual(preview.junkCount, 1)
        XCTAssertEqual(preview.countsByAccount[fixture.account.id]?.junkCount, 1)
        XCTAssertEqual(preview.matches.first?.actions, [.moveToJunk])
    }

    /// A Node account in fallback whose Node's capabilities weren't read yet: the core leaves its existing mail
    /// alone (the Node may run the rules), so nothing is previewed here.
    func testANodeAccountInFallbackIsLeftToItsNode() throws {
        let fixture = try MailRuleProcessorFixture()
        // The fixture's account has no source row, so it is Direct at generation 0.
        let nodeBacked = try fixture.store.mailSource(accountID: fixture.account.id).nodeBacked(
            nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "me@example.com"
        )
        try fixture.store.replaceMailSource(nodeBacked, expectedGeneration: 0)
        try fixture.store.replaceMailSource(nodeBacked.withMode(.fallback), expectedGeneration: nodeBacked.generation)

        let rule = try fixture.rule(id: "existing", actions: [.markAsRead], labelIDs: [])
        XCTAssertTrue(try MailRuleProcessor(store: fixture.store).previewExisting(rule: rule).matches.isEmpty)
        XCTAssertTrue(try MailRuleProcessor(store: fixture.store).previewExisting(rule: rule, includingNodeAccounts: true).matches.isEmpty)
        XCTAssertEqual(try fixture.store.mailRuleRoutes([fixture.account.id], pass: .existingMail)[fixture.account.id],
                       .none(reason: "connecting"))
    }

    // MARK: An older Sync Node (no rules.v1)

    private func olderNodeFixture(features: [String]?, mode: NodeBackedMode = .fallback) throws -> MailRuleProcessorFixture {
        let fixture = try MailRuleProcessorFixture()
        try fixture.store.cacheMailboxes([
            Mailbox(id: MailboxID("o-inbox"), accountID: fixture.account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            Mailbox(id: MailboxID("o-junk"), accountID: fixture.account.id, name: "Junk", path: "Junk", specialUse: "\\Junk"),
        ])
        let nodeBacked = try fixture.store.mailSource(accountID: fixture.account.id).nodeBacked(
            nodeID: Self.nodeID, logicalMailboxID: String(repeating: "A", count: 43), providerIdentity: "me@example.com"
        )
        try fixture.store.replaceMailSource(nodeBacked, expectedGeneration: 0)
        if mode == .fallback {
            try fixture.store.replaceMailSource(nodeBacked.withMode(.fallback), expectedGeneration: nodeBacked.generation)
        }
        try fixture.setNodeFeatures(Self.nodeID, features)
        return fixture
    }

    /// Block's "existing mail" on an older Node's account (no rules.v1): the Node can't take the request and the
    /// device doesn't move a Node account's mail, so the core leaves it out (CR-9; before, the Mac moved it here).
    /// Its new mail in fallback gets the rules on the device: the core's sync pass (mail-rules-v1 routing-v1).
    func testAnOlderNodesExistingMailIsLeftOut() throws {
        for mode in [NodeBackedMode.node, .fallback] {
            let fixture = try olderNodeFixture(features: ["templates.v1"], mode: mode)
            let rule = try fixture.rule(id: "block", actions: [.moveToJunk], labelIDs: [])

            let preview = try fixture.processor.previewExisting(rule: rule, includingNodeAccounts: true)
            XCTAssertTrue(preview.matches.isEmpty, "\(mode)")
            XCTAssertEqual(preview.nodeAccountIDs, [], "\(mode)")
            XCTAssertEqual(try fixture.store.mailRuleRoutes([fixture.account.id], pass: .existingMail)[fixture.account.id],
                           .none(reason: "nodeLacksFeature"), "\(mode)")
            XCTAssertEqual(try fixture.store.mailRuleRoutes([fixture.account.id], pass: .newMail)[fixture.account.id],
                           mode == .fallback ? .device : .none(reason: "nodeLacksFeature"), "\(mode)")
        }
    }

    /// A Node that runs rules (rules.v1) takes its account's existing mail, in fallback too.
    func testANodeWithRulesTakesItsAccountsExistingMail() throws {
        let fixture = try olderNodeFixture(features: ["rules.v1", "templates.v1"])
        let rule = try fixture.rule(id: "block", actions: [.moveToJunk], labelIDs: [])
        XCTAssertTrue(try fixture.processor.previewExisting(rule: rule).matches.isEmpty, "Apply to Existing: Direct only")
        let preview = try fixture.processor.previewExisting(rule: rule, includingNodeAccounts: true)
        XCTAssertEqual(preview.nodeAccountIDs, [fixture.account.id])
        XCTAssertEqual(preview.junkCount, 1)
        XCTAssertEqual(try fixture.store.mailRuleRoutes([fixture.account.id], pass: .newMail)[fixture.account.id],
                       .node(nodeID: Self.nodeID))
    }

    /// New mail keeps its thread headers, so the device's thread rule (Mute) catches a reply from
    /// someone new that names the root only in In-Reply-To, and one that carries it in References.
    func testRepliesKeepTheirThreadHeadersForMute() throws {
        let fixture = try MailRuleProcessorFixture()
        try fixture.store.cacheMailboxes([
            Mailbox(id: MailboxID("d-archive"), accountID: fixture.account.id, name: "Archive", path: "Archive", specialUse: "\\Archive"),
        ])
        try fixture.store.saveMailRule(TestMailRules.mute(
            .thread(rootMessageID: "<root@x.com>", subject: "Plans", accountID: fixture.account.id), now: Date()
        ))
        // As the core's sync stores them (it parses the headers): In-Reply-To only, References only.
        let threadHeaders: [(inReplyTo: String?, references: [String])] = [
            ("<Root@x.com>", []), (nil, ["<root@x.com>", "<r1@z.com>"]),
        ]
        var ids: [MessageID] = []
        for (index, thread) in threadHeaders.enumerated() {
            let message = try fixture.commitMessage(
                id: "imap-reply-\(index)", uid: 10 + index,
                rfcMessageID: "<reply\(index)@y.com>", inReplyTo: thread.inReplyTo, references: thread.references
            )
            let stored = try XCTUnwrap(fixture.store.messageSummaries(ids: [message.id]).first)
            XCTAssertEqual(stored.inReplyTo, thread.inReplyTo)
            XCTAssertEqual(stored.references, thread.references)
            ids.append(message.id)
        }

        let mute = try XCTUnwrap(fixture.store.mailRules(effectiveFor: fixture.account.id).first)
        let preview = try fixture.processor.previewExisting(rule: mute)
        XCTAssertEqual(Set(preview.matches.map(\.messageID)), Set(ids))
        for match in preview.matches {
            XCTAssertEqual(match.actions, [.skipInbox], "muted mail is not marked read; existing mail raises no alert")
        }
        XCTAssertEqual(try MailRuleNotificationPolicy.evaluate(
            messageIDs: ids, accountID: fixture.account.id, store: fixture.store
        ), Set(ids))
    }

}

private final class MailRuleProcessorFixture {
    let store: SQLiteMailStore
    let account = Account(
        id: AccountID("processor-account"),
        displayName: "Processor",
        email: EmailAddress("me@example.com"),
        imapHost: "imap.example.com",
        smtpHost: "smtp.example.com"
    )
    let message = MessageSummary(
        id: MessageID("processor-message"),
        threadID: nil,
        from: EmailAddress("sender@example.com"),
        subject: "Travel plans",
        preview: "Flights and hotel",
        smartCategory: .travel
    )
    let actor = Actor(
        id: "mail-rule-test",
        kind: .system,
        displayName: "Mail Rule Test",
        permissions: .guiUser
    )
    var processor: MailRuleProcessor { MailRuleProcessor(store: store) }

    private let url: URL

    init() throws {
        url = SQLiteTestFiles.databaseURL("plainpost-mail-rule-processor")
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([account])
        try store.saveMailLabel(try label(id: "travel", title: "Travel"))
        try store.saveMailLabel(try label(id: "vip", title: "VIP"))
        _ = try store.commitIncomingMessage(
            message,
            metadata: IncomingMessageSearchMetadata(
                to: [],
                cc: [],
                bcc: [],
                attachments: [],
                messageIdentifiers: []
            ),
            accountID: account.id,
            mailboxPath: "INBOX",
            uidValidity: 1,
            uid: 1,
            notificationEligible: false
        )
    }

    deinit {
        let auditLogURL = store.auditLogURL
        FileManager.default.removeSQLiteDatabase(at: url)
        try? FileManager.default.removeItem(at: auditLogURL)
    }

    /// Another Inbox message of the account, committed as IMAP sync commits new mail, with
    /// its thread headers.
    @discardableResult
    func commitMessage(
        id: String, uid: Int, rfcMessageID: String?, inReplyTo: String? = nil, references: [String] = []
    ) throws -> MessageSummary {
        let message = MessageSummary(
            id: MessageID(id), threadID: nil, from: EmailAddress("new@y.com"), subject: "Re: Plans",
            preview: "", smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX",
            isDeleted: false, body: "", rfcMessageID: rfcMessageID, inReplyTo: inReplyTo, references: references
        )
        _ = try store.commitIncomingMessage(
            message,
            metadata: IncomingMessageSearchMetadata(
                to: [], cc: [], bcc: [], attachments: [],
                messageIdentifiers: [rfcMessageID, inReplyTo].compactMap { $0 } + references
            ),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: uid, notificationEligible: false
        )
        return message
    }

    func saveRule(
        id: String,
        actions: Set<MailRuleAction> = [],
        labelIDs: [String]
    ) throws {
        try store.saveMailRule(try rule(id: id, actions: actions, labelIDs: labelIDs))
    }

    func rule(
        id: String,
        actions: Set<MailRuleAction> = [],
        labelIDs: [String]
    ) throws -> MailRule {
        try MailRule.validated(
            id: id,
            name: id,
            scope: .account(account.id),
            conditions: [.init(field: .from, operator: .domainIs, value: "example.com")],
            actions: actions,
            labelIDs: labelIDs
        )
    }

    /// Runs every saved rule of the account over its existing mail here (preview, then apply), as the rules'
    /// labels land on new mail in the core's sync pass.
    func applyEveryRuleHere() throws {
        for rule in try store.mailRules(effectiveFor: account.id) {
            _ = try processor.applyExisting(rule: rule)
        }
    }

    /// The core read `nodeID`'s capabilities as `features` (nil: never read): the input of its rule routes.
    func setNodeFeatures(_ nodeID: String, _ features: [String]?) throws {
        try store.seedNodeFeatures(nodeID: nodeID, features)
    }

    func failAudit(action: String) throws {
        let escapedAction = action.replacingOccurrences(of: "'", with: "''")
        try executeSQL(
            """
            CREATE TRIGGER fail_selected_rule_audit
            BEFORE INSERT ON audit_entries
            WHEN NEW.action = '\(escapedAction)'
            BEGIN
                SELECT RAISE(FAIL, 'forced rule audit failure');
            END;
            """
        )
    }

    /// The message left the Inbox here, as a Node's move shows once this device syncs.
    func leaveTheInbox(_ messageID: MessageID) throws {
        try executeSQL("DELETE FROM mailbox_messages WHERE message_id = '\(messageID.rawValue)'")
    }

    /// Runs on the store's writer, its triggers TEMP: on the split store (P4-f0) a trigger may sit on a core
    /// table or reach one only as a TEMP trigger, and the code under test writes through that connection.
    private func executeSQL(_ sql: String) throws {
        let temporary = sql.replacingOccurrences(of: "CREATE TRIGGER", with: "CREATE TEMP TRIGGER")
        do {
            try store.databasePool.write { try $0.execute(sql: temporary) }
        } catch {
            throw PlainpostError.validationFailed("The test failure trigger could not be installed.")
        }
    }

    private func label(id: String, title: String) throws -> MailLabelDefinition {
        try MailLabelDefinition.validated(
            id: id,
            title: title,
            description: "",
            isSmartInboxEnabled: false,
            scope: .allAccounts
        )
    }
}
