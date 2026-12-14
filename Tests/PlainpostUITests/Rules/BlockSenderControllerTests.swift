import Combine
import Foundation
import PlainpostDB
import PlainpostCoreBridge
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostUI
import PlainpostCoreTestSupport

@MainActor
final class BlockSenderControllerTests: XCTestCase {
    /// Rules evaluate in the Go core, as in the apps. Without it they degrade to "no rule matched",
    /// and a test that a rule doesn't match (or doesn't silence) would pass without evaluating.
    override func setUp() async throws {
        try await super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    @MainActor
    private final class FakeRules {
        var rules: [MailRule] = []
        var junkCount = 14
        var applied: [(ruleID: String, availableAt: Date)] = []
        var cancelledRunIDs: [String] = []
        var saveError: Error?
        var applyError: Error?
        var cancelError: Error?
        var deleteError: Error?
        var failedItems = 0
        /// How many of the queued moves had already started when Undo cancelled the run.
        var alreadyMoved = 0
        /// Runs inside `applyExisting`, to move a fake clock while the queueing "takes time".
        var duringApply: () -> Void = {}
        var rulesReads = 0

        func operations() -> BlockRuleOperations {
            BlockRuleOperations(
                rules: { self.rulesReads += 1; return self.rules },
                save: { rule in
                    if let error = self.saveError { throw error }
                    self.rules.removeAll { $0.id == rule.id }
                    self.rules.append(rule)
                },
                delete: { id in
                    if let error = self.deleteError { throw error }
                    self.rules.removeAll { $0.id == id }
                },
                previewExisting: { rule in
                    MailRuleExistingPreview(
                        ruleID: rule.id,
                        matches: (0..<self.junkCount).map {
                            MailRuleExistingMatch(
                                messageID: MessageID("m\($0)"), accountID: AccountID("acc_a"),
                                subject: "s", sender: EmailAddress("bob@x.com"), actions: [.moveToJunk]
                            )
                        },
                        countsByAccount: [:]
                    )
                },
                applyExisting: { rule, availableAt in
                    self.duringApply()
                    if let error = self.applyError { throw error }
                    self.applied.append((rule.id, availableAt))
                    let moved = (0..<self.junkCount).map { MessageID("m\($0)") }
                    return MailRuleRun(
                        id: "run-1", ruleID: rule.id, messageIDs: moved,
                        totalItemCount: moved.count, enqueuedItemCount: moved.count,
                        completedItemCount: 0, failedItemCount: self.failedItems
                    )
                },
                cancelExisting: { runID in
                    if let error = self.cancelError { throw error }
                    self.cancelledRunIDs.append(runID)
                    return MailRuleRunCancellation(restored: self.junkCount - self.alreadyMoved, alreadyMoved: self.alreadyMoved)
                },
                policy: TestCoreGrammar.mailRules
            )
        }
    }

    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private let storeChanges = PassthroughSubject<MailStoreChangeScope, Never>()

    private func controller(_ fake: FakeRules) -> BlockSenderController {
        BlockSenderController(
            operations: fake.operations(), now: { self.now },
            sleep: { _ in try await Task.sleep(for: .seconds(3600)) },
            storeChanges: storeChanges.eraseToAnyPublisher()
        )
    }

    func testSheetTitlesCountAndToggle() {
        let fake = FakeRules()
        let blocks = controller(fake)

        blocks.begin(target: .sender("Bob@X.com"), messageID: "m0")
        XCTAssertEqual(blocks.sheet?.title, "Block bob@x.com?")
        XCTAssertEqual(blocks.sheet?.existingToggleTitle, "Also move 14 existing messages to Junk")
        XCTAssertEqual(blocks.sheet?.footnote, "Future mail from them goes to Junk.")
        XCTAssertEqual(blocks.sheet?.moveExisting, true)

        blocks.cancel()
        fake.junkCount = 0
        blocks.begin(target: .domain("x.com"), messageID: "m0")
        XCTAssertEqual(blocks.sheet?.title, "Block everyone at x.com?")
        XCTAssertEqual(blocks.sheet?.showsExistingToggle, false)

        fake.junkCount = 1
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        XCTAssertEqual(blocks.sheet?.existingToggleTitle, "Also move 1 existing message to Junk")
    }

    /// While VoiceOver runs, the toast and its Undo last long enough to reach; the existing
    /// mail waits as long.
    func testVoiceOverGetsALongerUndoWindow() {
        let fake = FakeRules()
        let blocks = controller(fake)
        blocks.isVoiceOverRunning = { true }

        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        let deadline = now.addingTimeInterval(BlockSenderController.voiceOverUndoWindow)
        XCTAssertEqual(fake.applied.map(\.availableAt), [deadline])
        XCTAssertEqual(blocks.toast?.expiresAt, deadline)
    }

    func testConfirmSavesTheRuleDefersExistingMailAndShowsUndo() {
        let fake = FakeRules()
        var changes = 0
        let blocks = controller(fake)
        blocks.isVoiceOverRunning = { false }
        blocks.onRulesChanged = { changes += 1 }

        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        XCTAssertNil(blocks.sheet)
        XCTAssertEqual(fake.rules.map(\.name), ["Blocked: bob@x.com"])
        XCTAssertEqual(fake.applied.map(\.availableAt), [now.addingTimeInterval(BlockSenderController.undoWindow)])
        XCTAssertEqual(blocks.toast?.title, "Blocked bob@x.com")
        XCTAssertEqual(blocks.toast?.runID, "run-1")
        XCTAssertEqual(blocks.blockRuleID(sender: "BOB@x.com", accountID: AccountID("acc_a")), fake.rules.first?.id)
        XCTAssertEqual(changes, 1)
    }

    func testConfirmWithoutExistingMailMovesNothing() {
        let fake = FakeRules()
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.setMoveExisting(false)
        blocks.confirm()

        XCTAssertTrue(fake.applied.isEmpty)
        XCTAssertNil(blocks.toast?.runID)
    }

    func testUndoDeletesTheRuleAndCancelsTheRun() {
        let fake = FakeRules()
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        blocks.undo()

        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertEqual(fake.cancelledRunIDs, ["run-1"])
        XCTAssertNil(blocks.toast)
        XCTAssertNil(blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a")))
    }

    /// A block is a host kind on the undo ledger (A6) while its toast shows: Z undoes it, and its entry goes with the
    /// toast (dismissed, or its window over), since its moves start then.
    func testLedgerZUndoesTheBlockWhileItsToastShows() async {
        let fake = FakeRules()
        let blocks = controller(fake)
        let ledger = UndoLedger(transport: nil)
        ledger.now = { self.now }
        blocks.undoLedger = ledger
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        let entry = ledger.newestOpen()
        XCTAssertEqual(entry?.hostKind, .block)
        XCTAssertEqual(entry?.title, "Blocked bob@x.com")
        XCTAssertEqual(entry?.expiresAt, blocks.toast?.expiresAt, "open exactly the toast's window")
        XCTAssertTrue(ledger.undoNewest())
        for _ in 0..<40 { await Task.yield() }
        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertEqual(fake.cancelledRunIDs, ["run-1"])
        XCTAssertNil(blocks.toast)
        XCTAssertFalse(ledger.canUndo)

        blocks.begin(target: .sender("ann@x.com"), messageID: "m1")
        blocks.confirm()
        XCTAssertTrue(ledger.canUndo)
        blocks.dismissToast()
        XCTAssertFalse(ledger.canUndo, "the toast went: so did its entry")
    }

    func testUnblockDeletesTheRuleAndLeavesJunkAlone() {
        let fake = FakeRules()
        fake.rules = [TestMailRules.block(.domain("x.com"), scope: .allAccounts, now: now)]
        let blocks = controller(fake)

        blocks.unblock(ruleID: fake.rules[0].id)

        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertTrue(fake.cancelledRunIDs.isEmpty)
    }

    /// Two devices that each blocked bob before syncing leave two copies: Unblock removes
    /// both, and leaves a block of someone else, or of bob in one account only, alone.
    func testUnblockRemovesEveryCopyOfTheSameBlock() {
        let fake = FakeRules()
        let first = TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: now)
        let copy = TestMailRules.block(.sender("Bob@X.com"), scope: .allAccounts, now: now)
        let other = TestMailRules.block(.sender("eve@x.com"), scope: .allAccounts, now: now)
        let oneAccount = TestMailRules.block(.sender("bob@x.com"), scope: .account(AccountID("acc_a")), now: now)
        fake.rules = [first, copy, other, oneAccount]
        let blocks = controller(fake)

        blocks.unblock(ruleID: copy.id)

        XCTAssertEqual(Set(fake.rules.map(\.id)), [other.id, oneAccount.id])
    }

    func testASaveFailureIsReportedAndNothingElseHappens() {
        let fake = FakeRules()
        fake.saveError = PlainpostError.validationFailed("disk full")
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        XCTAssertEqual(blocks.failure, "Couldn't block bob@x.com.")
        XCTAssertTrue(fake.applied.isEmpty)
        XCTAssertNil(blocks.toast)
    }

    func testTheToastGoesAwayAfterTheUndoWindow() async throws {
        let fake = FakeRules()
        let blocks = BlockSenderController(
            operations: fake.operations(), now: { self.now }, sleep: { _ in },
            storeChanges: storeChanges.eraseToAnyPublisher()
        )
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()
        for _ in 0..<20 where blocks.toast != nil { await Task.yield() }
        XCTAssertNil(blocks.toast)
        XCTAssertTrue(fake.cancelledRunIDs.isEmpty, "expiring is not undoing")
    }

    // The menu builds its entries for every message and asks again each time.

    func testBlockRuleIDMatchesTheSenderInAnyCase() {
        let fake = FakeRules()
        fake.rules = [
            TestMailRules.block(.sender("Deals@Shop.example"), scope: .allAccounts, now: now),
            TestMailRules.block(.domain("Promo.Example"), scope: .allAccounts, now: now),
        ]
        let blocks = controller(fake)

        XCTAssertEqual(blocks.blockRuleID(sender: "Deals@Shop.example", accountID: AccountID("acc_a")), fake.rules[0].id)
        XCTAssertEqual(blocks.blockRuleID(sender: "DEALS@SHOP.EXAMPLE", accountID: AccountID("acc_a")), fake.rules[0].id)
        XCTAssertEqual(blocks.blockRuleID(sender: "News@Mail.Promo.Example", accountID: AccountID("acc_a")), fake.rules[1].id)
        XCTAssertNil(blocks.blockRuleID(sender: "Deals@Other.example", accountID: AccountID("acc_a")))
    }

    func testAskingAgainDoesNotReadTheRulesAgain() {
        let fake = FakeRules()
        fake.rules = [TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: now)]
        let blocks = controller(fake)

        for _ in 0..<50 {
            XCTAssertNotNil(blocks.blockRuleID(sender: "Bob@X.com", accountID: AccountID("acc_a")))
            XCTAssertNil(blocks.blockRuleID(sender: "amy@y.com", accountID: AccountID("acc_a")))
        }

        XCTAssertEqual(fake.rulesReads, 1)
    }

    func testTheUsersOwnAddressIsNeverBlockedAndCostsNoRead() {
        let fake = FakeRules()
        fake.rules = [TestMailRules.block(.domain("x.com"), scope: .allAccounts, now: now)]
        let blocks = controller(fake)
        blocks.ownAddresses = { ["me@x.com"] }

        XCTAssertNil(blocks.blockRuleID(sender: "Me@X.com", accountID: AccountID("acc_a")))
        XCTAssertEqual(fake.rulesReads, 0)
        XCTAssertNotNil(blocks.blockRuleID(sender: "amy@x.com", accountID: AccountID("acc_a")))
    }

    func testARuleChangeElsewhereRefreshesTheIndex() {
        let fake = FakeRules()
        let blocks = controller(fake)
        XCTAssertNil(blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a")))

        // Mailbox traffic isn't a rule change.
        fake.rules = [TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: now)]
        storeChanges.send(.mailbox)
        storeChanges.send(.operations)
        XCTAssertNil(blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a")))
        XCTAssertEqual(fake.rulesReads, 1)

        // A rule write (the store posts `.all`, or `.accounts` when an account and its rules go).
        storeChanges.send(.all)
        XCTAssertNotNil(blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a")))
        XCTAssertEqual(fake.rulesReads, 2)

        fake.rules = []
        storeChanges.send(.accounts)
        XCTAssertNil(blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a")))
        XCTAssertEqual(fake.rulesReads, 3)
    }

    func testUnblockMakesTheSenderBlockableAgain() {
        let fake = FakeRules()
        fake.rules = [TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: now)]
        let blocks = controller(fake)
        let ruleID = blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a"))
        XCTAssertNotNil(ruleID)

        blocks.unblock(ruleID: ruleID!)

        XCTAssertNil(blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a")))
    }

    // Undo must not claim what it did not do.

    func testUndoKeepsTheRuleAndTheToastWhenTheMovesCannotBeCancelled() {
        let fake = FakeRules()
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()
        fake.cancelError = PlainpostError.validationFailed("database is locked")

        blocks.undo()

        XCTAssertEqual(fake.rules.count, 1, "the rule stays while the moves could not be cancelled")
        XCTAssertNotNil(blocks.toast, "the toast stays, so Undo can be tried again")
        XCTAssertEqual(blocks.failure, "Couldn't undo blocking bob@x.com. It is still blocked.")

        fake.cancelError = nil
        blocks.failure = nil
        blocks.undo()
        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertNil(blocks.toast)
        XCTAssertNil(blocks.failure)
    }

    func testUndoSaysSoWhenTheRuleCannotBeDeletedAfterTheMovesWereCancelled() {
        let fake = FakeRules()
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()
        fake.deleteError = PlainpostError.validationFailed("database is locked")

        blocks.undo()

        XCTAssertEqual(fake.cancelledRunIDs, ["run-1"])
        XCTAssertEqual(fake.rules.count, 1)
        XCTAssertNotNil(blocks.toast)
        XCTAssertEqual(blocks.failure, "Couldn't remove the rule that blocks bob@x.com.")

        // The moves are already cancelled, so trying again only deletes the rule.
        fake.deleteError = nil
        blocks.failure = nil
        blocks.undo()
        XCTAssertEqual(fake.cancelledRunIDs, ["run-1"])
        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertNil(blocks.toast)
    }

    func testUndoReportsMessagesThatAlreadyMoved() {
        let fake = FakeRules()
        fake.alreadyMoved = 5
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        blocks.undo()

        XCTAssertTrue(fake.rules.isEmpty, "the block itself is still taken back")
        XCTAssertEqual(blocks.failure, "Unblocked, but 5 messages had already moved to Junk.")
    }

    func testARetriedUndoStillReportsMessagesThatAlreadyMoved() {
        let fake = FakeRules()
        fake.alreadyMoved = 3
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()
        fake.deleteError = PlainpostError.validationFailed("database is locked")
        blocks.undo()
        XCTAssertEqual(blocks.failure, "Couldn't remove the rule that blocks bob@x.com.")

        fake.deleteError = nil
        fake.alreadyMoved = 99 // a second cancel must not be asked, so this is never read
        blocks.undo()

        XCTAssertEqual(fake.cancelledRunIDs, ["run-1"], "the moves were cancelled once")
        XCTAssertEqual(blocks.failure, "Unblocked, but 3 messages had already moved to Junk.")
    }

    func testAnUndoInTimeSaysNothingWasLate() {
        let fake = FakeRules()
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()
        blocks.undo()
        XCTAssertNil(blocks.failure)
    }

    // Moving existing mail can fail part way.

    func testAFailedMoveIsReportedAndTheBlockStays() {
        let fake = FakeRules()
        fake.applyError = PlainpostError.validationFailed("source changed")
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        XCTAssertEqual(fake.rules.count, 1)
        XCTAssertEqual(blocks.failure, "Blocked bob@x.com, but its existing messages couldn't be moved to Junk.")
        XCTAssertEqual(blocks.toast?.title, "Blocked bob@x.com")
        XCTAssertNil(blocks.toast?.runID, "nothing is left queued to undo")
    }

    /// The core refused the run (#82): the block stays and the reason is the shared copy, with nothing to undo.
    func testARefusedMoveSaysWhy() {
        let fake = FakeRules()
        fake.applyError = MailRuleRunRefusal.differentNodes
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        XCTAssertEqual(fake.rules.count, 1)
        XCTAssertEqual(
            blocks.failure,
            "Blocked bob@x.com, but its existing messages couldn't be moved to Junk. "
                + MailRulesViewModel.message(for: .differentNodes)
        )
        XCTAssertNil(blocks.toast?.runID)
    }

    func testMessagesThatFailedToQueueAreReportedAndUndoStillCoversTheRest() {
        let fake = FakeRules()
        fake.failedItems = 2
        let blocks = controller(fake)
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        XCTAssertEqual(blocks.failure, "Blocked bob@x.com, but 2 existing messages couldn't be moved to Junk.")
        XCTAssertEqual(blocks.toast?.runID, "run-1")
        blocks.undo()
        XCTAssertEqual(fake.cancelledRunIDs, ["run-1"])
    }

    // Blocking yourself.

    func testYourOwnAddressCannotBeBlocked() {
        let fake = FakeRules()
        let blocks = controller(fake)
        blocks.ownAddresses = { ["me@mine.example"] }

        blocks.begin(target: .sender("Me@Mine.example"), messageID: "m0")

        XCTAssertNil(blocks.sheet)
        XCTAssertEqual(blocks.failure, "You can't block your own address.")
        XCTAssertTrue(fake.rules.isEmpty)
    }

    func testADomainThatIsOrContainsYourOwnAddressCannotBeBlocked() {
        let fake = FakeRules()
        let blocks = controller(fake)
        blocks.ownAddresses = { ["me@mail.mine.example"] }

        for domain in ["mail.mine.example", "Mine.example", "@example"] {
            blocks.failure = nil
            blocks.begin(target: .domain(domain), messageID: "m0")
            XCTAssertNil(blocks.sheet, domain)
            XCTAssertNotNil(blocks.failure, domain)
        }
        XCTAssertEqual(blocks.failure, "You can't block example, because it includes your own address.")

        // Another domain, and a lookalike that only shares a suffix as text, are fine.
        blocks.failure = nil
        blocks.begin(target: .domain("other.example"), messageID: "m0")
        XCTAssertNotNil(blocks.sheet)
        blocks.cancel()
        blocks.begin(target: .domain("ine.example"), messageID: "m0")
        XCTAssertNotNil(blocks.sheet)
        XCTAssertNil(blocks.failure)
    }

    // The block rule is exactly what Block makes.

    func testAHandMadeJunkAndLabelRuleIsNotOfferedForUnblock() throws {
        let fake = FakeRules()
        fake.rules = [try MailRule.validated(
            name: "Bob to Junk and Travel", scope: .allAccounts,
            conditions: [.init(field: .from, operator: .emailIs, value: "bob@x.com")],
            actions: [.moveToJunk, .suppressNotification], labelIDs: ["travel"]
        )]
        let blocks = controller(fake)

        XCTAssertNil(blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a")))
    }

    // Sync Node accounts.

    /// Whether a Sync Node account's mail counts is the core's (CR-9: PreviewRuleOnExisting routes each account;
    /// Services/PlainpostGo core/engine/device rules_route_test.go): the sheet shows the preview it answers, asked
    /// once per Block.
    func testNodeAccountsCountAsTheCorePreviewsThem() {
        let fake = FakeRules()
        var asked = 0
        var nodeRunsRules = false
        var operations = fake.operations()
        operations.previewExisting = { rule in
            asked += 1
            return MailRuleExistingPreview(
                ruleID: rule.id,
                matches: nodeRunsRules
                    ? [MailRuleExistingMatch(messageID: MessageID("n1"), accountID: AccountID("acc_node"), subject: "s", sender: EmailAddress("bob@x.com"), actions: [.moveToJunk])]
                    : [],
                countsByAccount: [:],
                nodeAccountIDs: nodeRunsRules ? [AccountID("acc_node")] : []
            )
        }
        let blocks = BlockSenderController(operations: operations, storeChanges: storeChanges.eraseToAnyPublisher())
        blocks.begin(target: .sender("bob@x.com"), messageID: "m")
        XCTAssertEqual(blocks.sheet?.showsExistingToggle, false, "the core left the Node account out")

        nodeRunsRules = true
        blocks.begin(target: .sender("bob@x.com"), messageID: "m")
        XCTAssertEqual(blocks.sheet?.existingCount, 1)
        XCTAssertEqual(asked, 2)
    }

    private func previewing(_ matches: [(String, Bool)]) -> BlockRuleOperations {
        var operations = FakeRules().operations()
        operations.previewExisting = { rule in
            MailRuleExistingPreview(
                ruleID: rule.id,
                matches: matches.enumerated().map { index, match in
                    MailRuleExistingMatch(messageID: MessageID("m\(index)"), accountID: AccountID(match.0), subject: "s",
                                          sender: EmailAddress("bob@x.com"), actions: [.moveToJunk])
                },
                countsByAccount: [:],
                nodeAccountIDs: Set(matches.filter(\.1).map { AccountID($0.0) })
            )
        }
        return operations
    }

    /// Direct mail is counted exactly; a Sync Node's share is an estimate (it skips mail a
    /// rule already acted on), and the sheet says the Node moves it.
    func testTheSheetSaysUpToWhenASyncNodeMovesSomeOfThem() {
        let direct = BlockSenderController(operations: previewing([("acc_a", false), ("acc_a", false)]), storeChanges: storeChanges.eraseToAnyPublisher())
        direct.begin(target: .sender("bob@x.com"), messageID: "m")
        XCTAssertEqual(direct.sheet?.existingToggleTitle, "Also move 2 existing messages to Junk")
        XCTAssertNil(direct.sheet?.existingNote)

        let node = BlockSenderController(operations: previewing([("acc_node", true)]), storeChanges: storeChanges.eraseToAnyPublisher())
        node.begin(target: .sender("bob@x.com"), messageID: "m")
        XCTAssertEqual(node.sheet?.existingToggleTitle, "Also move up to 1 existing message to Junk")
        XCTAssertEqual(node.sheet?.existingNote, "Your own server moves them, except mail a rule already acted on.")

        let mixed = BlockSenderController(operations: previewing([("acc_a", false), ("acc_node", true), ("acc_node", true)]), storeChanges: storeChanges.eraseToAnyPublisher())
        mixed.begin(target: .sender("bob@x.com"), messageID: "m")
        XCTAssertEqual(mixed.sheet?.existingToggleTitle, "Also move up to 3 existing messages to Junk")
        XCTAssertEqual(mixed.sheet?.existingNote, "Your own server moves the ones on its accounts, except mail a rule already acted on.")
    }

    /// An Undo that couldn't stop the Node for sure says "up to".
    func testAnUndoTheSyncNodeMayHaveBeatenSaysUpTo() {
        var operations = previewing([("acc_node", true), ("acc_node", true), ("acc_node", true)])
        operations.cancelExisting = { _ in MailRuleRunCancellation(restored: 0, alreadyMoved: 1, mayHaveMoved: 2) }
        let blocks = BlockSenderController(operations: operations, storeChanges: storeChanges.eraseToAnyPublisher())
        blocks.begin(target: .sender("bob@x.com"), messageID: "m")
        blocks.confirm()
        blocks.undo()
        XCTAssertNil(blocks.toast)
        XCTAssertEqual(blocks.failure, "Unblocked, but up to 3 messages may already have moved to Junk.")
    }

    // Block and Unblock over the real rule store.

    private func storeOperations(_ store: SQLiteMailStore) -> BlockRuleOperations {
        BlockRuleOperations(
            rules: { try BlockRuleOperations.blockableRules(in: store) },
            save: { try store.saveMailRule($0) },
            delete: { try store.deleteMailRule(id: $0) },
            previewExisting: { rule in MailRuleExistingPreview(ruleID: rule.id, matches: [], countsByAccount: [:]) },
            applyExisting: { rule, _ in
                MailRuleRun(id: "", ruleID: rule.id, messageIDs: [], totalItemCount: 0, enqueuedItemCount: 0,
                            completedItemCount: 0, failedItemCount: 0)
            },
            cancelExisting: { _ in MailRuleRunCancellation(restored: 0, alreadyMoved: 0) },
            policy: TestCoreGrammar.mailRules
        )
    }

    private func ruleStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("plainpost-block")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    /// A rule that also applies a label this device doesn't have (it is kept for another
    /// device) is not a plain block rule: the menu doesn't offer Unblock for it, and
    /// unblocking a plain copy of the same block leaves it alone.
    func testARuleWithAnotherDevicesLabelIsNotAPlainBlockRule() throws {
        let store = try ruleStore()
        let labelled = TestMailRules.block(.sender("bob@x.com"), scope: .allAccounts, now: now)
        var withLabel = labelled
        withLabel.labelIDs = ["label-on-the-mac"]
        try store.storeCoreMailRule(withLabel)
        XCTAssertEqual(try store.mailRule(id: labelled.id)?.labelIDs, [], "the label isn't on this device")
        let blocks = BlockSenderController(operations: storeOperations(store), storeChanges: storeChanges.eraseToAnyPublisher())

        XCTAssertNil(blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a")))
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.setMoveExisting(false)
        blocks.confirm()
        let plain = try XCTUnwrap(blocks.blockRuleID(sender: "bob@x.com", accountID: AccountID("acc_a")))
        XCTAssertNotEqual(plain, labelled.id)

        blocks.unblock(ruleID: plain)
        XCTAssertNil(try store.mailRule(id: plain))
        XCTAssertNotNil(try store.mailRule(id: labelled.id), "Unblock never deletes a richer rule")
    }

    // The toast ends when the moves become cancellable no longer.

    func testTheToastEndsAtTheInstantTheMovesBecomeAvailable() async {
        final class Clock: @unchecked Sendable { var current: Date; init(_ date: Date) { current = date } }
        final class Slept: @unchecked Sendable { var durations: [Duration] = [] }
        let clock = Clock(now)
        let slept = Slept()
        let fake = FakeRules()
        fake.duringApply = { clock.current = clock.current.addingTimeInterval(3) }
        let blocks = BlockSenderController(
            operations: fake.operations(), now: { clock.current },
            sleep: { slept.durations.append($0) },
            storeChanges: storeChanges.eraseToAnyPublisher()
        )
        blocks.begin(target: .sender("bob@x.com"), messageID: "m0")
        blocks.confirm()

        XCTAssertEqual(fake.applied.map(\.availableAt), [now.addingTimeInterval(8)])
        XCTAssertEqual(blocks.toast?.expiresAt, now.addingTimeInterval(8))
        for _ in 0..<20 where slept.durations.isEmpty { await Task.yield() }
        // Queueing took 3 s of the 8, so the toast has 5 s left, not a fresh 8.
        XCTAssertEqual(slept.durations, [.seconds(5)])
    }
}
