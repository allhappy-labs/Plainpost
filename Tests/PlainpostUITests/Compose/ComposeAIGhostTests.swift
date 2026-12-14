import XCTest
import PlainpostAI
import PlainpostCore
@testable import PlainpostUI

/// The ✦ AI bar's ghost text: AI output waits in grey for Keep or Undo, never in the body
/// until Keep, and Send waits for the choice.
@MainActor
final class ComposeAIGhostTests: XCTestCase {
    private func newMessage(body: String) -> ComposerViewModel {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.to = "maria@northwind.example"
        composer.subject = "Plans"
        composer.bodyMarkdown = body
        return composer
    }

    private func model(
        _ composer: ComposerViewModel,
        rewrite: @escaping @Sendable (String, ComposeAIAction) async throws -> String,
        draftReply: (@MainActor @Sendable (MessageID) async throws -> String)? = nil
    ) -> ComposeAIMenuModel {
        let model = ComposeAIMenuModel(composer: composer, services: ComposeAIServices(
            status: { .available(runsLocally: true, providerName: "Apple Foundation Models") },
            rewrite: rewrite,
            translationLanguages: { [TranslationLanguageOption(id: "en", localizedName: "English"),
                                     TranslationLanguageOption(id: "de", localizedName: "German")] },
            draftReply: draftReply
        ))
        model.announce = { _ in }
        model.refresh()
        return model
    }

    func testAChipMakesGhostTextAndLeavesTheBodyAlone() async throws {
        let composer = newMessage(body: "see you tuesday, we can talk about the plan then")
        let menu = model(composer) { _, action in
            XCTAssertEqual(action, .shorten)
            return "See you Tuesday."
        }
        XCTAssertTrue(composer.canSend)

        await menu.run(.shorten, output: .ghost)

        XCTAssertEqual(composer.bodyMarkdown, "see you tuesday, we can talk about the plan then")
        let ghost = try XCTUnwrap(composer.body.ghost)
        XCTAssertEqual(ghost.proposed, "See you Tuesday.")
        XCTAssertEqual(ghost.range, NSRange(location: 0, length: 16))
        XCTAssertFalse(composer.canSend, "Send waits for Keep or Undo")
        XCTAssertFalse(menu.canStart, "one suggestion at a time")
    }

    func testUndoLeavesTheBodyByteForByteAsItWas() async {
        let body = "see you tuesday  \n\nok"
        let composer = newMessage(body: body)
        let before = composer.bodyMarkdown
        let wasUnsaved = composer.hasUnsavedChanges
        let menu = model(composer) { _, _ in "Changed." }

        await menu.run(.makeFormal, output: .ghost)
        menu.discardGhost()

        XCTAssertNil(composer.body.ghost)
        XCTAssertEqual(composer.bodyMarkdown, before)
        XCTAssertEqual(composer.hasUnsavedChanges, wasUnsaved)
        XCTAssertTrue(composer.canSend)
        XCTAssertFalse(menu.showsUndo, "nothing was applied, so there's nothing to undo")
    }

    func testKeepAppliesItAndOffersUndo() async {
        let composer = newMessage(body: "see you tuesday")
        let menu = model(composer) { _, _ in "See you Tuesday." }

        await menu.run(.proofread, output: .ghost)
        menu.keepGhost()

        XCTAssertNil(composer.body.ghost)
        XCTAssertEqual(composer.bodyMarkdown, "See you Tuesday.")
        XCTAssertTrue(composer.canSend)
        XCTAssertTrue(menu.showsUndo)
        menu.undoLastChange()
        XCTAssertEqual(composer.bodyMarkdown, "see you tuesday")
    }

    func testKeepKeepsQuotedMailBelow() async throws {
        let quote = "On Sep 26, Maria Chen wrote:\n> Secret plans"
        let composer = newMessage(body: "see you tuesday\n\n" + quote)
        let menu = model(composer) { text, _ in
            XCTAssertEqual(text, "see you tuesday", "quoted mail never reaches AI")
            return "See you Tuesday."
        }

        await menu.run(.proofread, output: .ghost)
        let ghost = try XCTUnwrap(composer.body.ghost)
        XCTAssertEqual(ghost.range, NSRange(location: 0, length: 16), "only the AI's part is grey")
        menu.keepGhost()

        XCTAssertEqual(composer.bodyMarkdown, "See you Tuesday.\n\n" + quote)
    }

    func testKeepIsRefusedWhenTheBodyChangedMeanwhile() async {
        let composer = newMessage(body: "see you tuesday")
        let menu = model(composer) { _, _ in "See you Tuesday." }

        await menu.run(.proofread, output: .ghost)
        composer.bodyMarkdown = "see you wednesday"  // a template, an agent: not the read-only editor
        menu.keepGhost()

        XCTAssertEqual(composer.bodyMarkdown, "see you wednesday")
        XCTAssertNil(composer.body.ghost)
        XCTAssertEqual(menu.failure, ComposeAIMenuModel.changedMessage)
        XCTAssertFalse(menu.showsUndo)
    }

    func testFinishItDraftsAnEmptyReplyAndExpandsWrittenText() async throws {
        let composer = ComposerViewModel.preview()
        composer.prepareReply(context: ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID("m1"), rfcMessageID: "<m1@x>",
            references: [], recipient: "maria@northwind.example", subject: "Planning",
            senderName: "Maria Chen", dateLabel: "Sep 26", quotedBody: "Secret plans"
        ))
        let menu = model(composer, rewrite: { text, action in
            XCTAssertEqual(action, .expand)
            return text + " More."
        }, draftReply: { _ in "Tuesday works for me." })

        await menu.finishIt()
        XCTAssertEqual(composer.body.ghost?.proposed, "Tuesday works for me.")
        XCTAssertEqual(composer.bodyMarkdown, "", "the draft waits for Keep")
        menu.keepGhost()
        XCTAssertEqual(composer.bodyMarkdown, "Tuesday works for me.")
        XCTAssertEqual(menu.undo?.message, ComposeAIMenuModel.draftUndoMessage)

        await menu.finishIt()
        XCTAssertEqual(composer.body.ghost?.proposed, "Tuesday works for me. More.")
    }

    func testClosingTheComposerDropsGhostText() async {
        let composer = newMessage(body: "see you tuesday")
        let menu = model(composer) { _, _ in "See you Tuesday." }
        await menu.run(.proofread, output: .ghost)
        menu.stop()
        XCTAssertNil(composer.body.ghost)
        XCTAssertEqual(composer.bodyMarkdown, "see you tuesday")
    }

    func testNoGhostTextWhileWritingToolsIsActive() async {
        let composer = newMessage(body: "see you tuesday")
        let menu = model(composer) { _, _ in "See you Tuesday." }
        let selection = WritingToolsSelection()
        menu.textSelection = selection

        await menu.run(.proofread, output: .ghost)

        XCTAssertNil(composer.body.ghost)
        XCTAssertEqual(menu.failure, ComposeAIMenuModel.writingToolsMessage)
        withExtendedLifetime(selection) {}
    }

    func testTheMenuStillAppliesDirectly() async {
        let composer = newMessage(body: "see you tuesday")
        let menu = model(composer) { _, _ in "See you Tuesday." }
        await menu.run(.proofread)
        XCTAssertNil(composer.body.ghost)
        XCTAssertEqual(composer.bodyMarkdown, "See you Tuesday.")
    }
}

/// The Translate chip: shown only when the recipients' country domains point to another language.
final class ComposeAITranslateSuggestionTests: XCTestCase {
    private let options = [
        TranslationLanguageOption(id: "en", localizedName: "English"),
        TranslationLanguageOption(id: "de", localizedName: "German"),
        TranslationLanguageOption(id: "fr", localizedName: "French"),
        TranslationLanguageOption(id: "uk", localizedName: "Ukrainian"),
    ]

    func testCountryDomainsMapToLanguages() {
        XCTAssertEqual(ComposeAITranslateSuggestion.language(forAddress: "anna@firma.de"), "de")
        XCTAssertEqual(ComposeAITranslateSuggestion.language(forAddress: "Hans <hans@example.co.at>"), "de")
        XCTAssertEqual(ComposeAITranslateSuggestion.language(forAddress: "x@y.CH"), "de")
        XCTAssertEqual(ComposeAITranslateSuggestion.language(forAddress: "o@pošta.ua"), "uk")
        XCTAssertEqual(ComposeAITranslateSuggestion.language(forAddress: "j@example.com.br"), "pt")
        XCTAssertEqual(ComposeAITranslateSuggestion.language(forAddress: "k@naver.kr"), "ko")
        XCTAssertNil(ComposeAITranslateSuggestion.language(forAddress: "maria@northwind.example"))
        XCTAssertNil(ComposeAITranslateSuggestion.language(forAddress: "maria@gmail.com"))
        XCTAssertNil(ComposeAITranslateSuggestion.language(forAddress: "not an address"))
    }

    func testOffersTheRecipientsLanguageWhenItIsNotTheUsers() {
        let suggestion = ComposeAITranslateSuggestion.suggestion(
            recipients: ["anna@firma.de", "team@example.com"], userLanguages: ["en"], options: options
        )
        XCTAssertEqual(suggestion?.id, "de")
    }

    func testHiddenWhenTheRecipientsWriteTheUsersLanguage() {
        XCTAssertNil(ComposeAITranslateSuggestion.suggestion(
            recipients: ["anna@firma.de"], userLanguages: ["de", "en"], options: options
        ))
        XCTAssertNil(ComposeAITranslateSuggestion.suggestion(
            recipients: ["maria@gmail.com"], userLanguages: ["en"], options: options
        ), "no country domain, no guess")
        XCTAssertNil(ComposeAITranslateSuggestion.suggestion(recipients: [], userLanguages: ["en"], options: options))
    }

    func testHiddenWhenTranslateDoesntOfferTheLanguage() {
        XCTAssertNil(ComposeAITranslateSuggestion.suggestion(
            recipients: ["taro@example.jp"], userLanguages: ["en"], options: options
        ))
    }

    func testTheLanguageMostRecipientsShareWinsAndTheFirstBreaksATie() {
        XCTAssertEqual(ComposeAITranslateSuggestion.suggestion(
            recipients: ["a@x.fr", "b@y.de", "c@z.at"], userLanguages: ["en"], options: options
        )?.id, "de")
        XCTAssertEqual(ComposeAITranslateSuggestion.suggestion(
            recipients: ["a@x.fr", "b@y.de"], userLanguages: ["en"], options: options
        )?.id, "fr")
    }

    func testTheUsersLanguagesAreTheSettingsLanguageAndTheDevices() {
        let languages = ComposeAITranslateSuggestion.userLanguages(
            options: [TranslationLanguageOption(id: "uk", localizedName: "Ukrainian")],
            locale: Locale(identifier: "en_US")
        )
        XCTAssertEqual(languages, ["uk", "en"])
    }
}

@MainActor
private final class WritingToolsSelection: ComposeAITextSelecting {
    func selectedText() -> MarkdownEditorSelection? { nil }
    func replaceSelection(_ original: MarkdownEditorSelection, subrange: NSRange, with replacement: String) -> Bool { false }
    var isWritingToolsActive: Bool { true }
}
