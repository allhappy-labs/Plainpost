import XCTest
@testable import PlainpostCore

final class ReplyDraftFactoryTests: XCTestCase {
    private let browserActor = Actor(
        id: "browser-extension-user",
        kind: .user,
        displayName: "Plainpost Browser Extension",
        permissions: .guiUser
    )

    func testReplyFactoryPrefersReplyToAndPreservesThreadHeaders() throws {
        let source = fixtureMessage(
            from: "sender@example.com",
            replyTo: "team@example.com",
            subject: "Status",
            rfcMessageID: "<source@example.com>",
            references: ["<older@example.com>"]
        )

        let draft = try ReplyDraftFactory().makeDraft(
            source: source,
            account: fixtureAccount(),
            actor: browserActor,
            id: DraftID("draft-1")
        )

        XCTAssertEqual(draft.to, [EmailAddress("team@example.com")])
        XCTAssertEqual(draft.subject, "Re: Status")
        XCTAssertEqual(draft.inReplyTo, "<source@example.com>")
        XCTAssertEqual(draft.references, ["<older@example.com>", "<source@example.com>"])
        XCTAssertEqual(draft.sourceThreadID, ThreadID("thread-1"))
        XCTAssertEqual(draft.createdBy, browserActor.id)
        XCTAssertFalse(draft.aiGenerated)
    }

    func testReplyFactoryDoesNotDuplicateReplyPrefixOrMessageIDReference() throws {
        let source = fixtureMessage(
            subject: "rE: Status",
            rfcMessageID: "<source@example.com>",
            references: ["<source@example.com>"]
        )

        let draft = try ReplyDraftFactory().makeDraft(
            source: source,
            account: fixtureAccount(),
            actor: browserActor,
            id: DraftID("draft-2")
        )

        XCTAssertEqual(draft.subject, "rE: Status")
        XCTAssertEqual(draft.references, ["<source@example.com>"])
    }

    func testReplyFactoryRejectsMalformedSenders() {
        for address in [
            "missing-at.example.com",
            "two@@example.com",
            "local @example.com",
            "@example.com",
            "local@",
        ] {
            XCTAssertThrowsError(try makeDraft(from: address), "Expected \(address) to be rejected") { error in
                XCTAssertEqual(
                    error as? PlainpostError,
                    .validationFailed("This message does not have a safe reply address.")
                )
            }
        }
    }

    func testReplyFactoryAllowsAutomatedLookingSenders() throws {
        let draft = try makeDraft(from: "notifications@example.com")

        XCTAssertEqual(draft.to, [EmailAddress("notifications@example.com")])
    }

    func testReplyFactoryFallsBackToSenderWhenReplyToIsMalformed() throws {
        let source = fixtureMessage(from: "sender@example.com", replyTo: "not-an-address")

        let draft = try ReplyDraftFactory().makeDraft(
            source: source,
            account: fixtureAccount(),
            actor: browserActor,
            id: DraftID("draft-malformed-reply-to")
        )

        XCTAssertEqual(draft.to, [EmailAddress("sender@example.com")])
    }

    private func makeDraft(from: String) throws -> Draft {
        try ReplyDraftFactory().makeDraft(
            source: fixtureMessage(from: from),
            account: fixtureAccount(),
            actor: browserActor,
            id: DraftID("draft-unsafe")
        )
    }

    private func fixtureMessage(
        from: String = "sender@example.com",
        replyTo: String? = nil,
        subject: String = "Status",
        rfcMessageID: String? = nil,
        references: [String] = []
    ) -> MessageSummary {
        MessageSummary(
            id: MessageID("message-1"),
            threadID: ThreadID("thread-1"),
            from: EmailAddress(from),
            subject: subject,
            preview: "Preview",
            smartCategory: .personal,
            labels: [],
            isSeen: true,
            mailboxPath: "INBOX",
            isDeleted: false,
            body: "Body",
            rfcMessageID: rfcMessageID,
            references: references,
            replyTo: replyTo.map { EmailAddress($0) }
        )
    }

    private func fixtureAccount() -> Account {
        Account(
            id: AccountID("account-1"),
            displayName: "Me",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )
    }

    // MARK: - Replying to your own message

    private func ownMessage(
        from: String = "me@example.com", to: [String], cc: [String] = [], mailboxPath: String = "Sent"
    ) -> MessageSummary {
        MessageSummary(
            id: MessageID("own-1"), threadID: ThreadID("thread-1"), from: EmailAddress(from),
            subject: "Plan", preview: "Preview", smartCategory: .personal, labels: [], isSeen: true,
            mailboxPath: mailboxPath, isDeleted: false, body: "Body", rfcMessageID: "<own-1@example.com>",
            to: to.map { EmailAddress($0) }, cc: cc.map { EmailAddress($0) }
        )
    }

    func testReplyToYourOwnMessageGoesToItsOriginalTo() throws {
        let draft = try ReplyDraftFactory().makeDraft(
            source: ownMessage(to: ["maria@example.org"], cc: ["tom@example.org"]),
            account: fixtureAccount(), actor: browserActor, id: DraftID("own-reply"), kind: .reply
        )
        XCTAssertEqual(draft.to, [EmailAddress("maria@example.org")], "not back to yourself")
        XCTAssertEqual(draft.cc, [], "Reply leaves Cc out, as for anyone's message")
    }

    func testReplyAllToYourOwnMessageKeepsToAndCcWithoutYou() throws {
        let draft = try ReplyDraftFactory().makeDraft(
            source: ownMessage(to: ["maria@example.org", "ME@example.com"], cc: ["tom@example.org", "me@example.com"]),
            account: fixtureAccount(), actor: browserActor, id: DraftID("own-reply-all"), kind: .replyAll
        )
        XCTAssertEqual(draft.to, [EmailAddress("maria@example.org")])
        XCTAssertEqual(draft.cc, [EmailAddress("tom@example.org")], "Cc stays Cc")
    }

    func testYourOwnMessageSentOnlyToYourselfRepliesToYourself() throws {
        let draft = try ReplyDraftFactory().makeDraft(
            source: ownMessage(to: ["me@example.com"]),
            account: fixtureAccount(), actor: browserActor, id: DraftID("note-to-self"), kind: .reply
        )
        XCTAssertEqual(draft.to, [EmailAddress("me@example.com")])
    }

    func testAMessageFiledInSentFromAnAliasIsYours() throws {
        let draft = try ReplyDraftFactory().makeDraft(
            source: ownMessage(from: "alias@other.example", to: ["maria@example.org"]),
            account: fixtureAccount(), actor: browserActor, id: DraftID("alias"), kind: .reply,
            inSentFolder: true
        )
        XCTAssertEqual(draft.to, [EmailAddress("maria@example.org")])
    }

    func testSomeoneElsesMessageStillRepliesToItsSender() throws {
        let draft = try ReplyDraftFactory().makeDraft(
            source: ownMessage(from: "maria@example.org", to: ["me@example.com", "tom@example.org"], mailboxPath: "INBOX"),
            account: fixtureAccount(), actor: browserActor, id: DraftID("theirs"), kind: .reply
        )
        XCTAssertEqual(draft.to, [EmailAddress("maria@example.org")])
    }

    func testReplyToAMessageYouSentToYourselfAndCopiedToOthersGoesToTheCopiedPeople() throws {
        let source = ownMessage(to: ["me@example.com"], cc: ["maria@example.org", "tom@example.org"])
        let reply = try ReplyDraftFactory().makeDraft(
            source: source, account: fixtureAccount(), actor: browserActor, id: DraftID("self-cc"), kind: .reply
        )
        XCTAssertEqual(reply.to, [EmailAddress("maria@example.org"), EmailAddress("tom@example.org")])
        XCTAssertEqual(reply.cc, [])
        let replyAll = try ReplyDraftFactory().makeDraft(
            source: source, account: fixtureAccount(), actor: browserActor, id: DraftID("self-cc-all"), kind: .replyAll
        )
        XCTAssertEqual(replyAll.to, [EmailAddress("maria@example.org"), EmailAddress("tom@example.org")], "no empty To")
        XCTAssertEqual(replyAll.cc, [])
    }

    func testSentMailboxIsKnownByFlagOrNameUnlessAnotherRoleIsFlagged() {
        XCTAssertTrue(SentMailbox.isSent(path: "Anything", specialUse: "\\Sent"))
        XCTAssertTrue(SentMailbox.isSent(path: "INBOX.Sent Items", specialUse: nil))
        XCTAssertTrue(SentMailbox.isSent(path: "Sent", specialUse: nil))
        XCTAssertFalse(SentMailbox.isSent(path: "Sent", specialUse: "\\Archive"))
        XCTAssertFalse(SentMailbox.isSent(path: "INBOX", specialUse: nil))
        XCTAssertFalse(SentMailbox.isSent(path: "Projects", specialUse: nil))
    }

    func testAStoreSaysWhichMessagesAreFiledInSent() {
        struct Mailboxes: MailboxRepository {
            let mailboxes: [Mailbox]
        }
        let store = Mailboxes(mailboxes: [
            Mailbox(id: MailboxID("m1"), accountID: AccountID("account-1"), name: "Outbox copies", path: "Outbox copies", specialUse: "\\Sent"),
        ])
        XCTAssertTrue(store.isInSentFolder(ownMessage(to: ["a@b.example"], mailboxPath: "Outbox copies"), accountID: AccountID("account-1")))
        XCTAssertFalse(store.isInSentFolder(ownMessage(to: ["a@b.example"], mailboxPath: "INBOX"), accountID: AccountID("account-1")))
        XCTAssertFalse(store.isInSentFolder(ownMessage(to: ["a@b.example"], mailboxPath: "Outbox copies"), accountID: AccountID("other")))
    }

    func testOwnMessageDetectionComparesBareLowercasedAddresses() {
        XCTAssertTrue(ReplyAddressPolicy.isOwnMessage(
            sender: EmailAddress("Me <ME@Example.com>"), ownAddresses: ["me@example.com"], inSentFolder: false
        ))
        XCTAssertFalse(ReplyAddressPolicy.isOwnMessage(
            sender: EmailAddress("maria@example.org"), ownAddresses: ["me@example.com"], inSentFolder: false
        ))
        XCTAssertNil(ReplyAddressPolicy.ownMessageRecipients(replyAll: true, to: [], cc: [], ownAddresses: ["me@example.com"]),
                     "a message with no To falls back to the ordinary reply")
    }
}
