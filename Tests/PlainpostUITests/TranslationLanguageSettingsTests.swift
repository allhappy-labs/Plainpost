import XCTest
@testable import PlainpostUI

@MainActor
final class TranslationLanguageSettingsTests: XCTestCase {
    func testEnglishIsDefaultAndIsPersisted() throws {
        let suite = "TranslationLanguage.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let store = UserDefaultsTranslationLanguagePreferenceStore(defaults: defaults)

        let first = TranslationLanguageSettingsViewModel(
            options: [.init(id: "de", localizedName: "German"),
                      .init(id: "en", localizedName: "English")],
            preferenceStore: store
        )
        XCTAssertEqual(first.selectedLanguageID, "en")

        first.selectLanguage("de")
        let second = TranslationLanguageSettingsViewModel(
            options: first.options,
            preferenceStore: store
        )
        XCTAssertEqual(second.selectedLanguageID, "de")
    }

    func testSearchMatchesLocalizedNameAndIdentifier() {
        let viewModel = TranslationLanguageSettingsViewModel(
            options: [.init(id: "de", localizedName: "German"),
                      .init(id: "en", localizedName: "English")],
            preferenceStore: nil
        )
        viewModel.query = "ger"
        XCTAssertEqual(viewModel.filteredOptions.map(\.id), ["de"])
        viewModel.query = "en"
        XCTAssertEqual(viewModel.filteredOptions.map(\.id), ["en"])
    }

    func testTheChosenAndPreferredLanguagesComeFirstThenEveryOtherOnce() {
        let viewModel = TranslationLanguageSettingsViewModel(
            options: [.init(id: "de", localizedName: "German"), .init(id: "en", localizedName: "English"),
                      .init(id: "fr", localizedName: "French"), .init(id: "uk", localizedName: "Ukrainian")],
            preferenceStore: nil,
            preferredLanguageIDs: TranslationLanguageCatalog.preferredLanguageIDs(["uk-UA", "en-GB", "xx", "en-US"])
        )

        XCTAssertEqual(viewModel.suggestedOptions.map(\.id), ["en", "uk"], "the chosen one, then the device's, each once")
        XCTAssertEqual(viewModel.otherOptions.map(\.id), ["de", "fr"])

        viewModel.query = "fr"
        XCTAssertEqual(viewModel.suggestedOptions, [], "a search lists one group")
        XCTAssertEqual(viewModel.otherOptions.map(\.id), ["fr"])
    }

    func testSearchFindsALanguageByItsEnglishNameToo() {
        let viewModel = TranslationLanguageSettingsViewModel(
            options: [.init(id: "de", localizedName: "Deutsch"), .init(id: "uk", localizedName: "Українська")],
            preferenceStore: nil, preferredLanguageIDs: []
        )
        viewModel.query = "german"
        XCTAssertEqual(viewModel.filteredOptions.map(\.id), ["de"])
        viewModel.query = "Ukrain"
        XCTAssertEqual(viewModel.filteredOptions.map(\.id), ["uk"])
    }
}
