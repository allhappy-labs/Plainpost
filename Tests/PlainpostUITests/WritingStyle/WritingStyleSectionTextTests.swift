import Foundation
import XCTest
import PlainpostAI
import PlainpostCore
@testable import PlainpostUI

final class WritingStyleSectionTextTests: XCTestCase {
    private let gb = Locale(identifier: "en_GB")
    private let fresh = WritingStyleState(autoLearnDisabled: false, lastAutomaticAttemptAt: nil, nodeChecked: false, lastFailure: nil)

    func testStatusReadsNotLearnedYet() {
        XCTAssertEqual(WritingStyleSectionText.status(style: nil, state: fresh, progress: nil, error: nil, locale: gb), "Not learned yet")
    }

    func testStatusForALearnedStyle() {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = .current
        let learnedAt = calendar.date(from: DateComponents(year: 2026, month: 10, day: 20, hour: 12))!
        let style = WritingStyle(text: "Short.", origin: .learned, learnedAt: learnedAt, sampleCount: 100, updatedAt: learnedAt)
        XCTAssertEqual(
            WritingStyleSectionText.status(style: style, state: fresh, progress: nil, error: nil, locale: gb),
            "Learned from 100 sent emails on 20 Oct"
        )
    }

    func testStatusForAnEditedStyle() {
        let style = WritingStyle(text: "Mine.", origin: .edited, updatedAt: Date())
        XCTAssertEqual(WritingStyleSectionText.status(style: style, state: fresh, progress: nil, error: nil, locale: gb), "Edited by you")
    }

    func testStatusWhileLearning() {
        XCTAssertEqual(
            WritingStyleSectionText.status(style: nil, state: fresh, progress: .init(read: 40, total: 100), error: nil, locale: gb),
            "Reading 40 of 100…"
        )
    }

    func testStatusAfterAnInterruptedRun() {
        XCTAssertEqual(
            WritingStyleSectionText.status(style: nil, state: fresh, progress: nil, error: "Learning was interrupted, try again.", locale: gb),
            "Learning was interrupted, try again."
        )
    }

    func testProviderNoteNamesTheProvider() {
        XCTAssertEqual(WritingStyleSectionText.providerNote(providerName: "OpenRouter"), "Learning reads your recent sent emails with OpenRouter.")
    }

    func testSyncNoteOnlyForSyncNodeUsers() {
        XCTAssertEqual(WritingStyleSectionText.footer(providerName: "OpenRouter", isNodeUser: true),
                       "Learning reads your recent sent emails with OpenRouter. It syncs to your other devices through your own server.")
        XCTAssertEqual(WritingStyleSectionText.footer(providerName: "OpenRouter", isNodeUser: false),
                       "Learning reads your recent sent emails with OpenRouter.")
    }
}

final class WritingStyleSectionModeTests: XCTestCase {
    private let gb = Locale(identifier: "en_GB")
    private let fresh = WritingStyleState(autoLearnDisabled: false, lastAutomaticAttemptAt: nil, nodeChecked: false, lastFailure: nil)
    private let learned = WritingStyle(text: "Short.", origin: .learned, learnedAt: Date(), sampleCount: 100, updatedAt: Date())

    private func mode(style: WritingStyle?, learning: Bool, progress: WritingStyleLearningProgress? = nil, error: String? = nil, editing: Bool = false) -> WritingStyleSectionMode {
        WritingStyleSectionMode.make(style: style, state: fresh, isLearning: learning, progress: progress, error: error, isWritingByHand: editing, locale: gb)
    }

    func testNoStyleExplainsAndOffersToLearn() {
        XCTAssertEqual(mode(style: nil, learning: false), .empty(error: nil))
        XCTAssertEqual(WritingStyleSectionMode.emptyExplanation,
                       "Plainpost hasn't learned how you write yet. AI drafts use a neutral tone until it does.")
    }

    func testAFailureShowsUnderTheLearnButton() {
        XCTAssertEqual(mode(style: nil, learning: false, error: "Learning didn't finish. Your previous style is kept."),
                       .empty(error: "Learning didn't finish. Your previous style is kept."))
    }

    func testLearningBeforeTheFirstBatchIsIndeterminate() {
        XCTAssertEqual(mode(style: nil, learning: true), .learning(label: "Reading your sent mail…", fraction: nil))
    }

    func testLearningShowsHowFarItGot() {
        XCTAssertEqual(mode(style: nil, learning: true, progress: .init(read: 40, total: 100)),
                       .learning(label: "Reading 40 of 100…", fraction: 0.4))
    }

    func testRelearningAlsoShowsProgressInsteadOfTheEditor() {
        XCTAssertEqual(mode(style: learned, learning: true, progress: .init(read: 5, total: 10)),
                       .learning(label: "Reading 5 of 10…", fraction: 0.5))
    }

    func testASavedStyleShowsItsStatus() {
        guard case let .saved(status, error) = mode(style: learned, learning: false) else { return XCTFail() }
        XCTAssertTrue(status.hasPrefix("Learned from 100 sent emails on "), status)
        XCTAssertNil(error)
    }

    func testWritingItYourselfOpensTheEditorWithoutAStyle() {
        XCTAssertEqual(mode(style: nil, learning: false, editing: true), .saved(status: "Not saved yet", error: nil))
    }

    @MainActor
    func testSectionFooterExplainsTheEmptyStateAndWhoReadsTheMail() {
        XCTAssertEqual(
            WritingStyleSectionText.sectionFooter(isEmpty: true, isAIOff: false, providerName: "Anthropic", isNodeUser: false),
            [WritingStyleSectionMode.emptyExplanation, "Learning reads your recent sent emails with Anthropic."])
        XCTAssertEqual(
            WritingStyleSectionText.sectionFooter(isEmpty: false, isAIOff: true, providerName: "Anthropic", isNodeUser: false),
            ["Turn on AI to learn your style."], "with AI off nothing reads the mail")
    }
}
