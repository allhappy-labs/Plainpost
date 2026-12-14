import Foundation
import GRDB
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostCoreTestSupport
import PlainpostNodeSeeding

/// The rules are the core's definitions (phase 6 plan, decision 14; P6-u3): the store reads them with
/// `Definitions` and writes them with `DefinitionWrite`, which queues each change for the Sync Node in the core's
/// outbox (`core_user_record_outbox`); the core's user-record sync applies the Node's (P6-u1, Go tests). The
/// existing-mail requests (`mail_rule_apply.v1`) stay Swift's.
final class MailRuleSyncStoreTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    func testEveryLocalChangeIsQueuedInTheCoreOncePerRule() throws {
        let fixture = try SyncFixture()
        let rule = TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: now)
        try fixture.store.saveMailRule(rule)
        try fixture.store.setMailRuleEnabled(id: rule.id, isEnabled: false)

        let pending = try fixture.outbox(MailRuleRecordV1.kind)
        XCTAssertEqual(pending.map(\.recordID), [rule.id], "coalesced: one pending change per rule")
        XCTAssertEqual(try MailRuleRecordV1.decode(XCTUnwrap(pending[0].payload)).isEnabled, false)
        XCTAssertEqual(try fixture.store.mailRule(id: rule.id)?.isEnabled, false)

        try fixture.store.deleteMailRule(id: rule.id)
        let deletion = try fixture.outbox(MailRuleRecordV1.kind)
        XCTAssertEqual(deletion.map(\.recordID), [rule.id])
        XCTAssertNil(deletion[0].payload)
        XCTAssertNil(try fixture.store.mailRule(id: rule.id))
    }

    /// A rule the core holds for an account this device doesn't have (the Node's, decision (3) of "P6-u1 as
    /// built") is hidden from the lists and counted for their note; it isn't evaluated here either.
    func testARuleOfAnAbsentAccountIsHiddenFromTheList() throws {
        let fixture = try SyncFixture()
        let here = Account(id: AccountID("acc_here"), displayName: "Here", email: EmailAddress("me@here.example"), imapHost: "i", smtpHost: "s")
        try fixture.store.cacheAccounts([here])
        let mine = TestMailRules.block(.sender("a@x.com"), scope: .account(here.id), now: now)
        let elsewhere = TestMailRules.block(.sender("b@x.com"), scope: .account(AccountID("acc_elsewhere")), now: now)
        let everywhere = TestMailRules.block(.sender("c@x.com"), scope: .allAccounts, now: now)
        try fixture.store.writeDefinitions([mine, elsewhere, everywhere].map { .putMailRule(.init(rule: try SQLiteMailStore.mailRuleRecord($0))) })

        XCTAssertEqual(Set(try fixture.store.mailRules(effectiveFor: nil).map(\.id)), [mine.id, everywhere.id])
        XCTAssertEqual(Set(try fixture.store.mailRulesNamingEveryLabel().map(\.id)), [mine.id, everywhere.id])
        XCTAssertNil(try fixture.store.mailRule(id: elsewhere.id))
        XCTAssertEqual(try fixture.store.parkedMailRuleCounts().unknownAccount, 1)
        XCTAssertEqual(try fixture.store.definitions([.mailRules]).mailRules?.count, 3, "the core keeps it")
        // Its account arrives: it shows.
        try fixture.store.cacheAccounts([here, Account(
            id: AccountID("acc_elsewhere"), displayName: "E", email: EmailAddress("me@elsewhere.example"), imapHost: "i", smtpHost: "s"
        )])
        XCTAssertNotNil(try fixture.store.mailRule(id: elsewhere.id))
        XCTAssertEqual(try fixture.store.parkedMailRuleCounts().unknownAccount, 0)
    }

    /// The core stores a rule whatever labels it names: this device applies the ones it has, the rest are kept on
    /// the record (shown in the list's note) and go back to the Node with every edit made here.
    func testLabelsThisDeviceLacksStayOnTheRecord() throws {
        let fixture = try SyncFixture()
        try fixture.store.saveMailLabel(try MailLabelDefinition.validated(id: "here", title: "Here", description: "", isSmartInboxEnabled: false, scope: .allAccounts))
        var rule = TestMailRules.block(.domain("x.com"), scope: .allAccounts, now: now)
        rule.labelIDs = ["here", "elsewhere"]
        try fixture.store.writeDefinitions([.putMailRule(.init(rule: try SQLiteMailStore.mailRuleRecord(rule)))])

        let saved = try XCTUnwrap(fixture.store.mailRule(id: rule.id))
        XCTAssertEqual(saved.labelIDs, ["here"])
        XCTAssertEqual(try fixture.store.unresolvedLabelIDs(ruleID: rule.id), ["elsewhere"])
        XCTAssertEqual(try fixture.store.mailRulesNamingEveryLabel().first?.labelIDs, ["elsewhere", "here"])

        var edited = saved
        edited.name = "Renamed"
        try fixture.store.saveMailRule(edited)
        let pushed = try XCTUnwrap(fixture.outbox(MailRuleRecordV1.kind).last?.payload)
        XCTAssertEqual(try MailRuleRecordV1.labelIDs(in: pushed), ["elsewhere", "here"])
        XCTAssertEqual(try MailRuleRecordV1.decode(pushed).name, "Renamed")
    }

    func testTheNodesRuleStatusesAreTheCores() throws {
        let fixture = try SyncFixture()
        try fixture.store.writeDefinitions([
            .putMailRuleStatus(.init(ruleID: "r1", revision: 4, payloadJSON: Self.status(ruleID: "r1", applied: 4))),
        ])
        XCTAssertEqual(try fixture.store.mailRuleNodeStatus(ruleID: "r1")?.applied, 4)
        try fixture.store.writeDefinitions([.putMailRuleStatus(.init(ruleID: "r1", revision: 5))])
        XCTAssertNil(try fixture.store.mailRuleNodeStatus(ruleID: "r1"))
    }

    // MARK: Label deletion

    func testDeletingALabelRewritesTheRulesThatUsedIt() throws {
        let fixture = try SyncFixture()
        try fixture.store.saveMailLabel(try MailLabelDefinition.validated(id: "here", title: "Here", description: "", isSmartInboxEnabled: false, scope: .allAccounts))
        let labelOnly = try MailRule.validated(
            id: "rule_label_only", name: "Tag", scope: .allAccounts,
            conditions: [.init(field: .subject, operator: .contains, value: "Invoice")], actions: [], labelIDs: ["here"]
        )
        let withElsewhere = try MailRule.validated(
            id: "rule_label_elsewhere", name: "Tag too", scope: .allAccounts,
            conditions: [.init(field: .subject, operator: .contains, value: "Invoice")], actions: [],
            labelIDs: ["here", "elsewhere"], createdAt: now, updatedAt: now
        )
        try fixture.store.saveMailRule(labelOnly)
        try fixture.store.writeDefinitions([.putMailRule(.init(rule: try SQLiteMailStore.mailRuleRecord(withElsewhere)))])

        try fixture.store.deleteMailLabel(id: "here")

        XCTAssertEqual(try fixture.store.mailRule(id: labelOnly.id)?.isEnabled, false, "nothing left to do here or anywhere")
        XCTAssertEqual(try fixture.store.mailRule(id: withElsewhere.id)?.isEnabled, true, "another device's label still acts there")
        let pending = try fixture.outbox(MailRuleRecordV1.kind)
        XCTAssertEqual(Set(pending.map(\.recordID)), [labelOnly.id, withElsewhere.id])
        let pushed = try XCTUnwrap(pending.first { $0.recordID == withElsewhere.id }?.payload)
        XCTAssertEqual(try MailRuleRecordV1.labelIDs(in: pushed), ["elsewhere"])
    }

    /// The label change commits first and its rules' rewrite follows (P6-u3): a refused rewrite (or a crash in
    /// between) waits in the app DB, the change isn't reported as failed, and the next definitions use, of this
    /// store or a later launch's, writes it.
    func testARefusedRuleRewriteAfterALabelDeleteIsWrittenOnTheNextUse() throws {
        let fixture = try SyncFixture()
        try fixture.store.saveMailLabel(try MailLabelDefinition.validated(id: "here", title: "Here", description: "", isSmartInboxEnabled: false, scope: .allAccounts))
        try fixture.store.saveMailLabel(try MailLabelDefinition.validated(id: "kept", title: "Kept", description: "", isSmartInboxEnabled: false, scope: .allAccounts))
        let rule = try MailRule.validated(
            id: "rule_two_labels", name: "Tag", scope: .allAccounts,
            conditions: [.init(field: .subject, operator: .contains, value: "Invoice")], actions: [], labelIDs: ["here", "kept"]
        )
        try fixture.store.saveMailRule(rule)

        fixture.store.pendingDefinitionOps.refusalsForTesting = 100
        XCTAssertNoThrow(try fixture.store.deleteMailLabel(id: "here"), "the label delete committed: not a failure")
        XCTAssertFalse(try fixture.store.mailLabels(effectiveFor: nil).contains { $0.id == "here" })
        XCTAssertEqual(try fixture.waitingDefinitionRows(), 1)
        XCTAssertEqual(try fixture.coreRuleLabelIDs(rule.id), ["here", "kept"], "the core's rule isn't rewritten yet")

        // A later launch: a new store on the same files writes it at its first definitions use.
        fixture.store.pendingDefinitionOps.refusalsForTesting = 0
        let relaunched = try SQLiteMailStore(path: fixture.path)
        try relaunched.migrate()
        XCTAssertEqual(try relaunched.mailRule(id: rule.id)?.labelIDs, ["kept"])
        XCTAssertEqual(try fixture.waitingDefinitionRows(), 0)
        XCTAssertEqual(try fixture.coreRuleLabelIDs(rule.id), ["kept"])
    }

    /// A refused rewrite holds back later definition writes, so they never land before it.
    func testWaitingDefinitionOpsGoBeforeALaterWrite() throws {
        let fixture = try SyncFixture()
        try fixture.store.saveMailLabel(try MailLabelDefinition.validated(id: "here", title: "Here", description: "", isSmartInboxEnabled: false, scope: .allAccounts))
        let rule = try MailRule.validated(
            id: "rule_label", name: "Tag", scope: .allAccounts,
            conditions: [.init(field: .subject, operator: .contains, value: "Invoice")], actions: [], labelIDs: ["here", "elsewhere"]
        )
        try fixture.store.writeDefinitions([.putMailRule(.init(rule: try SQLiteMailStore.mailRuleRecord(rule)))])
        fixture.store.pendingDefinitionOps.refusalsForTesting = 1
        try fixture.store.deleteMailLabel(id: "here")
        XCTAssertEqual(try fixture.waitingDefinitionRows(), 1)

        var renamed = rule
        renamed.name = "Renamed"
        renamed.labelIDs = ["elsewhere"]
        try fixture.store.writeDefinitions([.putMailRule(.init(rule: try SQLiteMailStore.mailRuleRecord(renamed)))])
        XCTAssertEqual(try fixture.waitingDefinitionRows(), 0)
        XCTAssertEqual(try fixture.store.mailRule(id: rule.id)?.name, "Renamed", "the later write lands last")
    }

    /// A newer version of the rule pulled from the Node after the failed write, still naming the deleted label: the
    /// replay rewrites that version (only the label goes), never the one the label change saw.
    func testAReplayRewritesANewerPulledRuleAndKeepsItsEdits() throws {
        let fixture = try SyncFixture()
        try fixture.labels("here", "kept")
        let rule = try fixture.rule(name: "Tag", subject: "Invoice", labelIDs: ["here", "kept"])
        try fixture.store.saveMailRule(rule)
        fixture.store.pendingDefinitionOps.refusalsForTesting = 1
        try fixture.store.deleteMailLabel(id: "here")
        XCTAssertEqual(try fixture.waitingDefinitionRows(), 1)

        let newer = try fixture.rule(name: "From the Node", subject: "Receipt", labelIDs: ["here", "kept"])
        try fixture.nodePull(newer)
        try fixture.store.replayPendingDefinitionOps()

        XCTAssertEqual(try fixture.waitingDefinitionRows(), 0)
        let stored = try XCTUnwrap(fixture.store.mailRule(id: rule.id))
        XCTAssertEqual(stored.name, "From the Node")
        XCTAssertEqual(stored.conditions, newer.conditions)
        XCTAssertEqual(stored.labelIDs, ["kept"])
        XCTAssertEqual(try fixture.coreRuleLabelIDs(rule.id), ["kept"])
    }

    /// A newer pulled version that no longer names the deleted label: the replay writes nothing for it.
    func testAReplayLeavesARuleThatNoLongerNamesTheLabelAlone() throws {
        let fixture = try SyncFixture()
        try fixture.labels("here", "kept")
        let rule = try fixture.rule(name: "Tag", subject: "Invoice", labelIDs: ["here", "kept"])
        try fixture.store.saveMailRule(rule)
        fixture.store.pendingDefinitionOps.refusalsForTesting = 1
        try fixture.store.deleteMailLabel(id: "here")

        try fixture.nodePull(try fixture.rule(name: "From the Node", subject: "Receipt", labelIDs: ["kept"]))
        let storedBefore = try fixture.coreRuleRow(rule.id)
        let outboxBefore = try fixture.outbox(MailRuleRecordV1.kind).count
        try fixture.store.replayPendingDefinitionOps()

        XCTAssertEqual(try fixture.waitingDefinitionRows(), 0)
        XCTAssertEqual(try fixture.coreRuleRow(rule.id), storedBefore, "not rewritten")
        XCTAssertEqual(try fixture.outbox(MailRuleRecordV1.kind).count, outboxBefore, "nothing queued for the Node")
        XCTAssertEqual(try fixture.store.mailRule(id: rule.id)?.name, "From the Node")
    }

    /// A core that keeps refusing doesn't hold back definitions writes for good: after five failed attempts (counted
    /// across launches) the rewrite is given up and later writes go.
    func testAWaitingRewriteIsGivenUpAfterFiveFailures() throws {
        let fixture = try SyncFixture()
        try fixture.labels("here", "kept")
        let rule = try fixture.rule(name: "Tag", subject: "Invoice", labelIDs: ["here", "kept"])
        try fixture.store.saveMailRule(rule)
        fixture.store.pendingDefinitionOps.refusalsForTesting = 3
        try fixture.store.deleteMailLabel(id: "here")
        XCTAssertThrowsError(try fixture.store.replayPendingDefinitionOps())
        XCTAssertEqual(try fixture.rewriteFailures(), [2])
        let status = CoreAPIV1.DefinitionOp.putMailRuleStatus(.init(ruleID: "r1", revision: 1, payloadJSON: Self.status(ruleID: "r1", applied: 1)))
        XCTAssertThrowsError(try fixture.store.writeDefinitions([status]), "a later write waits behind it")
        XCTAssertEqual(try fixture.rewriteFailures(), [3])

        // A later launch keeps counting: its second failed attempt is the fifth, which gives the rewrite up, and the
        // write goes.
        let relaunched = try SQLiteMailStore(path: fixture.path)
        try relaunched.migrate()
        relaunched.pendingDefinitionOps.refusalsForTesting = 2
        XCTAssertThrowsError(try relaunched.writeDefinitions([status]))
        XCTAssertEqual(try fixture.rewriteFailures(), [4])
        try relaunched.writeDefinitions([status])
        XCTAssertEqual(try fixture.waitingDefinitionRows(), 0)
        XCTAssertEqual(try relaunched.mailRuleNodeStatus(ruleID: "r1")?.applied, 1)
        XCTAssertEqual(try fixture.coreRuleLabelIDs(rule.id), ["here", "kept"], "the given-up rewrite stays undone")
    }

    /// A refusal that won't pass (the core refuses the request itself) gives the rewrite up at once.
    func testALastingRefusalGivesTheRewriteUpAtOnce() throws {
        let fixture = try SyncFixture()
        try fixture.labels("here", "kept")
        let rule = try fixture.rule(name: "Tag", subject: "Invoice", labelIDs: ["here", "kept"])
        try fixture.store.saveMailRule(rule)
        fixture.store.pendingDefinitionOps.refusalForTesting = CoreReadClient.ReadError.failed(code: "invalid_request", message: "no")
        fixture.store.pendingDefinitionOps.refusalsForTesting = 1
        XCTAssertNoThrow(try fixture.store.deleteMailLabel(id: "here"))
        XCTAssertEqual(try fixture.waitingDefinitionRows(), 0)
        try fixture.store.writeDefinitions([.putMailRuleStatus(.init(ruleID: "r1", revision: 1))])
        XCTAssertEqual(try fixture.coreRuleLabelIDs(rule.id), ["here", "kept"])
    }

    /// Deleting an account's data drops other rules' Node statuses that name it (DEBUG seeding twin of
    /// `PurgeAccountMail`), with their Node state.
    func testDeletingAnAccountsDataDropsStatusesNamingIt() throws {
        let fixture = try SyncFixture()
        let gone = Account(id: AccountID("acc_gone"), displayName: "Gone", email: EmailAddress("me@gone.example"), imapHost: "i", smtpHost: "s")
        try fixture.store.cacheAccounts([gone])
        let naming = #"{"kind":"mail_rule_status.v1","ruleID":"r_naming","applied":1,"failed":0,"skipped":0,"lastError":"","noJunkFolderAccountIDs":["acc_gone"],"updatedAt":"2026-10-16T12:00:00Z"}"#
        try fixture.store.writeDefinitions([
            .putMailRuleStatus(.init(ruleID: "r_naming", revision: 1, payloadJSON: naming)),
            .putMailRuleStatus(.init(ruleID: "r_other", revision: 1, payloadJSON: Self.status(ruleID: "r_other", applied: 2))),
        ])
        try fixture.store.databasePool.write { database in
            for id in ["r_naming", "r_other"] {
                try database.execute(
                    sql: "INSERT OR REPLACE INTO core.core_user_record_remote (kind, record_id, revision, deleted) VALUES ('mail_rule_status.v1', ?, 1, 0)",
                    arguments: [id]
                )
            }
        }

        try fixture.store.deleteAccountData(accountID: gone.id)

        XCTAssertNil(try fixture.store.mailRuleNodeStatus(ruleID: "r_naming"))
        XCTAssertEqual(try fixture.store.mailRuleNodeStatus(ruleID: "r_other")?.applied, 2)
        let remote = try fixture.store.databasePool.read {
            try String.fetchAll($0, sql: "SELECT record_id FROM core.core_user_record_remote WHERE kind = 'mail_rule_status.v1' ORDER BY record_id")
        }
        XCTAssertEqual(remote, ["r_other"])
    }

    // MARK: Existing-mail requests (Swift's)

    /// The additive migrations (v76-v85) check foreign keys as they go instead of scanning the
    /// whole database after each one, so a launch that runs them doesn't scan nine times, and
    /// an unrelated row that broke a foreign key long ago doesn't stop them.
    func testTheAdditiveMigrationsRunWithoutAWholeDatabaseForeignKeyScan() throws {
        let fixture = try SyncFixture()
        try fixture.store.databasePool.writeWithoutTransaction { database in
            try database.execute(sql: "PRAGMA foreign_keys = OFF")
            try database.execute(sql: """
                INSERT INTO durable_job_produced_drafts (job_id, draft_id) VALUES ('job_missing', 'drf_orphan')
                """)
            try database.execute(sql: "PRAGMA foreign_keys = ON")
            try database.inTransaction {
                try database.execute(sql: """
                    DROP TABLE mail_template_remote;
                    DROP TABLE mail_template_outbox;
                    DROP TABLE mail_templates;
                    DELETE FROM grdb_migrations WHERE identifier IN (
                        'v76-mail-templates', 'v77-mail-template-sync', 'v85-mail-template-use-only'
                    );
                    """)
                return .commit
            }
        }

        try fixture.store.migrate()

        let tables = try fixture.store.databasePool.read { database in
            try ["mail_templates", "mail_template_outbox"].filter { try database.tableExists($0) }
        }
        XCTAssertEqual(tables, ["mail_templates", "mail_template_outbox"])
    }

    func testMigrationsRunTwiceApplyTheSyncTablesOnce() throws {
        let fixture = try SyncFixture()
        try fixture.store.migrate()
        let applied = try fixture.store.databasePool.read {
            try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM grdb_migrations WHERE identifier IN ('v82-mail-rule-sync', 'v83-mail-rule-sync-repull', 'v84-mail-rule-apply-hold')")
        }
        XCTAssertEqual(applied, 3)
        // v118 (#82) dropped them once: a second migrate doesn't bring them back.
        let remaining = try fixture.store.databasePool.read { database in
            try SQLiteMailStore.tablesDroppedWithMailRuleRuns.filter { try database.tableExists($0, in: "main") }
        }
        XCTAssertEqual(remaining, [])
    }

    private static func status(ruleID: String, applied: Int) -> String {
        #"{"kind":"mail_rule_status.v1","ruleID":"\#(ruleID)","applied":\#(applied),"failed":1,"skipped":0,"lastError":"timeout","noJunkFolderAccountIDs":[],"updatedAt":"2026-10-16T12:00:00Z"}"#
    }
}

private final class SyncFixture {
    let store: SQLiteMailStore
    private let url: URL

    init() throws {
        url = SQLiteTestFiles.databaseURL("plainpost-rule-sync")
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
    }

    var path: String { url.path }

    func labels(_ ids: String...) throws {
        for id in ids {
            try store.saveMailLabel(try MailLabelDefinition.validated(
                id: id, title: id.capitalized, description: "", isSmartInboxEnabled: false, scope: .allAccounts
            ))
        }
    }

    func rule(name: String, subject: String, labelIDs: [String]) throws -> MailRule {
        try MailRule.validated(
            id: "rule_replayed", name: name, scope: .allAccounts,
            conditions: [.init(field: .subject, operator: .contains, value: subject)], actions: [], labelIDs: labelIDs
        )
    }

    /// A newer version of `rule` as the core's user-record sync stores one it pulled: written straight to the core,
    /// with no waiting rewrite first.
    func nodePull(_ rule: MailRule) throws {
        try store.withDefinitionsWriter { client in
            _ = try client.call(.definitionWrite(.init(ops: [.putMailRule(.init(rule: try SQLiteMailStore.mailRuleRecord(rule)))])))
        }
    }

    func coreRuleRow(_ ruleID: String) throws -> [String] {
        try store.databasePool.read { database in
            let row = try XCTUnwrap(Row.fetchOne(
                database, sql: "SELECT record_json, updated_at FROM core.core_mail_rules WHERE id = ?", arguments: [ruleID]
            ))
            return [row["record_json"], row["updated_at"]]
        }
    }

    func rewriteFailures() throws -> [Int] {
        try store.databasePool.read { try Int.fetchAll($0, sql: "SELECT failures FROM main.pending_definition_ops ORDER BY id") }
    }

    /// The app DB's definition ops waiting since a committed label change.
    func waitingDefinitionRows() throws -> Int {
        try store.databasePool.read { try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM main.pending_definition_ops") ?? 0 }
    }

    /// The label IDs the core's stored rule names, read from its file (no definitions use, so no replay).
    func coreRuleLabelIDs(_ ruleID: String) throws -> [String] {
        try store.databasePool.read { database in
            let json = try String.fetchOne(database, sql: "SELECT record_json FROM core.core_mail_rules WHERE id = ?", arguments: [ruleID])
            return try MailRuleRecordV1.labelIDs(in: Data(XCTUnwrap(json).utf8))
        }
    }

    /// The core's waiting changes of `kind`, oldest first.
    func outbox(_ kind: String) throws -> [(recordID: String, operationID: String, payload: Data?)] {
        try store.coreUserRecordOutbox(kind: kind)
    }

    deinit {
        let auditLogURL = store.auditLogURL
        FileManager.default.removeSQLiteDatabase(at: url)
        try? FileManager.default.removeItem(at: auditLogURL)
    }
}
