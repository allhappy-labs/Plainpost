import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI

/// The composer says what its status is about (`statusKind`), so the iPad's capsule and the
/// status lines colour it without matching words.
final class ComposerStatusKindTests: XCTestCase {
    @MainActor
    private func composer(id: String) -> (ComposerViewModel, InMemoryMailStore) {
        let store = InMemoryMailStore()
        let viewModel = ComposerViewModel(
            composer: ComposerDraftService(
                store: store,
                accountID: AccountID("acc_personal"),
                from: EmailAddress("me@example.com"),
                actor: PlainpostFixtures.guiUser,
                idGenerator: { DraftID(id) }
            )
        )
        viewModel.to = "alice@example.com"
        viewModel.subject = "Status"
        viewModel.bodyMarkdown = "Hello."
        return (viewModel, store)
    }

    @MainActor
    func testANewDraftIsNeutral() {
        let viewModel = ComposerViewModel.preview()
        XCTAssertEqual(viewModel.statusKind, .neutral)
        XCTAssertEqual(viewModel.displayStatusKind, .neutral)
    }

    @MainActor
    func testASaveThatFailsIsAnError() async throws {
        let (viewModel, _) = composer(id: "drf_status_invalid")
        viewModel.attachments = [DraftAttachment(
            id: "att-invalid", filename: "notes\r\nBcc: victim@example.com", mimeType: "text/plain", data: Data()
        )]

        try await viewModel.saveDraft()

        XCTAssertEqual(viewModel.statusMessage, "An attachment is invalid.")
        XCTAssertEqual(viewModel.statusKind, .error)
        XCTAssertEqual(viewModel.displayStatusKind, .error)
        XCTAssertEqual(viewModel.reportedStatusMessage, "An attachment is invalid.")
    }

    @MainActor
    func testASavedDraftReadsInTheAccentAndItsSaveStatusIsNotReported() async throws {
        let (viewModel, _) = composer(id: "drf_status_saved")

        try await viewModel.saveDraft()

        XCTAssertEqual(viewModel.statusMessage, ComposerViewModel.savedStatus)
        XCTAssertEqual(viewModel.statusKind, .neutral)
        XCTAssertEqual(viewModel.displayStatusKind, .info)
        XCTAssertNil(viewModel.reportedStatusMessage, "the save state shows it")
    }

    @MainActor
    func testAMissingSnippetIsAWarningAndANewStatusResetsTheKind() {
        let viewModel = ComposerViewModel.preview()
        viewModel.applyTemplate(id: "gone")
        XCTAssertEqual(viewModel.statusMessage, ComposerViewModel.templateUnavailableStatus)
        XCTAssertEqual(viewModel.statusKind, .warning)
        XCTAssertEqual(viewModel.displayStatusKind, .warning)

        viewModel.statusMessage = "A note"
        XCTAssertEqual(viewModel.statusKind, .neutral, "a plain status carries no outcome")
    }

    func testTheCapsuleTakesItsColourAndGlyphFromTheKind() {
        let palette = PlainpostTokens.Palette.self
        let failed = ComposerStatusCapsuleLook.look(kind: .error, isWorking: false)
        XCTAssertEqual(failed.tint, palette.statusError)
        XCTAssertEqual(failed.systemImage, StatusKind.error.systemImage)
        let saved = ComposerStatusCapsuleLook.look(kind: .info, isWorking: false)
        XCTAssertEqual(saved.tint, palette.accent)
        XCTAssertEqual(saved.systemImage, "checkmark.circle.fill")
        XCTAssertNil(ComposerStatusCapsuleLook.look(kind: .neutral, isWorking: true).systemImage, "a spinner while saving")
        XCTAssertEqual(ComposerStatusCapsuleLook.look(kind: .neutral, isWorking: false).tint, palette.secondaryText)
    }
}
