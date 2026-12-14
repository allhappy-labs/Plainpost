import XCTest
@testable import PlainpostUI

@MainActor
final class AIStatusLineTests: XCTestCase {
    private let english = Locale(identifier: "en_US")

    func testDetectsTheBodiesLanguage() {
        let german = """
        Sehr geehrter Herr Vdovenko, die Frist für die Einreichung Ihrer Steuererklärung 2025 \
        endet am 31. März. Bitte reichen Sie Ihre Unterlagen über ZHprivateTax ein.
        """
        XCTAssertEqual(ConversationLanguage.dominantLanguageName(of: [german], locale: english), "German")
        let englishText = "Good catch, updated. See you Thursday at 10:00 in the Harbour room. Maria"
        XCTAssertEqual(ConversationLanguage.dominantLanguageName(of: [englishText], locale: english), "English")
    }

    /// Review Focus 4: too little text names no language, so the pill falls back.
    func testShortOrEmptyTextHasNoLanguage() {
        XCTAssertNil(ConversationLanguage.dominantLanguageName(of: ["Ok, thanks"], locale: english))
        XCTAssertNil(ConversationLanguage.dominantLanguageName(of: [""], locale: english))
        XCTAssertNil(ConversationLanguage.dominantLanguageName(of: [], locale: english))
        XCTAssertNil(ConversationLanguage.dominantLanguageName(of: ["12345 67890 · 2025-03-31"], locale: english))
    }

    func testTranslationLabelNamesTheSourceFallsBackAndShowsProgress() {
        XCTAssertEqual(TranslationStatusLine.label(sourceLanguageName: "German", progressText: nil), "Translated from German")
        XCTAssertEqual(TranslationStatusLine.label(sourceLanguageName: nil, progressText: nil), "Translated")
        XCTAssertEqual(TranslationStatusLine.label(sourceLanguageName: "German", progressText: "1 of 3"), "Translating 1 of 3…")
    }

    /// Both apps' summary line: a shimmering "Summarizing…" while it's written, then its text.
    func testSummaryPhaseShimmersWhileWrittenThenShowsTheText() {
        XCTAssertEqual(AIStatusPhase.summary(.loading), .working("Summarizing…"))
        XCTAssertEqual(AIStatusPhase.summary(.text("Anna asks for the deposit.")), .done)
        XCTAssertEqual(AIStatusPhase.summary(nil), .hidden)
        XCTAssertTrue(AIStatusPhase.summary(.loading).isWorking)
    }

    /// The translation's line: progress while it runs, the result or the failure after.
    func testTranslationPhaseShowsProgressThenTheResultOrWhy() {
        XCTAssertEqual(
            AIStatusPhase.translation(progressText: "2 of 3", isTranslated: false, failure: nil),
            .working("Translating 2 of 3…")
        )
        XCTAssertEqual(AIStatusPhase.translation(progressText: nil, isTranslated: true, failure: nil), .done)
        XCTAssertEqual(AIStatusPhase.translation(progressText: nil, isTranslated: false, failure: "No network"), .done)
        XCTAssertEqual(AIStatusPhase.translation(progressText: nil, isTranslated: false, failure: nil), .hidden)
    }

    func testModelDetectsTheConversationsLanguageAndClearsIt() {
        var seen: [[String]] = []
        let model = ConversationAIPaneModel(
            assistant: ThreadAIAssistantViewModel(assistant: PaneAssistant()),
            translation: ThreadTranslationViewModel(handler: UnconfiguredThreadTranslationHandler()),
            askMail: AskMailViewModel(handler: ScopedAskMailHandler()),
            languageName: { texts in seen.append(texts); return "German" }
        )

        model.setConversation(planContext(selected: "m2"))
        XCTAssertEqual(model.sourceLanguageName, "German")
        XCTAssertEqual(seen.last?.count, 2, "every original body of the conversation")

        model.setConversation(nil)
        XCTAssertNil(model.sourceLanguageName)
    }
}
