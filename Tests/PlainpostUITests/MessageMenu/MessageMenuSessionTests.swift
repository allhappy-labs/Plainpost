import XCTest
import PlainpostCore
@testable import PlainpostUI

/// The menu's session side: each entry acts on its own message, never the conversation's newest.
@MainActor
final class MessageMenuSessionTests: XCTestCase {
    func message(
        _ id: String, from sender: String, to: [String] = ["me@mine.example"], cc: [String] = []
    ) -> ThreadMessageModel {
        ThreadMessageModel(
            id: id, sender: sender, senderDisplayName: nil, replyTo: nil, dateLabel: "Sep 26",
            body: .plainText("Body of \(id)"), sourceThreadID: ThreadID("t1"), rfcMessageID: "<\(id)@x>",
            inReplyTo: nil, references: [], attachments: [], to: to, cc: cc
        )
    }

    func testMenuRepliesAnswerTheirOwnMessage() {
        let session = MailSession.make()
        var requests: [ComposeRequest] = []
        let host = MessageMenuHost(compose: { requests.append($0) })
        let older = message("m1", from: "maria@northwind.example")

        session.performMenuAction(.reply, on: older, shownIn: nil, host: host)
        session.performMenuAction(.replyAll, on: older, shownIn: nil, host: host)
        session.performMenuAction(.forward, on: older, shownIn: nil, host: host)

        XCTAssertEqual(requests, [.reply(messageID: "m1"), .replyAll(messageID: "m1"), .forward(messageID: "m1")])
    }

    func testReadOnlySessionRefusesReplies() {
        let session = MailSession.make(allowsMailboxMutations: { false })
        var requests: [ComposeRequest] = []
        session.performMenuAction(
            .reply, on: message("m1", from: "maria@northwind.example"), shownIn: nil,
            host: MessageMenuHost(compose: { requests.append($0) })
        )
        XCTAssertEqual(requests, [])
        let entries = session.messageMenuEntries(for: message("m1", from: "maria@northwind.example"), shownIn: nil)
        XCTAssertFalse(entries.filter { $0.group == .respond }.contains(where: \.isEnabled))
    }

    /// A reply to an older message of a thread quotes that message, not the newest.
    func testComposeReplyToAnOlderMessageQuotesThatMessage() async {
        let thread = ThreadDetailModel(
            subject: "Planning", participants: [], summaryStatus: "", actionItems: [], availableActions: [],
            messages: [
                message("m1", from: "maria@northwind.example"),
                message("m2", from: "me@mine.example", to: ["maria@northwind.example"]),
                message("m3", from: "maria@northwind.example"),
            ]
        )
        let coordinator = ComposeCoordinator(
            composer: .preview(), undoSend: .preview(state: .sent), policy: .embedded, thread: { thread }
        )

        let presentation = await coordinator.request(.reply(messageID: "m1"))

        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.replyContext?.sourceMessageID, MessageID("m1"))
        XCTAssertEqual(coordinator.composer.replyContext?.quotedBody, "Body of m1")
    }

    func testOtherRecipientsCountEveryoneButTheUserOnce() {
        let m = message(
            "m1", from: "Maria Chen <MARIA@Northwind.example>",
            to: ["Me <ME@mine.example>", "tom@x.example"], cc: ["maria@northwind.example"]
        )
        XCTAssertEqual(MailSession.otherRecipientCount(of: m, ownAddresses: ["me@mine.example"]), 2)
    }

    func testContextOffersReplyAllOnlyWithMoreThanOneOtherPerson() {
        let one = MailSession.messageActionContext(
            for: message("m1", from: "maria@northwind.example"), ownAddresses: ["me@mine.example"], allowsMutations: true
        )
        let two = MailSession.messageActionContext(
            for: message("m1", from: "maria@northwind.example", cc: ["tom@x.example"]),
            ownAddresses: ["me@mine.example"], allowsMutations: true
        )
        XCTAssertEqual(one.otherRecipientCount, 1)
        XCTAssertEqual(two.otherRecipientCount, 2)
    }

    func testReaderReplyAllShowsOnlyForThatMessageWithMoreThanOneOtherPerson() {
        let session = MailSession.make()
        let thread = ThreadDetailModel(
            subject: "Hi", participants: [], summaryStatus: "", actionItems: [], availableActions: [],
            messages: [
                message("m1", from: "maria@northwind.example", to: ["maria@northwind.example"]),
                message("m2", from: "maria@northwind.example", to: ["tom@x.example"]),
            ]
        )
        XCTAssertFalse(session.offersReplyAll(toMessageID: "m1", in: thread))
        XCTAssertTrue(session.offersReplyAll(toMessageID: "m2", in: thread))
        XCTAssertFalse(session.offersReplyAll(toMessageID: "gone", in: thread))
        XCTAssertFalse(session.offersReplyAll(toMessageID: nil, in: thread))
    }

    func testASessionFillsBlockAndUnblock() {
        // The session fills `templates`, `quickReply` and Block/Unblock when it is made;
        let extensions = MailSession.make().messageMenuExtensions
        XCTAssertNotNil(extensions.block)
        XCTAssertNotNil(extensions.unblock)
        XCTAssertNil(extensions.blockRuleID("promo@shop.example", AccountID("a")))
    }

    func testADefaultWiredSessionBuildsABlockEntryForAnotherSender() throws {
        let session = extensionSession()
        let entries = session.messageMenuEntries(for: message("m1", from: "promo@shop.example"), shownIn: nil)
        let block = try XCTUnwrap(entries.first { $0.id == "block" })
        XCTAssertEqual(block.children.map(\.id), ["block-sender", "block-domain"])
    }

    func testDetailsShowWhatTheStoreKeepsAboutThatMessage() {
        let session = MailSession.make(allowsMailboxMutations: { false })
        session.messageSummary = { id in
            id == "m1" ? MessageSummary(
                id: MessageID("m1"), threadID: nil, from: EmailAddress("maria@northwind.example"),
                subject: "Re: Plan", preview: "", smartCategory: .personal, labels: [], isSeen: true,
                mailboxPath: "Archive", isDeleted: false
            ) : nil
        }
        var shown: [MessageDetails] = []
        session.performMenuAction(
            .showDetails, on: message("m1", from: "maria@northwind.example"), shownIn: nil,
            host: MessageMenuHost(compose: { _ in }, showDetails: { shown.append($0) })
        )
        XCTAssertEqual(shown.map(\.id), ["m1"], "Details works while the mailbox is read-only")
        XCTAssertEqual(shown.first?.subject, "Re: Plan")
        XCTAssertEqual(shown.first?.mailbox, "Archive")
    }

    private struct Call: Equatable {
        let action: InboxMailAction
        let messageID: String
        let shownIn: String?
    }

    private actor RecordingActions: InboxMailActionHandling {
        var calls: [Call] = []
        func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
            try await perform(action, messageID: messageID, shownIn: nil)
        }
        func perform(
            _ action: InboxMailAction, messageID: MessageID, shownIn mailboxPath: String?
        ) async throws -> InboxMailActionResult {
            calls.append(Call(action: action, messageID: messageID.rawValue, shownIn: mailboxPath))
            return InboxMailActionResult(messageID: messageID, action: action)
        }
    }

    private let account = Account(
        id: AccountID("a"), displayName: "A", email: EmailAddress("me@mine.example"),
        imapHost: "imap.mine.example", smtpHost: "smtp.mine.example"
    )

    /// A session whose one account has `folders`, and whose messages are all filed in `filedIn`.
    private func spamSession(
        _ recorder: RecordingActions,
        folders: [(String, MailboxFolder.Role)] = [("INBOX", .inbox), ("Archive", .archive), ("Junk", .junk)],
        filedIn: String
    ) async -> MailSession {
        let owner = account
        let section = MailboxAccountSection(id: owner.id, title: "A", folders: folders.map {
            MailboxFolder(id: "a|\($0.0)", accountID: owner.id, name: $0.0, path: $0.0, role: $0.1, unread: 0)
        })
        let session = MailSession.make(
            inboxMailActions: InboxMailActionViewModel(handler: recorder),
            loadMailboxDirectory: { [section] },
            accountForMessage: { _ in owner }
        )
        session.messageSummary = { id in
            MessageSummary(
                id: MessageID(id), threadID: nil, from: EmailAddress("promo@shop.example"), subject: "Deal",
                preview: "", smartCategory: .personal, labels: [], isSeen: true, mailboxPath: filedIn, isDeleted: false
            )
        }
        await session.directory.refresh()
        return session
    }

    func testMarkAsSpamMovesThatMessageFromItsOwnFolderToTheAccountsJunk() async {
        let recorder = RecordingActions()
        let session = await spamSession(recorder, filedIn: "Archive")

        session.performMenuAction(
            .markAsSpam, on: message("m1", from: "promo@shop.example"), shownIn: nil,
            host: MessageMenuHost(compose: { _ in })
        )
        await session.actions.waitForStartedActions()

        let calls = await recorder.calls
        XCTAssertEqual(calls, [Call(action: .markAsJunk(junkPath: "Junk"), messageID: "m1", shownIn: "Archive")],
                       "the message's own copy, not the open list's")
    }

    /// The menu belongs to one message: Spam from it never takes the conversation along.
    func testMarkAsSpamFromTheMessageMenuStaysOnThatMessage() async {
        let recorder = RecordingActions()
        let session = await spamSession(recorder, filedIn: "Archive")
        var asked = 0
        session.actions.conversationSiblings = { _, _ in asked += 1; return Task { ["m1": ["older"]] } }
        session.performMenuAction(
            .markAsSpam, on: message("m1", from: "promo@shop.example"), shownIn: nil,
            host: MessageMenuHost(compose: { _ in })
        )
        await session.actions.waitForStartedActions()
        let calls = await recorder.calls
        XCTAssertEqual(calls.map(\.messageID), ["m1"])
        XCTAssertEqual(asked, 0)
    }

    /// The user's own mail is never spam: from the menu, a row or a selection.
    func testOwnMailIsNeverMarkedAsSpam() async {
        let recorder = RecordingActions()
        let session = await spamSession(
            recorder, folders: [("INBOX", .inbox), ("Sent", .sent), ("Junk", .junk)], filedIn: "Sent"
        )
        session.messageMailboxPaths = { _ in ["Sent"] }
        XCTAssertNil(session.spamRowAction(forMessageID: "m1", shownIn: nil).mailAction)
        session.performMenuAction(
            .markAsSpam, on: message("m1", from: "promo@shop.example"), shownIn: nil, host: MessageMenuHost(compose: { _ in })
        )
        await session.actions.waitForStartedActions()
        let calls = await recorder.calls
        XCTAssertTrue(calls.isEmpty)
    }

    func testNotSpamMovesMailInJunkToTheInbox() async {
        let recorder = RecordingActions()
        let session = await spamSession(recorder, filedIn: "Junk")
        let entries = session.messageMenuEntries(for: message("m1", from: "promo@shop.example"), shownIn: nil)
        XCTAssertTrue(entries.contains { $0.id == "not-spam" })

        session.performMenuAction(
            .markNotSpam, on: message("m1", from: "promo@shop.example"), shownIn: "Junk",
            host: MessageMenuHost(compose: { _ in })
        )
        await session.actions.waitForStartedActions()

        let calls = await recorder.calls
        XCTAssertEqual(calls, [Call(action: .markNotJunk(inboxPath: "INBOX"), messageID: "m1", shownIn: "Junk")])
    }

    func testWithoutAJunkFolderMarkAsSpamIsDisabledAndDoesNothing() async {
        let recorder = RecordingActions()
        let session = await spamSession(recorder, folders: [("INBOX", .inbox)], filedIn: "INBOX")
        let entry = session.messageMenuEntries(for: message("m1", from: "promo@shop.example"), shownIn: nil)
            .first { $0.group == .spam }
        XCTAssertEqual(entry?.disabledReason, MessageMenuModel.noJunkFolderReason)

        session.performMenuAction(
            .markAsSpam, on: message("m1", from: "promo@shop.example"), shownIn: nil,
            host: MessageMenuHost(compose: { _ in })
        )
        await session.actions.waitForStartedActions()
        let calls = await recorder.calls
        XCTAssertEqual(calls, [])
    }

    func testARowInJunkOffersNotSpamWithItsMailAction() async {
        let recorder = RecordingActions()
        let session = await spamSession(recorder, filedIn: "INBOX")
        let row = session.spamRowAction(forMessageID: "m1", shownIn: "Junk")
        XCTAssertEqual(row.entry.id, "not-spam")
        XCTAssertEqual(row.mailAction, .markNotJunk(inboxPath: "INBOX"))
    }

    /// Bcc shows on a message filed in Sent and never on one in the inbox.
    func testDetailsShowBccOnlyOnYourOwnMessages() async {
        let owner = account
        let section = MailboxAccountSection(id: owner.id, title: "A", folders: [
            MailboxFolder(id: "a|INBOX", accountID: owner.id, name: "Inbox", path: "INBOX", role: .inbox, unread: 0),
            MailboxFolder(id: "a|Sent", accountID: owner.id, name: "Sent", path: "Sent", role: .sent, unread: 0),
        ])
        let session = MailSession.make(loadMailboxDirectory: { [section] }, accountForMessage: { _ in owner })
        session.messageSummary = { id in
            MessageSummary(
                id: MessageID(id), threadID: nil, from: EmailAddress("alias@other.example"), subject: "Plan",
                preview: "", smartCategory: .personal, labels: [], isSeen: true,
                mailboxPath: id == "sent" ? "Sent" : "INBOX", isDeleted: false
            ).withBcc([EmailAddress("boss@mine.example")])
        }
        await session.directory.refresh()

        XCTAssertEqual(session.messageDetails(for: message("sent", from: "alias@other.example")).bcc, ["boss@mine.example"])
        XCTAssertEqual(session.messageDetails(for: message("received", from: "alias@other.example")).bcc, [])
    }

    func testOwnMessageIsKnownByAddressInAnyFormOrBySentFolder() {
        let own = Set(["me@mine.example"])
        let byAddress = MailSession.messageActionContext(
            for: message("m1", from: "Me <ME@Mine.example>"), ownAddresses: own, allowsMutations: true
        )
        let bySentFolder = MailSession.messageActionContext(
            for: message("m2", from: "alias@mine.example"), ownAddresses: own, allowsMutations: true, mailboxRole: .sent
        )
        let someoneElse = MailSession.messageActionContext(
            for: message("m3", from: "maria@northwind.example"), ownAddresses: own, allowsMutations: true
        )
        XCTAssertTrue(byAddress.isOwn)
        XCTAssertTrue(bySentFolder.isOwn)
        XCTAssertFalse(someoneElse.isOwn)
    }

    func testSendAgainOpensComposeForThatMessage() {
        let session = MailSession.make()
        var requests: [ComposeRequest] = []
        session.performMenuAction(
            .sendAgain, on: message("m2", from: "me@mine.example"), shownIn: nil,
            host: MessageMenuHost(compose: { requests.append($0) })
        )
        XCTAssertEqual(requests, [.sendAgain(messageID: "m2")])
    }

    private let nodeAccount = Account(
        id: AccountID("node"), displayName: "Node", email: EmailAddress("me@mine.example"),
        imapHost: "imap.mine.example", smtpHost: "smtp.mine.example"
    )

    private func extensionSession(snooze: SyncNodeFeatureAvailability = .available) -> MailSession {
        let account = nodeAccount
        let session = MailSession.make(accountForMessage: { _ in account })
        session.syncNodeFeatures = FakeSyncNodeFeatureGate([.snooze: snooze])
        return session
    }

    func testWithoutClosuresNoExtensionEntryShowsEvenOnANodeAccount() {
        let session = extensionSession()
        session.messageMenuExtensions.block = nil
        session.messageMenuExtensions.unblock = nil
        let ids = session.messageMenuEntries(for: message("m1", from: "promo@shop.example"), shownIn: nil).map(\.id)
        for hidden in ["quick-reply", "block", "unblock"] {
            XCTAssertFalse(ids.contains(hidden), hidden)
        }
    }

    func testStubClosuresReceiveThatMessageAndItsSender() {
        let session = extensionSession()
        var quickReplies: [String] = []
        var blocks: [BlockTarget] = []
        var blockedMessages: [String] = []
        var unblocked: [String] = []
        session.messageMenuExtensions.templates = { [MailTemplateSummary(id: "t1", name: "Thanks")] }
        session.messageMenuExtensions.quickReply = { quickReplies.append("\($0)/\($1)") }
        session.messageMenuExtensions.block = { target, messageID in
            blocks.append(target)
            blockedMessages.append(messageID)
        }
        session.messageMenuExtensions.unblock = { unblocked.append($0) }
        let m1 = message("m1", from: "Promo <Deals@Shop.example>")
        let ids = session.messageMenuEntries(for: m1, shownIn: nil).map(\.id)
        XCTAssertTrue(ids.contains("quick-reply"))
        XCTAssertTrue(ids.contains("snooze"))
        XCTAssertTrue(ids.contains("block"))

        let host = MessageMenuHost(compose: { _ in })
        session.performMenuAction(.quickReply(templateID: "t1"), on: m1, shownIn: nil, host: host)
        session.performMenuAction(.blockSender, on: m1, shownIn: nil, host: host)
        session.performMenuAction(.blockDomain, on: m1, shownIn: nil, host: host)
        session.performMenuAction(.unblock(ruleID: "rule-7"), on: m1, shownIn: nil, host: host)

        XCTAssertEqual(quickReplies, ["m1/t1"])
        XCTAssertEqual(blocks, [.sender("Deals@Shop.example"), .domain("shop.example")])
        XCTAssertEqual(blockedMessages, ["m1", "m1"])
        XCTAssertEqual(unblocked, ["rule-7"])
    }

    /// The source reader's host takes Quick Reply as it takes Reply, so the session's own path
    /// (which opens the message in the mailbox under the chat) doesn't run.
    func testQuickReplyGoesToAHostThatComposesIt() {
        let session = extensionSession()
        var sessionQuickReplies = 0
        session.messageMenuExtensions.quickReply = { _, _ in sessionQuickReplies += 1 }
        var requests: [ComposeRequest] = []
        let host = MessageMenuHost(compose: { requests.append($0) }, quickReplyComposes: true)

        session.performMenuAction(.quickReply(templateID: "t1"), on: message("m1", from: "maria@northwind.example"),
                                  shownIn: nil, host: host)

        XCTAssertEqual(requests, [.quickReply(messageID: "m1", templateID: "t1")])
        XCTAssertEqual(sessionQuickReplies, 0)
    }

    /// Menus and list rows ask for every message on each redraw; the store is read once per
    /// message until the list or thread loads again.
    func testRedrawsReadEachMessagesAccountAndFolderOnce() async {
        let account = nodeAccount
        var accountReads = 0
        let session = MailSession.make(accountForMessage: { _ in accountReads += 1; return account })
        var summaryReads = 0
        session.messageSummary = { id in
            summaryReads += 1
            return MessageSummary(
                id: MessageID(id), threadID: nil, from: EmailAddress("maria@northwind.example"), subject: "Plan",
                preview: "", smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "Archive", isDeleted: false
            )
        }
        let m1 = message("m1", from: "maria@northwind.example")

        for _ in 0..<3 {
            _ = session.messageMenuEntries(for: m1, shownIn: nil)
            _ = session.spamRowAction(forMessageID: "m1", shownIn: nil)
            _ = session.removalAction(forMessageID: "m1")
        }
        XCTAssertEqual(accountReads, 1)
        XCTAssertEqual(summaryReads, 1)
        XCTAssertEqual(session.menuMailboxPath(of: "m1", shownIn: nil), "Archive")

        session.refreshBus.bump()   // the list loaded again: the message may have moved
        _ = session.messageMenuEntries(for: m1, shownIn: nil)
        XCTAssertEqual(accountReads, 2)
        XCTAssertEqual(summaryReads, 2)
    }

    func testAMatchingBlockRuleShowsUnblock() {
        let session = extensionSession()
        var asked: [String] = []
        session.messageMenuExtensions.block = { _, _ in }
        session.messageMenuExtensions.unblock = { _ in }
        session.messageMenuExtensions.blockRuleID = { sender, accountID in
            asked.append("\(sender)/\(accountID.rawValue)")
            return "rule-7"
        }
        let ids = session.messageMenuEntries(for: message("m1", from: "Promo <deals@shop.example>"), shownIn: nil).map(\.id)
        XCTAssertTrue(ids.contains("unblock"))
        XCTAssertEqual(asked, ["deals@shop.example/node"])
    }

    /// Pressing it says the Node can't be reached (`RemindMeRoute`): the entry stays on.
    func testANodeInFallbackKeepsRemindMeOn() {
        let session = extensionSession(snooze: .unavailable(reason: "Your own server isn't reachable."))
        let entry = session.messageMenuEntries(for: message("m1", from: "promo@shop.example"), shownIn: nil)
            .first { $0.id == "snooze" }
        XCTAssertEqual(entry?.isEnabled, true)
    }

    func testBlockDomainUsesTheSendersBareLowercasedDomain() {
        XCTAssertEqual(MailSession.senderDomain(of: "Promo <Deals@Shop.Example>"), "shop.example")
        XCTAssertEqual(MailSession.senderDomain(of: "no-at-sign"), "")
        let context = MailSession.messageActionContext(
            for: message("m1", from: "Ann <ann@GMAIL.com>"), ownAddresses: [], allowsMutations: true, canBlock: true
        )
        XCTAssertTrue(context.senderDomainIsFreeMail)
    }

    /// Two folders tie for Junk (`JunkMailbox` tiers: neither is flagged or named exactly Junk or
    /// Spam, both end in one), so the account has none and the directory gives neither the role.
    func testTwoJunkFoldersDisableMarkAsSpamNamingTheCause() async {
        let session = await spamSession(
            RecordingActions(), folders: [("INBOX", .inbox), ("Work/Junk", .other), ("Lists/Spam", .other)], filedIn: "INBOX"
        )
        let entry = session.messageMenuEntries(for: message("m1", from: "promo@shop.example"), shownIn: nil)
            .first { $0.group == .spam }
        XCTAssertEqual(entry?.disabledReason, "This account has more than one Junk folder")
        XCTAssertEqual(
            session.spamRowAction(forMessageID: "m1", shownIn: nil).entry.disabledReason,
            "This account has more than one Junk folder", "list rows say the same"
        )
    }
}
