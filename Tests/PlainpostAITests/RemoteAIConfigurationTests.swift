import Foundation
@testable import PlainpostAI
import PlainpostCore
import XCTest

final class RemoteAIConfigurationTests: XCTestCase {
    func testOpenRouterSettingsSavedBeforeOtherVendorsStillLoad() throws {
        // The exact JSON the OpenRouter Keychain item held, with and without Ask Mail's model.
        let saved = Data(#"{"apiKey":"sk-or-1","modelID":"anthropic/claude-sonnet-5.5","askMailModelID":"openai/gpt-6-astra"}"#.utf8)
        let older = Data(#"{"apiKey":"sk-or-1","modelID":"meta-llama/llama-3.3-70b-instruct:free"}"#.utf8)

        let configuration = try JSONDecoder().decode(RemoteAIConfiguration.self, from: saved)
        XCTAssertEqual(configuration, RemoteAIConfiguration(apiKey: "sk-or-1", modelID: "anthropic/claude-sonnet-5.5",
                                                            askMailModelID: "openai/gpt-6-astra"))
        XCTAssertNil(try JSONDecoder().decode(RemoteAIConfiguration.self, from: older).askMailModelID)

        let encoded = try XCTUnwrap(JSONSerialization.jsonObject(with: JSONEncoder().encode(configuration)) as? [String: String])
        XCTAssertEqual(Set(encoded.keys), ["apiKey", "modelID", "askMailModelID"])
    }

    func testEachVendorHasItsOwnKeychainAccountInTheSharedService() {
        // The item names are what the Keychain stores; OpenRouter's predates the others.
        XCTAssertEqual(RemoteAIVendor.allCases.map(\.providerID), ["anthropic", "openai", "openrouter"])
        XCTAssertEqual(KeychainRemoteAIConfigurationStore.defaultService, "com.marynavdovenko.Plainpost.AI")
    }

    func testStoreRoundTrip() throws {
        let store = InMemoryRemoteAIConfigurationStore()
        let configuration = RemoteAIConfiguration(apiKey: " key ", modelID: "claude-sonnet-5-5", askMailModelID: " ")
        try store.save(configuration)
        XCTAssertEqual(store.load(), RemoteAIConfiguration(apiKey: "key", modelID: "claude-sonnet-5-5"))
        try store.clear()
        XCTAssertNil(store.load())
    }

    func testPresetsFillEmptyModelsAndAskMailFallsBackToTheMainModelWithoutOne() {
        let keyOnly = RemoteAIConfiguration(apiKey: "k", modelID: "")
        XCTAssertFalse(keyOnly.isComplete)
        XCTAssertEqual(keyOnly.filledIn(for: .anthropic).modelID, "claude-haiku-5-5")
        XCTAssertEqual(keyOnly.filledIn(for: .openAI).modelID, "gpt-6-luna")
        XCTAssertFalse(keyOnly.filledIn(for: .openRouter).isComplete)
        XCTAssertEqual(keyOnly.filledIn(for: .anthropic).forAskMail.modelID, "claude-sonnet-5-5")
        XCTAssertEqual(keyOnly.filledIn(for: .openAI).forAskMail.modelID, "gpt-6.1-terra")
        let custom = RemoteAIConfiguration(apiKey: "k", modelID: "claude-opus-5-5")
        XCTAssertEqual(custom.filledIn(for: .anthropic).forAskMail.modelID, "claude-sonnet-5-5", "an empty Ask Mail field is its preset")
        let typed = RemoteAIConfiguration(apiKey: "k", modelID: "", askMailModelID: "claude-opus-5-5")
        XCTAssertEqual(typed.filledIn(for: .anthropic).forAskMail.modelID, "claude-opus-5-5", "a typed Ask Mail model wins")
        let openRouter = RemoteAIConfiguration(apiKey: "k", modelID: "x/y").filledIn(for: .openRouter)
        XCTAssertEqual(openRouter.forAskMail.modelID, "x/y", "no Ask Mail preset: the main model")
        XCTAssertEqual(RemoteAIVendor.anthropic.suggestedModels.map(\.id), ["claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5"])
        XCTAssertEqual(RemoteAIVendor.openAI.suggestedModels.map(\.id), ["gpt-6-luna", "gpt-6.1-terra", "gpt-6.1-sol", "gpt-6-astra"])
        XCTAssertEqual(RemoteAIVendor.openAI.suggestedModels.first?.id, RemoteAIVendor.openAI.defaultModelID)
    }

    func testResolverBuildsEachVendorFromItsOwnStore() throws {
        let stores: [RemoteAIVendor: InMemoryRemoteAIConfigurationStore] = [
            .anthropic: InMemoryRemoteAIConfigurationStore(RemoteAIConfiguration(apiKey: "a", modelID: "")),
            .openAI: InMemoryRemoteAIConfigurationStore(RemoteAIConfiguration(apiKey: "o", modelID: "gpt-6-luna")),
            .openRouter: InMemoryRemoteAIConfigurationStore(),
        ]
        func resolve(_ id: String) throws -> AIProvider {
            try LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: id), remoteStore: { stores[$0]! })
        }

        let anthropic = try XCTUnwrap(try resolve("anthropic") as? RemoteAIProvider)
        XCTAssertEqual(anthropic.vendor, .anthropic)
        XCTAssertEqual(anthropic.chatModelID, "anthropic:claude-haiku-5-5")
        XCTAssertEqual(try resolve("openai").chatModelID, "openai:gpt-6-luna")
        XCTAssertThrowsError(try resolve("openrouter"))
        let injected = try LocalAIProviderResolver.resolve(
            LocalAIProviderSelection(providerID: "openrouter", remote: RemoteAIConfiguration(apiKey: "r", modelID: "x/y")),
            remoteStore: { stores[$0]! }
        )
        XCTAssertEqual(injected.chatModelID, "openrouter:x/y")
    }

    func testEveryRemoteVendorIsPaidAndMayReceiveMail() throws {
        for vendor in RemoteAIVendor.allCases {
            XCTAssertTrue(LocalAIProviderResolver.isPaid(vendor.providerID))
            let provider = RemoteAIProvider(vendor: vendor, configuration: RemoteAIConfiguration(apiKey: "k", modelID: "m"))
            XCTAssertTrue(provider.isPermittedMailProcessor)
            XCTAssertFalse(provider.capabilities.runsLocally)
        }
        XCTAssertFalse(LocalAIProviderResolver.isPaid("foundation"))
        XCTAssertFalse(LocalAIProviderResolver.isPaid("off"))
    }

    func testStatusNamesTheVendorAndCountsThePreset() {
        let ready = AIProviderStatusService.remote(.anthropic, configuration: RemoteAIConfiguration(apiKey: "k", modelID: ""))
        XCTAssertEqual(ready.state, .ready)
        XCTAssertEqual(ready.chatModelID, "claude-haiku-5-5")
        XCTAssertEqual(ready.detail, "Mail you use with AI is sent to Anthropic.")
        let missing = AIProviderStatusService.remote(.openAI, configuration: nil)
        XCTAssertEqual(missing.state, .unavailable)
        XCTAssertEqual(missing.detail, "Add an OpenAI API key to use OpenAI.")
        XCTAssertEqual(AIProviderStatusService.remote(.openRouter, configuration: nil).detail,
                       "Add an OpenRouter API key and model to use OpenRouter.")
    }

    func testFailureMessagesNameTheVendorAndRoundTrip() {
        for failure in AIProviderFailure.allCases {
            for vendor in [nil] + RemoteAIVendor.allCases.map(Optional.some) {
                XCTAssertEqual(AIProviderFailure(message: failure.message(for: vendor)), failure)
            }
        }
        XCTAssertEqual(AIProviderFailure.unauthorized.message(for: .anthropic), "Anthropic rejected the API key. Check it in Settings.")
        XCTAssertEqual(AIProviderFailure.notConfigured.message(for: .openAI), "Add an OpenAI API key in Settings.")
        XCTAssertEqual(RemoteAIError(.openAI, .unreachable).failureMessage,
                       "Plainpost couldn’t reach OpenAI. Check your connection and try again.")
    }
}
