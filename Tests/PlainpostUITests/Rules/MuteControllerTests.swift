import Combine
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
final class MuteControllerTests: XCTestCase {
    /// Rules evaluate in the Go core, as in the apps. Without it they degrade to "no rule matched",
    /// and a test that a rule doesn't match (or doesn't silence) would pass without evaluating.
    override func setUp() async throws {
        try await super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    @MainActor
    private final class Fake {
        var rules: [MailRule] = []
        var saveError: Error?
        var deleteError: Error?
        var deleted: [String] = []
        var previewCalls = 0
        var applyCalls = 0
        /// The conversations marked Done, each with its Undo hook.
        var done: [(messageID: String, onUndo: @MainActor () -> Void)] = []
        var undoneDone = 0

        /// Done's own Undo (its toast or Z): the Done goes back and its hook runs.
        func undoTheDone() {
            guard let last = done.popLast() else { return }
            undoneDone += 1
            last.onUndo()
        }
        var movedToInbox: [String] = []

        func operations() -> BlockRuleOperations {
            BlockRuleOperations(
                rules: { self.rules },
                save: { rule in
                    if let error = self.saveError { throw error }
                    self.rules.removeAll { $0.id == rule.id }
                    self.rules.append(rule)
                },
                delete: { id in
                    if let error = self.deleteError { throw error }
                    self.deleted.append(id)
                    self.rules.removeAll { $0.id == id }
                },
                previewExisting: { rule in
                    self.previewCalls += 1
                    return MailRuleExistingPreview(ruleID: rule.id, matches: [], countsByAccount: [:])
                },
                applyExisting: { rule, _ in
                    self.applyCalls += 1
                    return MailRuleRun(id: "", ruleID: rule.id, messageIDs: [], totalItemCount: 0, enqueuedItemCount: 0,
                                       completedItemCount: 0, failedItemCount: 0)
                },
                cancelExisting: { _ in MailRuleRunCancellation(restored: 0, alreadyMoved: 0) },
                policy: TestCoreGrammar.mailRules
            )
        }

        /// Wires the controller as the root view does: Done with an Undo that runs its hook.
        func connect(_ mute: MuteController) {
            mute.markDone = { messageID, onUndo in
                self.done.append((messageID, onUndo))
                return true
            }
            mute.moveToInbox = { self.movedToInbox.append($0) }
        }
    }

    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let account = AccountID("acc_a")
    private let storeChanges = PassthroughSubject<MailStoreChangeScope, Never>()

    private func controller(_ fake: Fake) -> MuteController {
        let mute = MuteController(
            operations: fake.operations(), now: { self.now },
            storeChanges: storeChanges.eraseToAnyPublisher()
        )
        mute.isVoiceOverRunning = { false }
        fake.connect(mute)
        return mute
    }

    private var thread: MuteTarget { .thread(rootMessageID: "<Root@x.com>", subject: "Plans", accountID: account) }

    func testMuteThreadSavesRuleAndMarksDone() async {
        let fake = Fake()
        let mute = controller(fake)
        var changes = 0
        mute.onRulesChanged = { changes += 1 }

        await mute.mute(thread, conversationMessageID: "m1")

        XCTAssertEqual(fake.rules.map(\.name), ["Muted: Plans"])
        XCTAssertEqual(fake.rules.first?.scope, .account(account))
        XCTAssertEqual(fake.rules.first?.actions, [.skipInbox, .suppressNotification])
        XCTAssertEqual(fake.done.map(\.messageID), ["m1"])
        XCTAssertNil(mute.toast, "Done's own toast says Muted")
        XCTAssertEqual(mute.threadRule(rootMessageID: "root@x.com", accountID: nil)?.id, fake.rules.first?.id)
        XCTAssertTrue(mute.isMuted(thread))
        XCTAssertEqual(changes, 1)
        XCTAssertEqual(fake.previewCalls + fake.applyCalls, 0, "no rule is run on existing mail")
    }

    /// One conversation in two accounts (mail to both addresses): muting it in one account doesn't
    /// mute the other's, so muting there saves its own rule, and each account finds its own mute.
    func testMutingTheSameConversationInASecondAccountSavesItsOwnRule() async {
        let fake = Fake()
        let mute = controller(fake)
        let other = MuteTarget.thread(rootMessageID: "<Root@x.com>", subject: "Plans", accountID: AccountID("acc_b"))

        await mute.mute(thread, conversationMessageID: "m1")
        XCTAssertFalse(mute.isMuted(other), "muted in acc_a only")

        await mute.mute(other, conversationMessageID: "m2")

        XCTAssertEqual(fake.rules.map(\.scope), [.account(account), .account(AccountID("acc_b"))])
        XCTAssertEqual(fake.done.map(\.messageID), ["m1", "m2"])
        XCTAssertEqual(mute.rule(for: thread)?.id, fake.rules.first?.id)
        XCTAssertEqual(mute.rule(for: other)?.id, fake.rules.last?.id, "Unmute in acc_b removes acc_b's rule")
    }

    /// Undo of Mute is Done's Undo ("Muted · Undo", or Z): the conversation returns and the
    /// Done's hook deletes the rule, once; nothing ran on existing mail.
    func testUndoDeletesTheRuleAndRestoresTheConversation() async {
        let fake = Fake()
        let mute = controller(fake)
        await mute.mute(thread, conversationMessageID: "m1")
        let ruleID = fake.rules.first?.id

        fake.undoTheDone()

        XCTAssertEqual(fake.undoneDone, 1)
        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertEqual(fake.deleted, [ruleID].compactMap { $0 }, "deleted once")
        XCTAssertFalse(mute.isMuted(thread))
        XCTAssertEqual(fake.previewCalls + fake.applyCalls, 0)
        XCTAssertNil(mute.toast)
    }

    /// A sender mute's toast, then ⇧M on a conversation within its window: the sender toast
    /// goes, and an Undo for it (late, from a stale view) deletes only the sender's rule. The
    /// thread mute and its Done stand.
    func testSenderToastUndoNeverTouchesALaterThreadMute() async throws {
        let fake = Fake()
        let mute = controller(fake)
        await mute.mute(.sender(address: "news@shop.com"), conversationMessageID: nil)
        let senderToast = try XCTUnwrap(mute.toast)

        await mute.mute(thread, conversationMessageID: "m1")
        XCTAssertNil(mute.toast, "Done's toast takes over")

        await mute.undoMute(ruleID: senderToast.ruleID)

        XCTAssertEqual(fake.rules.map(\.name), ["Muted: Plans"])
        XCTAssertEqual(fake.done.map(\.messageID), ["m1"], "the Done stands")
        XCTAssertEqual(fake.undoneDone, 0)
        XCTAssertTrue(mute.isMuted(thread))
    }

    func testMuteSenderDoesNotTouchExistingMail() async throws {
        let fake = Fake()
        let mute = controller(fake)

        await mute.mute(.sender(address: "News@Shop.com"), conversationMessageID: "m1")

        XCTAssertEqual(fake.rules.map(\.name), ["Muted: news@shop.com"])
        XCTAssertEqual(fake.rules.first?.scope, .allAccounts)
        XCTAssertTrue(fake.done.isEmpty, "existing mail stays where it is")
        XCTAssertEqual(fake.previewCalls + fake.applyCalls, 0)
        XCTAssertEqual(mute.toast?.title, "Muted news@shop.com")
        XCTAssertNotNil(mute.rule(for: .sender(address: "news@shop.com")))

        await mute.undoMute(ruleID: try XCTUnwrap(mute.toast).ruleID)
        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertNil(mute.toast)
        XCTAssertEqual(fake.undoneDone, 0)
    }

    /// A sender's mute is a host kind on the undo ledger (A6) while its toast shows: Z deletes its rule. A
    /// conversation's mute goes with Done's entry instead, so it adds none of its own.
    func testLedgerZUndoesASendersMuteWhileItsToastShows() async {
        let fake = Fake()
        let mute = controller(fake)
        let ledger = UndoLedger(transport: nil)
        ledger.now = { self.now }
        mute.undoLedger = ledger

        await mute.mute(.sender(address: "News@Shop.com"), conversationMessageID: "m1")
        let entry = ledger.newestOpen()
        XCTAssertEqual(entry?.hostKind, .mute)
        XCTAssertEqual(entry?.title, "Muted news@shop.com")
        XCTAssertEqual(entry?.expiresAt, mute.toast?.expiresAt)
        XCTAssertTrue(ledger.undoNewest())
        for _ in 0..<40 { await Task.yield() }
        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertNil(mute.toast)
        XCTAssertFalse(ledger.canUndo)

        await mute.mute(thread, conversationMessageID: "m1")
        XCTAssertFalse(ledger.canUndo, "Done's entry undoes a conversation's mute")
    }

    /// In the window's toast slot: a newer toast in its place hides it but leaves Z its mute until the window ends;
    /// its time running out (or a dismiss) ends both.
    func testAReplacedMuteToastKeepsItsUndoAndAnExpiredOneDoesNot() async throws {
        let fake = Fake()
        let mute = controller(fake)
        let ledger = UndoLedger(transport: nil)
        ledger.now = { self.now }
        mute.undoLedger = ledger
        let presenter = PlainpostToastPresenter()
        presenter.sleep = { _ in try? await Task.sleep(for: .seconds(3600)) }

        await mute.mute(.sender(address: "a@x.com"), conversationMessageID: nil)
        presenter.show(MailToasts.mute(try XCTUnwrap(mute.toast), controller: mute))
        presenter.show(PlainpostToastItem(id: "newer", message: "Done"))
        XCTAssertNil(mute.toast, "the newer toast took its place")
        XCTAssertEqual(ledger.newestOpen()?.hostKind, .mute, "Z still undoes it")

        await mute.mute(.sender(address: "b@x.com"), conversationMessageID: nil)
        presenter.show(MailToasts.mute(try XCTUnwrap(mute.toast), controller: mute))
        presenter.dismiss()
        XCTAssertNil(mute.toast)
        XCTAssertNotEqual(ledger.newestOpen()?.title, "Muted b@x.com", "gone with its toast")
    }

    func testMutingYourOwnAddressIsRefused() async {
        let fake = Fake()
        let mute = controller(fake)
        mute.ownAddresses = { ["me@x.com"] }

        await mute.mute(.sender(address: "Me@X.com"), conversationMessageID: nil)

        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertEqual(mute.failure, "You can't mute your own address.")
    }

    /// A conversation already Done gets its rule and Mute's own toast.
    func testMutingADoneConversationShowsItsOwnToast() async {
        let fake = Fake()
        let mute = controller(fake)
        mute.markDone = { _, _ in false }

        await mute.mute(thread, conversationMessageID: "m1")

        XCTAssertEqual(fake.rules.count, 1)
        XCTAssertEqual(mute.toast?.title, "Muted")
        XCTAssertEqual(mute.toast?.expiresAt, now.addingTimeInterval(BlockSenderController.undoWindow))
    }

    func testUnmuteThreadDeletesRuleAndMovesBackToInbox() async {
        let fake = Fake()
        let mute = controller(fake)
        // Two devices muted the same conversation before syncing.
        let copy = TestMailRules.mute(thread, now: now)
        fake.rules = [TestMailRules.mute(thread, now: now), copy,
                      TestMailRules.mute(.sender(address: "a@x.com"), now: now)]
        mute.reload()
        let ruleID = try? XCTUnwrap(mute.threadRule(rootMessageID: "root@x.com", accountID: nil)?.id)

        await mute.unmute(ruleID: ruleID ?? "", restoreToInboxMessageID: "m1")

        XCTAssertEqual(fake.rules.map(\.name), ["Muted: a@x.com"], "every copy goes, the sender mute stays")
        XCTAssertEqual(fake.movedToInbox, ["m1"])
        XCTAssertFalse(mute.isMuted(thread))
    }

    func testUnmuteSenderLeavesMailWhereItIs() async {
        let fake = Fake()
        let mute = controller(fake)
        fake.rules = [TestMailRules.mute(.sender(address: "a@x.com"), now: now)]
        mute.reload()

        await mute.unmute(ruleID: fake.rules[0].id, restoreToInboxMessageID: nil)

        XCTAssertTrue(fake.rules.isEmpty)
        XCTAssertTrue(fake.movedToInbox.isEmpty)
    }

    func testIndexFollowsRuleChangesFromElsewhere() {
        let fake = Fake()
        let mute = controller(fake)
        XCTAssertFalse(mute.isMuted(thread))

        fake.rules = [TestMailRules.mute(thread, now: now)]
        storeChanges.send(.mailbox)
        XCTAssertFalse(mute.isMuted(thread), "mailbox traffic leaves the rules alone")
        storeChanges.send(.all)
        XCTAssertTrue(mute.isMuted(thread))
    }

    /// The "…" menu asks for Mute's state on every redraw: the conversation is read once per
    /// message until the list or thread loads again, or the store changes (`forget`).
    func testMuteTargetsAreReadOncePerLoad() {
        let facts = MessageFactsCache()
        var reads = 0
        let read: (String) -> MuteTarget? = { _ in reads += 1; return self.thread }
        XCTAssertEqual(facts.muteTarget("m1", read: read), thread)
        XCTAssertEqual(facts.muteTarget("m1", read: read), thread)
        XCTAssertEqual(reads, 1)
        var senderReads = 0
        XCTAssertNil(facts.muteSender("m1") { _ in senderReads += 1; return nil })
        XCTAssertNil(facts.muteSender("m1") { _ in senderReads += 1; return nil })
        XCTAssertEqual(senderReads, 1, "a nil answer is kept too")
        facts.forget()
        _ = facts.muteTarget("m1", read: read)
        XCTAssertEqual(reads, 2)
    }

    // MARK: Where the rule runs

    /// A Node account whose Node runs rules (rules.v1): the mute rule is saved and sent to the
    /// Node, which runs it like every other rule; this device doesn't run it on the account's
    /// new mail too.
    func testThreadMuteOnANodeAccountGoesToTheNode() async throws {
        let url = SQLiteTestFiles.databaseURL("mute")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(id: self.account, displayName: "A", email: EmailAddress("me@example.com"), imapHost: "i", smtpHost: "s")
        try store.cacheAccounts([account])
        try store.cacheMailboxes([
            Mailbox(id: MailboxID("inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            Mailbox(id: MailboxID("archive"), accountID: account.id, name: "Archive", path: "Archive", specialUse: "\\Archive"),
        ])
        let nodeBacked = try store.mailSource(accountID: account.id).nodeBacked(
            nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "me@example.com"
        )
        try store.replaceMailSource(nodeBacked, expectedGeneration: 0)
        try store.replaceMailSource(nodeBacked.withMode(.fallback), expectedGeneration: nodeBacked.generation)

        let operations = BlockRuleOperations(
            rules: { try BlockRuleOperations.blockableRules(in: store) },
            save: { try store.saveMailRule($0) },
            delete: { try store.deleteMailRule(id: $0) },
            previewExisting: BlockRuleOperations.unavailable.previewExisting,
            applyExisting: BlockRuleOperations.unavailable.applyExisting,
            cancelExisting: BlockRuleOperations.unavailable.cancelExisting,
            policy: TestCoreGrammar.mailRules
        )
        let mute = MuteController(operations: operations, now: { self.now }, storeChanges: Empty().eraseToAnyPublisher())
        mute.markDone = { _, _ in true }
        await mute.mute(thread, conversationMessageID: "m1")
        let ruleID = try XCTUnwrap(mute.threadRule(rootMessageID: "root@x.com", accountID: nil)?.id)

        // A reply from someone new, naming the root only in In-Reply-To.
        let reply = MessageSummary(
            id: MessageID("reply"), threadID: nil, from: EmailAddress("new@y.com"), subject: "Re: Plans",
            preview: "", smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX",
            isDeleted: false, body: "", rfcMessageID: "<r2@y.com>", inReplyTo: "<root@x.com>", references: []
        )
        _ = try store.commitIncomingMessage(
            reply, metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        // The Node runs its rules (CR-9: the core's route; its sync pass records nothing for the Node's account,
        // Services/PlainpostGo core/engine/device rules_route_test.go): nothing is recorded here.
        XCTAssertFalse(try store.hasMailRuleAction(.skipInbox, messageID: reply.id), "the Node runs it")

        // The core queued it for the Node (P6-u3).
        let sent = try store.coreUserRecordOutbox(kind: MailRuleRecordV1.kind)
        XCTAssertEqual(sent.map(\.recordID), [ruleID])
        let rule = try MailRuleRecordV1.decode(try XCTUnwrap(sent.first?.payload))
        XCTAssertEqual(rule.conditions.map(\.field), [.thread])
    }

    /// Undo of a thread mute the Node never received still sends its delete (a tombstone): the
    /// Node takes a delete for a record it never had as an ordinary tombstone write
    /// (`ApplyUserRecordWrite` upserts `deleted`), so other devices drop any copy they pulled.
    func testUndoOfANeverSentThreadMuteSendsItsTombstone() async throws {
        let url = SQLiteTestFiles.databaseURL("mute")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([Account(id: account, displayName: "A", email: EmailAddress("me@example.com"), imapHost: "i", smtpHost: "s")])
        let operations = BlockRuleOperations(
            rules: { try BlockRuleOperations.blockableRules(in: store) },
            save: { try store.saveMailRule($0) },
            delete: { try store.deleteMailRule(id: $0) },
            previewExisting: BlockRuleOperations.unavailable.previewExisting,
            applyExisting: BlockRuleOperations.unavailable.applyExisting,
            cancelExisting: BlockRuleOperations.unavailable.cancelExisting,
            policy: TestCoreGrammar.mailRules
        )
        let mute = MuteController(operations: operations, now: { self.now }, storeChanges: Empty().eraseToAnyPublisher())
        var undo: (@MainActor () -> Void)?
        mute.markDone = { _, onUndo in undo = onUndo; return true }
        await mute.mute(thread, conversationMessageID: "m1")
        let ruleID = try XCTUnwrap(mute.threadRule(rootMessageID: "root@x.com", accountID: nil)?.id)
        let pending = try store.coreUserRecordOutbox(kind: MailRuleRecordV1.kind)
        XCTAssertEqual(pending.map(\.recordID), [ruleID], "not yet acknowledged")

        try XCTUnwrap(undo)()

        XCTAssertNil(try store.mailRule(id: ruleID))
        let sent = try store.coreUserRecordOutbox(kind: MailRuleRecordV1.kind)
        XCTAssertEqual(sent.map(\.recordID), [ruleID])
        XCTAssertEqual(sent.map(\.payload), [nil], "a delete")
    }
}
