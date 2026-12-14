import Foundation
import GRDB
import PlainpostCore
import PlainpostCoreBridge
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostSecrets
import XCTest
import PlainpostCoreTestSupport
import PlainpostOperations
import PlainpostProtocolTypes

/// P4-f1b: with a `CoreMailStoreWriter` installed (as on the iPhone), `SQLiteMailStore`'s label and rule writes
/// reach the moved tables only through the writer core. Each test opens a real writer core in `Core/` beside the
/// app DB (so the store attaches the core's own file), seeds through the Swift store before the writer is
/// installed, then puts TEMP triggers on the store's writer connection that abort any Swift write into a
/// moved label or rule table: the core's own connection doesn't see them, so a passing test proves the rows
/// it asserts in the core file were written by the core.
final class CoreMailStoreWriterLabelTests: XCTestCase {
    static let user = Actor(
        id: "label-user", kind: .user, displayName: "User",
        permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: true))

    final class Fixture {
        let root: URL
        let core: PlainpostCore
        let store: SQLiteMailStore
        let account = Account(id: AccountID("acc_labels"), displayName: "W", email: EmailAddress("w@example.com"),
                              imapHost: "h", imapPort: 993, smtpHost: "h", smtpPort: 465)
        var corePath: String { root.appendingPathComponent("Core/core-mail.sqlite").path }

        init(debugHooks: Bool = false, host: CoreSecretHost? = nil) throws {
            root = FileManager.default.temporaryDirectory.appendingPathComponent("cmwl-\(UUID().uuidString.prefix(8))", isDirectory: true)
            let directory = root.appendingPathComponent("Core", isDirectory: true)
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            if let host {
                core = try PlainpostCore(
                    configuration: .init(dataDirectory: directory, role: .writer, debugHooks: debugHooks, allowTestAnchors: true),
                    hostHandler: { request in
                        guard let result = try await host.answer(request) else { throw CancellationError() }
                        return result
                    })
            } else {
                core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
            }
            // It seeds moved tables through the store: a test seeding attach (P4-f3).
            CoreAttachSeedingForTesting.isOn = true
            defer { CoreAttachSeedingForTesting.isOn = false }
            store = try SQLiteMailStore(path: root.appendingPathComponent("p.sqlite").path)
            try store.migrate()
            XCTAssertEqual(store.coreStorePath.map(CoreMailStoreWriters.normalized), CoreMailStoreWriters.normalized(corePath))
            try store.cacheAccounts([account])
        }

        deinit {
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
            try? FileManager.default.removeItem(at: root)
        }

        func addMessage(_ id: String, uid: Int64) throws {
            _ = try store.commitIncomingMessage(
                MessageSummary(id: MessageID(id), threadID: nil, from: EmailAddress("s@example.com"), subject: id,
                               preview: "P", smartCategory: .personal),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: Int(uid), notificationEligible: false)
        }

        /// Installs the writer and, from now on, refuses every Swift write into the moved label and rule tables.
        func switchToCore() throws {
            CoreMailStoreWriter.install(on: core)
            XCTAssertNotNil(store.coreMailWriter)
            let guarded = ["mail_labels", "message_label_assignments", "message_label_exclusions", "messages",
                           "message_seen_intents", "mail_rule_message_actions", "mail_rule_run_items"]
            try store.databasePool.write { database in
                for table in guarded {
                    for op in ["INSERT", "UPDATE", "DELETE"] {
                        try database.execute(sql: """
                            CREATE TEMP TRIGGER guard_\(table)_\(op.lowercased()) BEFORE \(op) ON core.\(table)
                            BEGIN SELECT RAISE(ABORT, 'Swift wrote \(table)'); END
                            """)
                    }
                }
            }
        }

        func coreRows(_ sql: String, _ arguments: StatementArguments = []) throws -> [Row] {
            var configuration = Configuration()
            configuration.readonly = true
            return try DatabaseQueue(path: corePath, configuration: configuration).read { try Row.fetchAll($0, sql: sql, arguments: arguments) }
        }

        func labelsJSON(_ id: String) throws -> String? {
            try coreRows("SELECT labels_json FROM messages WHERE id = ?", [id]).first?["labels_json"]
        }

        func label(_ id: String, _ title: String, smart: Bool = false) throws -> MailLabelDefinition {
            try MailLabelDefinition.validated(id: id, title: title, description: "About \(title)", isSmartInboxEnabled: smart,
                                              scope: .allAccounts, createdAt: Date(timeIntervalSince1970: 100),
                                              updatedAt: Date(timeIntervalSince1970: 100))
        }
    }

    func testLabelSettingsWriteThroughTheCore() throws {
        let f = try Fixture()
        try f.addMessage("m1", uid: 1)
        try f.switchToCore()
        XCTAssertThrowsError(try f.store.databasePool.write { try $0.execute(sql: "UPDATE mail_labels SET title = title") },
                             "the guard refuses a Swift write")

        let start = Date()
        try f.store.saveMailLabel(try f.label("travel", "Travel", smart: true))
        try f.store.establishUserLabel(labelID: "travel", on: MessageID("m1"), actor: Self.user)
        XCTAssertLessThan(Date().timeIntervalSince(start), 2, "a core call waited on the store's write lock")
        XCTAssertEqual(try f.labelsJSON("m1"), #"["Travel"]"#)
        XCTAssertEqual(try f.coreRows("SELECT synced FROM mail_labels WHERE id = 'travel'").first?["synced"], 1)

        // Rename rebuilds the message's labels.
        try f.store.saveMailLabel(try f.label("travel", "Trips", smart: true))
        XCTAssertEqual(try f.labelsJSON("m1"), #"["Trips"]"#)
        XCTAssertEqual(try f.store.mailLabel(id: "travel")?.title, "Trips")

        try f.store.setMailLabelAutoDone(id: "travel", isEnabled: true)
        XCTAssertEqual(try f.coreRows("SELECT auto_done FROM mail_labels WHERE id = 'travel'").first?["auto_done"], 1)
        try f.store.setMailLabelSmartInboxEnabled(id: "travel", isEnabled: false)
        let row = try XCTUnwrap(f.coreRows("SELECT smart_inbox_enabled, auto_done FROM mail_labels WHERE id = 'travel'").first)
        XCTAssertEqual(row["smart_inbox_enabled"], 0)
        XCTAssertEqual(row["auto_done"], 0, "Auto Done needs the Smart Inbox pass")
        // The app DB's halves stay Swift's: the record outbox and the audit.
        XCTAssertEqual(try f.store.databasePool.read {
            try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM user_record_outbox WHERE record_id = 'travel'")
        }, 1)

        try f.store.removeUserOrSmartInboxLabel(labelID: "travel", from: MessageID("m1"), actor: Self.user)
        XCTAssertEqual(try f.labelsJSON("m1"), "[]")
    }

    func testDeletingALabelClearsItsRulesAndMessages() throws {
        let f = try Fixture()
        try f.addMessage("m1", uid: 1)
        try f.store.saveMailLabel(try f.label("travel", "Travel"))
        let rule = try MailRule.validated(
            id: "rule-travel", name: "Travel", scope: .allAccounts,
            conditions: [MailRuleCondition(field: .from, operator: .emailIs, value: "s@example.com")],
            actions: [], labelIDs: ["travel"])
        try f.switchToCore()
        // The rules are the core's definitions (P6-u3): saved through the writer.
        try f.store.saveMailRule(rule)

        try f.store.replaceRuleLabels(ruleID: rule.id, labelIDs: ["travel", "unknown"], on: MessageID("m1"), actor: Self.user)
        XCTAssertEqual(try f.labelsJSON("m1"), #"["Travel"]"#)
        XCTAssertEqual(try f.store.labelAssignments(for: MessageID("m1")).map(\.source), [.rule(ruleID: rule.id)])

        try f.store.deleteMailLabel(id: "travel")
        XCTAssertNil(try f.store.mailLabel(id: "travel"))
        XCTAssertEqual(try f.labelsJSON("m1"), "[]")
        XCTAssertEqual(try f.coreRows("SELECT COUNT(*) AS n FROM message_label_assignments").first?["n"], 0)
        // The rule loses the label in the core, and with nothing left to do it is disabled (queued for the Node).
        let stored = try XCTUnwrap(f.store.mailRulesNamingEveryLabel().first { $0.id == rule.id })
        XCTAssertEqual(stored.labelIDs, [])
        XCTAssertFalse(stored.isEnabled, "a rule left with nothing to do is disabled")
        XCTAssertEqual(try f.coreRows("SELECT record_id FROM core_user_record_outbox WHERE kind = 'mail_rule.v1'").map { $0["record_id"] as String }, [rule.id])
        XCTAssertEqual(try f.coreRows("SELECT ids FROM core_changes WHERE kind = 'labelDeleted'").map { $0["ids"] as String }, [#"["travel"]"#])
    }

    func testRuleEditsDropTheirLabelsInTheCore() throws {
        let f = try Fixture()
        try f.addMessage("m1", uid: 1)
        try f.store.saveMailLabel(try f.label("a", "Alpha"))
        try f.store.saveMailLabel(try f.label("b", "Beta"))
        var rule = try MailRule.validated(
            id: "rule-ab", name: "AB", scope: .allAccounts,
            conditions: [MailRuleCondition(field: .from, operator: .emailIs, value: "s@example.com")],
            actions: [], labelIDs: ["a", "b"])
        try f.switchToCore()
        try f.store.saveMailRule(rule)

        try f.store.replaceRuleLabels(ruleID: rule.id, labelIDs: ["a", "b"], on: MessageID("m1"), actor: Self.user)
        XCTAssertEqual(try f.labelsJSON("m1"), #"["Alpha","Beta"]"#)
        rule.labelIDs = ["a"]
        try f.store.saveMailRule(rule)
        XCTAssertEqual(try f.labelsJSON("m1"), #"["Alpha"]"#)
        try f.store.deleteMailRule(id: rule.id)
        XCTAssertEqual(try f.labelsJSON("m1"), "[]")
        XCTAssertTrue(try f.store.labelAssignments(for: MessageID("m1")).isEmpty)
    }

    func testPulledLabelMergesTheLocalOneInTheCore() throws {
        let f = try Fixture()
        try f.addMessage("m1", uid: 1)
        try f.store.saveMailLabel(try f.label("local", "Travel"))
        try f.store.establishUserLabel(labelID: "local", on: MessageID("m1"), actor: Self.user)
        try f.switchToCore()

        let remote = try f.label("remote", "travel")
        XCTAssertTrue(try f.store.applyRemoteUserRecords(kind: MailLabelRecordV1.kind, [
            UserRecordRemote(recordID: "remote", revision: 1, payload: try MailLabelRecordV1.encode(remote), deleted: false),
        ]))
        XCTAssertEqual(try f.coreRows("SELECT id FROM mail_labels WHERE id NOT LIKE 'builtin.%' ORDER BY id").map { $0["id"] as String }, ["remote"])
        XCTAssertEqual(try f.store.labelAssignments(for: MessageID("m1")).map(\.labelID), ["remote"])
        XCTAssertEqual(try f.labelsJSON("m1"), #"["travel"]"#)

        // A tombstone deletes it.
        XCTAssertTrue(try f.store.applyRemoteUserRecords(kind: MailLabelRecordV1.kind, [
            UserRecordRemote(recordID: "remote", revision: 2, payload: nil, deleted: true),
        ]))
        XCTAssertTrue(try f.coreRows("SELECT id FROM mail_labels WHERE id NOT LIKE 'builtin.%'").isEmpty)
        XCTAssertEqual(try f.labelsJSON("m1"), "[]")
    }

    /// The merge moves the local label's assignments, rule labels and split to the pulled ID, and the merged-away
    /// label (never on the Node) queues nothing (moved from InboxSplitRecordSyncTests by P5-r3: it runs through the
    /// writer core, as production does).
    func testSameTitleLabelMergesIntoPulledID() throws {
        let f = try Fixture()
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        try f.addMessage("m1", uid: 1)
        try f.store.saveMailLabel(try f.label("local-work", "Work", smart: true))
        try f.store.addUserLabel(labelID: "local-work", to: MessageID("m1"), actor: Self.user)
        try f.switchToCore()
        // The rules and splits are the core's definitions (P6-u3): saved through the writer.
        try f.store.saveMailRule(try MailRule.validated(
            id: "rule", name: "Label work", scope: .allAccounts,
            conditions: [.init(field: .from, operator: .emailIs, value: "boss@x.com")], actions: [], labelIDs: ["local-work"]
        ))
        try f.store.applyInboxSplitChoices(InboxSplitCatalog.defaultChoices.union([InboxSplitID("label.local-work")]), now: now)

        let pulled = try f.label("node-work", "work", smart: true)
        XCTAssertTrue(try f.store.applyRemoteUserRecords(kind: MailLabelRecordV1.kind, [
            UserRecordRemote(recordID: "node-work", revision: 1, payload: try MailLabelRecordV1.encode(pulled), deleted: false),
        ]))
        // This fixture keeps the built-in labels (never on the Node, so the first upload sends them).
        XCTAssertEqual(try f.store.prepareUserRecordInitialUpload(kind: MailLabelRecordV1.kind).map(\.recordID)
            .filter { !$0.hasPrefix("builtin.") }, [])

        XCTAssertEqual(try f.store.mailLabels(effectiveFor: nil).map(\.id).filter { !$0.hasPrefix("builtin.") }, ["node-work"])
        XCTAssertEqual(try f.store.labelAssignments(for: MessageID("m1")).map(\.labelID), ["node-work"])
        XCTAssertEqual(try f.store.mailRules(effectiveFor: nil).first?.labelIDs, ["node-work"])
        let splitIDs = try f.store.inboxSplits().map(\.id.rawValue)
        XCTAssertTrue(splitIDs.contains("label.node-work"))
        XCTAssertFalse(splitIDs.contains("label.local-work"))
        XCTAssertEqual(try f.store.userRecordPendingChanges(kind: MailLabelRecordV1.kind).map(\.recordID)
            .filter { !$0.hasPrefix("builtin.") }, [], "the merged-away label was never on the Node")
    }

    /// Filter splits and sender overrides that named the merged-away label follow it (moved from
    /// InboxSplitRecordSyncTests by P5-r3).
    func testMergeRewritesLabelFiltersAndOverrides() throws {
        let f = try Fixture()
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        try f.store.saveMailLabel(try f.label("local-work", "Work", smart: true))
        try f.store.acknowledgeUserRecordChanges(
            kind: MailLabelRecordV1.kind, operationIDs: try f.store.userRecordPendingChanges(kind: MailLabelRecordV1.kind).map(\.operationID)
        )
        try f.switchToCore()
        // The splits and overrides are the core's definitions (P6-u3): saved through the writer.
        try f.store.applyInboxSplitChoices(InboxSplitCatalog.defaultChoices.union([InboxSplitID("label.local-work")]), now: now)
        try f.store.saveInboxSplit(InboxSplit(
            id: InboxSplitID("f_work"), title: "Work from Anna",
            source: .filter([.init(field: .label, value: "local-work"), .init(field: .sender, value: "anna@x.com")]),
            position: 9, alsoShowInImportant: false, updatedAt: now
        ))
        try f.store.setSenderSplitOverride(address: "boss@x.com", target: .split(InboxSplitID("label.local-work")), now: now)

        try f.store.applyRemoteUserRecords(kind: MailLabelRecordV1.kind, [
            UserRecordRemote(recordID: "node-work", revision: 1,
                             payload: try MailLabelRecordV1.encode(try f.label("node-work", "Work", smart: true)), deleted: false),
        ])

        let filter = try XCTUnwrap(try f.store.inboxSplits().first { $0.id.rawValue == "f_work" })
        XCTAssertEqual(filter.source, .filter([.init(field: .label, value: "node-work"), .init(field: .sender, value: "anna@x.com")]))
        XCTAssertEqual(try f.store.senderSplitOverride(address: "boss@x.com")?.target, .split(InboxSplitID("label.node-work")))
        // The rewrites went through the core's DefinitionWrite: each record's waiting change for the Node is the
        // rewritten one.
        let splitChange = try XCTUnwrap(f.store.coreUserRecordOutbox(kind: InboxSplitRecordV1.kind).first { $0.recordID == "f_work" })
        XCTAssertEqual(try InboxSplitRecordV1.decode(XCTUnwrap(splitChange.payload)).source,
                       .filter([.init(field: .label, value: "node-work"), .init(field: .sender, value: "anna@x.com")]))
        let overrideChanges = try f.store.coreUserRecordOutbox(kind: SenderSplitRecordV1.kind)
        XCTAssertEqual(overrideChanges.map(\.recordID), [SenderSplitOverride.recordID(address: "boss@x.com")])
        XCTAssertEqual(try SenderSplitRecordV1.decode(XCTUnwrap(overrideChanges.first?.payload)).target, .split(InboxSplitID("label.node-work")))
        XCTAssertNotNil(try f.store.coreUserRecordOutbox(kind: InboxSplitRecordV1.kind).first { $0.recordID == "label.node-work" })
    }

    func testAPulledLabelThatClashesIsParkedAndWritesNothing() throws {
        let f = try Fixture()
        // A Node label already here takes the title: the pulled one can't merge it and is parked.
        try f.store.saveMailLabel(try f.label("node-a", "Travel"))
        try f.switchToCore()
        _ = try f.store.applyRemoteUserRecords(kind: MailLabelRecordV1.kind, [
            UserRecordRemote(recordID: "node-a", revision: 1, payload: try MailLabelRecordV1.encode(try f.label("node-a", "Travel")), deleted: false),
        ])
        XCTAssertFalse(try f.store.applyRemoteUserRecords(kind: MailLabelRecordV1.kind, [
            UserRecordRemote(recordID: "node-b", revision: 1, payload: try MailLabelRecordV1.encode(try f.label("node-b", "travel")), deleted: false),
        ]))
        XCTAssertEqual(try f.coreRows("SELECT id FROM mail_labels WHERE id NOT LIKE 'builtin.%' ORDER BY id").map { $0["id"] as String }, ["node-a"])
    }

    /// Apply to Existing runs in the core (#82): the run, its item, the held job and Undo are the core's, through
    /// the installed writer (the Mac app's path to the service as much as the iPhone's own core).
    func testAnExistingMailRunRecordsItsItemsAndUndoInTheCore() throws {
        let f = try Fixture()
        try f.addMessage("m1", uid: 1)
        try f.switchToCore()
        let rule = try MailRule.validated(
            id: "rule-1", name: "Tidy", scope: .account(f.account.id),
            conditions: [.init(field: .from, operator: .emailIs, value: "s@example.com")], actions: [.skipInbox]
        )
        try f.store.saveMailRule(rule)
        let stored = try XCTUnwrap(f.store.mailRule(id: rule.id))

        var run = try f.store.applyMailRuleToExisting(stored, nodeAccounts: false, availableAt: Date().addingTimeInterval(3600))
        XCTAssertEqual(run.messageIDs, [MessageID("m1")])
        XCTAssertEqual(run.totalItemCount, 1)
        XCTAssertEqual(run.enqueuedItemCount, 1)
        XCTAssertEqual(try f.coreRows("SELECT state FROM mail_rule_run_items WHERE run_id = ?", [run.id]).map { $0["state"] as String }, ["enqueued"])
        let jobIDs = try f.coreRows("SELECT id FROM core_mutations WHERE kind = 'ruleMove'").map { $0["id"] as String }
        XCTAssertEqual(jobIDs.count, 1)
        XCTAssertTrue(try f.store.hasActiveMailRuleHold(.skipInbox, messageID: MessageID("m1")))
        XCTAssertEqual(try f.store.databasePool.read {
            try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM durable_jobs WHERE kind IN ('mailbox-archive', 'mailbox-flag')")
        }, 0, "no Swift write-back job beside the core")
        XCTAssertEqual(try f.store.applyMailRuleToExisting(stored, nodeAccounts: false).id, run.id, "the same revision's run")
        XCTAssertEqual(try f.store.mailRuleRun(id: run.id), run)

        let cancellation = try f.store.cancelMailRuleRun(runID: run.id)
        XCTAssertEqual(cancellation, MailRuleRunCancellation(restored: 1, alreadyMoved: 0))
        XCTAssertFalse(try f.store.hasActiveMailRuleHold(.skipInbox, messageID: MessageID("m1")))
        XCTAssertEqual(try f.coreRows("SELECT state FROM core_mutations WHERE id = ?", [jobIDs[0]]).first?["state"], "cancelled")
        run = try f.store.mailRuleRun(id: run.id)
        XCTAssertEqual(run.failedItemCount, 0, "a cancelled item counts as neither")
        XCTAssertThrowsError(try f.store.mailRuleRun(id: "rule_run_unknown")) {
            guard case PlainpostError.notFound = $0 else { return XCTFail("\($0)") }
        }

        // Another device's edit: the rule shown here is refused, and nothing is written.
        var edited = stored
        edited.name = "Tidy up"
        XCTAssertThrowsError(try f.store.applyMailRuleToExisting(edited, nodeAccounts: false)) {
            XCTAssertEqual($0 as? MailRuleRunRefusal, .ruleChanged)
        }
    }

    /// Block / Apply to existing mail end to end: the store records the held rows in the core and the core's
    /// journal, already running, carries them out on the server without a sync pass; a later pass queues
    /// nothing more.
    func testRecordedRuleActionsRunOnTheCoresJournal() async throws {
        let vault = InMemoryCredentialVault()
        let email = "rules@example.test"
        let f = try Fixture(debugHooks: true, host: CoreSecretHost(vault: vault))
        guard case .debugIMAPFixtureStarted(let fixture) = try f.core.call(.debugStartIMAPFixture(.init(
            username: email, password: "pw", messageCount: 2))) else { return XCTFail("no IMAP fixture") }
        let account = Account(id: AccountID("acc_rules_example_test"), displayName: "Rules", email: EmailAddress(email),
                              imapHost: fixture.host, imapPort: UInt16(fixture.port), smtpHost: fixture.host, smtpPort: fixture.smtpPort ?? 465)
        try f.store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_\(account.id.rawValue)_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        try await vault.store(Data("pw".utf8), for: CredentialRecordKey(rawValue: "account:\(account.id.rawValue):imap-password"))
        try await vault.store(Data("pw".utf8), for: CredentialRecordKey(rawValue: "account:\(account.id.rawValue):smtp-password"))
        try f.core.registerAccount(.init(
            accountID: account.id.rawValue, email: email, username: email,
            servers: .init(imap: .init(host: fixture.host, port: fixture.port, security: .ssl),
                           smtp: .init(host: fixture.host, port: fixture.port, security: .implicitTLS)),
            authKind: .password,
            secretRefs: .init(imapPassword: PlainpostCore.secretRef(account.id, .imapPassword),
                              smtpPassword: PlainpostCore.secretRef(account.id, .smtpPassword))))
        _ = try await f.core.submit(.syncNow(.init(accountID: account.id.rawValue)))
        let ids = try f.coreRows("SELECT id FROM messages WHERE account_id = ? ORDER BY id", [account.id.rawValue]).map { $0["id"] as String }
        XCTAssertEqual(ids.count, 2)
        try f.switchToCore()

        let records = try f.store.enqueueMailRuleActions(
            messageID: MessageID(ids[0]), accountID: account.id, actions: [.markAsRead], sourceRuleIDs: ["block-1"])
        XCTAssertEqual(records.map(\.action), [.markAsRead])
        let jobID = try XCTUnwrap(records.first?.durableJobIDs.first)
        XCTAssertEqual(try f.coreRows("SELECT is_seen FROM messages WHERE id = ?", [ids[0]]).first?["is_seen"], 1)
        // No sync pass: the journal the command woke stores \Seen on the server.
        let deadline = Date().addingTimeInterval(10)
        while try f.coreRows("SELECT state FROM core_mutations WHERE id = ?", [jobID]).first?["state"] != "completed", Date() < deadline {
            try await Task.sleep(nanoseconds: 50_000_000)
        }
        XCTAssertEqual(try f.coreRows("SELECT state FROM core_mutations WHERE id = ?", [jobID]).first?["state"], "completed")
        // A pass afterwards sees \Seen on the server and queues nothing more.
        _ = try await f.core.submit(.syncNow(.init(accountID: account.id.rawValue)))
        XCTAssertEqual(try f.coreRows("SELECT COUNT(*) AS n FROM core_mutations WHERE kind = 'seen'").first?["n"], 1)
        XCTAssertEqual(try f.coreRows("SELECT is_seen FROM messages WHERE id = ?", [ids[0]]).first?["is_seen"], 1)
        // Skip Inbox: the held row hides it at once, the journal moves it out of the Inbox on the server.
        let skipped = try f.store.enqueueMailRuleActions(
            messageID: MessageID(ids[1]), accountID: account.id, actions: [.skipInbox], sourceRuleIDs: ["block-1"])
        let moveID = try XCTUnwrap(skipped.first?.durableJobIDs.first)
        let moveDeadline = Date().addingTimeInterval(10)
        while try f.coreRows("SELECT state FROM core_mutations WHERE id = ?", [moveID]).first?["state"] != "completed", Date() < moveDeadline {
            try await Task.sleep(nanoseconds: 50_000_000)
        }
        let move = try f.coreRows("SELECT state, last_error FROM core_mutations WHERE id = ?", [moveID])
        XCTAssertEqual(move.first?["state"], "completed", "\(move)")
        XCTAssertNotNil(try f.coreRows("SELECT moved_uid FROM mail_rule_message_actions WHERE message_id = ?", [ids[1]]).first?["moved_uid"] as Int64?)
        _ = try await f.core.submit(.syncNow(.init(accountID: account.id.rawValue)))
        XCTAssertEqual(try f.coreRows("SELECT COUNT(*) AS n FROM core_mutations WHERE kind = 'ruleMove'").first?["n"], 1, "one move, after the pass too")
        // Recording it again is no new action.
        let again = try f.store.enqueueMailRuleActions(
            messageID: MessageID(ids[0]), accountID: account.id, actions: [.markAsRead], sourceRuleIDs: ["block-1"])
        XCTAssertTrue(again.isEmpty)
        let swiftJobs = try await f.store.databasePool.read { try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM durable_jobs") }
        XCTAssertEqual(swiftJobs, 0)
    }
}

/// The core file's change log, read directly (the replayer's `ChangesSince`).
private struct FileChangeLog: CoreChangeLog {
    let path: String

    func changes(since seq: Int64, limit: Int) throws -> [CoreChangeEntry] {
        var configuration = Configuration()
        configuration.readonly = true
        return try DatabaseQueue(path: path, configuration: configuration).read { database in
            try Row.fetchAll(database, sql: "SELECT seq, kind, ids, created FROM core_changes WHERE seq > ? ORDER BY seq LIMIT ?",
                             arguments: [seq, limit]).map { row in
                CoreChangeEntry(seq: row["seq"], kind: row["kind"],
                                ids: try JSONDecoder().decode([String].self, from: Data((row["ids"] as String).utf8)),
                                created: Date(timeIntervalSince1970: row["created"]))
            }
        }
    }

    func trimChanges(below seq: Int64) throws {}
}
