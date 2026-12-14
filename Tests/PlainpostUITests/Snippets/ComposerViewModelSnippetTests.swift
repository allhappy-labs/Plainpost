import XCTest
import PlainpostCore
@testable import PlainpostUI

@MainActor
final class ComposerViewModelSnippetTests: XCTestCase {
    private let ada = Account(id: AccountID("acc_ada"), displayName: "Ada Lovelace", email: EmailAddress("ada@example.com"),
                              imapHost: "imap.example.com", smtpHost: "smtp.example.com")
    private let epoch = Date(timeIntervalSince1970: 1_000)

    private func makeComposer(templates: [MailTemplate] = []) -> (ComposerViewModel, SnippetsViewModel) {
        let account = ada
        let composer = ComposerViewModel(
            composer: UnavailableComposerDraftHandler(),
            fromAccounts: ComposerFromAccounts(
                accounts: { [account] }, defaultAccountID: { account.id },
                owner: { _ in account.id }, makeComposer: { _ in UnavailableComposerDraftHandler() }
            )
        )
        let clock = epoch.addingTimeInterval(500)
        let library = SnippetsViewModel(store: InMemoryMailTemplateStore(templates: templates), now: { clock })
        composer.templates = library
        return (composer, library)
    }

    private func template(to: String = "", subject: String = "", body: String) -> MailTemplate {
        MailTemplate(id: "tpl_t", name: "T", to: to, subject: subject, bodyMarkdown: body, createdAt: epoch)
    }

    func testANewMessageGetsRecipientsSubjectAndBodyWithNamesFilledIn() {
        let (composer, library) = makeComposer(templates: [template(
            to: "finance@example.com", subject: "Invoice for {{recipient.full_name}}",
            body: "Hi {{recipient.first_name}},\n\nThanks.\n\n{{my.first_name}}"
        )])
        composer.prepareNewMessage()
        composer.to = "Maria Chen <maria@northwind.example>"

        composer.applyTemplate(library.templates[0])

        XCTAssertEqual(composer.to, "Maria Chen <maria@northwind.example>, finance@example.com")
        XCTAssertEqual(composer.subject, "Invoice for Maria Chen")
        XCTAssertEqual(composer.bodyMarkdown, "Hi Maria,\n\nThanks.\n\nAda")
        XCTAssertNil(composer.statusMessage)
        XCTAssertTrue(composer.hasUnsavedChanges)
        XCTAssertEqual(library.template(id: "tpl_t")?.lastUsedAt, epoch.addingTimeInterval(500))
    }

    func testATemplateWithNoRecipientsKeepsTheSubjectAndAppendsToTheBody() {
        let (composer, _) = makeComposer()
        composer.prepareNewMessage()
        composer.to = "tom@okafor.example"
        composer.subject = "Plans"
        composer.bodyMarkdown = "Sounds good."

        composer.applyTemplate(template(subject: "Ignored", body: "See you then."))

        XCTAssertEqual(composer.to, "tom@okafor.example")
        XCTAssertEqual(composer.subject, "Plans")
        XCTAssertEqual(composer.bodyMarkdown, "Sounds good.\n\nSee you then.")
    }

    func testABareAddressWithNoKnownNameLeavesAGreetingWithoutAName() {
        let (composer, _) = makeComposer()
        composer.prepareNewMessage()
        composer.to = "maria@northwind.example"

        composer.applyTemplate(template(subject: "For {{recipient.first_name}}", body: "Hi {{recipient.first_name}},"))

        XCTAssertEqual(composer.bodyMarkdown, "Hi,")
        XCTAssertEqual(composer.subject, "For")
        XCTAssertEqual(composer.statusMessage, ComposerViewModel.recipientNameUnknownStatus)
        for text in [composer.to, composer.cc, composer.bcc, composer.subject, composer.bodyMarkdown] {
            XCTAssertFalse(text.contains("{{"), text)
        }
    }

    func testAKnownNameForABareAddressIsUsed() {
        let (composer, _) = makeComposer()
        composer.recipientNameLookup = { address in address == "maria@northwind.example" ? ["Maria Chen"] : [] }
        composer.prepareNewMessage()
        composer.to = "maria@northwind.example"

        composer.applyTemplate(template(body: "Hi {{recipient.first_name}},"))

        XCTAssertEqual(composer.bodyMarkdown, "Hi Maria,")
    }

    func testTheTemplatesFirstToRecipientIsUsedWhenToIsEmpty() {
        let (composer, _) = makeComposer()
        composer.prepareNewMessage()
        composer.applyTemplate(template(to: "Tom Okafor <tom@okafor.example>", body: "Hi {{recipient.first_name}}"))
        XCTAssertEqual(composer.to, "Tom Okafor <tom@okafor.example>")
        XCTAssertEqual(composer.bodyMarkdown, "Hi Tom")
    }

    func testAReplyUsesTheSendersNameAndKeepsTheQuoteSeparate() {
        let (composer, _) = makeComposer()
        composer.prepareReply(context: ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID("m1"), rfcMessageID: "<m1@x>",
            references: [], recipient: "maria@northwind.example", subject: "Planning",
            senderName: "Maria Chen", dateLabel: "Sep 26", quotedBody: "Hello"
        ))

        composer.applyTemplate(template(subject: "Ignored", body: "Hi {{recipient.first_name}}, thanks!"))

        XCTAssertEqual(composer.subject, "Re: Planning")
        XCTAssertEqual(composer.bodyMarkdown, "Hi Maria, thanks!")
        XCTAssertNotNil(composer.quotedHistoryMarkdown)
    }

    func testInsertingIntoAForwardGoesAboveTheForwardedMessage() {
        let (composer, _) = makeComposer()
        composer.prepareForward(
            context: ComposerForwardContext(sourceMessageID: MessageID("m1"), subject: "Deck", senderName: "Maria Chen",
                                            senderAddress: "maria@northwind.example", dateLabel: "Sep 26", quotedBody: "Slides"),
            attachments: [], unavailable: []
        )

        composer.applyTemplate(template(body: "FYI"))

        XCTAssertTrue(composer.bodyMarkdown.hasPrefix("FYI\n\n\(TemplateResolver.forwardedMessageHeader)"), composer.bodyMarkdown)
    }

    func testApplyingTwiceInsertsTwice() {
        let (composer, _) = makeComposer()
        composer.prepareNewMessage()
        composer.applyTemplate(template(body: "Thanks!"))
        composer.applyTemplate(template(body: "Thanks!"))
        XCTAssertEqual(composer.bodyMarkdown, "Thanks!\n\nThanks!")
    }

    func testAComposerWithoutAFromChoiceUsesItsFixedSenderName() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.fixedSenderDisplayName = { "Grace Hopper" }
        composer.prepareNewMessage()
        composer.applyTemplate(template(body: "{{my.full_name}}"))
        XCTAssertEqual(composer.bodyMarkdown, "Grace Hopper")
    }

    func testApplyingAMissingTemplateByIDSaysSo() {
        let (composer, _) = makeComposer()
        composer.prepareNewMessage()
        composer.applyTemplate(id: "tpl_gone")
        XCTAssertEqual(composer.bodyMarkdown, "")
        XCTAssertEqual(composer.statusMessage, ComposerViewModel.templateUnavailableStatus)
    }

    func testAReopenedReplyDraftGetsTheBodyAboveItsQuote() {
        let (composer, _) = makeComposer()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Sounds good.\n\nOn Sep 26, 2026, Maria Chen <maria@northwind.example> wrote:\n> Can we meet?\n> Friday?"

        composer.applyTemplate(template(body: "Best,\nAda"))

        XCTAssertEqual(
            composer.bodyMarkdown,
            "Sounds good.\n\nBest,\nAda\n\nOn Sep 26, 2026, Maria Chen <maria@northwind.example> wrote:\n> Can we meet?\n> Friday?"
        )
    }

    func testAGermanAttributionStartsTheQuoteSoTheBodyLandsAboveIt() {
        let (composer, _) = makeComposer()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Danke!\n\nAm 26.09.2026 um 09:00 schrieb Maria Chen <maria@northwind.example>:\n> Passt Freitag?"

        composer.applyTemplate(template(body: "Viele Gruesse"))

        XCTAssertEqual(
            composer.bodyMarkdown,
            "Danke!\n\nViele Gruesse\n\nAm 26.09.2026 um 09:00 schrieb Maria Chen <maria@northwind.example>:\n> Passt Freitag?"
        )
    }

    func testTheForwardMarkerTheAIMenuUsesIsTheOneTheResolverUses() {
        XCTAssertEqual(MailQuoteParts.forwardMarker, TemplateResolver.forwardedMessageHeader)
    }

    func testTheUnknownNameNoticeDoesNotLingerAfterANextApply() {
        let (composer, _) = makeComposer()
        composer.prepareNewMessage()
        composer.to = "maria@northwind.example"
        composer.applyTemplate(template(body: "Hi {{recipient.first_name}},"))
        XCTAssertEqual(composer.statusMessage, ComposerViewModel.recipientNameUnknownStatus)

        composer.applyTemplate(template(body: "Thanks."))

        XCTAssertNil(composer.statusMessage)
    }
}
