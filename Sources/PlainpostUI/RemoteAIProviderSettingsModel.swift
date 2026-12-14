import Combine
import Foundation
import PlainpostAI
import PlainpostCore

/// One bring-your-own-key vendor's settings (Anthropic, OpenAI or OpenRouter): the key, the
/// model, Ask Mail's model, Save and Check, and the copy around them. Settings and onboarding
/// on both apps show it through `RemoteAIProviderFields`.
public final class RemoteAIProviderSettingsModel: ObservableObject, Identifiable {
    public let vendor: RemoteAIVendor
    @Published public var apiKey: String
    /// Empty uses the vendor's preset (`RemoteAIVendor.defaultModelID`), where it has one.
    @Published public var modelID: String
    /// Ask Mail's model; empty uses the vendor's Ask Mail preset, else `modelID`.
    @Published public var askMailModelID: String
    @Published public private(set) var message: String?
    /// What `message` says about the outcome, for its colour and glyph.
    @Published public private(set) var messageKind: StatusKind = .neutral
    @Published public private(set) var isChecking = false

    private let store: (any RemoteAIConfigurationStoring)?
    private let checkConnection: @Sendable (RemoteAIConfiguration) async throws -> Void
    /// After a save, with the configuration as stored (empty when cleared); set by the
    /// settings model so its status rows follow.
    var didSave: (RemoteAIConfiguration) -> Void = { _ in }

    public init(
        vendor: RemoteAIVendor,
        store: (any RemoteAIConfigurationStoring)?,
        checkConnection: @escaping @Sendable (RemoteAIConfiguration) async throws -> Void
    ) {
        self.vendor = vendor
        self.store = store
        self.checkConnection = checkConnection
        let stored = store?.load()
        apiKey = stored?.apiKey ?? ""
        modelID = stored?.modelID ?? ""
        askMailModelID = stored?.askMailModelID ?? ""
    }

    public var id: String { vendor.providerID }
    public var displayName: String { vendor.displayName }

    // MARK: Copy

    public var apiKeyTitle: String { "API key" }
    public var modelTitle: String { "Model" }
    public var askMailModelTitle: String { "Ask Mail model" }
    public var apiKeyPrompt: String {
        switch vendor {
        case .anthropic: "sk-ant-…"
        case .openAI: "sk-…"
        case .openRouter: "sk-or-…"
        }
    }

    /// The preset shows as the placeholder: an empty field uses it.
    public var modelPrompt: String { vendor.defaultModelID ?? OnboardingCopy.AI.modelPrompt }
    public var askMailModelPrompt: String { vendor.defaultAskMailModelID ?? "Same as Model" }
    // Every vendor's name starts with a vowel.
    public var getKeyTitle: String { "Get an \(displayName) API key" }
    public var apiKeyURL: URL { vendor.apiKeyURL }
    public var suggestedModels: [RemoteAIModelSuggestion] { vendor.suggestedModels }

    /// Who reads the mail.
    public var privacyLine: String {
        vendor == .openRouter
            ? "Mail you use with AI, including Smart Inbox sorting, is sent to OpenRouter and the model’s provider."
            : "Mail you use with AI, including Smart Inbox sorting, is sent to \(displayName)."
    }

    /// The Settings footer: the privacy line, then what the model fields do.
    public var footer: String {
        let model = if let preset = vendor.defaultModelID, let askMail = vendor.defaultAskMailModelID {
            "Model sorts Smart Inbox and writes summaries; empty uses \(preset). Ask Mail model answers questions about your mail; empty uses \(askMail). Any \(displayName) model name works."
        } else {
            "Enter any model name from openrouter.ai/models. Model sorts Smart Inbox and writes summaries; Ask Mail can use a smarter one."
        }
        return "\(privacyLine) \(model)"
    }

    // MARK: State

    /// The fields as typed, trimmed.
    public var configuration: RemoteAIConfiguration {
        RemoteAIConfiguration(apiKey: apiKey, modelID: modelID, askMailModelID: askMailModelID)
    }

    /// The model that runs: the one typed, else the preset; empty when there is neither.
    public var effectiveModelID: String { configuration.filledIn(for: vendor).modelID }

    /// A key, and a model or a preset to fall back on.
    public var hasRequiredFields: Bool { configuration.filledIn(for: vendor).isComplete }

    /// Fills Model with a suggestion and saves.
    public func useSuggestedModel(_ id: String) {
        modelID = id
        save()
    }

    /// Stores the key and models; clearing every field removes them.
    @discardableResult
    public func save() -> Bool {
        guard let store else { return false }
        let configuration = configuration
        do {
            if configuration.apiKey.isEmpty && configuration.modelID.isEmpty && configuration.askMailModelID == nil {
                try store.clear()
            } else {
                try store.save(configuration)
            }
        } catch {
            message = "Couldn’t save the \(displayName) settings to the Keychain."
            messageKind = .error
            return false
        }
        apiKey = configuration.apiKey
        modelID = configuration.modelID
        askMailModelID = configuration.askMailModelID ?? ""
        message = hasRequiredFields ? nil : RemoteAIError(vendor, .notConfigured).errorDescription
        messageKind = .warning
        didSave(configuration)
        return true
    }

    /// Saves, then sends the vendor a one-word request and reports its answer. Ask Mail's own
    /// model, when it has one, is asked too.
    @MainActor
    public func check() async {
        guard save() else { return }
        let configuration = configuration.filledIn(for: vendor)
        guard configuration.isComplete else { return }
        isChecking = true
        message = nil
        defer { isChecking = false }
        do {
            try await checkConnection(RemoteAIConfiguration(apiKey: configuration.apiKey, modelID: configuration.modelID))
        } catch {
            message = checkFailure(error)
            messageKind = .error
            return
        }
        guard let askMail = configuration.askMailModelID, askMail != configuration.modelID else {
            message = "Connected. \(configuration.modelID) answered."
            messageKind = .success
            return
        }
        do {
            try await checkConnection(configuration.forAskMail)
            message = "Connected. \(configuration.modelID) and \(askMail) answered."
            messageKind = .success
        } catch {
            message = "\(configuration.modelID) answered. Ask Mail model: \(checkFailure(error))"
            messageKind = .warning
        }
    }

    private func checkFailure(_ error: Error) -> String {
        (error as? LocalizedError)?.errorDescription
            ?? "Couldn’t reach \(displayName). Check your connection and try again."
    }
}
