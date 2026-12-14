import Foundation
@testable import PlainpostAI
import PlainpostCore
import XCTest

/// The gateway's routing and refusals, the usage stores, and the AI provider asking the
/// gateway before each request and recording what each one used.
final class ModelGatewayTests: XCTestCase {
    override func setUp() {
        super.setUp()
        RemoteAIEffortMemory.reset()
        RemoteAIStub.reset()
    }

    private func gateway(_ policy: ProviderPolicy = .standalone) -> (LocalModelGateway, InMemoryModelUsageStore) {
        let store = InMemoryModelUsageStore()
        return (LocalModelGateway(policy: { policy }, store: store), store)
    }

    private func provider(_ vendor: RemoteAIVendor, model: String = "m", gateway: any ModelGateway) -> RemoteAIProvider {
        RemoteAIProvider(vendor: vendor, configuration: RemoteAIConfiguration(apiKey: "sk-test", modelID: model),
                         session: RemoteAIStub.session(), gateway: gateway)
    }

    // MARK: - Routing

    func testTheStandalonePolicyRoutesEachVendorToItsEndpointOnTheUsersKey() throws {
        let (gateway, _) = gateway()
        for vendor in RemoteAIVendor.allCases {
            let route = try gateway.route(.askMail, provider: .remote(vendor))
            XCTAssertEqual(route.vendor, vendor)
            XCTAssertEqual(route.endpoint, vendor.endpoint)
            XCTAssertEqual(route.billing, .byok)
        }
        let onDevice = try gateway.route(.askMail, provider: .foundation)
        XCTAssertNil(onDevice.vendor)
        XCTAssertNil(onDevice.endpoint)
        XCTAssertEqual(onDevice.billing, .onDevice)
    }

    func testThePolicyRefusesWithItsReason() {
        let (gateway, _) = gateway(ProviderPolicy(allowedProviders: ["openai"]))
        XCTAssertThrowsError(try gateway.route(.askMail, provider: .remote(.anthropic))) { error in
            XCTAssertEqual(error as? ModelRouteRefusal,
                           ModelRouteRefusal(reason: .providerNotAllowed, providerID: "anthropic", feature: .askMail))
        }
    }

    func testAProviderTheGatewayCantReachIsRefusedEvenWhenThePolicyAllowsIt() {
        let (gateway, _) = gateway(ProviderPolicy(plainpostOnly: true))
        let call = ModelCall(feature: .generate, dataClass: .userText, actor: .person, priority: .interactive)
        XCTAssertThrowsError(try gateway.route(call, provider: ModelProviderRef(id: "plainpost", runsLocally: false))) { error in
            XCTAssertEqual((error as? ModelRouteRefusal)?.reason, .providerUnavailable)
        }
    }

    func testIsPermittedMailProcessorIsThePolicysMailInput() {
        XCTAssertTrue(ProviderPolicy.isPermittedMailProcessor(providerID: "anthropic", runsLocally: false))
        XCTAssertTrue(ProviderPolicy.isPermittedMailProcessor(providerID: "anything", runsLocally: true))
        XCTAssertFalse(ProviderPolicy.isPermittedMailProcessor(providerID: "example-cloud", runsLocally: false))
    }

    func testAnURLRequestNeedsARouteForItsOwnVendor() throws {
        let route = try gateway().0.route(.askMail, provider: .remote(.openAI))
        XCTAssertThrowsError(try RemoteAIVendor.anthropic.urlRequest(route: route, apiKey: "k", body: [:], streaming: false))
        let request = try RemoteAIVendor.openAI.urlRequest(route: route, apiKey: "k", body: [:], streaming: false)
        XCTAssertEqual(request.url, RemoteAIVendor.openAI.endpoint)
    }

    func testOutcomesFollowTheError() {
        XCTAssertEqual(ModelCallOutcome(nil), .completed)
        XCTAssertEqual(ModelCallOutcome(CancellationError()), .cancelled)
        XCTAssertEqual(ModelCallOutcome(URLError(.cancelled)), .cancelled)
        XCTAssertEqual(ModelCallOutcome(RemoteAIError(.anthropic, .refused(message: ""))), .refused)
        XCTAssertEqual(ModelCallOutcome(RemoteAIError(.anthropic, .timedOut)), .failed)
        XCTAssertEqual(ModelCallOutcome(URLError(.notConnectedToInternet)), .failed)
    }

    // MARK: - The provider through the gateway

    func testAReplyIsRecordedWithItsTokensAndCall() async throws {
        RemoteAIStub.enqueue(json: [
            "type": "message", "role": "assistant", "stop_reason": "end_turn",
            "content": [["type": "text", "text": "Tuesday."]],
            "usage": ["input_tokens": 40, "output_tokens": 7, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0],
        ])
        let (gateway, store) = gateway()

        _ = try await provider(.anthropic, model: "claude-haiku-5-5", gateway: gateway).generate(AIGenerationRequest(prompt: "When?"))

        let records = await store.records()
        XCTAssertEqual(records.count, 1)
        let record = try XCTUnwrap(records.first)
        XCTAssertEqual(record.provider, "anthropic")
        XCTAssertEqual(record.model, "claude-haiku-5-5")
        XCTAssertEqual(record.feature, .generate)
        XCTAssertEqual(record.dataClass, .mailContent)
        XCTAssertEqual(record.actor, .person)
        XCTAssertEqual(record.billing, .byok)
        XCTAssertEqual(record.outcome, .completed)
        XCTAssertEqual(record.tokens, ModelTokenUsage(inputTokens: 40, outputTokens: 7))
        XCTAssertGreaterThanOrEqual(record.durationMilliseconds, 0)
    }

    func testARefusedRouteSendsNothing() async {
        let (gateway, store) = gateway(ProviderPolicy(mailContentProviders: ["foundation"]))
        do {
            _ = try await provider(.openAI, gateway: gateway).classifyBatch(AIClassificationBatchRequest(messages: []))
            XCTFail("expected a refusal")
        } catch {
            XCTAssertEqual((error as? ModelRouteRefusal)?.reason, .mailContentNotAllowed)
        }
        XCTAssertTrue(RemoteAIStub.requests.isEmpty)
        let records = await store.records()
        XCTAssertTrue(records.isEmpty)
    }

    func testTheConnectionCheckCarriesNoMailSoAMailOnlyLimitDoesntStopIt() async throws {
        RemoteAIStub.enqueue(json: ["output": [["type": "message", "content": [["type": "output_text", "text": "OK"]]]],
                                    "usage": ["input_tokens": 9, "output_tokens": 2]])
        let (gateway, store) = gateway(ProviderPolicy(mailContentProviders: ["foundation"]))

        try await provider(.openAI, gateway: gateway).checkConnection()

        let records = await store.records()
        XCTAssertEqual(records.map(\.feature), [.connectionCheck])
        XCTAssertEqual(records.first?.dataClass, ModelDataClass.none)
        XCTAssertEqual(records.first?.tokens, ModelTokenUsage(inputTokens: 9, outputTokens: 2))
    }

    func testAFailedReplyIsRecordedAsFailedWithWhateverUsageItHad() async {
        RemoteAIStub.enqueue(json: ["error": ["message": "Overloaded", "code": 529]], status: 200)
        let (gateway, store) = gateway()

        _ = try? await provider(.openRouter, gateway: gateway).generate(AIGenerationRequest(prompt: "x"))

        let records = await store.records()
        XCTAssertEqual(records.map(\.outcome), [.failed])
        XCTAssertNil(records.first?.tokens)
    }

    func testEachRequestOfTheEffortLadderIsRecorded() async throws {
        RemoteAIStub.enqueue(json: ["error": ["message": "Unsupported parameter: reasoning.effort"]], status: 400)
        RemoteAIStub.enqueue(json: ["output": [["type": "message", "content": [["type": "output_text", "text": "[]"]]]]])
        let (gateway, store) = gateway()

        _ = try? await provider(.openAI, gateway: gateway).classify(AIClassificationRequest(message: MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("a@example.com"), subject: "Hi",
            preview: "Hello", smartCategory: .unknown
        )))

        let records = await store.records()
        XCTAssertEqual(RemoteAIStub.requests.count, 2)
        XCTAssertEqual(records.map(\.outcome), [.failed, .completed])
        XCTAssertEqual(records.map(\.feature), [.smartInbox, .smartInbox])
        XCTAssertEqual(records.first?.actor, .system)
    }

    func testAStreamedTranslationRecordsTheUsageOfItsLastEvent() async throws {
        RemoteAIStub.enqueue(events: [
            ["type": "message_start", "message": ["id": "m", "usage": ["input_tokens": 50, "cache_read_input_tokens": 1024, "output_tokens": 1]]],
            ["type": "content_block_start", "index": 0, "content_block": ["type": "text", "text": ""]],
            ["type": "content_block_delta", "index": 0, "delta": ["type": "text_delta", "text": "1|Hallo\n2|Welt\n"]],
            ["type": "message_delta", "delta": ["stop_reason": "end_turn"], "usage": ["output_tokens": 12]],
            ["type": "message_stop"],
        ])
        let (gateway, store) = gateway()
        let request = AITranslationRequest(targetLanguageID: "de", targetLanguageName: "German", segments: [
            AITranslationSegment(id: "a", text: "Hello"), AITranslationSegment(id: "b", text: "World"),
        ])

        let response = try await provider(.anthropic, gateway: gateway).translate(request, onSegment: { _ in })

        XCTAssertEqual(response.segments.map(\.translation), ["Hallo", "Welt"])
        let records = await store.records()
        XCTAssertEqual(records.map(\.feature), [.translate])
        XCTAssertEqual(records.first?.tokens, ModelTokenUsage(inputTokens: 50, outputTokens: 12, cacheReadTokens: 1024))
        XCTAssertEqual(records.first?.outcome, .completed)
    }

    func testAStreamTheModelDeclinesIsRecordedAsRefused() async {
        RemoteAIStub.enqueue(events: [
            ["type": "response.output_text.delta", "delta": "1|Hallo\n"],
            ["type": "response.refusal.delta", "delta": "No."],
        ])
        let (gateway, store) = gateway()
        let request = AITranslationRequest(targetLanguageID: "de", targetLanguageName: "German", segments: [
            AITranslationSegment(id: "a", text: "Hello"),
        ])

        _ = try? await provider(.openAI, gateway: gateway).translate(request, onSegment: { _ in })

        let records = await store.records()
        XCTAssertEqual(records.map(\.outcome), [.refused])
    }

    // MARK: - Stores

    func testTheMemoryStoreKeepsTheNewestRecords() async {
        let store = InMemoryModelUsageStore(limit: 2)
        for feature in [ModelFeature.askMail, .summary, .translate] { await store.append(Self.record(feature)) }
        let kept = await store.records()
        XCTAssertEqual(kept.map(\.feature), [.summary, .translate])
    }

    func testTheFileStoreKeepsRecordsAcrossInstancesAndTrimsToTheNewest() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("ModelUsage-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: directory) }
        let url = directory.appendingPathComponent("usage.jsonl")
        let store = FileModelUsageStore(fileURL: url, limit: 2)
        let first = Self.record(.askMail, tokens: ModelTokenUsage(inputTokens: 1, outputTokens: 2, cacheReadTokens: 3, cacheWriteTokens: 4))
        await store.append(first)
        let reread = await FileModelUsageStore(fileURL: url, limit: 2).records()
        XCTAssertEqual(reread, [first])

        for feature in [ModelFeature.summary, .translate, .embed] { await store.append(Self.record(feature)) }
        // Trimmed to the newest `limit` once it held twice that many.
        let kept = await store.records()
        XCTAssertEqual(kept.map(\.feature), [.translate, .embed])
        let text = try String(contentsOf: url, encoding: .utf8)
        XCTAssertFalse(text.contains("prompt"))
    }

    func testTheDeviceStoreIsATemporaryFileWhileTestsRun() {
        XCTAssertTrue(FileModelUsageStore.device.fileURL.path.hasPrefix(FileManager.default.temporaryDirectory.path))
    }

    private static func record(_ feature: ModelFeature, tokens: ModelTokenUsage? = nil) -> ModelUsage {
        ModelUsage(at: Date(timeIntervalSince1970: 1_800_000_000), feature: feature, dataClass: .mailContent,
                   priority: .interactive, provider: "anthropic", model: "m", tokens: tokens, durationMilliseconds: 5,
                   actor: .person, runID: nil, accountID: nil, billing: .byok, outcome: .completed)
    }
}
