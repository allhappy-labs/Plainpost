import Combine
import XCTest
import PlainpostAI
import PlainpostCore
import PlainpostOperations
@testable import PlainpostUI

final class AIProviderSettingsViewModelTests: XCTestCase {
    func testSmartInboxDefaultsOnAndOffPersistsWithoutChangingProvider() throws {
        let suite = "SmartInboxSettings.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let preferences = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        preferences.saveSelectedProviderID("ollama")
        var writes: [SmartInboxMode] = []
        let settings = AIProviderSettingsViewModel.production(preferenceStore: preferences,
            persistSmartInboxPolicy: { writes.append($0) })
        XCTAssertTrue(settings.smartInboxEnabled)
        settings.setSmartInboxMode(.off)
        settings.setSmartInboxMode(.off)
        XCTAssertFalse(settings.smartInboxEnabled)
        XCTAssertEqual(writes, [.off])
        XCTAssertEqual(preferences.selectedProviderID(), "ollama")
        let reopened = AIProviderSettingsViewModel.production(preferenceStore: UserDefaultsAIProviderPreferenceStore(defaults: defaults))
        XCTAssertFalse(reopened.smartInboxEnabled)
        reopened.setSmartInboxMode(.allMail)
        XCTAssertTrue(preferences.smartInboxEnabled())
    }

    /// Before iOS 26 Smart Inbox counts as Off, but the stored choice survives so an
    /// upgrade restores it.
    func testUnavailableAIGenerationTreatsSmartInboxAsOffWithoutOverwritingTheStoredMode() throws {
        let suite = "SmartInboxPreIOS26.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let preferences = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        preferences.saveSmartInboxMode(.allMail)
        var writes: [SmartInboxMode] = []
        let settings = AIProviderSettingsViewModel.production(
            preferenceStore: preferences,
            aiGenerationAvailable: false,
            persistSmartInboxPolicy: { writes.append($0) }
        )

        XCTAssertEqual(settings.smartInboxMode, .off)
        XCTAssertFalse(settings.smartInboxEnabled)
        settings.setSmartInboxMode(.newMailOnly)
        XCTAssertEqual(settings.smartInboxMode, .off)
        XCTAssertEqual(writes, [])
        XCTAssertEqual(preferences.smartInboxMode(), .allMail)

        let upgraded = AIProviderSettingsViewModel.production(
            preferenceStore: preferences, aiGenerationAvailable: true
        )
        XCTAssertEqual(upgraded.smartInboxMode, .allMail)
        XCTAssertTrue(upgraded.smartInboxEnabled)
    }

    func testSmartInboxPolicyFailurePreservesPublishedAndPersistedChoice() throws {
        let suite = "SmartInboxSettingsFailure.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let preferences = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        preferences.saveSmartInboxMode(.allMail)
        let settings = AIProviderSettingsViewModel.production(preferenceStore: preferences,
            persistSmartInboxPolicy: { _ in throw CocoaError(.fileWriteNoPermission) })
        settings.setSmartInboxMode(.off)
        XCTAssertTrue(settings.smartInboxEnabled)
        XCTAssertTrue(preferences.smartInboxEnabled())
        XCTAssertEqual(settings.smartInboxPolicyError, "Unable to update Smart Inbox. Try again.")
    }

    func testChoosingNewMailOnlyStampsTheCutoffAndPersistsBothCopies() throws {
        let suite = "SmartInboxModeChoice.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let preferences = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        preferences.saveSmartInboxMode(.allMail)
        var mirrored: [SmartInboxMode] = []
        let now = Date(timeIntervalSince1970: 7_000)
        let settings = AIProviderSettingsViewModel.production(
            preferenceStore: preferences,
            now: { now },
            persistSmartInboxPolicy: { mirrored.append($0) }
        )
        settings.setSmartInboxMode(.newMailOnly)
        XCTAssertEqual(settings.smartInboxMode, .newMailOnly(since: now))
        XCTAssertEqual(preferences.smartInboxMode(), .newMailOnly(since: now))
        XCTAssertEqual(mirrored, [.newMailOnly(since: now)])
        // Re-picking the same choice keeps the existing cutoff.
        settings.setSmartInboxMode(.newMailOnly)
        XCTAssertEqual(mirrored.count, 1)
    }

    func testSmartInboxModeFailureKeepsThePreviousChoice() throws {
        let suite = "SmartInboxModeFailure.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let preferences = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        preferences.saveSmartInboxMode(.allMail)
        let settings = AIProviderSettingsViewModel.production(
            preferenceStore: preferences,
            persistSmartInboxPolicy: { _ in throw CocoaError(.fileWriteNoPermission) }
        )
        settings.setSmartInboxMode(.off)
        XCTAssertEqual(settings.smartInboxMode, .allMail)
        XCTAssertEqual(preferences.smartInboxMode(), .allMail)
        XCTAssertEqual(settings.smartInboxPolicyError, "Unable to update Smart Inbox. Try again.")
    }

    func testCanonicalPreferenceResolverReadsSuiteScopedStore() throws {
        let suiteName = "PlainpostAIProviderPolicy.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suiteName))
        defer { defaults.removePersistentDomain(forName: suiteName) }
        let store = UserDefaultsAIProviderPreferenceStore(defaults: defaults)

        store.saveSelectedProviderID("ollama")
        XCTAssertEqual(AIProviderSelection.resolvedProviderID(from: store), "ollama")

        store.saveSelectedProviderID("deterministic")
        XCTAssertEqual(AIProviderSelection.resolvedProviderID(from: store), "foundation")
    }

    func testDefaultSettingsRowsExposeProviderChoicesAndFlagTheRemoteOne() {
        let viewModel = AIProviderSettingsViewModel.preview()

        XCTAssertEqual(
            viewModel.rows.map(\.title),
            ["Apple Foundation Models", "Ollama Local", "Anthropic", "OpenAI", "OpenRouter", "Off"]
        )
        XCTAssertEqual(viewModel.title, "AI Providers")
        XCTAssertEqual(viewModel.rows.map(\.localityLabel), ["Local only", "Local only", "Sent to Anthropic", "Sent to OpenAI", "Sent to OpenRouter", "Local only"])
        XCTAssertFalse(viewModel.rows.contains { $0.detail.localizedCaseInsensitiveContains("cloud") })
    }

    func testSelectedProviderRowExposesStatusModelsAndSymbol() throws {
        let viewModel = AIProviderSettingsViewModel(
            statuses: [
                AIProviderStatusService.foundation(availability: .available),
                ollamaStatus(state: .unavailable)
            ],
            selectedProviderID: "foundation"
        )
        let selected = try XCTUnwrap(viewModel.selectedRow)

        XCTAssertEqual(selected.id, "foundation")
        XCTAssertEqual(selected.statusLabel, "Ready")
        XCTAssertEqual(selected.localityLabel, "Local only")
        XCTAssertEqual(selected.modelSummary, "Apple system language model")
        XCTAssertEqual(selected.systemImage, "apple.intelligence")
        XCTAssertTrue(selected.isSelected)
    }

    func testOllamaSettingsRowCanReflectReadyLocalStatus() throws {
        let viewModel = AIProviderSettingsViewModel(
            statuses: [
                AIProviderStatusService.foundation(availability: .available),
                AIProviderStatusSnapshot(
                    providerID: "ollama",
                    displayName: "Ollama Local",
                    state: .ready,
                    chatModelID: "qwen3:8b",
                    embeddingModelID: "mxbai-embed-large",
                    localOnly: true,
                    detail: "Ollama responded locally with configured models."
                )
            ],
            selectedProviderID: "ollama"
        )

        let selected = try XCTUnwrap(viewModel.selectedRow)
        XCTAssertEqual(selected.id, "ollama")
        XCTAssertEqual(selected.statusLabel, "Ready")
        XCTAssertEqual(selected.localityLabel, "Local only")
        XCTAssertEqual(selected.modelSummary, "Chat: qwen3:8b · Embeddings: mxbai-embed-large")
        XCTAssertEqual(selected.systemImage, "server.rack")
        XCTAssertEqual(selected.detail, "Ollama responded locally with configured models.")
    }

    func testFoundationModelsRowShowsLocalAppleProviderDetails() throws {
        let viewModel = AIProviderSettingsViewModel(
            statuses: [
                AIProviderStatusService.foundation(availability: .available)
            ],
            selectedProviderID: "foundation"
        )

        let selected = try XCTUnwrap(viewModel.selectedRow)
        XCTAssertEqual(selected.id, "foundation")
        XCTAssertEqual(selected.title, "Apple Foundation Models")
        XCTAssertEqual(selected.statusLabel, "Ready")
        XCTAssertEqual(selected.localityLabel, "Local only")
        XCTAssertEqual(selected.modelSummary, "Apple system language model")
        XCTAssertEqual(selected.systemImage, "apple.intelligence")
        XCTAssertEqual(selected.detail, "Apple on-device Foundation Models are available.")
    }

    func testSelectingProviderUpdatesRowsAndPersistsAcrossReload() throws {
        let suiteName = "PlainpostAIProviderSettings.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suiteName))
        defer { defaults.removePersistentDomain(forName: suiteName) }
        let store = UserDefaultsAIProviderPreferenceStore(defaults: defaults)

        let statuses = [
            AIProviderStatusService.foundation(availability: .available),
            ollamaStatus(state: .ready)
        ]
        let first = AIProviderSettingsViewModel(
            statuses: statuses,
            selectedProviderID: "foundation",
            preferenceStore: store
        )
        first.selectProvider("ollama")

        XCTAssertEqual(first.selectedProviderID, "ollama")
        XCTAssertTrue(first.rows.first { $0.id == "ollama" }?.isSelected == true)
        XCTAssertFalse(first.rows.first { $0.id == "foundation" }?.isSelected == true)

        let second = AIProviderSettingsViewModel(
            statuses: statuses,
            selectedProviderID: "foundation",
            preferenceStore: store
        )
        let selected = try XCTUnwrap(second.selectedRow)
        XCTAssertEqual(selected.id, "ollama")
        XCTAssertTrue(selected.isSelected)
    }

    func testLegacyDeterministicSelectionMigratesToFoundationAndPersists() throws {
        let suiteName = "PlainpostAIProviderSettings.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suiteName))
        defer { defaults.removePersistentDomain(forName: suiteName) }
        let store = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        store.saveSelectedProviderID("deterministic")

        let viewModel = AIProviderSettingsViewModel(
            statuses: [AIProviderStatusService.foundation(availability: .available)],
            selectedProviderID: "foundation",
            preferenceStore: store
        )

        XCTAssertEqual(viewModel.selectedProviderID, "foundation")
        XCTAssertEqual(store.selectedProviderID(), "foundation")
        XCTAssertTrue(viewModel.rows.first { $0.id == "foundation" }?.isSelected == true)
    }

    func testUnavailableProviderCannotReplaceCurrentSelection() throws {
        let viewModel = AIProviderSettingsViewModel(
            statuses: [
                AIProviderStatusService.foundation(availability: .available),
                ollamaStatus(state: .unavailable)
            ],
            selectedProviderID: "foundation"
        )
        viewModel.selectProvider("remote-cloud")
        viewModel.selectProvider("ollama")

        XCTAssertEqual(viewModel.selectedProviderID, "foundation")
        XCTAssertTrue(viewModel.rows.first { $0.id == "foundation" }?.isSelected == true)
    }

    func testSmartInboxModeDefaultsPerPlatformOnFreshInstall() throws {
        let suite = "SmartInboxModeFresh.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let now = Date(timeIntervalSince1970: 1_000)
        let store = UserDefaultsAIProviderPreferenceStore(defaults: defaults, now: { now })
        #if os(iOS)
        XCTAssertEqual(store.smartInboxMode(), .newMailOnly(since: now))
        #else
        XCTAssertEqual(store.smartInboxMode(), .allMail)
        #endif
        // The resolved default is persisted, so the cutoff never drifts on later reads.
        let later = UserDefaultsAIProviderPreferenceStore(defaults: defaults, now: { Date(timeIntervalSince1970: 9_000) })
        XCTAssertEqual(later.smartInboxMode(), store.smartInboxMode())
    }

    func testSmartInboxModeMigratesLegacyBoolean() throws {
        for (legacy, expectedMac, expectedIOS) in [
            (false, SmartInboxMode.off, SmartInboxMode.off),
            (true, .allMail, .newMailOnly(since: Date(timeIntervalSince1970: 2_000))),
        ] {
            let suite = "SmartInboxModeLegacy.\(UUID().uuidString)"
            let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
            defer { defaults.removePersistentDomain(forName: suite) }
            defaults.set(legacy, forKey: UserDefaultsAIProviderPreferenceStore.smartInboxEnabledKey)
            let store = UserDefaultsAIProviderPreferenceStore(defaults: defaults, now: { Date(timeIntervalSince1970: 2_000) })
            #if os(iOS)
            XCTAssertEqual(store.smartInboxMode(), expectedIOS)
            #else
            XCTAssertEqual(store.smartInboxMode(), expectedMac)
            #endif
            XCTAssertEqual(store.smartInboxEnabled(), legacy)
        }
    }

    func testSavingSmartInboxModeRoundTripsAndKeepsLegacyKeyInSync() throws {
        let suite = "SmartInboxModeSave.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let store = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        let since = Date(timeIntervalSince1970: 5_000)
        store.saveSmartInboxMode(.newMailOnly(since: since))
        XCTAssertEqual(store.smartInboxMode(), .newMailOnly(since: since))
        XCTAssertTrue(defaults.bool(forKey: UserDefaultsAIProviderPreferenceStore.smartInboxEnabledKey))
        store.saveSmartInboxMode(.off)
        XCTAssertFalse(store.smartInboxEnabled())
        XCTAssertFalse(defaults.bool(forKey: UserDefaultsAIProviderPreferenceStore.smartInboxEnabledKey))
    }

    private func ollamaStatus(state: AIProviderStatusState) -> AIProviderStatusSnapshot {
        AIProviderStatusSnapshot(
            providerID: "ollama",
            displayName: "Ollama Local",
            state: state,
            chatModelID: "qwen3:8b",
            embeddingModelID: "mxbai-embed-large",
            localOnly: true,
            detail: "Ollama status for test."
        )
    }

    private func memoryStores(
        _ seeded: [RemoteAIVendor: RemoteAIConfiguration] = [:]
    ) -> [RemoteAIVendor: InMemoryRemoteAIConfigurationStore] {
        Dictionary(uniqueKeysWithValues: RemoteAIVendor.allCases.map { ($0, InMemoryRemoteAIConfigurationStore(seeded[$0])) })
    }

    func testThePickerOffersEveryVendorInOrder() {
        let settings = AIProviderSettingsViewModel.production(preferenceStore: nil, remoteStores: memoryStores())
        XCTAssertEqual(settings.choosableRows.map(\.id), ["foundation", "anthropic", "openai", "openrouter", "off"])
        XCTAssertEqual(settings.choosableRows.map(\.choiceTitle), ["Apple Intelligence", "Anthropic", "OpenAI", "OpenRouter", "Off"])
        XCTAssertEqual(settings.remoteProviders.map(\.vendor), [.anthropic, .openAI, .openRouter])
        for row in settings.choosableRows where RemoteAIVendor(providerID: row.id) != nil {
            XCTAssertEqual(row.systemImage, "network")
            XCTAssertEqual(row.localityLabel, "Sent to \(row.title)")
        }
        XCTAssertNil(settings.selectedRemote, "Apple Intelligence has no key fields")
    }

    /// Every vendor: choosable before setup, ready once a key (and, without a preset, a model)
    /// is saved to its own store, and loaded again when Settings reopens.
    func testEachVendorIsChoosableBeforeSetupAndBecomesReadyOnceSaved() throws {
        for vendor in RemoteAIVendor.allCases {
            let suite = "RemoteAISettings.\(vendor.providerID).\(UUID().uuidString)"
            let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
            defer { defaults.removePersistentDomain(forName: suite) }
            let preferences = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
            let stores = memoryStores()
            let settings = AIProviderSettingsViewModel.production(preferenceStore: preferences, remoteStores: stores)

            settings.selectProvider(vendor.providerID)
            XCTAssertEqual(settings.selectedProviderID, vendor.providerID)
            XCTAssertEqual(preferences.selectedProviderID(), vendor.providerID)
            XCTAssertEqual(settings.selectedRow?.isSelectable, false, vendor.providerID)
            let provider = try XCTUnwrap(settings.selectedRemote)
            XCTAssertEqual(provider.vendor, vendor)

            let keyBefore = settings.providerConfigurationKey
            provider.apiKey = " key-1 "
            XCTAssertTrue(provider.save())
            XCTAssertEqual(stores[vendor]?.load(), RemoteAIConfiguration(apiKey: "key-1", modelID: ""))
            XCTAssertEqual(provider.apiKey, "key-1")
            if let preset = vendor.defaultModelID {
                XCTAssertNil(provider.message, "the preset counts as a model")
                XCTAssertEqual(settings.selectedRow?.isSelectable, true)
                XCTAssertEqual(settings.selectedRow?.modelSummary, preset)
                XCTAssertEqual(settings.selectedRemoteModelID, preset)
            } else {
                XCTAssertEqual(provider.message, "Add an OpenRouter API key and model.")
                XCTAssertEqual(settings.selectedRow?.isSelectable, false)
                provider.modelID = "openai/gpt-4o-mini"
                XCTAssertTrue(provider.save())
                XCTAssertNil(provider.message)
                XCTAssertEqual(settings.selectedRow?.isSelectable, true)
                XCTAssertEqual(settings.selectedRow?.modelSummary, "openai/gpt-4o-mini")
            }
            XCTAssertNotEqual(settings.providerConfigurationKey, keyBefore)
            for other in RemoteAIVendor.allCases where other != vendor {
                XCTAssertNil(stores[other]?.load(), "\(other) keeps its own key")
            }

            let reopened = AIProviderSettingsViewModel.production(
                preferenceStore: UserDefaultsAIProviderPreferenceStore(defaults: defaults), remoteStores: stores)
            XCTAssertEqual(reopened.selectedProviderID, vendor.providerID)
            XCTAssertEqual(reopened.selectedRemote?.apiKey, "key-1")
            XCTAssertEqual(reopened.selectedRow?.isSelectable, true)
        }
    }

    /// Ask Mail's model is saved with the key and the main model, and shows again when Settings opens.
    func testTheAskMailModelIsSavedAndLoaded() {
        let stores = memoryStores([.anthropic: RemoteAIConfiguration(apiKey: "k", modelID: "m", askMailModelID: "big")])
        let settings = AIProviderSettingsViewModel.production(preferenceStore: nil, remoteStores: stores)
        let anthropic = settings.remote(.anthropic)
        XCTAssertEqual(anthropic.askMailModelID, "big")
        anthropic.askMailModelID = "bigger"
        XCTAssertTrue(anthropic.save())
        XCTAssertEqual(stores[.anthropic]?.load()?.askMailModelID, "bigger")
        XCTAssertEqual(stores[.anthropic]?.load()?.modelID, "m")
    }

    func testClearingEveryFieldRemovesTheStoredConfiguration() {
        for vendor in RemoteAIVendor.allCases {
            let stores = memoryStores([vendor: RemoteAIConfiguration(apiKey: "k", modelID: "m")])
            let settings = AIProviderSettingsViewModel.production(preferenceStore: nil, remoteStores: stores)
            let provider = settings.remote(vendor)
            provider.apiKey = ""
            provider.modelID = " "
            XCTAssertTrue(provider.save())
            XCTAssertNil(stores[vendor]?.load())
            XCTAssertEqual(provider.message, RemoteAIError(vendor, .notConfigured).errorDescription)
            XCTAssertEqual(provider.messageKind, .warning, "a missing key needs a look, it isn't a failure")
        }
        XCTAssertEqual(RemoteAIError(.anthropic, .notConfigured).errorDescription, "Add an Anthropic API key.")
    }

    func testAFailedKeychainWriteNamesTheVendor() {
        struct Failing: RemoteAIConfigurationStoring {
            func load() -> RemoteAIConfiguration? { nil }
            func save(_ configuration: RemoteAIConfiguration) throws { throw CocoaError(.fileWriteNoPermission) }
            func clear() throws {}
        }
        let settings = AIProviderSettingsViewModel.production(preferenceStore: nil, remoteStores: [.openAI: Failing()])
        settings.remote(.openAI).apiKey = "k"
        XCTAssertFalse(settings.remote(.openAI).save())
        XCTAssertEqual(settings.remote(.openAI).message, "Couldn’t save the OpenAI settings to the Keychain.")
        XCTAssertEqual(settings.remote(.openAI).messageKind, .error)
        XCTAssertFalse(settings.remote(.anthropic).save(), "no store, nothing saved")
    }

    func testPresetFallbackAndCopyPerVendor() {
        let settings = AIProviderSettingsViewModel.production(preferenceStore: nil, remoteStores: memoryStores())
        let anthropic = settings.remote(.anthropic)
        XCTAssertEqual(anthropic.modelPrompt, "claude-haiku-5-5")
        XCTAssertEqual(anthropic.askMailModelPrompt, "claude-sonnet-5-5")
        XCTAssertEqual(anthropic.effectiveModelID, "claude-haiku-5-5")
        XCTAssertFalse(anthropic.hasRequiredFields)
        anthropic.apiKey = "k"
        XCTAssertTrue(anthropic.hasRequiredFields)
        anthropic.modelID = "claude-opus-5-5"
        XCTAssertEqual(anthropic.effectiveModelID, "claude-opus-5-5")
        XCTAssertEqual(anthropic.apiKeyPrompt, "sk-ant-…")
        XCTAssertEqual(anthropic.getKeyTitle, "Get an Anthropic API key")
        XCTAssertEqual(anthropic.apiKeyURL, RemoteAIVendor.anthropic.apiKeyURL)
        XCTAssertEqual(anthropic.privacyLine, "Mail you use with AI, including Smart Inbox sorting, is sent to Anthropic.")
        XCTAssertTrue(anthropic.footer.contains("empty uses claude-haiku-5-5"), anthropic.footer)
        XCTAssertTrue(anthropic.footer.contains("empty uses claude-sonnet-5-5"), anthropic.footer)

        let openAI = settings.remote(.openAI)
        XCTAssertEqual(openAI.modelPrompt, "gpt-6-luna")
        XCTAssertEqual(openAI.askMailModelPrompt, "gpt-6.1-terra")
        XCTAssertEqual(openAI.suggestedModels.first?.id, "gpt-6-luna")
        XCTAssertEqual(openAI.apiKeyPrompt, "sk-…")

        let openRouter = settings.remote(.openRouter)
        openRouter.apiKey = "k"
        XCTAssertFalse(openRouter.hasRequiredFields, "OpenRouter has no preset")
        XCTAssertEqual(openRouter.effectiveModelID, "")
        XCTAssertEqual(openRouter.modelPrompt, OnboardingCopy.AI.modelPrompt)
        XCTAssertTrue(openRouter.suggestedModels.isEmpty)
        XCTAssertTrue(openRouter.privacyLine.contains("OpenRouter and the model’s provider"))
        XCTAssertEqual(openRouter.askMailModelPrompt, "Same as Model")
        XCTAssertTrue(openRouter.footer.contains("openrouter.ai/models"))
    }

    func testPickingASuggestedModelFillsAndSavesIt() {
        let stores = memoryStores()
        let settings = AIProviderSettingsViewModel.production(preferenceStore: nil, remoteStores: stores)
        let anthropic = settings.remote(.anthropic)
        anthropic.apiKey = "k"
        anthropic.useSuggestedModel("claude-sonnet-5-5")
        XCTAssertEqual(anthropic.modelID, "claude-sonnet-5-5")
        XCTAssertEqual(stores[.anthropic]?.load()?.modelID, "claude-sonnet-5-5")
    }

    /// Editing the selected vendor's fields redraws the page, whose summary and Auto Drafts
    /// lines name its model.
    func testEditingTheSelectedVendorNotifiesTheSettingsPage() {
        let settings = AIProviderSettingsViewModel.production(preferenceStore: nil, remoteStores: memoryStores())
        var changes = 0
        let watch = settings.objectWillChange.sink { changes += 1 }
        settings.remote(.openAI).modelID = "gpt-6-luna"
        XCTAssertGreaterThan(changes, 0)
        watch.cancel()
    }

    @MainActor
    func testCheckingSavesThenReportsTheVendorsAnswer() async {
        actor Asked { var calls: [String] = []; func add(_ c: String) { calls.append(c) } }
        let asked = Asked()
        let stores = memoryStores()
        let settings = AIProviderSettingsViewModel(
            statuses: RemoteAIVendor.allCases.map { AIProviderStatusService.remote($0, configuration: nil) },
            selectedProviderID: "anthropic",
            remoteStores: stores,
            checkRemoteConnection: { vendor, configuration in
                await asked.add("\(vendor.providerID):\(configuration.modelID)")
                if configuration.modelID == "nope" {
                    throw RemoteAIError(vendor, .requestFailed(status: 404, message: "Unknown model."))
                }
            }
        )
        let anthropic = settings.remote(.anthropic)
        anthropic.apiKey = "k"
        await anthropic.check()
        XCTAssertEqual(anthropic.message, "Connected. claude-haiku-5-5 and claude-sonnet-5-5 answered.", "both presets are checked")
        XCTAssertFalse(anthropic.isChecking)

        let openAI = settings.remote(.openAI)
        openAI.apiKey = "k"
        openAI.modelID = "nope"
        await openAI.check()
        XCTAssertEqual(stores[.openAI]?.load()?.modelID, "nope", "saved before the check")
        XCTAssertEqual(openAI.message, "OpenAI doesn’t know this model. Check the model name. Unknown model.")
        let calls = await asked.calls
        XCTAssertEqual(calls, ["anthropic:claude-haiku-5-5", "anthropic:claude-sonnet-5-5", "openai:nope"])

        // OpenRouter without a model saves and says what is missing, without asking.
        let openRouter = settings.remote(.openRouter)
        openRouter.apiKey = "k"
        await openRouter.check()
        XCTAssertEqual(openRouter.message, "Add an OpenRouter API key and model.")
        let after = await asked.calls
        XCTAssertEqual(after.count, 3)
    }

    /// Check Connection asks both models when Ask Mail has its own, and says which one failed.
    @MainActor
    func testCheckingAsksTheAskMailModelToo() async {
        actor Asked { var models: [String] = []; func add(_ m: String) { models.append(m) } }
        let asked = Asked()
        let settings = AIProviderSettingsViewModel(
            statuses: [AIProviderStatusService.remote(.openRouter, configuration: nil)],
            selectedProviderID: "openrouter",
            remoteStores: [.openRouter: InMemoryRemoteAIConfigurationStore()],
            checkRemoteConnection: { vendor, configuration in
                await asked.add(configuration.modelID)
                if configuration.modelID == "nope/big" { throw RemoteAIError(vendor, .requestFailed(status: 404, message: "No endpoints found.")) }
            }
        )
        let openRouter = settings.remote(.openRouter)
        openRouter.apiKey = "k"
        openRouter.modelID = "small/model"
        openRouter.askMailModelID = "big/model"
        await openRouter.check()
        let models = await asked.models
        XCTAssertEqual(models, ["small/model", "big/model"])
        XCTAssertEqual(openRouter.message, "Connected. small/model and big/model answered.")

        openRouter.askMailModelID = "nope/big"
        await openRouter.check()
        XCTAssertEqual(openRouter.message,
                       "small/model answered. Ask Mail model: OpenRouter doesn’t know this model. Check the model name. No endpoints found.")
    }

    func testSmartInboxClassifierModelTracksEachVendorsModel() {
        let stores = memoryStores([
            .openRouter: RemoteAIConfiguration(apiKey: "k", modelID: "x/y"),
            .openAI: RemoteAIConfiguration(apiKey: "k", modelID: "gpt-6-luna"),
            .anthropic: RemoteAIConfiguration(apiKey: "k", modelID: ""),
        ])
        let lookup: (RemoteAIVendor) -> any RemoteAIConfigurationStoring = { stores[$0]! }
        XCTAssertEqual(AIProviderSelection.classifierModelID(providerID: "openrouter", remoteStore: lookup), "openrouter:x/y")
        XCTAssertEqual(AIProviderSelection.classifierModelID(providerID: "openai", remoteStore: lookup), "openai:gpt-6-luna")
        XCTAssertEqual(AIProviderSelection.classifierModelID(providerID: "anthropic", remoteStore: lookup), "anthropic:claude-haiku-5-5",
                       "an empty model is the preset")
        XCTAssertNil(AIProviderSelection.classifierModelID(providerID: "foundation", remoteStore: lookup))
        let empty: (RemoteAIVendor) -> any RemoteAIConfigurationStoring = { _ in InMemoryRemoteAIConfigurationStore() }
        XCTAssertNil(AIProviderSelection.classifierModelID(providerID: "openrouter", remoteStore: empty), "OpenRouter has no preset")
        XCTAssertEqual(AIProviderSelection.classifierModelID(providerID: "openai", remoteStore: empty), "openai:gpt-6-luna")
        for vendor in RemoteAIVendor.allCases {
            XCTAssertEqual(AIProviderSelection.resolvedProviderID(vendor.providerID), vendor.providerID)
        }
    }

    func testNotSetUpReasonNamesTheVendor() {
        XCTAssertEqual(AIProviderSelection.notSetUpReason(.anthropic), "Anthropic isn’t set up. Add an API key in Settings › AI.")
        XCTAssertEqual(AIProviderSelection.notSetUpReason(.openRouter),
                       "OpenRouter isn’t set up. Add an API key and model in Settings › AI.")
    }

    @MainActor
    func testACheckReportsItsOutcomeAsAKind() async {
        let ok = RemoteAIProviderSettingsModel(
            vendor: .anthropic, store: InMemoryRemoteAIConfigurationStore(), checkConnection: { _ in })
        ok.apiKey = "k"
        await ok.check()
        XCTAssertEqual(ok.message, "Connected. claude-haiku-5-5 and claude-sonnet-5-5 answered.")
        XCTAssertEqual(ok.messageKind, .success)

        struct Refused: Error {}
        let failed = RemoteAIProviderSettingsModel(
            vendor: .anthropic, store: InMemoryRemoteAIConfigurationStore(), checkConnection: { _ in throw Refused() })
        failed.apiKey = "k"
        await failed.check()
        XCTAssertEqual(failed.messageKind, .error)
    }
}
