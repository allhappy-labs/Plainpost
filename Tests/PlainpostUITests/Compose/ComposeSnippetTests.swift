import XCTest
import PlainpostCore
@testable import PlainpostUI

/// ";" snippets: finding the ";query" word, matching templates, and `insertSnippet`.
@MainActor
final class ComposeSnippetTests: XCTestCase {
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

    private func template(name: String = "Thanks", to: String = "", cc: String = "", subject: String = "", body: String) -> MailTemplate {
        MailTemplate(id: "tpl_\(name.lowercased())", name: name, to: to, cc: cc, subject: subject, bodyMarkdown: body, createdAt: epoch)
    }

    // MARK: Finding the word

    func testASemicolonStartsAWordOnlyAtTheStartOrAfterWhiteSpace() {
        XCTAssertEqual(ComposeSnippetTrigger.token(in: ";th", caret: 3)?.range, NSRange(location: 0, length: 3))
        XCTAssertEqual(ComposeSnippetTrigger.token(in: "Hi ;th", caret: 6)?.query, "th")
        XCTAssertEqual(ComposeSnippetTrigger.token(in: "Hi\n;", caret: 4)?.query, "")
        XCTAssertNil(ComposeSnippetTrigger.token(in: "Hi;th", caret: 5), "inside a word it is punctuation")
        XCTAssertNil(ComposeSnippetTrigger.token(in: "Hi ; th", caret: 7), "a space right after it")
        XCTAssertNil(ComposeSnippetTrigger.token(in: ";th\nmore", caret: 8), "not across a line")
        XCTAssertEqual(ComposeSnippetTrigger.token(in: "x ;thank yo", caret: 11)?.query, "thank yo", "a name can hold spaces")
        XCTAssertNil(ComposeSnippetTrigger.token(in: "", caret: 0))
    }

    func testMatchingIgnoresCaseAndPutsNamesThatStartWithTheQueryFirst() {
        let templates = [
            template(name: "Say thanks", body: "a"),
            template(name: "Thanks", body: "b"),
            template(name: "Invoice", body: "c"),
        ]
        XCTAssertEqual(ComposeSnippetMatcher.matches(templates, query: "THA").map(\.name), ["Thanks", "Say thanks"])
        XCTAssertEqual(ComposeSnippetMatcher.matches(templates, query: "").count, 3)
        XCTAssertEqual(ComposeSnippetMatcher.matches(templates, query: "thanks ").map(\.name), [],
                       "a space with no match finds nothing, so the picker closes")
    }

    // MARK: insertSnippet (no editor attached: the body and its selection)

    func testASnippetGoesInAtTheCaret() {
        let (composer, library) = makeComposer(templates: [template(body: "Thanks, {{recipient.first_name}}!")])
        composer.prepareNewMessage()
        composer.to = "Maria Chen <maria@northwind.example>"
        composer.bodyMarkdown = "Hello\n\nSee you"
        composer.body.selection = NSRange(location: 7, length: 0)

        composer.insertSnippet(library.templates[0], replacing: nil)

        XCTAssertEqual(composer.bodyMarkdown, "Hello\n\nThanks, Maria!See you")
        XCTAssertEqual(composer.body.selection, NSRange(location: 21, length: 0), "the caret is after it")
        XCTAssertEqual(library.template(id: "tpl_thanks")?.lastUsedAt, epoch.addingTimeInterval(500), "the use is recorded")
    }

    func testASnippetReplacesTheSemicolonWord() {
        let (composer, library) = makeComposer(templates: [template(body: "Thank you!")])
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hi ;tha there"

        composer.insertSnippet(library.templates[0], replacing: NSRange(location: 3, length: 4))

        XCTAssertEqual(composer.bodyMarkdown, "Hi Thank you! there")
    }

    func testASnippetFillsOnlyEmptyToCcAndSubject() {
        let snippet = template(to: "finance@example.com", cc: "boss@example.com", subject: "Invoice", body: "Attached.")
        let (composer, library) = makeComposer(templates: [snippet])
        composer.prepareNewMessage()
        composer.to = "maria@northwind.example"

        composer.insertSnippet(library.templates[0], replacing: nil)

        XCTAssertEqual(composer.to, "maria@northwind.example", "To had someone, so it stays")
        XCTAssertEqual(composer.cc, "boss@example.com")
        XCTAssertEqual(composer.subject, "Invoice")

        composer.subject = "Mine"
        composer.cc = "tom@example.com"
        composer.insertSnippet(library.templates[0], replacing: nil)
        XCTAssertEqual(composer.subject, "Mine")
        XCTAssertEqual(composer.cc, "tom@example.com")
    }

    func testASnippetBeforeOpeningCountsAsContentThePersonAskedFor() {
        let (composer, library) = makeComposer(templates: [template(body: "Thanks, got it.")])
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.prepareReply(to: "maria@northwind.example", subject: "Plans")
        composer.markOpened()
        XCTAssertFalse(composer.holdsUnfinishedDraft, "an untouched reply holds nothing worth a draft")

        composer.prepareReply(to: "maria@northwind.example", subject: "Plans")
        composer.insertSnippet(library.templates[0], replacing: nil)
        composer.markOpened()
        XCTAssertTrue(composer.holdsUnfinishedDraft, "a snippet the person picked is kept, even untouched")
    }

    func testAnUnknownRecipientNameSaysSo() {
        let (composer, library) = makeComposer(templates: [template(body: "Hi {{recipient.first_name}},")])
        composer.prepareNewMessage()
        composer.insertSnippet(library.templates[0], replacing: nil)
        XCTAssertEqual(composer.statusMessage, ComposerViewModel.recipientNameUnknownStatus)
        XCTAssertFalse(composer.bodyMarkdown.contains("{{"), "no marker is left")
    }
}
