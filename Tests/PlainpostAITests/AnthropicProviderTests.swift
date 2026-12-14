import Foundation
@testable import PlainpostAI
import PlainpostCore
import XCTest

final class AnthropicProviderTests: XCTestCase {
    override func setUp() {
        super.setUp()
        RemoteAIEffortMemory.reset()
        RemoteAIStub.reset()
    }

    private static func message(_ text: String, stop: String = "end_turn") -> [String: Any] {
        ["type": "message", "role": "assistant", "stop_reason": stop,
         "content": [["type": "thinking", "thinking": "", "signature": "sig"], ["type": "text", "text": text]]]
    }

    func testGenerateSendsAMessagesRequestWithTheKeyVersionAndExplicitEffort() async throws {
        RemoteAIStub.enqueue(json: Self.message("Tuesday works."))
        let provider = RemoteAIStub.provider(.anthropic, model: "claude-opus-5-5")

        let response = try await provider.generate(AIGenerationRequest(prompt: "When?"))

        XCTAssertEqual(response.text, "Tuesday works.")
        XCTAssertEqual(response.modelID, "anthropic:claude-opus-5-5")
        let request = try XCTUnwrap(RemoteAIStub.requests.first)
        XCTAssertEqual(request.url?.absoluteString, "https://api.anthropic.com/v1/messages")
        XCTAssertEqual(request.value(forHTTPHeaderField: "x-api-key"), "sk-test")
        XCTAssertEqual(request.value(forHTTPHeaderField: "anthropic-version"), "2026-10-21")
        XCTAssertNil(request.value(forHTTPHeaderField: "Authorization"))
        // Opus 5.5 opts into server-side refusal fallbacks.
        XCTAssertEqual(request.value(forHTTPHeaderField: "anthropic-beta"), "server-side-fallback-2026-07-01")
        let body = try request.remoteJSONBody()
        XCTAssertEqual(body["model"] as? String, "claude-opus-5-5")
        XCTAssertEqual(body["fallbacks"] as? String, "default")
        XCTAssertEqual(body["max_tokens"] as? Int, 16_000)
        XCTAssertEqual(body["stream"] as? Bool, false)
        XCTAssertEqual((body["output_config"] as? [String: Any])?["effort"] as? String, "medium")
        for absent in ["temperature", "top_p", "top_k", "thinking", "system", "output_format"] {
            XCTAssertNil(body[absent], absent)
        }
        let messages = try XCTUnwrap(body["messages"] as? [[String: String]])
        XCTAssertEqual(messages, [["role": "user", "content": "When?"]])
    }

    func testAnEmptyModelUsesThePreset() async throws {
        RemoteAIStub.enqueue(json: Self.message("OK"))
        let provider = RemoteAIProvider(vendor: .anthropic, configuration: RemoteAIConfiguration(apiKey: "k", modelID: ""),
                                        session: RemoteAIStub.session())
        XCTAssertEqual(provider.chatModelID, "anthropic:claude-haiku-5-5")
        _ = try await provider.generate(AIGenerationRequest(prompt: "x"))
        XCTAssertEqual(try RemoteAIStub.requests.first?.remoteJSONBody()["model"] as? String, "claude-haiku-5-5")
    }

    func testHaikuIsNotSentFallbacks() async throws {
        RemoteAIStub.enqueue(json: Self.message("OK"))
        _ = try await RemoteAIStub.provider(.anthropic, model: "claude-haiku-5-5").generate(AIGenerationRequest(prompt: "x"))
        let request = try XCTUnwrap(RemoteAIStub.requests.first)
        XCTAssertNil(request.value(forHTTPHeaderField: "anthropic-beta"))
        XCTAssertNil(try request.remoteJSONBody()["fallbacks"])
    }

    func testClassifyBatchSendsAClosedSchemaInOutputConfigAtLowEffort() async throws {
        RemoteAIStub.enqueue(json: Self.message(#"{"results":[{"id":"m1","category":"personal","priority":"high","requires_action":true,"confidence":0.9,"labels":[]}]}"#))
        let request = AIClassificationBatchRequest(messages: [
            AIClassificationMessage(MailboxListMessage(id: MessageID("m1"), threadID: nil, from: EmailAddress("a@example.com"),
                                                       subject: "Hi", preview: "Hello", smartCategory: .unknown)),
        ])

        let response = try await RemoteAIStub.provider(.anthropic).classifyBatch(request)

        XCTAssertEqual(response.results.map(\.id), ["m1"])
        let config = try XCTUnwrap(try RemoteAIStub.requests.first?.remoteJSONBody()["output_config"] as? [String: Any])
        XCTAssertEqual(config["effort"] as? String, "low")
        let format = try XCTUnwrap(config["format"] as? [String: Any])
        XCTAssertEqual(format["type"] as? String, "json_schema")
        let schema = try XCTUnwrap(format["schema"] as? [String: Any])
        XCTAssertEqual(schema["additionalProperties"] as? Bool, false)
        let item = try XCTUnwrap(((schema["properties"] as? [String: Any])?["results"] as? [String: Any])?["items"] as? [String: Any])
        let confidence = try XCTUnwrap((item["properties"] as? [String: Any])?["confidence"] as? [String: Any])
        // Numeric limits aren't accepted by structured outputs; the prompt keeps them.
        XCTAssertNil(confidence["minimum"])
        XCTAssertNil(confidence["maximum"])
        XCTAssertEqual(confidence["type"] as? String, "number")
    }

    func testStructuredSchemaClosesNestedObjectsAndDropsLengthLimits() {
        let schema = AIStructuredSchema.object(name: "x", description: nil, properties: [
            AIStructuredProperty(name: "tags", schema: .array(.object(name: "t", description: nil, properties: [
                AIStructuredProperty(name: "name", schema: .string(description: nil, choices: nil), isOptional: false),
            ]), description: nil, maxCount: 3), isOptional: false),
        ]).jsonSchema
        let cleaned = AnthropicWire.structuredOutputSchema(schema)
        let tags = (cleaned["properties"] as? [String: Any])?["tags"] as? [String: Any]
        XCTAssertNil(tags?["maxItems"])
        XCTAssertEqual((tags?["items"] as? [String: Any])?["additionalProperties"] as? Bool, false)
        XCTAssertEqual(cleaned["additionalProperties"] as? Bool, false)
    }

    func testARefusalIsFlaggedNotRead() async throws {
        RemoteAIStub.enqueue(json: ["type": "message", "stop_reason": "refusal", "content": [],
                                    "stop_details": ["type": "refusal", "category": "cyber", "explanation": "Declined."]])
        let error = await remoteFailure { _ = try await RemoteAIStub.provider(.anthropic).generate(AIGenerationRequest(prompt: "x")) }
        XCTAssertEqual(error?.reason, .refused(message: "Declined."))
        XCTAssertEqual(error?.failure, .flagged)
        XCTAssertEqual(error?.failureMessage, "Anthropic’s safety checks flagged this request. Try rephrasing it.")
    }

    func testMaxTokensWithoutTextIsTruncated() async throws {
        RemoteAIStub.enqueue(json: ["type": "message", "stop_reason": "max_tokens",
                                    "content": [["type": "thinking", "thinking": "", "signature": "s"]]])
        let error = await remoteFailure { _ = try await RemoteAIStub.provider(.anthropic).generate(AIGenerationRequest(prompt: "x")) }
        XCTAssertEqual(error?.reason, .truncatedBeforeAnswer)
    }

    func testErrorsMapToTheReasonsEveryScreenShows() async throws {
        let cases: [(Int, String, AIProviderFailure)] = [
            (401, "authentication_error", .unauthorized),
            (402, "billing_error", .paymentRequired),
            (404, "not_found_error", .unknownModel),
            (429, "rate_limit_error", .rateLimited),
            (529, "overloaded_error", .upstreamFailed),
            (400, "invalid_request_error", .badRequest),
        ]
        for (status, type, failure) in cases {
            RemoteAIStub.reset()
            RemoteAIStub.enqueue(json: ["type": "error", "error": ["type": type, "message": "m\(status)"]], status: status)
            let error = await remoteFailure { try await RemoteAIStub.provider(.anthropic).checkConnection() }
            XCTAssertEqual(error?.reason, .requestFailed(status: status, message: "m\(status)"), type)
            XCTAssertEqual(error?.failure, failure, type)
        }
        XCTAssertEqual(RemoteAIError(.anthropic, .requestFailed(status: 401, message: "")).errorDescription,
                       "Anthropic rejected the API key. ")
    }

    func testAModelWithoutEffortGetsTheRequestWithoutIt() async throws {
        RemoteAIStub.enqueue(json: ["type": "error", "error": ["type": "invalid_request_error", "message": "effort is not supported"]], status: 400)
        RemoteAIStub.enqueue(json: Self.message("OK"))
        let provider = RemoteAIStub.provider(.anthropic, model: "claude-haiku-4-5")
        _ = try await provider.generate(AIGenerationRequest(prompt: "x"))
        XCTAssertEqual(RemoteAIStub.requests.count, 2)
        XCTAssertNotNil(try RemoteAIStub.requests[0].remoteJSONBody()["output_config"])
        XCTAssertNil(try RemoteAIStub.requests[1].remoteJSONBody()["output_config"])
    }

    func testStreamingTranslationReadsTextDeltasAtLowEffort() async throws {
        RemoteAIStub.enqueue(events: Self.stream(text: ["1|Hallo\n", "2|Welt\n"]))
        let request = AITranslationRequest(targetLanguageID: "de", targetLanguageName: "German", segments: [
            AITranslationSegment(id: "a", text: "Hello"), AITranslationSegment(id: "b", text: "World"),
        ])
        let response = try await RemoteAIStub.provider(.anthropic).translate(request, onSegment: { _ in })
        XCTAssertEqual(response.segments.map(\.translation), ["Hallo", "Welt"])
        let body = try XCTUnwrap(RemoteAIStub.requests.first?.remoteJSONBody())
        XCTAssertEqual(body["stream"] as? Bool, true)
        XCTAssertEqual(body["max_tokens"] as? Int, 64_000)
        XCTAssertEqual((body["output_config"] as? [String: Any])?["effort"] as? String, "low")
        XCTAssertNil(body["temperature"])
        XCTAssertEqual(RemoteAIStub.requests.first?.value(forHTTPHeaderField: "Accept"), "text/event-stream")
    }

    func testAnErrorEventMidStreamIsTheVendorsFailure() async throws {
        RemoteAIStub.enqueue(events: [
            ["type": "message_start", "message": ["id": "m"]],
            ["type": "error", "error": ["type": "overloaded_error", "message": "Overloaded"]],
        ])
        let request = AITranslationRequest(targetLanguageID: "de", targetLanguageName: "German",
                                           segments: [AITranslationSegment(id: "a", text: "Hello")])
        let error = await remoteFailure { _ = try await RemoteAIStub.provider(.anthropic).translate(request, onSegment: { _ in }) }
        XCTAssertEqual(error?.reason, .requestFailed(status: 529, message: "Overloaded"))
        XCTAssertFalse(error?.failure.isPermanent ?? true)
    }

    func testAStreamedRefusalFails() async throws {
        RemoteAIStub.enqueue(events: Self.stream(text: [], stop: "refusal"))
        let request = AITranslationRequest(targetLanguageID: "de", targetLanguageName: "German",
                                           segments: [AITranslationSegment(id: "a", text: "Hello")])
        let error = await remoteFailure { _ = try await RemoteAIStub.provider(.anthropic).translate(request, onSegment: { _ in }) }
        XCTAssertEqual(error?.failure, .flagged)
    }

    static func stream(text: [String], stop: String = "end_turn") -> [[String: Any]] {
        var events: [[String: Any]] = [
            ["type": "message_start", "message": ["id": "msg", "type": "message", "role": "assistant", "content": []]],
            ["type": "content_block_start", "index": 0, "content_block": ["type": "thinking", "thinking": ""]],
            ["type": "content_block_delta", "index": 0, "delta": ["type": "signature_delta", "signature": "sig"]],
            ["type": "content_block_stop", "index": 0],
            ["type": "ping"],
        ]
        if !text.isEmpty {
            events.append(["type": "content_block_start", "index": 1, "content_block": ["type": "text", "text": ""]])
            events += text.map { ["type": "content_block_delta", "index": 1, "delta": ["type": "text_delta", "text": $0]] }
            events.append(["type": "content_block_stop", "index": 1])
        }
        events.append(["type": "message_delta", "delta": ["stop_reason": stop]])
        events.append(["type": "message_stop"])
        return events
    }
}
