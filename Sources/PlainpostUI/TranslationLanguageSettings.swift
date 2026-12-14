import Foundation
import Combine

public struct TranslationLanguageOption: Equatable, Identifiable, Sendable {
    public let id: String
    public let localizedName: String

    /// The language's English name, for prompts and the chat's Translate suggestion; the
    /// localized name when English has none.
    public var englishName: String {
        Locale(identifier: "en").localizedString(forLanguageCode: id) ?? localizedName
    }
}

public extension TranslationLanguageOption {
    /// The saved translation language, read off the main actor: what summaries are written in.
    static func saved(
        in store: any TranslationLanguagePreferenceStore = UserDefaultsTranslationLanguagePreferenceStore()
    ) -> TranslationLanguageOption {
        let id = store.selectedLanguageID() ?? TranslationLanguageCatalog.defaultLanguageID
        return TranslationLanguageOption(id: id, localizedName: Locale.current.localizedString(forLanguageCode: id) ?? id)
    }
}

public protocol TranslationLanguagePreferenceStore {
    func selectedLanguageID() -> String?
    func saveSelectedLanguageID(_ languageID: String)
}

public enum TranslationLanguageCatalog {
    public static let defaultLanguageID = "en"

    /// The device's preferred languages as language codes ("en-GB" → "en"), in order.
    public static func preferredLanguageIDs(_ preferred: [String] = Locale.preferredLanguages) -> [String] {
        preferred.compactMap { Locale(identifier: $0).language.languageCode?.identifier }
    }

    public static func options(locale: Locale = .current) -> [TranslationLanguageOption] {
        Set(Locale.availableIdentifiers.compactMap {
            Locale(identifier: $0).language.languageCode?.identifier
        }).compactMap { id in
            guard let name = locale.localizedString(forLanguageCode: id) else { return nil }
            return TranslationLanguageOption(id: id, localizedName: name)
        }
        .sorted {
            let order = $0.localizedName.localizedCaseInsensitiveCompare($1.localizedName)
            return order == .orderedSame ? $0.id < $1.id : order == .orderedAscending
        }
    }
}

public final class UserDefaultsTranslationLanguagePreferenceStore:
    TranslationLanguagePreferenceStore, @unchecked Sendable {
    private let defaults: UserDefaults
    private let key: String

    public init(
        defaults: UserDefaults = .standard,
        key: String = "Plainpost.ai.translationLanguageID"
    ) {
        self.defaults = defaults
        self.key = key
    }

    public func selectedLanguageID() -> String? {
        defaults.string(forKey: key)
    }

    public func saveSelectedLanguageID(_ languageID: String) {
        defaults.set(languageID, forKey: key)
    }
}

@MainActor
public final class TranslationLanguageSettingsViewModel: ObservableObject {
    public let options: [TranslationLanguageOption]
    @Published public private(set) var selectedLanguageID: String
    @Published public var query = ""

    /// The languages this person reads (the device's preferred languages), offered first.
    public let preferredLanguageIDs: [String]

    private let preferenceStore: (any TranslationLanguagePreferenceStore)?

    public init(
        options: [TranslationLanguageOption],
        preferenceStore: (any TranslationLanguagePreferenceStore)? = nil,
        preferredLanguageIDs: [String] = TranslationLanguageCatalog.preferredLanguageIDs()
    ) {
        self.options = options
        self.preferenceStore = preferenceStore
        self.preferredLanguageIDs = preferredLanguageIDs

        let storedLanguageID = preferenceStore?.selectedLanguageID()
        let resolvedLanguageID: String
        if let storedLanguageID, options.contains(where: { $0.id == storedLanguageID }) {
            resolvedLanguageID = storedLanguageID
        } else if options.contains(where: { $0.id == TranslationLanguageCatalog.defaultLanguageID }) {
            resolvedLanguageID = TranslationLanguageCatalog.defaultLanguageID
        } else {
            resolvedLanguageID = options.first?.id ?? TranslationLanguageCatalog.defaultLanguageID
        }

        selectedLanguageID = resolvedLanguageID
        if storedLanguageID != resolvedLanguageID {
            preferenceStore?.saveSelectedLanguageID(resolvedLanguageID)
        }
    }

    public var selectedOption: TranslationLanguageOption {
        options.first { $0.id == selectedLanguageID }
            ?? TranslationLanguageOption(id: "en", localizedName: "English")
    }

    /// The languages matching the search: by name in this language or in English ("German" finds
    /// Deutsch on a German Mac), or by code.
    public var filteredOptions: [TranslationLanguageOption] {
        let needle = query.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !needle.isEmpty else { return options }
        return options.filter {
            $0.id.localizedCaseInsensitiveContains(needle)
                || $0.localizedName.localizedStandardContains(needle)
                || $0.englishName.localizedStandardContains(needle)
        }
    }

    /// The picker's first group while nothing is searched: the chosen language and the device's
    /// preferred ones, in that order, each once.
    public var suggestedOptions: [TranslationLanguageOption] {
        guard query.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return [] }
        var seen = Set<String>()
        return ([selectedLanguageID] + preferredLanguageIDs).compactMap { id in
            guard seen.insert(id).inserted else { return nil }
            return options.first { $0.id == id }
        }
    }

    /// The picker's second group: every other matching language, A to Z.
    public var otherOptions: [TranslationLanguageOption] {
        let suggested = Set(suggestedOptions.map(\.id))
        return filteredOptions.filter { !suggested.contains($0.id) }
    }

    public func selectLanguage(_ id: String) {
        guard options.contains(where: { $0.id == id }) else { return }
        selectedLanguageID = id
        preferenceStore?.saveSelectedLanguageID(id)
    }
}
