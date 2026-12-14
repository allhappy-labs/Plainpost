import Foundation
@testable import PlainpostAI
import PlainpostCore
import XCTest

final class OpenAIProviderTests: XCTestCase {
    override func setUp() {
        super.setUp()
        RemoteAIEffortMemory.reset()
        RemoteAIStub.reset()
    }

    private static func response(_ text: String) -> [String: Any] {
        ["id": "resp", "object": "response", "status": "completed",
         "output": [
            ["type": "reasoning", "id": "rs_1", "summary": [], "encrypted_content": "enc"],
            ["type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
             "content": [["type": "output_text", "text": text, "annotations": []]]],
         ]]
    }

    func testGenerateSendsAStatelessResponsesRequestWithoutSamplingSettings() async throws {
        RemoteAIStub.enqueue(json: Self.response("Tuesday works."))
        let provider = RemoteAIStub.provider(.openAI, model: "gpt-6.1-sol")

        let response = try await provider.generate(AIGenerationRequest(prompt: "When?"))

        XCTAssertEqual(response.text, "Tuesday works.")
        XCTAssertEqual(response.modelID, "openai:gpt-6.1-sol")
        let request = try XCTUnwrap(RemoteAIStub.requests.first)
        XCTAssertEqual(request.url?.absoluteString, "https://api.openai.com/v1/responses")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Authorization"), "Bearer sk-test")
        XCTAssertNil(request.value(forHTTPHeaderField: "X-Title"))
        let body = try request.remoteJSONBody()
        XCTAssertEqual(body["model"] as? String, "gpt-6.1-sol")
        XCTAssertEqual(body["store"] as? Bool, false)
        XCTAssertEqual(body["stream"] as? Bool, false)
        XCTAssertEqual(body["input"] as? [[String: String]], [["role": "user", "content": "When?"]])
        for absent in ["temperature", "messages", "max_tokens", "reasoning", "text"] { XCTAssertNil(body[absent], absent) }
    }

    func testAnEmptyModelUsesThePreset() {
        let provider = RemoteAIProvider(vendor: .openAI, configuration: RemoteAIConfiguration(apiKey: "k", modelID: " "))
        XCTAssertEqual(provider.configuration.modelID, "gpt-6-luna")
    }

    func testClassifyBatchAsksForTheSchemaAtLowEffort() async throws {
        RemoteAIStub.enqueue(json: Self.response(#"{"results":[{"id":"m1","category":"personal","priority":"high","requires_action":true,"confidence":0.9,"labels":[]}]}"#))
        let request = AIClassificationBatchRequest(messages: [
            AIClassificationMessage(MailboxListMessage(id: MessageID("m1"), threadID: nil, from: EmailAddress("a@example.com"),
                                                       subject: "Hi", preview: "Hello", smartCategory: .unknown)),
        ])

        let response = try await RemoteAIStub.provider(.openAI).classifyBatch(request)

        XCTAssertEqual(response.results.map(\.id), ["m1"])
        let body = try XCTUnwrap(RemoteAIStub.requests.first?.remoteJSONBody())
        XCTAssertEqual(body["reasoning"] as? [String: String], ["effort": "low"])
        let format = try XCTUnwrap((body["text"] as? [String: Any])?["format"] as? [String: Any])
        XCTAssertEqual(format["type"] as? String, "json_schema")
        XCTAssertEqual(format["name"] as? String, "smart_inbox_batch")
        XCTAssertNotNil(format["schema"])
    }

    func testTranslateUsesJSONMode() async throws {
        RemoteAIStub.enqueue(json: Self.response(#"{"segments":[{"id":"s1","translation":"Hallo"}]}"#))
        let request = AITranslationRequest(targetLanguageID: "de", targetLanguageName: "German",
                                           segments: [AITranslationSegment(id: "s1", text: "Hello")])
        let response = try await RemoteAIStub.provider(.openAI).translate(request)
        XCTAssertEqual(response.segments.map(\.translation), ["Hallo"])
        let format = try XCTUnwrap(((try RemoteAIStub.requests.first?.remoteJSONBody())?["text"] as? [String: Any])?["format"] as? [String: String])
        XCTAssertEqual(format, ["type": "json_object"])
    }

    func testIncompleteAtTheTokenLimitIsTruncatedAndARefusalIsFlagged() async throws {
        RemoteAIStub.enqueue(json: ["status": "incomplete", "incomplete_details": ["reason": "max_output_tokens"],
                                    "output": [["type": "reasoning", "id": "rs", "summary": []]]])
        let truncated = await remoteFailure { _ = try await RemoteAIStub.provider(.openAI).generate(AIGenerationRequest(prompt: "x")) }
        XCTAssertEqual(truncated?.reason, .truncatedBeforeAnswer)

        RemoteAIStub.enqueue(json: ["status": "completed", "output": [
            ["type": "message", "role": "assistant", "content": [["type": "refusal", "refusal": "I can’t help with that."]]],
        ]])
        let refused = await remoteFailure { _ = try await RemoteAIStub.provider(.openAI).generate(AIGenerationRequest(prompt: "x")) }
        XCTAssertEqual(refused?.reason, .refused(message: "I can’t help with that."))
        XCTAssertEqual(refused?.failure, .flagged)
    }

    func testErrorsMapToTheReasonsEveryScreenShows() async throws {
        let cases: [(Int, String, Int, AIProviderFailure)] = [
            (401, "invalid_api_key", 401, .unauthorized),
            (429, "insufficient_quota", 402, .paymentRequired),
            (404, "model_not_found", 404, .unknownModel),
            (429, "rate_limit_exceeded", 429, .rateLimited),
            (500, "server_error", 500, .upstreamFailed),
        ]
        for (status, code, expected, failure) in cases {
            RemoteAIStub.reset()
            RemoteAIStub.enqueue(json: ["error": ["message": "m", "type": "x", "code": code]], status: status)
            let error = await remoteFailure { try await RemoteAIStub.provider(.openAI).checkConnection() }
            XCTAssertEqual(error?.reason, .requestFailed(status: expected, message: "m"), code)
            XCTAssertEqual(error?.failure, failure, code)
        }
        XCTAssertEqual(RemoteAIError(.openAI, .requestFailed(status: 402, message: "")).errorDescription,
                       "Your OpenAI account is out of credits. ")
    }

    func testStreamingTranslationTurnsReasoningOffAndFallsBackToLow() async throws {
        let model = "gpt-6-astra-\(UUID().uuidString)"
        RemoteAIStub.enqueue(json: ["error": ["message": "Unsupported value: 'none' for reasoning.effort", "code": "unsupported_value"]],
                             status: 400)
        RemoteAIStub.enqueue(events: Self.textStream(["1|Hal", "lo\n2|Welt"]))
        RemoteAIStub.enqueue(events: Self.textStream(["1|Hallo\n2|Welt"]))
        let provider = RemoteAIStub.provider(.openAI, model: model)
        let request = AITranslationRequest(targetLanguageID: "de", targetLanguageName: "German", segments: [
            AITranslationSegment(id: "a", text: "Hello"), AITranslationSegment(id: "b", text: "World"),
        ])

        let first = try await provider.translate(request, onSegment: { _ in })
        _ = try await provider.translate(request, onSegment: { _ in })

        XCTAssertEqual(first.segments.map(\.translation), ["Hallo", "Welt"])
        XCTAssertEqual(try RemoteAIStub.requests.map { try $0.remoteJSONBody()["reasoning"] as? [String: String] },
                       [["effort": "none"], ["effort": "low"], ["effort": "low"]])
        XCTAssertNil(try RemoteAIStub.requests[0].remoteJSONBody()["temperature"])
    }

    func testAFailedStreamIsTheVendorsFailure() async throws {
        RemoteAIStub.enqueue(events: [
            ["type": "response.created", "response": ["status": "in_progress"]],
            ["type": "response.failed", "response": ["status": "failed", "error": ["code": "server_error", "message": "boom"]]],
        ])
        let request = AITranslationRequest(targetLanguageID: "de", targetLanguageName: "German",
                                           segments: [AITranslationSegment(id: "a", text: "Hello")])
        let error = await remoteFailure { _ = try await RemoteAIStub.provider(.openAI).translate(request, onSegment: { _ in }) }
        XCTAssertEqual(error?.reason, .requestFailed(status: 500, message: "boom"))
    }

    static func textStream(_ deltas: [String]) -> [[String: Any]] {
        [["type": "response.created", "response": ["status": "in_progress"]]]
            + deltas.map { ["type": "response.output_text.delta", "item_id": "msg", "output_index": 0, "delta": $0] }
            + [["type": "response.completed", "response": ["status": "completed", "output": []]]]
    }
}
