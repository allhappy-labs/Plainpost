import XCTest
@testable import PlainpostUI

final class ComposeAITranslationLanguagesTests: XCTestCase {
    func testSettingsLanguageThenDeviceLanguagesThenTheShortlistEachOnce() {
        let catalog = [("de", "German"), ("en", "English"), ("es", "Spanish"), ("fr", "French"), ("uk", "Ukrainian")]
            .map { TranslationLanguageOption(id: $0.0, localizedName: $0.1) }
        let options = ComposeAITranslationLanguages.options(
            preferred: TranslationLanguageOption(id: "uk", localizedName: "Ukrainian"),
            catalog: catalog,
            deviceLanguages: ["en-GB", "de-DE", "xx"]
        )
        XCTAssertEqual(options.map(\.id), ["uk", "en", "de", "es", "fr"])
    }
}
