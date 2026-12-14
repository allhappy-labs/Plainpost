import Foundation

/// The Translate to › languages. Mail translation has one Settings language and its catalog
/// is every language the OS names, too long for a menu. So the list is: that Settings
/// language, the device's own languages, then a fixed shortlist, each once.
enum ComposeAITranslationLanguages {
    static let shortlist = ["en", "es", "fr", "de", "it", "pt", "nl", "pl", "uk", "ja", "zh", "ko"]

    static func options(
        preferred: TranslationLanguageOption,
        catalog: [TranslationLanguageOption],
        deviceLanguages: [String] = Locale.preferredLanguages
    ) -> [TranslationLanguageOption] {
        let deviceCodes = deviceLanguages.compactMap { Locale(identifier: $0).language.languageCode?.identifier }
        var seen = Set<String>()
        var result: [TranslationLanguageOption] = []
        for id in [preferred.id] + deviceCodes + shortlist {
            guard seen.insert(id).inserted else { continue }
            if id == preferred.id {
                result.append(preferred)
            } else if let option = catalog.first(where: { $0.id == id }) {
                result.append(option)
            }
        }
        return result
    }
}
