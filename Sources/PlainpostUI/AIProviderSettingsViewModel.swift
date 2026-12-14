import Combine
import Foundation
import PlainpostAI
import PlainpostCore
import PlainpostOperations

public protocol AIProviderPreferenceStore {
    func selectedProviderID() -> String?
    func saveSelectedProviderID(_ providerID: String)
    func smartInboxMode() -> SmartInboxMode
    func saveSmartInboxMode(_ mode: SmartInboxMode)
}

extension AIProviderPreferenceStore {
    public func smartInboxMode() -> SmartInboxMode { .allMail }
    public func saveSmartInboxMode(_ mode: SmartInboxMode) {}
    public func smartInboxEnabled() -> Bool { smartInboxMode().isEnabled }
}

public enum AIProviderSelection {
    public static let defaultProviderID = "foundation"
    /// AI turned off: no provider is built and no AI call is made anywhere. Rules still sort mail.
    public static let offProviderID = LocalAIProviderResolver.offProviderID
    public static let supportedProviderIDs: Set<String> = Set(RemoteAIVendor.allCases.map(\.providerID))
        .union(["foundation", "ollama", offProviderID])
    /// The providers Settings offers. Ollama stays a development option configured by environment.
    public static let userChoosableProviderIDs: [String] = ["foundation"]
        + [RemoteAIVendor.anthropic, .openAI, .openRouter].map(\.providerID) + [offProviderID]

    /// The bring-your-own-key vendor `providerID` names, nil for a local provider or Off.
    public static func remoteVendor(_ providerID: String) -> RemoteAIVendor? {
        RemoteAIVendor(providerID: providerID)
    }

    /// Why an AI action can't run while `vendor` is chosen but has no key (or, without a
    /// preset, no model).
    public static func notSetUpReason(_ vendor: RemoteAIVendor) -> String {
        let fields = vendor.defaultModelID == nil ? "an API key and model" : "an API key"
        return "\(vendor.displayName) isn’t set up. Add \(fields) in Settings › AI."
    }

    /// The remote vendor chosen in Settings, if one is.
    public static func selectedRemoteVendor(
        from preferenceStore: any AIProviderPreferenceStore = UserDefaultsAIProviderPreferenceStore()
    ) -> RemoteAIVendor? {
        remoteVendor(resolvedProviderID(from: preferenceStore))
    }

    /// What an AI entry point says while AI is off.
    public static let offTitle = "AI is off"
    public static let offReason = AIUnavailableError.off.errorDescription ?? "AI is off."
    public static let turnOnTitle = "Turn On AI…"
    public static let turnOnToReclassify = "Turn on AI to reclassify"

    /// Whether the user turned AI off.
    public static func isOff(_ preferenceStore: any AIProviderPreferenceStore) -> Bool {
        resolvedProviderID(from: preferenceStore) == offProviderID
    }

    /// Whether each call costs the user money, so Auto Drafts' daily cap applies.
    public static func isPaid(_ providerID: String) -> Bool {
        LocalAIProviderResolver.isPaid(providerID)
    }

    /// Called before building a provider: throws `AIUnavailableError.off` when AI is off.
    public static func requireEnabled(_ providerID: String) throws {
        if resolvedProviderID(providerID) == offProviderID { throw AIUnavailableError.off }
    }

    public static func resolvedProviderID(_ storedProviderID: String?) -> String {
        guard let storedProviderID, supportedProviderIDs.contains(storedProviderID) else {
            return defaultProviderID
        }
        return storedProviderID
    }

    public static func resolvedProviderID(
        from preferenceStore: any AIProviderPreferenceStore
    ) -> String {
        resolvedProviderID(preferenceStore.selectedProviderID())
    }

    /// The model a Smart Inbox run records, so changing a remote vendor's model shows up as a
    /// new classifier; an empty model is the vendor's preset. Nil lets the classifier identity
    /// pick the provider's default (local providers, and OpenRouter with no model).
    public static func classifierModelID(
        providerID: String,
        remoteStore: (RemoteAIVendor) -> any RemoteAIConfigurationStoring = { KeychainRemoteAIConfigurationStore.shared(for: $0) }
    ) -> String? {
        guard let vendor = remoteVendor(providerID) else { return nil }
        let stored = remoteStore(vendor).load() ?? RemoteAIConfiguration(apiKey: "", modelID: "")
        let modelID = stored.filledIn(for: vendor).modelID
        guard !modelID.isEmpty else { return nil }
        return "\(vendor.providerID):\(modelID)"
    }
}

public final class UserDefaultsAIProviderPreferenceStore: AIProviderPreferenceStore, @unchecked Sendable {
    private let defaults: UserDefaults
    private let now: () -> Date
    public static let smartInboxEnabledKey = "Plainpost.smartInbox.enabled"
    public static let smartInboxModeKey = "Plainpost.smartInbox.mode"
    public static let selectedProviderDefaultsKey = LocalAIProviderResolver.selectedProviderDefaultsKey
    private let selectedProviderKey: String

    public init(
        defaults: UserDefaults = .standard,
        selectedProviderKey: String = selectedProviderDefaultsKey,
        now: @escaping () -> Date = Date.init
    ) {
        self.defaults = defaults
        self.selectedProviderKey = selectedProviderKey
        self.now = now
    }

    public func smartInboxMode() -> SmartInboxMode {
        if let data = defaults.data(forKey: Self.smartInboxModeKey),
           let mode = try? JSONDecoder().decode(SmartInboxMode.self, from: data) {
            return mode
        }
        let legacy = defaults.object(forKey: Self.smartInboxEnabledKey) == nil
            ? nil : defaults.bool(forKey: Self.smartInboxEnabledKey)
        let mode = SmartInboxMode.migratingLegacy(enabled: legacy, now: now())
        saveSmartInboxMode(mode)
        return mode
    }

    public func saveSmartInboxMode(_ mode: SmartInboxMode) {
        defaults.set(try? JSONEncoder().encode(mode), forKey: Self.smartInboxModeKey)
        // `@AppStorage(smartInboxEnabledKey)` readers (the Mac Navigate menu) keep working.
        defaults.set(mode.isEnabled, forKey: Self.smartInboxEnabledKey)
    }

    public func selectedProviderID() -> String? {
        defaults.string(forKey: selectedProviderKey)
    }

    public func saveSelectedProviderID(_ providerID: String) {
        defaults.set(providerID, forKey: selectedProviderKey)
    }
}

public enum SmartInboxModeChoice: String, CaseIterable, Identifiable, Sendable {
    case off, newMailOnly, allMail
    public var id: String { rawValue }
    public var title: String {
        switch self {
        case .off: "Off"
        case .newMailOnly: "New mail only"
        case .allMail: "All mail"
        }
    }
    public init(_ mode: SmartInboxMode) {
        switch mode {
        case .off: self = .off
        case .newMailOnly: self = .newMailOnly
        case .allMail: self = .allMail
        }
    }
}

public final class AIProviderSettingsViewModel: ObservableObject {
    @Published public private(set) var rows: [AIProviderSettingsRowModel]
    @Published public private(set) var selectedProviderID: String
    @Published public private(set) var smartInboxMode: SmartInboxMode
    @Published public private(set) var smartInboxPolicyError: String?
    /// One section model per bring-your-own-key vendor, in picker order.
    public let remoteProviders: [RemoteAIProviderSettingsModel]
    /// Bumps whenever the selected provider's configuration changes, so open AI panes rebuild.
    @Published public private(set) var configurationRevision = 0
    private let persistSmartInboxPolicy: (SmartInboxMode) throws -> Void
    private let now: () -> Date
    /// False before iOS 26: Smart Inbox then counts as Off everywhere (no mailbox row, no
    /// sorting) while the stored choice is left alone, so upgrading restores it.
    public let aiGenerationAvailable: Bool

    public let title = "AI Providers"
    private var statuses: [AIProviderStatusSnapshot]
    private let preferenceStore: (any AIProviderPreferenceStore)?
    private var remoteChanges: [AnyCancellable] = []

    public var smartInboxEnabled: Bool { smartInboxMode.isEnabled }
    /// Switching to Off: the runtime cancels AI work already queued or paused.
    var didTurnAIOff: () -> Void = {}
    var didChangeProvider: () -> Void = {}
    /// The writing style the page shows below the AI model; set by the runtime.
    var writingStyle: WritingStyleCoordinator?
    /// Who the user writes as (the "So drafts sound like you" section); set by the runtime.
    var writerProfile: WriterProfileEditorModel?
    var autoDrafts: AutoDraftSettingsModel?

    public init(
        statuses: [AIProviderStatusSnapshot],
        selectedProviderID: String,
        preferenceStore: (any AIProviderPreferenceStore)? = nil,
        now: @escaping () -> Date = Date.init,
        aiGenerationAvailable: Bool = true,
        persistSmartInboxPolicy: @escaping (SmartInboxMode) throws -> Void = { _ in },
        remoteStores: [RemoteAIVendor: any RemoteAIConfigurationStoring] = [:],
        checkRemoteConnection: @escaping @Sendable (RemoteAIVendor, RemoteAIConfiguration) async throws -> Void = {
            try await RemoteAIProvider(vendor: $0, configuration: $1).checkConnection()
        }
    ) {
        self.aiGenerationAvailable = aiGenerationAvailable
        self.remoteProviders = Self.remoteVendorOrder.map { vendor in
            RemoteAIProviderSettingsModel(
                vendor: vendor, store: remoteStores[vendor],
                checkConnection: { try await checkRemoteConnection(vendor, $0) }
            )
        }
        self.smartInboxMode = aiGenerationAvailable
            ? preferenceStore?.smartInboxMode() ?? .allMail
            : .off
        self.persistSmartInboxPolicy = persistSmartInboxPolicy
        self.now = now
        self.statuses = statuses
        self.preferenceStore = preferenceStore
        let supportedProviderIDs = Set(statuses.map(\.providerID))
        let defaultProviderID = supportedProviderIDs.contains(AIProviderSelection.defaultProviderID)
            ? AIProviderSelection.defaultProviderID
            : statuses.first?.providerID ?? selectedProviderID
        let resolvedProviderID: String
        if let storedProviderID = preferenceStore?.selectedProviderID(),
           supportedProviderIDs.contains(storedProviderID) {
            resolvedProviderID = storedProviderID
        } else if supportedProviderIDs.contains(selectedProviderID) {
            resolvedProviderID = selectedProviderID
        } else {
            resolvedProviderID = defaultProviderID
        }
        self.selectedProviderID = resolvedProviderID
        self.rows = Self.rows(for: statuses, selectedProviderID: resolvedProviderID)
        if preferenceStore?.selectedProviderID() != resolvedProviderID {
            preferenceStore?.saveSelectedProviderID(resolvedProviderID)
        }
        for provider in remoteProviders {
            provider.didSave = { [weak self] configuration in
                self?.remoteConfigurationSaved(configuration, for: provider.vendor)
            }
            // The page reads the selected vendor's fields through this model (the summary and
            // Auto Drafts lines name its model), so its edits redraw the page.
            provider.objectWillChange
                .sink { [weak self] _ in self?.objectWillChange.send() }
                .store(in: &remoteChanges)
        }
    }

    /// The order vendors appear in the picker and onboarding.
    static let remoteVendorOrder: [RemoteAIVendor] = [.anthropic, .openAI, .openRouter]

    /// `vendor`'s section model.
    public func remote(_ vendor: RemoteAIVendor) -> RemoteAIProviderSettingsModel {
        remoteProviders.first { $0.vendor == vendor }!
    }

    /// The selected provider's section model, when it is a remote vendor.
    public var selectedRemote: RemoteAIProviderSettingsModel? {
        AIProviderSelection.remoteVendor(selectedProviderID).map(remote)
    }

    /// The model the selected remote vendor runs (typed or preset); empty for local providers.
    public var selectedRemoteModelID: String { selectedRemote?.effectiveModelID ?? "" }

    private func remoteConfigurationSaved(_ configuration: RemoteAIConfiguration, for vendor: RemoteAIVendor) {
        let status = AIProviderStatusService.remote(vendor, configuration: configuration)
        statuses = statuses.map { $0.providerID == status.providerID ? status : $0 }
        rows = Self.rows(for: statuses, selectedProviderID: selectedProviderID)
        configurationRevision += 1
    }

    public func setSmartInboxMode(_ choice: SmartInboxModeChoice) {
        guard aiGenerationAvailable, choice != SmartInboxModeChoice(smartInboxMode) else { return }
        let mode: SmartInboxMode = switch choice {
        case .off: .off
        case .newMailOnly: .newMailOnly(since: now())
        case .allMail: .allMail
        }
        do {
            try persistSmartInboxPolicy(mode)
            preferenceStore?.saveSmartInboxMode(mode)
            smartInboxPolicyError = nil
            smartInboxMode = mode
        } catch {
            smartInboxPolicyError = "Unable to update Smart Inbox. Try again."
        }
    }

    public var selectedRow: AIProviderSettingsRowModel? {
        rows.first { $0.id == selectedProviderID }
    }

    /// Changes with the selected provider and with any change to its configuration.
    public var providerConfigurationKey: String { "\(selectedProviderID)#\(configurationRevision)" }

    public var choosableRows: [AIProviderSettingsRowModel] {
        AIProviderSelection.userChoosableProviderIDs.compactMap { id in rows.first { $0.id == id } }
    }

    public func selectProvider(_ providerID: String) {
        // Settings' own choices stay selectable while unready, so their setup shows.
        guard let status = statuses.first(where: { $0.providerID == providerID }),
              status.state == .ready || AIProviderSelection.userChoosableProviderIDs.contains(providerID) else {
            return
        }
        let wasOff = selectedProviderID == AIProviderSelection.offProviderID
        let changed = selectedProviderID != providerID
        selectedProviderID = providerID
        preferenceStore?.saveSelectedProviderID(providerID)
        rows = Self.rows(for: statuses, selectedProviderID: providerID)
        if providerID == AIProviderSelection.offProviderID, !wasOff { didTurnAIOff() }
        if changed { didChangeProvider() }
    }

    public static func production(
        preferenceStore: (any AIProviderPreferenceStore)? = UserDefaultsAIProviderPreferenceStore(),
        now: @escaping () -> Date = Date.init,
        aiGenerationAvailable: Bool? = nil,
        persistSmartInboxPolicy: @escaping (SmartInboxMode) throws -> Void = { _ in },
        remoteStores: [RemoteAIVendor: any RemoteAIConfigurationStoring] = AIProviderSettingsViewModel.keychainRemoteStores
    ) -> AIProviderSettingsViewModel {
        configuredDefault(
            preferenceStore: preferenceStore, now: now,
            aiGenerationAvailable: aiGenerationAvailable ?? PlainpostAIGenerationPolicy.current,
            persistSmartInboxPolicy: persistSmartInboxPolicy,
            remoteStores: remoteStores
        )
    }

    /// Every vendor's Keychain store.
    public static var keychainRemoteStores: [RemoteAIVendor: any RemoteAIConfigurationStoring] {
        Dictionary(uniqueKeysWithValues: RemoteAIVendor.allCases.map { ($0, KeychainRemoteAIConfigurationStore.shared(for: $0)) })
    }

    public static func preview(
        preferenceStore: (any AIProviderPreferenceStore)? = nil
    ) -> AIProviderSettingsViewModel {
        configuredDefault(preferenceStore: preferenceStore)
    }

    private static func configuredDefault(
        preferenceStore: (any AIProviderPreferenceStore)?,
        now: @escaping () -> Date = Date.init,
        aiGenerationAvailable: Bool = true,
        persistSmartInboxPolicy: @escaping (SmartInboxMode) throws -> Void = { _ in },
        remoteStores: [RemoteAIVendor: any RemoteAIConfigurationStoring] = [:]
    ) -> AIProviderSettingsViewModel {
        AIProviderSettingsViewModel(
            statuses: [
                AIProviderStatusService.foundation(),
                AIProviderStatusSnapshot(
                    providerID: "ollama",
                    displayName: "Ollama Local",
                    state: .unavailable,
                    chatModelID: "qwen3:8b",
                    embeddingModelID: "mxbai-embed-large",
                    localOnly: true,
                    detail: "Ollama has not been checked in this session."
                ),
            ] + remoteVendorOrder.map { AIProviderStatusService.remote($0, configuration: remoteStores[$0]?.load()) } + [
                AIProviderStatusSnapshot(
                    providerID: AIProviderSelection.offProviderID,
                    displayName: "Off",
                    state: .ready,
                    chatModelID: nil,
                    embeddingModelID: nil,
                    localOnly: true,
                    detail: "No AI features."
                ),
            ],
            selectedProviderID: AIProviderSelection.defaultProviderID,
            preferenceStore: preferenceStore,
            now: now,
            aiGenerationAvailable: aiGenerationAvailable,
            persistSmartInboxPolicy: persistSmartInboxPolicy,
            remoteStores: remoteStores
        )
    }

    private static func rows(
        for statuses: [AIProviderStatusSnapshot],
        selectedProviderID: String
    ) -> [AIProviderSettingsRowModel] {
        statuses.map { status in
            AIProviderSettingsRowModel(status: status, isSelected: status.providerID == selectedProviderID)
        }
    }
}

public struct AIProviderSettingsRowModel: Equatable, Identifiable, Sendable {
    public let id: String
    public let title: String
    public let statusLabel: String
    public let localityLabel: String
    public let modelSummary: String
    public let detail: String
    public let systemImage: String
    public let isSelected: Bool
    public let isSelectable: Bool

    public init(
        id: String,
        title: String,
        statusLabel: String,
        localityLabel: String,
        modelSummary: String,
        detail: String,
        systemImage: String,
        isSelected: Bool,
        isSelectable: Bool = true
    ) {
        self.id = id
        self.title = title
        self.statusLabel = statusLabel
        self.localityLabel = localityLabel
        self.modelSummary = modelSummary
        self.detail = detail
        self.systemImage = systemImage
        self.isSelected = isSelected
        self.isSelectable = isSelectable
    }

    public init(status: AIProviderStatusSnapshot, isSelected: Bool) {
        self.id = status.providerID
        self.title = status.displayName
        self.statusLabel = status.state == .ready ? "Ready" : "Unavailable"
        self.localityLabel = status.localOnly ? "Local only" : "Sent to \(status.displayName)"
        self.modelSummary = Self.modelSummary(
            providerID: status.providerID,
            chatModelID: status.chatModelID,
            embeddingModelID: status.embeddingModelID
        )
        self.detail = status.detail
        self.systemImage = Self.systemImage(providerID: status.providerID)
        self.isSelected = isSelected
        self.isSelectable = status.state == .ready
    }

    /// The name Settings shows in the provider picker.
    public var choiceTitle: String { id == "foundation" ? "Apple Intelligence" : title }

    private static func modelSummary(
        providerID: String,
        chatModelID: String?,
        embeddingModelID: String?
    ) -> String {
        if providerID == "foundation" {
            return "Apple system language model"
        }
        if RemoteAIVendor(providerID: providerID) != nil {
            return chatModelID ?? "No model"
        }
        let chat = chatModelID ?? "none"
        let embeddings = embeddingModelID ?? "none"
        return "Chat: \(chat) · Embeddings: \(embeddings)"
    }

    public var isAppleSystemModel: Bool { id == "foundation" }

    private static func systemImage(providerID: String) -> String {
        switch providerID {
        case "foundation":
            return "apple.intelligence"
        case "ollama":
            return "server.rack"
        case let id where RemoteAIVendor(providerID: id) != nil:
            // A service the user connects with their own key; no vendor has an SF Symbol.
            return "network"
        case "disabled", AIProviderSelection.offProviderID:
            return "power"
        default:
            return "cpu"
        }
    }
}
