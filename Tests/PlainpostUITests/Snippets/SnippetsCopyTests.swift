import XCTest
import PlainpostCore
@testable import PlainpostUI

/// Templates are Snippets everywhere the user looks. `MailTemplate`, its tables, `template.v1`
/// and `templates.v1` keep their names: they are the Node contract.
@MainActor
final class SnippetsCopyTests: XCTestCase {
    func testSettingsSectionIsSnippets() {
        XCTAssertEqual(PlainpostSettingsSection.snippets.title, "Snippets")
        XCTAssertEqual(PlainpostSettingsSection.snippets.systemImage, "doc.text")
        XCTAssertEqual(PlainpostSettingsSection.snippets.rawValue, "snippets")
    }

    func testViewModelStringsSaySnippet() {
        for text in [
            SnippetsViewModel.settingsEmptyText, SnippetsViewModel.insertEmptyText,
            SnippetsViewModel.variablesFootnote, SnippetsViewModel.missingNameMessage,
            SnippetsViewModel.tooLargeMessage, ComposerViewModel.templateUnavailableStatus,
        ] {
            XCTAssertTrue(text.lowercased().contains("snippet"), text)
            XCTAssertFalse(text.lowercased().contains("template"), text)
        }
        XCTAssertEqual(SnippetEditorView.newTitle, "New Snippet")
        XCTAssertEqual(SnippetEditorView.editTitle, "Edit Snippet")
        XCTAssertEqual(SnippetEditorView.deleteTitle, "Delete Snippet")
        XCTAssertEqual(SnippetEditorView.deleteConfirmation, "Delete this snippet?")
        XCTAssertEqual(SnippetsSettingsPage.addTitle, "Add Snippet…")
    }

    func testSyncLinesSaySnippet() {
        let model = SnippetsViewModel.preview()
        let lines: [String] = {
            model.syncAvailability = { .available }
            let available = model.syncFooter ?? ""
            model.syncAvailability = { .unavailable(reason: "Offline") }
            let unavailable = model.syncFooter ?? ""
            let row = SyncNodeFeatureList(mode: .advertise).rows.first { $0.id == "synced-rules-templates" }?.title ?? ""
            return [available, unavailable, row]
        }()
        for line in lines { XCTAssertTrue(line.lowercased().contains("snippet"), line) }
    }

    #if os(macOS)
    func testMacSettingsOrderMatchesSpec() {
        XCTAssertEqual(
            PlainpostSettingsGroup.allCases.flatMap(\.sections),
            [.general, .inbox, .ai, .signatures, .snippets, .rulesLabels, .privacy, .syncNode, .calendars, .advanced]
        )
    }
    #endif

    /// Signatures is a Settings section on both apps.
    func testSignaturesSection() {
        XCTAssertEqual(PlainpostSettingsSection.signatures.title, "Signatures")
        XCTAssertEqual(PlainpostSettingsSection.signatures.systemImage, "pencil.line")
    }
}
