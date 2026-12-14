import Foundation
import PlainpostCore
import PlainpostSecrets

/// The user's connection to one remote vendor: their API key and model names. The vendor is
/// not part of it: each vendor has its own Keychain item (`KeychainRemoteAIConfigurationStore`).
/// The JSON field names are the ones OpenRouter settings were saved with, so those load as is.
public struct RemoteAIConfiguration: Equatable, Codable, Sendable {
    public let apiKey: String
    /// The model for everything but Ask Mail: Smart Inbox sorting, summaries, writing help.
    /// Empty means the vendor's preset (`RemoteAIVendor.defaultModelID`), where it has one.
    public let modelID: String
    /// Ask Mail's own model, usually a smarter one; nil means the vendor's Ask Mail preset
    /// (`RemoteAIVendor.defaultAskMailModelID`), else `modelID`. Settings saved before it
    /// existed load as nil.
    public let askMailModelID: String?

    public init(apiKey: String, modelID: String, askMailModelID: String? = nil) {
        self.apiKey = apiKey.trimmingCharacters(in: .whitespacesAndNewlines)
        self.modelID = modelID.trimmingCharacters(in: .whitespacesAndNewlines)
        let askMail = askMailModelID?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        self.askMailModelID = askMail.isEmpty ? nil : askMail
    }

    /// Both a key and a model. Check `filledIn(for:)` first so a vendor's preset model counts.
    public var isComplete: Bool { !apiKey.isEmpty && !modelID.isEmpty }

    /// The configuration Ask Mail talks to: its own model, or the main one.
    public var forAskMail: RemoteAIConfiguration {
        RemoteAIConfiguration(apiKey: apiKey, modelID: askMailModelID ?? modelID)
    }

    /// This configuration with empty model fields replaced by `vendor`'s presets, where it has them.
    public func filledIn(for vendor: RemoteAIVendor) -> RemoteAIConfiguration {
        RemoteAIConfiguration(
            apiKey: apiKey,
            modelID: modelID.isEmpty ? vendor.defaultModelID ?? "" : modelID,
            askMailModelID: askMailModelID ?? vendor.defaultAskMailModelID
        )
    }
}

/// A model Settings offers for a vendor; the user can still type any other model ID.
public struct RemoteAIModelSuggestion: Equatable, Sendable, Identifiable {
    public let id: String
    public let displayName: String
    /// One line on what it is for, e.g. "Most capable".
    public let note: String

    public init(id: String, displayName: String, note: String) {
        self.id = id
        self.displayName = displayName
        self.note = note
    }
}

public extension RemoteAIVendor {
    /// The model used when the user leaves the model field empty: a small, fast one, since
    /// every Smart Inbox sort and summary is a paid call. OpenRouter has none: its catalogue
    /// is the user's to pick from.
    var defaultModelID: String? {
        switch self {
        case .anthropic: "claude-haiku-5-5"
        // The only Luna OpenAI lists (developers.openai.com/api/docs/models, Nov 2026).
        case .openAI: "gpt-6-luna"
        case .openRouter: nil
        }
    }

    /// Ask Mail's model when its field is empty: a mid-tier one, as Ask Mail reasons over
    /// many tool calls. Nil uses the main model.
    var defaultAskMailModelID: String? {
        switch self {
        case .anthropic: "claude-sonnet-5-5"
        case .openAI: "gpt-6.1-terra"
        case .openRouter: nil
        }
    }

    /// Models Settings suggests, the preset first.
    var suggestedModels: [RemoteAIModelSuggestion] {
        switch self {
        case .anthropic: [
            RemoteAIModelSuggestion(id: "claude-haiku-5-5", displayName: "Claude Haiku 5.5", note: "Fastest, lowest cost"),
            RemoteAIModelSuggestion(id: "claude-sonnet-5-5", displayName: "Claude Sonnet 5.5", note: "Balanced"),
            RemoteAIModelSuggestion(id: "claude-opus-5-5", displayName: "Claude Opus 5.5", note: "Most capable"),
        ]
        case .openAI: [
            RemoteAIModelSuggestion(id: "gpt-6-luna", displayName: "GPT-6 Luna", note: "Fastest, lowest cost"),
            RemoteAIModelSuggestion(id: "gpt-6.1-terra", displayName: "GPT-6.1 Terra", note: "Fast, lower cost"),
            RemoteAIModelSuggestion(id: "gpt-6.1-sol", displayName: "GPT-6.1 Sol", note: "Capable, moderate cost"),
            RemoteAIModelSuggestion(id: "gpt-6-astra", displayName: "GPT-6 Astra", note: "Most capable"),
        ]
        case .openRouter: []
        }
    }

    /// Where the user creates an API key.
    var apiKeyURL: URL {
        switch self {
        case .anthropic: URL(string: "https://platform.claude.com/settings/keys")!
        case .openAI: URL(string: "https://platform.openai.com/api-keys")!
        case .openRouter: URL(string: "https://openrouter.ai/keys")!
        }
    }

    /// Where the user browses the model names to type.
    var modelsURL: URL {
        switch self {
        case .anthropic: URL(string: "https://platform.claude.com/docs/en/about-claude/models/overview")!
        case .openAI: URL(string: "https://developers.openai.com/api/docs/models")!
        case .openRouter: URL(string: "https://openrouter.ai/models")!
        }
    }
}

public protocol RemoteAIConfigurationStoring: Sendable {
    func load() -> RemoteAIConfiguration?
    func save(_ configuration: RemoteAIConfiguration) throws
    func clear() throws
}

/// Keeps one vendor's key and models in one Keychain item, account = the vendor's provider
/// ID. On macOS the items live in the access group the app shares with the background
/// service, which runs the AI jobs; on iOS in the app's own group, out of the Notification
/// Service extension's reach.
public struct KeychainRemoteAIConfigurationStore: RemoteAIConfigurationStoring {
    #if os(iOS)
    public static let defaultAccessGroup = "9XN7WN8JN2.com.marynavdovenko.Plainpost.iOS"
    #else
    public static let defaultAccessGroup = "9XN7WN8JN2.com.marynavdovenko.Plainpost.AccountShared"
    #endif
    public static let defaultService = "com.marynavdovenko.Plainpost.AI"

    /// The production store for `vendor`.
    public static func shared(for vendor: RemoteAIVendor) -> KeychainRemoteAIConfigurationStore {
        KeychainRemoteAIConfigurationStore(vendor: vendor)
    }

    private let item: KeychainDataItem

    public init(
        vendor: RemoteAIVendor,
        service: String = Self.defaultService,
        accessGroup: String? = Self.defaultAccessGroup
    ) {
        item = KeychainDataItem(service: service, account: vendor.providerID, accessGroup: accessGroup)
    }

    public func load() -> RemoteAIConfiguration? {
        item.load().flatMap { try? JSONDecoder().decode(RemoteAIConfiguration.self, from: $0) }
    }

    public func save(_ configuration: RemoteAIConfiguration) throws {
        try item.save(JSONEncoder().encode(configuration))
    }

    public func clear() throws {
        try item.delete()
    }
}

public final class InMemoryRemoteAIConfigurationStore: RemoteAIConfigurationStoring, @unchecked Sendable {
    private let lock = NSLock()
    private var configuration: RemoteAIConfiguration?

    public init(_ configuration: RemoteAIConfiguration? = nil) {
        self.configuration = configuration
    }

    public func load() -> RemoteAIConfiguration? { lock.withLock { configuration } }
    public func save(_ configuration: RemoteAIConfiguration) throws { lock.withLock { self.configuration = configuration } }
    public func clear() throws { lock.withLock { configuration = nil } }
}

public extension AIProviderStatusService {
    /// `vendor`'s status for Settings: ready once it has a key and a model (its preset counts).
    static func remote(_ vendor: RemoteAIVendor, configuration: RemoteAIConfiguration?) -> AIProviderStatusSnapshot {
        let configuration = configuration?.filledIn(for: vendor)
        let isComplete = configuration?.isComplete == true
        let name = vendor.displayName
        return AIProviderStatusSnapshot(
            providerID: vendor.providerID,
            displayName: name,
            state: isComplete ? .ready : .unavailable,
            chatModelID: configuration.flatMap { $0.modelID.isEmpty ? nil : $0.modelID },
            embeddingModelID: nil,
            localOnly: false,
            detail: isComplete
                ? "Mail you use with AI is sent to \(name)."
                : "Add an \(name) API key\(vendor.defaultModelID == nil ? " and model" : "") to use \(name)."
        )
    }
}

public extension AIProvider {
    /// Whether this provider may receive mail content (`ProviderPolicy.isPermittedMailProcessor`,
    /// one input to the provider policy's decision).
    var isPermittedMailProcessor: Bool {
        ProviderPolicy.isPermittedMailProcessor(providerID: id, runsLocally: capabilities.runsLocally)
    }
}
