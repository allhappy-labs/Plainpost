import XCTest
import PlainpostCore
@testable import PlainpostUI

/// The message menu's entries: which show, in what order, and why one is disabled. iPhone and
/// Mac render exactly these, so these tests are the parity tests too.
final class MessageMenuModelTests: XCTestCase {
    private func respondIDs(_ context: MessageActionContext) -> [String] {
        MessageMenuModel.entries(for: context).filter { $0.group == .respond }.map(\.id)
    }

    func testOneOtherPersonOffersReplyAndForwardButNotReplyAll() {
        XCTAssertEqual(respondIDs(MessageActionContext(otherRecipientCount: 1)), ["reply", "forward"])
    }

    func testNoOtherPersonStillOffersReplyAndForward() {
        XCTAssertEqual(respondIDs(MessageActionContext(otherRecipientCount: 0)), ["reply", "forward"])
    }

    func testMoreThanOneOtherPersonAddsReplyAllBetweenReplyAndForward() {
        XCTAssertEqual(respondIDs(MessageActionContext(otherRecipientCount: 2)), ["reply", "reply-all", "forward"])
    }

    func testWritableMailEnablesEveryReplyEntry() {
        let entries = MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 2))
        XCTAssertTrue(entries.filter { $0.group == .respond }.allSatisfy(\.isEnabled))
    }

    func testReadOnlyMailDisablesEveryReplyEntryWithTheReason() {
        let entries = MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 3, allowsMutations: false))
            .filter { $0.group == .respond }
        XCTAssertEqual(entries.map(\.id), ["reply", "reply-all", "forward"], "read-only disables, it doesn't hide")
        XCTAssertTrue(entries.allSatisfy { $0.disabledReason == MessageMenuModel.readOnlyReason })
    }

    func testDraftReplyWithAIFollowsReplyWhenAIIsAvailable() {
        var context = MessageActionContext(otherRecipientCount: 1)
        context.aiReplyAvailable = true
        XCTAssertEqual(respondIDs(context), ["reply", "forward", "draft-reply-ai"])
        let entry = MessageMenuModel.entries(for: context).first { $0.id == "draft-reply-ai" }
        XCTAssertEqual(entry?.title, "Draft Reply with AI")
        XCTAssertEqual(entry?.action, .draftReplyWithAI)
    }

    func testNoDraftReplyWithAIWithoutAI() {
        XCTAssertFalse(respondIDs(MessageActionContext(otherRecipientCount: 1)).contains("draft-reply-ai"))
        var readOnly = MessageActionContext(otherRecipientCount: 1, allowsMutations: false)
        readOnly.aiReplyAvailable = true
        XCTAssertFalse(respondIDs(readOnly).contains("draft-reply-ai"), "hidden, since it opens a reply")
    }

    func testEntriesKeepTheSpecsSectionOrder() {
        let groups = MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 2)).map(\.group)
        XCTAssertEqual(groups, groups.sorted())
    }

    func testEveryReplyEntryRunsItsOwnAction() {
        let entries = MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 2))
        XCTAssertEqual(entries.filter { $0.group == .respond }.map(\.action), [.reply, .replyAll, .forward])
    }

    @MainActor
    func testExtensionsStartEmptySoEveryExtensionEntryIsHidden() {
        let extensions = MessageMenuExtensions()
        XCTAssertTrue(extensions.templates().isEmpty)
        XCTAssertNil(extensions.quickReply)
        XCTAssertNil(extensions.block)
        XCTAssertNil(extensions.unblock)
        XCTAssertNil(extensions.blockRuleID("promo@shop.example", AccountID("a")))
        XCTAssertEqual(MailTemplateSummary(id: "t1", name: "Thanks").name, "Thanks")
        XCTAssertNotEqual(BlockTarget.sender("a@shop.example"), BlockTarget.domain("shop.example"))
    }

    func testDetailsIsTheLastEntry() {
        XCTAssertEqual(MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 2)).last?.id, "details")
    }

    func testDetailsStayAvailableWhileReadOnly() {
        let details = MessageMenuModel.entries(for: MessageActionContext(allowsMutations: false)).last
        XCTAssertEqual(details?.action, .showDetails)
        XCTAssertEqual(details?.isEnabled, true)
    }

    private func spam(_ context: MessageActionContext) -> MessageMenuEntry? {
        MessageMenuModel.entries(for: context).first { $0.group == .spam }
    }

    func testMailOutsideJunkOffersMarkAsSpam() {
        let entry = spam(MessageActionContext(hasJunkMailbox: true))
        XCTAssertEqual(entry?.id, "mark-as-spam")
        XCTAssertEqual(entry?.action, .markAsSpam)
        XCTAssertEqual(entry?.isEnabled, true)
    }

    func testMailInJunkOffersNotSpam() {
        let entry = spam(MessageActionContext(isInJunk: true, hasJunkMailbox: true))
        XCTAssertEqual(entry?.id, "not-spam")
        XCTAssertEqual(entry?.title, "Not Spam")
        XCTAssertEqual(entry?.action, .markNotSpam)
    }

    func testAnAccountWithoutJunkDisablesMarkAsSpamWithTheReason() {
        XCTAssertEqual(spam(MessageActionContext())?.disabledReason, "This account has no Junk folder")
    }

    func testReadOnlyMailDisablesSpamWithTheReadOnlyReason() {
        XCTAssertEqual(spam(MessageActionContext(allowsMutations: false, hasJunkMailbox: true))?.disabledReason,
                       MessageMenuModel.readOnlyReason)
    }

    func testSpamSitsJustBeforeDetails() {
        let ids = MessageMenuModel.entries(for: MessageActionContext(hasJunkMailbox: true)).map(\.id)
        XCTAssertEqual(Array(ids.suffix(2)), ["mark-as-spam", "details"])
    }

    func testOwnMessagesOfferSendAgainAfterTheReplies() {
        let ids = MessageMenuModel.entries(for: MessageActionContext(otherRecipientCount: 2, isOwn: true)).map(\.id)
        XCTAssertEqual(ids, ["reply", "reply-all", "forward", "send-again", "snooze", "mark-as-spam", "details"])
    }

    func testOthersMessagesHaveNoSendAgain() {
        XCTAssertFalse(MessageMenuModel.entries(for: MessageActionContext()).contains { $0.id == "send-again" })
    }

    func testReadOnlyMailDisablesSendAgain() {
        let entry = MessageMenuModel.entries(for: MessageActionContext(allowsMutations: false, isOwn: true))
            .first { $0.id == "send-again" }
        XCTAssertEqual(entry?.disabledReason, MessageMenuModel.readOnlyReason)
    }

    func testTwoJunkFoldersDisableMarkAsSpamWithTheirOwnReason() {
        let entry = MessageMenuModel.entries(for: MessageActionContext(hasSeveralJunkMailboxes: true))
            .first { $0.id == "mark-as-spam" }
        XCTAssertEqual(entry?.disabledReason, "This account has more than one Junk folder")
    }

    private let templates = [MailTemplateSummary(id: "t2", name: "On my way"), MailTemplateSummary(id: "t1", name: "Thanks")]

    func testQuickReplyListsTemplatesInTheGivenRecentFirstOrder() {
        let entry = MessageMenuModel.entries(for: MessageActionContext(templates: templates)).first { $0.id == "quick-reply" }
        XCTAssertEqual(entry?.children.map(\.id), ["quick-reply.t2", "quick-reply.t1"])
        XCTAssertEqual(entry?.children.map(\.action), [.quickReply(templateID: "t2"), .quickReply(templateID: "t1")])
    }

    func testNoTemplatesHidesQuickReply() {
        XCTAssertFalse(MessageMenuModel.entries(for: MessageActionContext()).contains { $0.id == "quick-reply" })
    }

    func testRemindMeOnEveryAccountOffOnlyWhileReadOnly() {
        func remind(writable: Bool = true) -> MessageMenuEntry? {
            MessageMenuModel.entries(for: MessageActionContext(allowsMutations: writable))
                .first { $0.id == "snooze" }
        }
        XCTAssertEqual(remind()?.title, "Remind Me…", "a Direct account too")
        XCTAssertEqual(remind()?.isEnabled, true)
        XCTAssertEqual(remind()?.isEnabled, true, "the route says so")
        XCTAssertEqual(remind(writable: false)?.disabledReason, MessageMenuModel.readOnlyReason)
    }

    func testBlockOffersSenderAndDomainForACompanyDomain() {
        let block = MessageMenuModel.entries(for: MessageActionContext(canBlock: true)).first { $0.id == "block" }
        XCTAssertEqual(block?.children.map(\.id), ["block-sender", "block-domain"])
    }

    func testBlockHidesBlockDomainForFreeMail() {
        let block = MessageMenuModel.entries(for: MessageActionContext(canBlock: true, senderDomainIsFreeMail: true))
            .first { $0.id == "block" }
        XCTAssertEqual(block?.children.map(\.id), ["block-sender"])
    }

    func testABlockedSenderOffersUnblockInstead() {
        let ids = MessageMenuModel.entries(for: MessageActionContext(canBlock: true, senderBlockRuleID: "rule-7")).map(\.id)
        XCTAssertTrue(ids.contains("unblock"))
        XCTAssertFalse(ids.contains("block"))
        XCTAssertEqual(MessageMenuModel.entries(for: MessageActionContext(senderBlockRuleID: "rule-7"))
            .first { $0.id == "unblock" }?.action, .unblock(ruleID: "rule-7"))
    }

    func testOwnMessagesCannotBeBlocked() {
        let ids = MessageMenuModel.entries(for: MessageActionContext(isOwn: true, canBlock: true, senderBlockRuleID: "r")).map(\.id)
        XCTAssertFalse(ids.contains("block"))
        XCTAssertFalse(ids.contains("unblock"))
    }

    func testEverySectionInTheSpecsOrder() {
        let someoneElse = MessageMenuModel.entries(for: MessageActionContext(
            otherRecipientCount: 2, hasJunkMailbox: true, templates: templates, canBlock: true
        )).map(\.id)
        XCTAssertEqual(someoneElse, ["reply", "reply-all", "forward", "quick-reply", "snooze", "block", "mark-as-spam", "details"])
        let own = MessageMenuModel.entries(for: MessageActionContext(
            otherRecipientCount: 2, hasJunkMailbox: true, isOwn: true, templates: templates, canBlock: true
        )).map(\.id)
        XCTAssertEqual(own, ["reply", "reply-all", "forward", "quick-reply", "send-again", "snooze", "mark-as-spam", "details"])
    }
}
