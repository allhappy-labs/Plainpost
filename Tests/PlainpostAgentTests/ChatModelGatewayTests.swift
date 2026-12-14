import Foundation
@testable import PlainpostAgent
import PlainpostAI
import PlainpostCore
import XCTest

/// Each Ask Mail model asks the model gateway before every request of a turn and records
/// what each one used; a refused route sends nothing.
final class ChatModelGatewayTests: XCTestCase {
    override func setUp() { super.setUp(); SSEStub.reset() }
    override func tearDown() { SSEStub.reset(); super.tearDown() }

    private let search = AgentToolDescriptor(name: "search_mail", title: "Searching mail", description: "Search.",
                                             parameters: .object(["type": .string("object")]))

    private func session() -> URLSession {
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [SSEStub.self]
        return URLSession(configuration: config)
    }

    private func gateway(_ policy: ProviderPolicy = .standalone) -> (LocalModelGateway, InMemoryModelUsageStore) {
        let store = InMemoryModelUsageStore()
        return (LocalModelGateway(policy: { policy }, store: store), store)
    }

    private func respond(_ model: any AgentModel) async throws -> [AgentMessage] {
        try await model.respond(messages: [.system("S"), .user("Find invoices")], tools: [search],
                                onText: { _ in }, executeTool: { _ in "[]" })
    }

    func testAnthropicRecordsEachRoundWithItsUsage() async throws {
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "message_start", "message": ["id": "m1", "role": "assistant", "content": [],
                                                  "usage": ["input_tokens": 300, "cache_creation_input_tokens": 1200, "output_tokens": 1]]],
            ["type": "content_block_start", "index": 0, "content_block": ["type": "tool_use", "id": "t1", "name": "search_mail", "input": [:]]],
            ["type": "content_block_delta", "index": 0, "delta": ["type": "input_json_delta", "partial_json": "{}"]],
            ["type": "content_block_stop", "index": 0],
            ["type": "message_delta", "delta": ["stop_reason": "tool_use"], "usage": ["output_tokens": 20]],
        ]))
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "message_start", "message": ["id": "m2", "role": "assistant", "content": [],
                                                  "usage": ["input_tokens": 12, "cache_read_input_tokens": 1500, "output_tokens": 1]]],
            ["type": "content_block_start", "index": 0, "content_block": ["type": "text", "text": ""]],
            ["type": "content_block_delta", "index": 0, "delta": ["type": "text_delta", "text": "None."]],
            ["type": "message_delta", "delta": ["stop_reason": "end_turn"], "usage": ["output_tokens": 5]],
        ]))
        let (gateway, store) = gateway()

        _ = try await respond(AnthropicChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "claude-opus-5-5"),
                                                 session: session(), gateway: gateway))

        let records = await store.records()
        XCTAssertEqual(records.map(\.tokens), [
            ModelTokenUsage(inputTokens: 300, outputTokens: 20, cacheWriteTokens: 1200),
            ModelTokenUsage(inputTokens: 12, outputTokens: 5, cacheReadTokens: 1500),
        ])
        XCTAssertEqual(Set(records.map(\.feature)), [.askMail])
        XCTAssertEqual(Set(records.map(\.actor)), [.agent])
        XCTAssertEqual(Set(records.map(\.model)), ["claude-opus-5-5"])
        XCTAssertEqual(records.map(\.outcome), [.completed, .completed])
        // The request itself is unchanged by the gateway.
        XCTAssertEqual(SSEStub.requests.first?.url, RemoteAIVendor.anthropic.endpoint)
    }

    func testAnAnthropicRefusalIsRecordedAsRefused() async {
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "message_start", "message": ["id": "m", "usage": ["input_tokens": 5, "output_tokens": 0]]],
            ["type": "message_delta", "delta": ["stop_reason": "refusal"], "usage": ["output_tokens": 0]],
        ]))
        let (gateway, store) = gateway()

        _ = try? await respond(AnthropicChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "claude-opus-5-5"),
                                                  session: session(), gateway: gateway))

        let records = await store.records()
        XCTAssertEqual(records.map(\.outcome), [.refused])
    }

    func testOpenAIRecordsTheCompletedResponsesUsage() async throws {
        SSEStub.enqueue(status: 200, lines: sseLines([
            ["type": "response.output_text.delta", "delta": "None."],
            ["type": "response.completed", "response": ["output": [], "usage": [
                "input_tokens": 2000, "input_tokens_details": ["cached_tokens": 1800], "output_tokens": 40,
            ]]],
        ]))
        let (gateway, store) = gateway()

        _ = try await respond(OpenAIChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "gpt-6.1-sol"),
                                              session: session(), gateway: gateway))

        let records = await store.records()
        XCTAssertEqual(records.map(\.tokens), [ModelTokenUsage(inputTokens: 200, outputTokens: 40, cacheReadTokens: 1800)])
        XCTAssertEqual(records.first?.provider, "openai")
        XCTAssertEqual(records.first?.billing, .byok)
    }

    func testOpenRouterRecordsTheUsageChunk() async throws {
        SSEStub.enqueue(status: 200, lines: [
            #"data: {"choices":[{"delta":{"content":"None."},"finish_reason":"stop"}]}"#,
            #"data: {"choices":[],"usage":{"prompt_tokens":700,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":600}}}"#,
            "data: [DONE]",
        ])
        let (gateway, store) = gateway()

        _ = try await respond(OpenRouterChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "test/model"),
                                                  session: session(), checksToolSupport: false, gateway: gateway))

        let records = await store.records()
        XCTAssertEqual(records.map(\.tokens), [ModelTokenUsage(inputTokens: 100, outputTokens: 9, cacheReadTokens: 600)])
    }

    func testAFailedRequestIsRecordedAsFailed() async {
        SSEStub.enqueue(status: 401, lines: [#"{"error":{"message":"Bad key"}}"#])
        let (gateway, store) = gateway()

        _ = try? await respond(OpenRouterChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "test/model"),
                                                   session: session(), checksToolSupport: false, gateway: gateway))

        let records = await store.records()
        XCTAssertEqual(records.map(\.outcome), [.failed])
    }

    func testARefusedRouteSendsNoRequest() async {
        let (gateway, store) = gateway(ProviderPolicy(allowedProviders: ["foundation"]))
        let models: [any AgentModel] = [
            AnthropicChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "claude-opus-5-5"), session: session(), gateway: gateway),
            OpenAIChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "gpt-6.1-sol"), session: session(), gateway: gateway),
            OpenRouterChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "test/model"), session: session(),
                                checksToolSupport: false, gateway: gateway),
        ]
        for model in models {
            do {
                _ = try await respond(model)
                XCTFail("\(model.displayName) should be refused")
            } catch {
                XCTAssertEqual((error as? ModelRouteRefusal)?.reason, .providerNotAllowed, model.displayName)
            }
        }
        XCTAssertTrue(SSEStub.requests.isEmpty)
        let records = await store.records()
        XCTAssertTrue(records.isEmpty)
    }

    func testRemoteAgentModelPassesTheGatewayOn() async throws {
        SSEStub.enqueue(status: 200, lines: [#"data: {"choices":[{"delta":{"content":"Hi"},"finish_reason":"stop"}]}"#])
        let (gateway, _) = gateway(ProviderPolicy(allowedProviders: []))
        let model = RemoteAgentModel.make(vendor: .openAI, configuration: RemoteAIConfiguration(apiKey: "k", modelID: "m"), gateway: gateway)
        do {
            _ = try await model.respond(messages: [.user("Hi")], tools: [], onText: { _ in }, executeTool: { _ in "" })
            XCTFail("expected a refusal")
        } catch {
            XCTAssertEqual((error as? ModelRouteRefusal)?.reason, .providerNotAllowed)
        }
    }
}
