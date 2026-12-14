import Combine
import Foundation
import PlainpostCoreBridge
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import PlainpostCoreTestSupport

/// The Muted view (spec §5.4): muted conversations as ordinary rows, newest first, with the
/// muted senders above them, and Unmute for either.
@MainActor
final class MutedViewTests: XCTestCase {
    /// Rules evaluate in the Go core, as in the apps. Without it they degrade to "no rule matched",
    /// and a test that a rule doesn't match (or doesn't silence) would pass without evaluating.
    override func setUp() async throws {
        try await super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let a = AccountID("acc_a")
    private let b = AccountID("acc_b")

    private func account(_ id: AccountID) -> Account {
        Account(id: id, displayName: id.rawValue, email: EmailAddress("\(id.rawValue)@example.com"),
                imapHost: "imap.example.com", smtpHost: "smtp.example.com")
    }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("muted-view")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([account(a), account(b)])
        return store
    }

    private var uid = 0

    private func commit(
        _ store: SQLiteMailStore, _ id: String, thread: String, messageID: String, references: [String] = [],
        account: AccountID, path: String = "Archive", at: Double
    ) throws {
        uid += 1
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID(id), threadID: ThreadID(thread), from: EmailAddress("x@example.com"),
                           subject: id, preview: "", smartCategory: .personal, labels: [], isSeen: true,
                           mailboxPath: path, isDeleted: false, body: "", sentAt: Date(timeIntervalSince1970: at),
                           rfcMessageID: messageID, references: references),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account, mailboxPath: path, uidValidity: 1, uid: uid, notificationEligible: false
        )
    }

    private func threadMute(_ root: String, in account: AccountID) -> MailRule {
        TestMailRules.mute(.thread(rootMessageID: root, subject: root, accountID: account), now: now)
    }

    private func senderMute(_ address: String) -> MailRule {
        TestMailRules.mute(.sender(address: address), now: now)
    }

    func testMutedViewListsThreadsAndSenders() async throws {
        let store = try makeStore()
        try commit(store, "a-root", thread: "ta", messageID: "<A-Root@x>", account: a, at: 1)
        try commit(store, "a-reply", thread: "ta", messageID: "<a2@x>", references: ["<a-root@x>"], account: a, at: 5)
        try commit(store, "b-root", thread: "tb", messageID: "<b-root@x>", account: b, at: 3)
        try commit(store, "plain", thread: "tc", messageID: "<c@x>", account: a, at: 9)
        try store.saveMailRule(threadMute("a-root@x", in: a))
        try store.saveMailRule(threadMute("b-root@x", in: b))
        try store.saveMailRule(senderMute("News@Example.com"))

        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        let every = try await repository.mutedRows(limit: 10)
        XCTAssertEqual(every.map(\.id), ["a-reply", "b-root"], "one row per muted conversation, newest first")
        let one = try await repository.mutedRows(accountID: b, limit: 10)
        XCTAssertEqual(one.map(\.id), ["b-root"], "an account scope shows that account's thread mutes")
        let missing = try await repository.mutedRows(accountID: AccountID("nobody"), limit: 10)
        XCTAssertEqual(missing.map(\.id), [])

        // A mute in one account finds no mail of another account's.
        try commit(store, "b-copy", thread: "tb2", messageID: "<a-root@x>", account: b, at: 8)
        let after = try await repository.mutedRows(accountID: b, limit: 10)
        XCTAssertEqual(after.map(\.id), ["b-root"])

        // The senders section lists every sender mute, under any scope.
        let index = try TestCoreGrammar.mailRules.index(rules: store.mailRulesNamingEveryLabel())
        XCTAssertEqual(MutedView.senders(in: index).map(\.address), ["news@example.com"])
    }

    /// B3/C3 (#32): every account's mutes are one `MailboxRows` query (`accountRoots`), each account's roots still
    /// finding only its own mail, and the view pages through the core's cursor.
    func testMutedViewIsOneQueryAcrossAccountsAndPages() async throws {
        let store = try makeStore()
        try commit(store, "a-root", thread: "ta", messageID: "<a-root@x>", account: a, at: 1)
        try commit(store, "a-reply", thread: "ta", messageID: "<a2@x>", references: ["<a-root@x>"], account: a, at: 5)
        try commit(store, "b-root", thread: "tb", messageID: "<b-root@x>", account: b, at: 3)
        try commit(store, "b-other", thread: "tb3", messageID: "<b3@x>", account: b, at: 7)
        // b's copy of a's thread: a's mute doesn't reach it.
        try commit(store, "b-copy", thread: "tb2", messageID: "<a-root@x>", account: b, at: 8)
        try store.saveMailRule(threadMute("a-root@x", in: a))
        try store.saveMailRule(threadMute("b-root@x", in: b))
        try store.saveMailRule(threadMute("b3@x", in: b))

        let meter = BridgeMeter.install(on: store)
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        meter.reset()
        let first = try await repository.mutedRows(after: nil, limit: 2)
        XCTAssertEqual(meter.calls["MailboxRows"], 1, "one query for both accounts")
        XCTAssertNil(meter.calls["MailboxPage"])
        XCTAssertEqual(first.rows.map(\.id), ["b-other", "a-reply"])
        let next = try XCTUnwrap(first.next)
        let second = try await repository.mutedRows(after: next, limit: 2)
        XCTAssertEqual(second.rows.map(\.id), ["b-root"])
        XCTAssertNil(second.next)
        XCTAssertEqual(meter.calls["MailboxRows"], 2)
        XCTAssertTrue((first.rows + second.rows).allSatisfy { $0.threadMessageCount == 1 }, "a row speaks for its message")
    }

    func testRulesOtherThanMutesDoNotListConversations() async throws {
        let store = try makeStore()
        try commit(store, "m", thread: "t", messageID: "<m@x>", account: a, at: 1)
        var rule = threadMute("m@x", in: a)
        rule = MailRule(id: rule.id, name: rule.name, isEnabled: true, scope: rule.scope,
                        conditions: rule.conditions, actions: [.skipInbox], labelIDs: [], createdAt: now, updatedAt: now)
        try store.saveMailRule(rule)
        let rows = try await InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
            .mutedRows(limit: 10)
        XCTAssertEqual(rows.map(\.id), [], "the user's own rule isn't a mute")
    }

    /// A Sync Node account's mail is in the Node's snapshot, matched by the same roots.
    func testNodeSnapshotRowsMatchByRootInAnyHeader() {
        func message(_ id: String, thread: String?, messageID: String? = nil, inReplyTo: String? = nil,
                     references: [String] = [], at: Double, deleted: Bool = false) -> MessageSummary {
            MessageSummary(id: MessageID(id), threadID: thread.map { ThreadID($0) }, from: EmailAddress("x@example.com"),
                           subject: id, preview: "", smartCategory: .personal, labels: [], isSeen: true,
                           mailboxPath: "Archive", isDeleted: deleted, body: "", sentAt: Date(timeIntervalSince1970: at),
                           rfcMessageID: messageID, inReplyTo: inReplyTo, references: references)
        }
        let rows = MutedMailbox.rows(from: [
            message("root", thread: "t", messageID: "<Root@x>", at: 1),
            message("reply", thread: "t", messageID: "<r@x>", inReplyTo: "<root@x>", at: 4),
            message("orphan", thread: nil, references: ["<z@x>", "<ROOT@x>"], at: 3),
            message("gone", thread: nil, messageID: "<root@x>", at: 9, deleted: true),
            message("other", thread: "o", messageID: "<o@x>", at: 8),
        ], roots: ["root@x"], limit: 10)
        XCTAssertEqual(rows.map(\.id), ["reply", "orphan"])
        XCTAssertEqual(MutedMailbox.rows(from: [], roots: [], limit: 10).count, 0)
        XCTAssertEqual(MutedMailbox.rows(from: [message("root", thread: "t", messageID: "<root@x>", at: 1)],
                                         roots: [], limit: 10).count, 0)
    }

    func testThreadRuleMatchesAConversationByAnyRootItCarries() throws {
        let rules = [threadMute("root@x", in: a)]
        func message(_ id: String, messageID: String?, inReplyTo: String? = nil, references: [String] = []) -> MessageSummary {
            MessageSummary(id: MessageID(id), threadID: nil, from: EmailAddress("x@example.com"), subject: "s", preview: "",
                           smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false,
                           body: "", rfcMessageID: messageID, inReplyTo: inReplyTo, references: references)
        }
        func matched(_ messages: [MessageSummary], accountID: AccountID? = nil) throws -> Bool {
            try TestCoreGrammar.mailRules.index(rules: rules, lookups: [.muteThreadMatching(messages: messages, accountID: accountID)])
                .answers.first?.ruleID == rules[0].id
        }
        XCTAssertTrue(try matched([message("1", messageID: "<other@x>"), message("2", messageID: "<b@x>", references: ["<ROOT@x>"])]))
        XCTAssertTrue(try matched([message("1", messageID: nil, inReplyTo: "<root@x>")]))
        XCTAssertFalse(try matched([message("1", messageID: "<other@x>")]))
        XCTAssertFalse(try matched([message("1", messageID: "<root@x>")], accountID: b), "another account's conversation")
        XCTAssertTrue(try matched([message("1", messageID: "<root@x>")], accountID: a))
    }

    /// A rule list held in memory, as the block flow's operations.
    @MainActor
    private final class Rules {
        var list: [MailRule]
        init(_ list: [MailRule]) { self.list = list }
        var operations: BlockRuleOperations {
            BlockRuleOperations(
                rules: { self.list }, save: { self.list.append($0) },
                delete: { id in self.list.removeAll { $0.id == id } },
                previewExisting: { rule in MailRuleExistingPreview(ruleID: rule.id, matches: [], countsByAccount: [:]) },
                applyExisting: { rule, _ in
                    MailRuleRun(id: "", ruleID: rule.id, messageIDs: [], totalItemCount: 0, enqueuedItemCount: 0,
                                completedItemCount: 0, failedItemCount: 0)
                },
                cancelExisting: { _ in MailRuleRunCancellation(restored: 0, alreadyMoved: 0) },
                policy: TestCoreGrammar.mailRules
            )
        }
    }

    private func controller(_ rules: Rules) -> MuteController {
        MuteController(operations: rules.operations, now: { self.now }, storeChanges: Empty().eraseToAnyPublisher())
    }

    func testUnmuteSenderRemovesItFromTheSection() async throws {
        let thread = threadMute("root@x", in: a)
        let rules = Rules([senderMute("news@example.com"), thread])
        let mute = controller(rules)
        var movedToInbox: [String] = []
        mute.moveToInbox = { movedToInbox.append($0) }
        let section = MutedView.senders(in: mute.index)
        XCTAssertEqual(section.map(\.address), ["news@example.com"])

        await mute.unmute(ruleID: try XCTUnwrap(section.first).ruleID, restoreToInboxMessageID: nil)

        XCTAssertEqual(MutedView.senders(in: mute.index), [])
        XCTAssertEqual(rules.list.map(\.id), [thread.id], "only the thread mute is left")
        XCTAssertEqual(movedToInbox, [], "a sender has no conversation to restore")
    }

    func testUnmuteConversationRestoresItToTheInbox() async throws {
        let rule = threadMute("root@x", in: a)
        let rules = Rules([rule])
        let mute = controller(rules)
        var movedToInbox: [String] = []
        mute.moveToInbox = { movedToInbox.append($0) }
        await mute.unmute(ruleID: rule.id, restoreToInboxMessageID: "m1")
        XCTAssertEqual(rules.list, [])
        XCTAssertEqual(movedToInbox, ["m1"])
    }

    /// Unmute finds the rule by the conversation's own root or by any root its messages carry
    /// (both apps: `MailSession.threadMuteRule`).
    func testThreadRuleByOwnRootOrCarriedRoot() {
        let rule = threadMute("root@x", in: a)
        let mute = MuteController(operations: Rules([rule, senderMute("s@x.com")]).operations)
        func message(references: [String]) -> MessageSummary {
            MessageSummary(id: MessageID("m"), threadID: nil, from: EmailAddress("x@example.com"), subject: "s", preview: "",
                           smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "Archive", isDeleted: false,
                           body: "", rfcMessageID: "<other@x>", references: references)
        }
        let carrying = [message(references: ["<root@x>"])]
        XCTAssertEqual(MutedView.threadRule(mute: mute, target: nil, messages: carrying, accountID: a)?.id, rule.id)
        let own = MuteTarget.thread(rootMessageID: "root@x", subject: "s", accountID: a)
        XCTAssertEqual(MutedView.threadRule(mute: mute, target: own, messages: [], accountID: a)?.id, rule.id)
        XCTAssertNil(MutedView.threadRule(mute: mute, target: nil, messages: [message(references: [])], accountID: a))
    }

    /// Conversation Unmute, the one both apps run (`MailSession.unmuteConversation`; the
    /// iPhone's Mute triage toggles to it, the Mac's ⇧M and Muted-row Unmute call it): Mute
    /// offers Unmute while the conversation is muted, and Unmute removes the thread mute and
    /// brings the Done conversation back to the Inbox.
    func testSessionUnmutesAMutedConversationAndBringsItBackFromDone() async throws {
        let rule = threadMute("root@x", in: a)
        let rules = Rules([rule, senderMute("news@example.com")])
        let recorder = RecordingActions()
        let owner = account(a)
        let section = MailboxAccountSection(id: a, title: "A", folders: [
            MailboxFolder(id: "a|INBOX", accountID: a, name: "Inbox", path: "INBOX", role: .inbox, unread: 0),
            MailboxFolder(id: "a|Archive", accountID: a, name: "Archive", path: "Archive", role: .archive, unread: 0),
        ])
        let session = MailSession.make(
            inboxMailActions: InboxMailActionViewModel(handler: recorder), blockRuleOperations: rules.operations,
            loadMailboxDirectory: { [section] }, accountForMessage: { _ in owner }
        )
        let message = MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("x@example.com"), subject: "Plans", preview: "",
            smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "Archive", isDeleted: false,
            body: "", rfcMessageID: "<Root@x>"
        )
        session.messageSummary = { _ in message }
        session.conversationMessages = { _ in [message] }
        session.messageMailboxPaths = { _ in ["Archive"] }
        await session.directory.refresh()

        XCTAssertEqual(session.threadMuteRule(forMessageID: "m1")?.id, rule.id)
        func context(muted: Bool) -> MailActionContext {
            MailActionContext(isUnread: false, isFlagged: false, allowsMutations: true, offersPermanentDelete: true,
                              folderRole: .archive, primaryRemoval: .archive, isMuted: muted)
        }
        XCTAssertEqual(MailTriageAction.mute.resolve(in: context(muted: false))?.title, "Mute")
        let unmute = try XCTUnwrap(MailTriageAction.mute.resolve(in: context(muted: true)))
        XCTAssertEqual(unmute.title, "Unmute")
        XCTAssertEqual(unmute.systemImage, "bell")

        session.performTriage(unmute, messageID: "m1", shownIn: nil, scope: .reader)
        for _ in 0..<200 where rules.list.contains(where: { $0.id == rule.id }) { await Task.yield() }
        await session.actions.waitForStartedActions()

        XCTAssertEqual(try TestCoreGrammar.mailRules.index(rules: rules.list).mutes.map(\.target),
                       [.sender(address: "news@example.com")], "only the thread mute goes")
        XCTAssertNil(session.threadMuteRule(forMessageID: "m1"))
        let calls = await recorder.calls
        XCTAssertEqual(calls.map(\.action), [.move(to: "INBOX")], "Done mail goes back to the Inbox")
        XCTAssertEqual(calls.map(\.messageID), ["m1"])
    }

    /// The conversation was opened from the Inbox, then muted: the Done that went with the mute moved it to the
    /// archive after its copies were read for the menus. Unmute reads them again, so it still brings it back.
    func testUnmuteSeesTheDoneThatCameAfterTheConversationWasShown() async throws {
        let rule = threadMute("root@x", in: a)
        let rules = Rules([rule])
        let recorder = RecordingActions()
        let owner = account(a)
        let section = MailboxAccountSection(id: a, title: "A", folders: [
            MailboxFolder(id: "a|INBOX", accountID: a, name: "Inbox", path: "INBOX", role: .inbox, unread: 0),
            MailboxFolder(id: "a|Archive", accountID: a, name: "Archive", path: "Archive", role: .archive, unread: 0),
        ])
        let session = MailSession.make(
            inboxMailActions: InboxMailActionViewModel(handler: recorder), blockRuleOperations: rules.operations,
            loadMailboxDirectory: { [section] }, accountForMessage: { _ in owner }
        )
        let message = MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("x@example.com"), subject: "Plans", preview: "",
            smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false,
            body: "", rfcMessageID: "<Root@x>"
        )
        var paths = ["INBOX"]
        session.messageSummary = { _ in message }
        session.conversationMessages = { _ in [message] }
        session.messageMailboxPaths = { _ in paths }
        await session.directory.refresh()
        XCTAssertEqual(session.copyRoles(ofMessage: "m1", shownIn: nil), [.inbox], "shown from the Inbox")

        paths = ["Archive"]
        session.mute.moveToInbox = { [weak session] id in
            session?.actions.perform(.move(to: "INBOX"), messageID: id, shownIn: nil, isNotDone: true, scope: .reader)
        }
        session.unmuteConversation("m1", shownIn: nil)
        for _ in 0..<200 where rules.list.contains(where: { $0.id == rule.id }) { await Task.yield() }
        await session.actions.waitForStartedActions()

        XCTAssertEqual(rules.list, [])
        let calls = await recorder.calls
        XCTAssertEqual(calls.map(\.action), [.move(to: "INBOX")], "the Done conversation goes back to the Inbox")
    }

    /// A conversation that isn't muted has no Unmute: Mute's triage mutes it instead.
    func testSessionHasNoThreadMuteForAnUnmutedConversation() async {
        let session = MailSession.make(blockRuleOperations: Rules([senderMute("x@example.com")]).operations)
        let message = MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("x@example.com"), subject: "s", preview: "",
            smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false,
            body: "", rfcMessageID: "<root@x>"
        )
        session.conversationMessages = { _ in [message] }
        XCTAssertNil(session.threadMuteRule(forMessageID: "m1"))
    }

    private actor RecordingActions: InboxMailActionHandling {
        struct Call: Equatable {
            let action: InboxMailAction
            let messageID: String
        }
        var calls: [Call] = []
        func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
            try await perform(action, messageID: messageID, shownIn: nil)
        }
        func perform(
            _ action: InboxMailAction, messageID: MessageID, shownIn mailboxPath: String?
        ) async throws -> InboxMailActionResult {
            calls.append(Call(action: action, messageID: messageID.rawValue))
            return InboxMailActionResult(messageID: messageID, action: action)
        }
    }

    func testEmptyStateCopy() {
        XCTAssertEqual(MutedView.emptyState.title, "Nothing muted")
        XCTAssertEqual(MutedView.emptyState.detail, "Conversations and senders you mute appear here.")
        XCTAssertEqual(MutedView.emptyState.symbol, "bell.slash")
    }
}
