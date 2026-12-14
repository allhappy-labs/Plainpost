import Foundation
import PlainpostCoreBridge
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperationRuntime
@testable import PlainpostUI
import PlainpostCoreTestSupport
import PlainpostNodeSeeding

@MainActor
final class MailRulesViewModelTests: XCTestCase {
    /// Rules evaluate in the Go core, as in the apps. Without it they degrade to "no rule matched",
    /// and a test that a rule doesn't match (or doesn't silence) would pass without evaluating.
    override func setUp() async throws {
        try await super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    func testDirectAccountScopeHidesGlobalAndNodeRulesAndRejectsForeignMutations() throws {
        let fixture = try MailRulesViewModelFixture()
        let direct = fixture.work.id
        let node = fixture.personal.id
        try fixture.store.saveMailRule(try rule(id: "global-rule", scope: .allAccounts))
        try fixture.store.saveMailRule(try rule(id: "direct-rule", scope: .account(direct)))
        try fixture.store.saveMailRule(try rule(id: "node-rule", scope: .account(node)))
        let nodeSource = try fixture.store.mailSource(accountID: node).nodeBacked(
            nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "node@example.com"
        )
        try fixture.store.replaceMailSource(nodeSource, expectedGeneration: 1)
        let model = MailRulesViewModel(
            store: fixture.store, processor: MailRuleProcessor(store: fixture.store),
            accounts: [fixture.work, fixture.personal], selectedDirectAccountID: direct
        )

        XCTAssertEqual(model.visibleRules.map(\.id), ["direct-rule"])
        XCTAssertEqual(model.accounts.map(\.id), [direct])
        model.selectAccount(.allAccounts)
        XCTAssertEqual(model.selection, .account(direct))
        model.setEnabled(id: "node-rule", isEnabled: false)
        XCTAssertEqual(try fixture.store.mailRule(id: "node-rule")?.isEnabled, true)
        model.beginAddingRule()
        XCTAssertEqual(model.draft?.scope, .account(direct))
        model.draft = MailRuleDraft(
            name: "Cross-account", scope: .account(node),
            conditions: [.init(field: .from, operator: .domainIs, value: "example.com")]
        )
        model.saveDraft()
        XCTAssertFalse(try fixture.store.mailRules(effectiveFor: node).contains { $0.name == "Cross-account" })
        model.beginAddingRule()
        model.draft?.name = "Direct-only"
        model.draft?.conditions = [.init(field: .from, operator: .domainIs, value: "example.com")]
        model.saveDraft()
        XCTAssertTrue(try fixture.store.mailRules(effectiveFor: direct).contains { $0.name == "Direct-only" })

        let directSource = try fixture.store.mailSource(accountID: direct).nodeBacked(
            nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1eb",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "direct@example.com"
        )
        try fixture.store.replaceMailSource(directSource, expectedGeneration: 1)
        model.reload()
        XCTAssertTrue(model.visibleRules.isEmpty)
        model.beginAddingRule()
        model.saveDraft()
        XCTAssertNil(model.draft)
    }

    func testAccountSelectionFiltersRulesAndNewDraftInheritsScope() throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-rules-vm")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.removeBuiltInLabels()
        let work = Account(
            id: AccountID("acc-vm-work"), displayName: "Work",
            email: EmailAddress("me@work.example"), imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )
        try store.cacheAccounts([work])
        try store.saveMailRule(try rule(id: "global", scope: .allAccounts))
        try store.saveMailRule(try rule(id: "work", scope: .account(work.id)))
        let viewModel = MailRulesViewModel(
            store: store,
            processor: MailRuleProcessor(store: store),
            accounts: [work]
        )

        viewModel.selectAccount(.account(work.id))
        XCTAssertEqual(viewModel.visibleRules.map(\.id), ["global", "work"])
        viewModel.beginAddingRule()
        XCTAssertEqual(viewModel.draft?.scope, .account(work.id))
        viewModel.selectAccount(.allAccounts)
        viewModel.beginAddingRule()
        XCTAssertEqual(viewModel.draft?.scope, .allAccounts)
    }

    func testAccountRuleOffersGlobalAndSameAccountLabelsOnly() throws {
        let fixture = try MailRulesViewModelFixture()
        let viewModel = fixture.makeViewModel()

        viewModel.selectAccount(.account(fixture.work.id))
        viewModel.beginAddingRule()

        XCTAssertEqual(
            viewModel.availableLabelActions.map(\.id),
            ["global", "account-a"]
        )
    }

    func testGlobalRuleOffersOnlyGlobalLabels() throws {
        let fixture = try MailRulesViewModelFixture()
        let viewModel = fixture.makeViewModel()

        viewModel.beginAddingRule()

        XCTAssertEqual(viewModel.availableLabelActions.map(\.id), ["global"])
    }

    func testSavingLabelOnlyDraftPersistsSelectedLabels() throws {
        let fixture = try MailRulesViewModelFixture()
        let viewModel = fixture.makeViewModel()
        viewModel.beginAddingRule()
        var draft = try XCTUnwrap(viewModel.draft)
        draft.name = "Global travel"
        draft.actions = []
        draft.selectedLabelIDs = ["global"]
        draft.conditions = [
            .init(field: .subject, operator: .contains, value: "flight"),
        ]
        viewModel.draft = draft

        viewModel.saveDraft()

        let saved = try XCTUnwrap(
            fixture.store.mailRules(effectiveFor: nil).first { $0.name == "Global travel" }
        )
        XCTAssertTrue(saved.isEnabled)
        XCTAssertEqual(saved.actions, [])
        XCTAssertEqual(saved.labelIDs, ["global"])
        XCTAssertNil(viewModel.validationMessage)
    }

    func testRulePersistenceRejectsLabelsOutsideItsScope() throws {
        let fixture = try MailRulesViewModelFixture()
        let condition = MailRuleCondition(
            field: .subject,
            operator: .contains,
            value: "flight"
        )
        XCTAssertThrowsError(try fixture.store.saveMailRule(MailRule.validated(
            id: "invalid-global",
            name: "Invalid global",
            scope: .allAccounts,
            conditions: [condition],
            actions: [],
            labelIDs: ["account-a"]
        ))) { error in
            XCTAssertEqual(error as? MailLabelValidationError, .outOfScopeLabel)
        }
        XCTAssertThrowsError(try fixture.store.saveMailRule(MailRule.validated(
            id: "invalid-account",
            name: "Invalid account",
            scope: .account(fixture.work.id),
            conditions: [condition],
            actions: [],
            labelIDs: ["account-b"]
        ))) { error in
            XCTAssertEqual(error as? MailLabelValidationError, .outOfScopeLabel)
        }

        let valid = try MailRule.validated(
            id: "valid-account",
            name: "Valid account",
            scope: .account(fixture.work.id),
            conditions: [condition],
            actions: [],
            labelIDs: ["global", "account-a"]
        )
        try fixture.store.saveMailRule(valid)
        XCTAssertEqual(
            try fixture.store.mailRule(id: valid.id)?.labelIDs,
            ["account-a", "global"]
        )
    }

    func testLabelDeletionKeepsSelectedRuleAndShowsDisabledRepairState() throws {
        let fixture = try MailRulesViewModelFixture()
        let rule = try MailRule.validated(
            id: "label-only",
            name: "Label only",
            scope: .allAccounts,
            conditions: [.init(field: .subject, operator: .contains, value: "flight")],
            actions: [],
            labelIDs: ["global"]
        )
        try fixture.store.saveMailRule(rule)
        let viewModel = fixture.makeViewModel()
        viewModel.selectRule(id: rule.id)

        try fixture.store.deleteMailLabel(id: "global")
        viewModel.reload()

        XCTAssertEqual(viewModel.selectedRuleID, rule.id)
        XCTAssertEqual(viewModel.draft?.selectedLabelIDs, Set<String>())
        XCTAssertEqual(viewModel.draft?.isEnabled, false)
        XCTAssertEqual(
            viewModel.validationMessage,
            "Choose at least one action before enabling this rule."
        )
    }

    func testSelectingAndReselectingDisabledActionlessRuleShowsRepairMessage() throws {
        let fixture = try MailRulesViewModelFixture()
        let repairRule = try MailRule.validated(
            id: "repair",
            name: "Repair",
            isEnabled: false,
            scope: .allAccounts,
            conditions: [.init(field: .subject, operator: .contains, value: "flight")],
            actions: [],
            labelIDs: []
        )
        let healthyRule = try MailRule.validated(
            id: "healthy",
            name: "Healthy",
            scope: .allAccounts,
            conditions: [.init(field: .subject, operator: .contains, value: "flight")],
            actions: [.markAsRead]
        )
        try fixture.store.saveMailRule(repairRule)
        try fixture.store.saveMailRule(healthyRule)
        let viewModel = fixture.makeViewModel()

        viewModel.selectRule(id: repairRule.id)
        XCTAssertEqual(
            viewModel.validationMessage,
            "Choose at least one action before enabling this rule."
        )

        viewModel.selectRule(id: healthyRule.id)
        XCTAssertNil(viewModel.validationMessage)
        viewModel.selectRule(id: repairRule.id)
        XCTAssertEqual(
            viewModel.validationMessage,
            "Choose at least one action before enabling this rule."
        )
    }

    func testDeletingSelectedRuleClearsEditorPresentationSignal() throws {
        let fixture = try MailRulesViewModelFixture()
        try fixture.store.saveMailRule(try rule(id: "solo", scope: .allAccounts))
        let viewModel = fixture.makeViewModel()
        viewModel.selectRule(id: "solo")
        XCTAssertNotNil(
            viewModel.draft,
            "selecting a rule must present its editor (draft != nil is the presentation signal)"
        )

        viewModel.deleteSelectedRule()

        XCTAssertNil(viewModel.selectedRuleID)
        XCTAssertNil(
            viewModel.draft,
            "deleting the selected rule must clear the presentation signal so a pushed iOS editor pops"
        )
    }

    private func rule(id: String, scope: MailRuleScope) throws -> MailRule {
        try MailRule.validated(
            id: id, name: id, scope: scope,
            conditions: [.init(field: .from, operator: .domainIs, value: "example.com")],
            actions: [.skipInbox]
        )
    }

    func testRuleNotesSayWhereRulesRunAndWhatIsMissing() throws {
        let fixture = try MailRulesViewModelFixture()
        let nodeSource = try fixture.store.mailSource(accountID: fixture.personal.id).nodeBacked(
            nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "me@personal.example"
        )
        try fixture.store.replaceMailSource(nodeSource, expectedGeneration: 1)
        // The core read the Node's capabilities: it runs rules (CR-9: the core's route, MailRuleRoutes).
        try fixture.store.seedNodeFeatures(nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", ["rules.v1"])
        let model = fixture.makeViewModel()

        let nodeRule = TestMailRules.block(.sender("bob@x.com"), scope: .account(fixture.personal.id), now: Date())
        let directRule = TestMailRules.block(.sender("bob@x.com"), scope: .account(fixture.work.id), now: Date())
        var everywhere = TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: Date())
        everywhere.labelIDs = ["global"]

        XCTAssertEqual(model.accounts.map(\.id), [fixture.work.id, fixture.personal.id], "Node accounts are listed")
        XCTAssertEqual(model.runLocationNote(for: nodeRule), "Runs on your own server")
        XCTAssertNil(model.runLocationNote(for: directRule))
        XCTAssertEqual(model.runLocationNote(for: everywhere), "Runs on your own server and on this device")
        XCTAssertEqual(model.junkWarning(for: directRule), "This account has no Junk folder")
        XCTAssertEqual(model.junkWarning(for: everywhere), "Work has no Junk folder")
        XCTAssertNil(model.junkWarning(for: nodeRule), "the Node reports its own accounts' folders")
        XCTAssertEqual(model.labelNote(for: everywhere), "Labels apply only on this device")
        XCTAssertNil(model.labelNote(for: directRule))

        try fixture.store.seedNodeFeatures(nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", ["templates.v1"])
        model.reload()
        XCTAssertEqual(model.runLocationNote(for: nodeRule), "Your server needs an update to run this rule")

        // A Node whose capabilities weren't read yet is connecting, never "needs an update" (#82); beside a Direct
        // account the scope's answer is connecting too (location-v1).
        try fixture.store.seedNodeFeatures(nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", nil)
        model.reload()
        XCTAssertEqual(model.runLocationNote(for: nodeRule), "Connecting to your own server…")
        XCTAssertEqual(model.runLocationNote(for: everywhere), MailRulesViewModel.connectingNote)
        XCTAssertNil(model.runLocationNote(for: directRule))
        try fixture.store.seedNodeFeatures(nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", ["templates.v1"])
        model.reload()

        try fixture.store.cacheMailboxes([
            Mailbox(id: MailboxID("a-junk"), accountID: fixture.work.id, name: "Junk", path: "Junk", specialUse: "\\Junk"),
        ])
        XCTAssertEqual(model.junkWarning(for: directRule), "This account has no Junk folder", "notes are read at reload, not per redraw")
        model.reload()
        XCTAssertNil(model.junkWarning(for: directRule))
    }

    /// Each location the core answers has its line (#82), the same on both apps.
    func testEveryLocationHasItsNote() {
        XCTAssertNil(MailRulesViewModel.runLocationNote(.device))
        XCTAssertEqual(MailRulesViewModel.runLocationNote(.node), "Runs on your own server")
        XCTAssertEqual(MailRulesViewModel.runLocationNote(.nodeAndDevice), "Runs on your own server and on this device")
        XCTAssertEqual(MailRulesViewModel.runLocationNote(.none(reason: "nodeLacksFeature")), "Your server needs an update to run this rule")
        XCTAssertEqual(MailRulesViewModel.runLocationNote(.none(reason: "connecting")), "Connecting to your own server…")
        XCTAssertNil(MailRulesViewModel.runLocationNote(.none(reason: "checkFailed")))
        XCTAssertNil(MailRulesViewModel.runLocationNote(.none(reason: "aNewerReason")))
    }

    /// Apply to Existing runs in the core (#82): the shown rule's run starts there (its refusals are the core's,
    /// `CoreMailStoreWriterLabelTests`; their lines below).
    func testApplyToExistingRunsInTheCore() async throws {
        let fixture = try MailRulesViewModelFixture()
        try fixture.store.saveMailRule(try rule(id: "tidy", scope: .account(fixture.work.id)))
        let model = fixture.makeViewModel()
        model.selectRule(id: "tidy")
        await model.previewExisting()
        XCTAssertNotNil(model.existingPreview)
        await model.confirmApplyExisting()
        XCTAssertNil(model.validationMessage)
        XCTAssertEqual(model.activeRun?.ruleID, "tidy")
        XCTAssertNil(model.existingPreview)
    }

    func testRefusalsHaveTheirLines() {
        XCTAssertEqual(MailRulesViewModel.message(for: .ruleChanged), MailRulesViewModel.editConflictMessage)
        XCTAssertEqual(MailRulesViewModel.message(for: .differentNodes), "These accounts are on different servers.")
        XCTAssertEqual(MailRulesViewModel.message(for: .nodeUnnamed), "This account doesn't name its server.")
    }

    /// The Node's results show on a rule that runs there: what it applied the rule to, not
    /// counting mail that had already moved, and its own "no Junk folder" for its accounts.
    func testNodeStatusAndNodeJunkWarningsShowOnTheRule() throws {
        let fixture = try MailRulesViewModelFixture()
        let nodeSource = try fixture.store.mailSource(accountID: fixture.personal.id).nodeBacked(
            nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "me@personal.example"
        )
        try fixture.store.replaceMailSource(nodeSource, expectedGeneration: 1)
        let rule = TestMailRules.block(.sender("bob@x.com"), scope: .account(fixture.personal.id), now: Date())
        try fixture.store.saveMailRule(rule)
        try fixture.store.storeCoreMailRuleStatus(ruleID: rule.id, payload: Data("""
            {"kind":"mail_rule_status.v1","ruleID":"\(rule.id)","applied":12,"failed":1,"skipped":3,"lastError":"timeout","noJunkFolderAccountIDs":["\(fixture.personal.id.rawValue)"],"updatedAt":"2026-10-16T12:00:00Z"}
            """.utf8))
        let other = TestMailRules.block(.sender("eve@x.com"), scope: .account(fixture.personal.id), now: Date())
        try fixture.store.saveMailRule(other)
        try fixture.store.storeCoreMailRuleStatus(ruleID: other.id, payload: Data("""
            {"kind":"mail_rule_status.v1","ruleID":"\(other.id)","applied":1,"failed":0,"skipped":0,"lastError":"","noJunkFolderAccountIDs":[],"updatedAt":"2026-10-16T12:00:00Z"}
            """.utf8))
        let model = fixture.makeViewModel()

        XCTAssertEqual(model.nodeStatusNote(for: rule), "Your own server applied it to 12 messages · 1 failed")
        XCTAssertEqual(model.junkWarning(for: rule), "This account has no Junk folder", "the Node's own report")
        XCTAssertEqual(model.junkWarning(scope: rule.scope, actions: rule.actions, ruleID: rule.id), "This account has no Junk folder", "and in the editor")
        XCTAssertEqual(model.nodeStatusNote(for: other), "Your own server applied it to 1 message")
        XCTAssertNil(model.junkWarning(for: other), "a Node account with no Junk folder on this device is the Node's to judge")
    }

    /// Apply to Existing runs on this device's Direct accounts only: off, with a note, for a
    /// rule whose accounts are all on the Sync Node; noted for a mixed scope.
    func testApplyToExistingSaysItCoversOnlyThisDevicesAccounts() async throws {
        let fixture = try MailRulesViewModelFixture()
        let nodeSource = try fixture.store.mailSource(accountID: fixture.personal.id).nodeBacked(
            nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "me@personal.example"
        )
        try fixture.store.replaceMailSource(nodeSource, expectedGeneration: 1)
        let nodeRule = TestMailRules.block(.sender("bob@x.com"), scope: .account(fixture.personal.id), now: Date())
        try fixture.store.saveMailRule(nodeRule)
        let model = fixture.makeViewModel()

        XCTAssertNil(model.existingMailNote(scope: .account(fixture.work.id)))
        XCTAssertTrue(model.canApplyToExisting(scope: .account(fixture.work.id)))
        XCTAssertEqual(model.existingMailNote(scope: .allAccounts), MailRulesViewModel.mixedExistingMailNote)
        XCTAssertTrue(model.canApplyToExisting(scope: .allAccounts))
        XCTAssertEqual(model.existingMailNote(scope: nodeRule.scope), MailRulesViewModel.nodeOnlyExistingMailNote)
        XCTAssertFalse(model.canApplyToExisting(scope: nodeRule.scope))

        model.selectRule(id: nodeRule.id)
        await model.previewExisting()
        XCTAssertNil(model.existingPreview)
        XCTAssertEqual(model.validationMessage, MailRulesViewModel.nodeOnlyExistingMailNote)
    }

    /// A Direct-only user has no Node: no status note, whatever is stored.
    func testDirectRulesShowNoNodeStatus() throws {
        let fixture = try MailRulesViewModelFixture()
        let rule = TestMailRules.block(.sender("bob@x.com"), scope: .account(fixture.work.id), now: Date())
        try fixture.store.saveMailRule(rule)
        try fixture.store.storeCoreMailRuleStatus(ruleID: rule.id, payload: Data("""
            {"kind":"mail_rule_status.v1","ruleID":"\(rule.id)","applied":4,"failed":0,"skipped":0,"lastError":"","noJunkFolderAccountIDs":[],"updatedAt":"2026-10-16T12:00:00Z"}
            """.utf8))
        let model = fixture.makeViewModel()

        XCTAssertNil(model.nodeStatusNote(for: rule))
        XCTAssertNil(model.nodeStatusNote(for: TestMailRules.block(.sender("x@y.com"), scope: .allAccounts, now: Date())))
    }

    func testLabelNoteSaysLabelsApplyNowhereWhenEveryAccountInScopeIsOnTheNode() throws {
        let fixture = try MailRulesViewModelFixture()
        let nodeSource = try fixture.store.mailSource(accountID: fixture.personal.id).nodeBacked(
            nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "me@personal.example"
        )
        try fixture.store.replaceMailSource(nodeSource, expectedGeneration: 1)
        let model = fixture.makeViewModel()

        XCTAssertEqual(model.labelNote(scope: .account(fixture.personal.id), hasLabels: true), "Your own server doesn't apply labels")
        XCTAssertEqual(model.labelNote(scope: .allAccounts, hasLabels: true), "Labels apply only on this device")
        XCTAssertNil(model.labelNote(scope: .account(fixture.work.id), hasLabels: true))
        XCTAssertNil(model.labelNote(scope: .account(fixture.personal.id), hasLabels: false))
    }

    func testNotesFollowTheDraftsActionsAsTheyAreEdited() throws {
        let fixture = try MailRulesViewModelFixture()
        let model = fixture.makeViewModel()
        XCTAssertNil(model.junkWarning(scope: .account(fixture.work.id), actions: [.skipInbox]))
        XCTAssertEqual(
            model.junkWarning(scope: .account(fixture.work.id), actions: [.moveToJunk]),
            "This account has no Junk folder"
        )
    }

    /// A rule for an account this device doesn't have is hidden (the core keeps it, P6-u3) and noted; a label kept
    /// aside for another device is noted on its rule. (A record a newer Plainpost made is parked by the core's sync
    /// and never listed.)
    func testSyncNotesExplainParkedRulesAndMissingLabels() throws {
        let fixture = try MailRulesViewModelFixture()
        var rule = TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: Date())
        rule.labelIDs = ["label-elsewhere"]
        try fixture.store.storeCoreMailRule(rule)
        let elsewhere = TestMailRules.block(.sender("eve@x.com"), scope: .account(AccountID("acc_elsewhere")), now: Date())
        try fixture.store.storeCoreMailRule(elsewhere)
        let model = fixture.makeViewModel()

        XCTAssertEqual(model.syncNotes, [
            "1 rule is for an account that isn't on this device.",
        ])
        XCTAssertFalse(model.visibleRules.contains { $0.id == elsewhere.id })
        let saved = try XCTUnwrap(model.visibleRules.first { $0.id == rule.id })
        XCTAssertEqual(model.labelNote(for: saved), "1 label on this rule isn't on this device, so it's skipped here.")
        XCTAssertEqual(
            MailRulesViewModel.syncNotes(parked: (undecodable: 2, unknownAccount: 3)),
            [
                "2 rules from another device need a newer version of Plainpost.",
                "3 rules are for accounts that aren't on this device.",
            ]
        )
    }

    /// Without a Sync Node nothing is parked or kept aside: Rules & Labels looks as before.
    func testADirectOnlyUserSeesNoSyncNotes() throws {
        let fixture = try MailRulesViewModelFixture()
        try fixture.store.saveMailRule(try MailRule.validated(
            id: "local", name: "Local", scope: .allAccounts,
            conditions: [.init(field: .from, operator: .emailIs, value: "a@x.com")],
            actions: [], labelIDs: ["global"]
        ))
        let model = fixture.makeViewModel()

        XCTAssertEqual(model.syncNotes, [])
        XCTAssertNil(model.labelNote(for: try XCTUnwrap(model.visibleRules.first)))
    }

    /// A pull while a rule is open: the list shows the new rule, the open rule's unsaved
    /// edits stay, and an unedited open rule shows the pulled version.
    func testAStoreChangeReloadsWithoutLosingUnsavedEdits() throws {
        let fixture = try MailRulesViewModelFixture()
        let open = TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: Date())
        try fixture.store.saveMailRule(open)
        let model = fixture.makeViewModel()
        model.selectRule(id: open.id)
        model.draft?.name = "Typing a new name"

        let pulled = TestMailRules.block(.domain("y.com"), scope: .allAccounts, now: Date())
        try fixture.store.storeCoreMailRule(pulled)
        model.reloadKeepingUnsavedEdits()

        XCTAssertEqual(Set(model.visibleRules.map(\.id)), [open.id, pulled.id])
        XCTAssertEqual(model.draft?.name, "Typing a new name")

        model.selectRule(id: pulled.id)
        var renamed = pulled
        renamed.name = "Renamed elsewhere"
        renamed.updatedAt = pulled.updatedAt.addingTimeInterval(60)
        try fixture.store.storeCoreMailRule(renamed)
        model.reloadKeepingUnsavedEdits()
        XCTAssertEqual(model.draft?.name, "Renamed elsewhere")
    }

    /// Block and Unblock see each rule with the labels kept for other devices too.
    func testBlockAndUnblockSeeEveryRuleWithEveryLabelItNames() throws {
        let fixture = try MailRulesViewModelFixture()
        let rule = TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: Date())
        var labelled = TestMailRules.block(.sender("ann@x.com"), scope: .allAccounts, now: Date())
        labelled.labelIDs = ["global", "only-elsewhere"]
        try fixture.store.storeCoreMailRule(rule)
        try fixture.store.storeCoreMailRule(labelled)
        let rules = Dictionary(uniqueKeysWithValues: try BlockRuleOperations.blockableRules(in: fixture.store).map { ($0.id, $0) })
        XCTAssertEqual(rules[rule.id]?.labelIDs, [])
        XCTAssertEqual(rules[labelled.id]?.labelIDs, ["global", "only-elsewhere"])
        XCTAssertEqual(try fixture.store.mailRule(id: labelled.id)?.labelIDs, ["global"], "the stored rule keeps only this device's labels")
    }

    /// A save over a version another device saved meanwhile asks first. Reload takes theirs;
    /// Keep Mine keeps the fields changed here and takes theirs everywhere else.
    func testSavingOverAnotherDevicesChangeAsksAndNeverRevertsUntouchedFields() throws {
        let fixture = try MailRulesViewModelFixture()
        let rule = try MailRule.validated(
            id: "rule_shared", name: "Newsletters", scope: .allAccounts,
            conditions: [.init(field: .from, operator: .domainIs, value: "news.example")], actions: [.skipInbox],
            createdAt: Date(timeIntervalSince1970: 1_800_000_000), updatedAt: Date(timeIntervalSince1970: 1_800_000_000)
        )
        try fixture.store.storeCoreMailRule(rule)
        let model = fixture.makeViewModel()
        model.selectRule(id: rule.id)
        model.draft?.name = "Mine"

        var theirs = rule
        theirs.actions = [.skipInbox, .markAsRead]
        theirs.updatedAt = rule.updatedAt.addingTimeInterval(60)
        try fixture.store.storeCoreMailRule(theirs)
        model.reloadKeepingUnsavedEdits()
        XCTAssertEqual(model.draft?.name, "Mine")

        model.saveDraft()
        XCTAssertTrue(model.hasEditConflict)
        XCTAssertEqual(try fixture.store.mailRule(id: rule.id)?.name, "Newsletters", "nothing saved yet")

        model.resolveEditConflictKeepingMine()
        XCTAssertFalse(model.hasEditConflict)
        let saved = try XCTUnwrap(fixture.store.mailRule(id: rule.id))
        XCTAssertEqual(saved.name, "Mine")
        XCTAssertEqual(saved.actions, [.skipInbox, .markAsRead], "their action stays")

        model.draft?.name = "Mine again"
        theirs.name = "Theirs"
        theirs.updatedAt = Date().addingTimeInterval(3600)
        try fixture.store.storeCoreMailRule(theirs)
        model.saveDraft()
        XCTAssertTrue(model.hasEditConflict)
        model.resolveEditConflictByReloading()
        XCTAssertEqual(model.draft?.name, "Theirs")
        XCTAssertFalse(model.hasEditConflict)
    }

    func testStoreChangesCoalesceIntoOneReload() async throws {
        let fixture = try MailRulesViewModelFixture()
        let model = fixture.makeViewModel()
        let pulled = TestMailRules.block(.domain("y.com"), scope: .allAccounts, now: Date())
        try fixture.store.storeCoreMailRule(pulled)

        model.storeDidChange(after: .milliseconds(50))
        model.storeDidChange(after: .milliseconds(50))
        XCTAssertTrue(model.visibleRules.isEmpty, "not yet: changes settle first")
        try await Task.sleep(for: .milliseconds(300))
        XCTAssertEqual(model.visibleRules.map(\.id), [pulled.id])
    }

    func testAReloadKeepsANewRulesMessage() throws {
        let fixture = try MailRulesViewModelFixture()
        let model = fixture.makeViewModel()
        model.beginAddingRule()
        model.draft?.name = "No value yet"
        model.saveDraft()
        let message = try XCTUnwrap(model.validationMessage)

        model.reloadKeepingUnsavedEdits()

        XCTAssertEqual(model.validationMessage, message)
        XCTAssertNotNil(model.draft)
    }

    /// The editor shows Mute's thread condition read-only, named for the conversation.
    func testThreadConditionReadsAsTheConversation() {
        let condition = MailRuleCondition(field: .thread, operator: .threadIs, value: "root@x.com")
        XCTAssertEqual(
            MailRuleDraft(name: "Muted: Plans", scope: .allAccounts, conditions: [condition]).conversationConditionText,
            "Conversation: Plans"
        )
        XCTAssertEqual(
            MailRuleDraft(name: "Quiet thread", scope: .allAccounts, conditions: [condition]).conversationConditionText,
            "Conversation: Quiet thread"
        )
    }
}

private final class MailRulesViewModelFixture {
    let store: SQLiteMailStore
    let work = Account(
        id: AccountID("a"),
        displayName: "Work",
        email: EmailAddress("me@work.example"),
        imapHost: "imap.work.example",
        smtpHost: "smtp.work.example"
    )
    let personal = Account(
        id: AccountID("b"),
        displayName: "Personal",
        email: EmailAddress("me@personal.example"),
        imapHost: "imap.personal.example",
        smtpHost: "smtp.personal.example"
    )

    private let url: URL

    init() throws {
        url = SQLiteTestFiles.databaseURL("plainpost-rules-vm-labels")
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.removeBuiltInLabels()
        for account in [work, personal] {
            let source = try AccountMailSource(
                accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
            let inbox = Mailbox(
                id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                name: "Inbox", path: "INBOX", specialUse: "\\Inbox"
            )
            try store.cacheAccountSetup(account: account, inbox: inbox, source: source)
        }
        try store.saveMailLabel(try label(id: "global", title: "Global", scope: .allAccounts))
        try store.saveMailLabel(try label(
            id: "account-a",
            title: "Account A",
            scope: .account(work.id)
        ))
        try store.saveMailLabel(try label(
            id: "account-b",
            title: "Account B",
            scope: .account(personal.id)
        ))
    }

    deinit {
        let auditLogURL = store.auditLogURL
        FileManager.default.removeSQLiteDatabase(at: url)
        try? FileManager.default.removeItem(at: auditLogURL)
    }

    @MainActor
    func makeViewModel() -> MailRulesViewModel {
        MailRulesViewModel(
            store: store,
            processor: MailRuleProcessor(store: store),
            accounts: [work, personal]
        )
    }

    private func label(
        id: String,
        title: String,
        scope: MailLabelScope
    ) throws -> MailLabelDefinition {
        try MailLabelDefinition.validated(
            id: id,
            title: title,
            description: "",
            isSmartInboxEnabled: false,
            scope: scope
        )
    }
}
