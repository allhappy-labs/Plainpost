import Foundation
@testable import PlainpostAI
import PlainpostCore
import XCTest

/// 403 mapping, the narrowed effort fallback, the watchdog hearing non-text events, and
/// refusals ending a streamed translation at once.
final class RemoteAIStreamingAndErrorTests: XCTestCase {
    override func setUp() {
        super.setUp()
        RemoteAIStub.reset()
        RemoteAIEffortMemory.reset()
    }

    private let translation = AITranslationRequest(targetLanguageID: "de", targetLanguageName: "German", segments: [
        AITranslationSegment(id: "a", text: "Hello"), AITranslationSegment(id: "b", text: "World"),
    ])

    func testA403IsNoAccessForAnthropicAndOpenAIButFlaggedForOpenRouter() async {
        RemoteAIStub.enqueue(json: ["type": "error", "error": ["type": "permission_error", "message": "no access"]], status: 403)
        let anthropic = await remoteFailure { try await RemoteAIStub.provider(.anthropic).checkConnection() }
        XCTAssertEqual(anthropic?.failure, .noAccess)
        XCTAssertEqual(anthropic?.failureMessage, "Your Anthropic API key can’t use this model. Choose another model or check your account’s access.")
        XCTAssertEqual(anthropic?.errorDescription, "Anthropic won’t let this API key use this model. no access")
        XCTAssertTrue(anthropic?.failure.isPermanent ?? false)

        RemoteAIStub.enqueue(json: ["error": ["message": "Country, region, or territory not supported", "code": "unsupported_country_region_territory"]],
                             status: 403)
        let openAI = await remoteFailure { try await RemoteAIStub.provider(.openAI).checkConnection() }
        XCTAssertEqual(openAI?.failure, .noAccess)
        XCTAssertEqual(openAI?.failureMessage, "Your OpenAI API key can’t use this model. Choose another model or check your account’s access.")

        XCTAssertEqual(RemoteAIError(.openRouter, .requestFailed(status: 403, message: "")).failure, .flagged)
        XCTAssertEqual(AIProviderFailure(message: AIProviderFailure.noAccess.message(for: .openAI)), .noAccess)
        XCTAssertEqual(AIProviderFailure(rawValue: 112), .noAccess)
    }

    func testOnlyA400ThatTalksAboutEffortOrReasoningRetriesWithoutTheSetting() async {
        XCTAssertTrue(RemoteAIError(.anthropic, .requestFailed(status: 400, message: "output_config.effort: not supported")).rejectsReasoningSetting)
        XCTAssertTrue(RemoteAIError(.openAI, .requestFailed(status: 400, message: "Unsupported value for reasoning.effort")).rejectsReasoningSetting)
        XCTAssertFalse(RemoteAIError(.anthropic, .requestFailed(status: 400, message: "output_config.format.schema: invalid")).rejectsReasoningSetting)
        XCTAssertFalse(RemoteAIError(.openRouter, .requestFailed(status: 429, message: "reasoning tokens rate limited")).rejectsReasoningSetting)

        RemoteAIStub.enqueue(json: ["type": "error", "error": ["type": "invalid_request_error", "message": "schema is invalid"]], status: 400)
        let error = await remoteFailure { _ = try await RemoteAIStub.provider(.anthropic).generate(AIGenerationRequest(prompt: "x")) }
        XCTAssertEqual(error?.failure, .badRequest)
        XCTAssertEqual(RemoteAIStub.requests.count, 1, "a 400 about something else is not sent again")
    }

    func testThinkingEventsKeepAStreamAliveThatSendsNoTextForLongerThanTheSilenceDeadline() async throws {
        // 6 × 100 ms of thinking (600 ms) against a 300 ms silence deadline, then the answer.
        var chunks: [[[String: Any]]] = [[
            ["type": "message_start", "message": ["id": "m"]],
            ["type": "content_block_start", "index": 0, "content_block": ["type": "thinking", "thinking": ""]],
        ]]
        for _ in 0..<6 {
            chunks.append([["type": "content_block_delta", "index": 0, "delta": ["type": "thinking_delta", "thinking": "…"]]])
        }
        chunks.append([["type": "ping"]])
        chunks.append([
            ["type": "content_block_stop", "index": 0],
            ["type": "content_block_start", "index": 1, "content_block": ["type": "text", "text": ""]],
            ["type": "content_block_delta", "index": 1, "delta": ["type": "text_delta", "text": "1|Hallo\n2|Welt"]],
            ["type": "content_block_stop", "index": 1],
            ["type": "message_delta", "delta": ["stop_reason": "end_turn"]],
            ["type": "message_stop"],
        ])
        DripStub.chunks = chunks.map { DripStub.sse($0) }
        let configuration = URLSessionConfiguration.ephemeral
        configuration.protocolClasses = [DripStub.self]
        let provider = RemoteAIProvider(vendor: .anthropic, configuration: RemoteAIConfiguration(apiKey: "k", modelID: "claude-opus-5-5"),
                                        session: URLSession(configuration: configuration),
                                        deadlines: RemoteAIDeadlines(reply: .seconds(5), silence: .milliseconds(300)))

        let response = try await provider.translate(translation, onSegment: { _ in })

        XCTAssertEqual(response.segments.map(\.translation), ["Hallo", "Welt"])
    }

    func testAnAnthropicRefusalStopsTheTranslationBeforeAnyLaterLine() async {
        RemoteAIStub.enqueue(events: [
            ["type": "message_start", "message": ["id": "m"]],
            ["type": "content_block_start", "index": 0, "content_block": ["type": "text", "text": ""]],
            ["type": "content_block_delta", "index": 0, "delta": ["type": "text_delta", "text": "1|Hallo\n"]],
            ["type": "message_delta", "delta": ["stop_reason": "refusal", "stop_details": ["explanation": "Declined."]]],
            // Nothing after the refusal is read as translation.
            ["type": "content_block_delta", "index": 0, "delta": ["type": "text_delta", "text": "2|Welt\n"]],
            ["type": "message_stop"],
        ])
        let delivered = Delivered()
        let error = await remoteFailure {
            _ = try await RemoteAIStub.provider(.anthropic).translate(translation, onSegment: { delivered.add($0.translation) })
        }
        XCTAssertEqual(error?.reason, .refused(message: "Declined."))
        XCTAssertEqual(delivered.values, ["Hallo"])
    }

    func testAnOpenAIRefusalOrContentFilterStopsTheTranslationAtOnce() async {
        RemoteAIStub.enqueue(events: [
            ["type": "response.output_text.delta", "delta": "1|Hallo\n"],
            ["type": "response.refusal.delta", "delta": "I can’t help with that."],
            ["type": "response.output_text.delta", "delta": "2|Welt\n"],
        ])
        let delivered = Delivered()
        let refused = await remoteFailure {
            _ = try await RemoteAIStub.provider(.openAI).translate(translation, onSegment: { delivered.add($0.translation) })
        }
        XCTAssertEqual(refused?.reason, .refused(message: "I can’t help with that."))
        XCTAssertEqual(delivered.values, ["Hallo"])

        RemoteAIStub.enqueue(events: [
            ["type": "response.incomplete", "response": ["status": "incomplete", "incomplete_details": ["reason": "content_filter"]]],
        ])
        let filtered = await remoteFailure { _ = try await RemoteAIStub.provider(.openAI).translate(translation, onSegment: { _ in }) }
        XCTAssertEqual(filtered?.failure, .flagged)
    }
}

private final class Delivered: @unchecked Sendable {
    private let lock = NSLock()
    private var items: [String] = []
    var values: [String] { lock.withLock { items } }
    func add(_ value: String) { lock.withLock { items.append(value) } }
}

/// Sends a 200 event stream one chunk every 100 ms.
private final class DripStub: URLProtocol, @unchecked Sendable {
    nonisolated(unsafe) static var chunks: [String] = []

    static func sse(_ events: [[String: Any]]) -> String {
        events.map { event in
            let data = String(decoding: try! JSONSerialization.data(withJSONObject: event), as: UTF8.self)
            return "event: \(event["type"] as? String ?? "message")\ndata: \(data)\n\n"
        }.joined()
    }

    private var dripTask: Task<Void, Never>?

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    override func startLoading() {
        let response = HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: "HTTP/1.1",
                                       headerFields: ["Content-Type": "text/event-stream"])!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        let chunks = Self.chunks
        let box = UncheckedSendableBox(self)
        dripTask = Task {
            for chunk in chunks {
                try? await Task.sleep(for: .milliseconds(100))
                if Task.isCancelled { return }
                box.value.client?.urlProtocol(box.value, didLoad: Data(chunk.utf8))
            }
            box.value.client?.urlProtocolDidFinishLoading(box.value)
        }
    }

    override func stopLoading() { dripTask?.cancel() }
}
