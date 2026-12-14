import Foundation
import PlainpostCore
@testable import PlainpostAI
import XCTest

final class OpenRouterProviderTests: XCTestCase {
    private let configuration = RemoteAIConfiguration(apiKey: " sk-or-test ", modelID: " meta-llama/llama-3.3-70b-instruct:free ")

    override func tearDown() {
        OpenRouterURLProtocolStub.reset(status: 200, body: [:])
        super.tearDown()
    }

    func testConfigurationTrimsAndRequiresKeyAndModel() {
        XCTAssertEqual(configuration.apiKey, "sk-or-test")
        XCTAssertEqual(configuration.modelID, "meta-llama/llama-3.3-70b-instruct:free")
        XCTAssertTrue(configuration.isComplete)
        XCTAssertFalse(RemoteAIConfiguration(apiKey: "key", modelID: "  ").isComplete)
        XCTAssertFalse(RemoteAIConfiguration(apiKey: "", modelID: "model").isComplete)
    }

    func testGenerateSendsChatCompletionWithBearerKeyAndFreeTextModel() async throws {
        OpenRouterURLProtocolStub.reset(content: "Tuesday works.")

        let response = try await makeProvider().generate(AIGenerationRequest(prompt: "When?"))

        XCTAssertEqual(response.text, "Tuesday works.")
        XCTAssertEqual(response.modelID, "openrouter:meta-llama/llama-3.3-70b-instruct:free")
        XCTAssertFalse(response.localOnly)
        let request = try XCTUnwrap(OpenRouterURLProtocolStub.recordedRequests.first)
        XCTAssertEqual(request.url, RemoteAIVendor.openRouter.endpoint)
        XCTAssertEqual(request.httpMethod, "POST")
        XCTAssertEqual(request.value(forHTTPHeaderField: "Authorization"), "Bearer sk-or-test")
        let body = try request.openRouterJSONBody()
        XCTAssertEqual(body["model"] as? String, "meta-llama/llama-3.3-70b-instruct:free")
        XCTAssertEqual(body["stream"] as? Bool, false)
        let messages = try XCTUnwrap(body["messages"] as? [[String: String]])
        XCTAssertEqual(messages, [["role": "user", "content": "When?"]])
        XCTAssertNil(body["response_format"])
    }

    func testClassifyBatchRequestsJSONSchemaAndParsesFencedReply() async throws {
        OpenRouterURLProtocolStub.reset(content: """
        ```json
        {"results":[{"id":"m1","category":"personal","priority":"high","requires_action":true,"confidence":0.9,"labels":[]}]}
        ```
        """)
        let request = AIClassificationBatchRequest(messages: [
            AIClassificationMessage(
                MailboxListMessage(
                    id: MessageID("m1"),
                    threadID: nil,
                    from: EmailAddress("a@example.com"),
                    subject: "Hi",
                    preview: "Hello",
                    smartCategory: .unknown
                )
            ),
        ])

        let response = try await makeProvider().classifyBatch(request)

        XCTAssertEqual(response.results.map(\.id), ["m1"])
        XCTAssertEqual(response.results.first?.category, "personal")
        XCTAssertEqual(response.results.first?.requiresAction, true)
        let body = try XCTUnwrap(OpenRouterURLProtocolStub.recordedRequests.first).openRouterJSONBody()
        XCTAssertEqual(body["temperature"] as? Int, 0)
        let format = try XCTUnwrap(body["response_format"] as? [String: Any])
        XCTAssertEqual(format["type"] as? String, "json_schema")
        let schema = try XCTUnwrap((format["json_schema"] as? [String: Any])?["schema"] as? [String: Any])
        XCTAssertNotNil((schema["properties"] as? [String: Any])?["results"])
    }

    func testTranslateDecodesSegmentsFromJSONObjectReply() async throws {
        OpenRouterURLProtocolStub.reset(content: #"Sure! {"segments":[{"id":"s1","translation":"Hallo"}]}"#)

        let response = try await makeProvider().translate(AITranslationRequest(
            targetLanguageID: "de", targetLanguageName: "German",
            segments: [AITranslationSegment(id: "s1", text: "Hello")]
        ))

        XCTAssertEqual(response.segments, [AITranslatedSegment(id: "s1", translation: "Hallo")])
        XCTAssertFalse(response.localOnly)
        let body = try XCTUnwrap(OpenRouterURLProtocolStub.recordedRequests.first).openRouterJSONBody()
        XCTAssertEqual((body["response_format"] as? [String: Any])?["type"] as? String, "json_object")
    }

    func testGenerateStructuredExtractsObject() async throws {
        OpenRouterURLProtocolStub.reset(content: #"{"answer":"yes"}"#)
        let schema = AIStructuredSchema.object(name: "Answer", description: nil, properties: [
            AIStructuredProperty(name: "answer", schema: .string(description: nil, choices: nil), isOptional: false),
        ])

        let response = try await makeProvider().generateStructured(
            AIStructuredGenerationRequest(prompt: "Answer.", schema: schema)
        )

        let object = try JSONSerialization.jsonObject(with: response.json) as? [String: String]
        XCTAssertEqual(object, ["answer": "yes"])
    }

    func testErrorInsideSuccessfulResponseKeepsItsReason() async throws {
        OpenRouterURLProtocolStub.reset(status: 200, body: ["error": ["code": 502, "message": "Upstream failed"]])

        do {
            _ = try await makeProvider().generate(AIGenerationRequest(prompt: "Hi"))
            XCTFail("Expected failure")
        } catch let error as RemoteAIError {
            XCTAssertEqual(error.reason, .requestFailed(status: 502, message: "Upstream failed"))
            XCTAssertEqual(error.failure, .upstreamFailed)
        }
    }

    func testHTTPStatusesMapToActionableFailures() async throws {
        let cases: [(Int, AIProviderFailure)] = [
            (400, .badRequest), (401, .unauthorized), (402, .paymentRequired), (403, .flagged),
            (404, .unknownModel), (429, .rateLimited), (500, .upstreamFailed), (503, .upstreamFailed),
        ]
        for (status, expected) in cases {
            OpenRouterURLProtocolStub.reset(status: status, body: ["error": ["code": status, "message": "x"]])
            do {
                _ = try await makeProvider().generate(AIGenerationRequest(prompt: "Hi"))
                XCTFail("Expected failure for \(status)")
            } catch let error as RemoteAIError {
                XCTAssertEqual(error.failure, expected, "status \(status)")
            }
        }
    }

    func testTranslateKeepsTheReasonInsteadOfUnavailable() async throws {
        OpenRouterURLProtocolStub.reset(status: 401, body: ["error": ["code": 401, "message": "No auth credentials found"]])

        do {
            _ = try await makeProvider().translate(AITranslationRequest(
                targetLanguageID: "de", targetLanguageName: "German",
                segments: [AITranslationSegment(id: "s1", text: "Hello")]
            ))
            XCTFail("Expected failure")
        } catch let error as RemoteAIError {
            XCTAssertEqual(error.failure, .unauthorized)
        }
    }

    func testOfflineIsUnreachableAndCancelIsCancellation() async throws {
        OpenRouterURLProtocolStub.reset(failure: URLError(.notConnectedToInternet))
        do {
            _ = try await makeProvider().generate(AIGenerationRequest(prompt: "Hi"))
            XCTFail("Expected failure")
        } catch let error as RemoteAIError {
            XCTAssertEqual(error.reason, .unreachable)
            XCTAssertEqual(error.failure, .unreachable)
        }

        OpenRouterURLProtocolStub.reset(failure: URLError(.cancelled))
        do {
            _ = try await makeProvider().generate(AIGenerationRequest(prompt: "Hi"))
            XCTFail("Expected cancellation")
        } catch {
            XCTAssertTrue(error is CancellationError, "got \(error)")
        }
    }

    func testModerationFlagAdvisesRephrasingNotAnotherModel() {
        XCTAssertTrue(AIProviderFailure.flagged.isPermanent)
        XCTAssertTrue(AIProviderFailure.flagged.message.contains("flagged"))
        XCTAssertFalse(AIProviderFailure.flagged.message.contains("may not support"))
    }

    func testUnreadableResponseNeverShowsStatusZero() async throws {
        OpenRouterURLProtocolStub.reset(failure: NSError(domain: "PlainpostTest", code: 7))
        do {
            try await makeProvider().checkConnection()
            XCTFail("Expected failure")
        } catch let error as RemoteAIError {
            XCTAssertEqual(error.reason, .invalidResponse)
            XCTAssertEqual(error.failure, .upstreamFailed)
            XCTAssertFalse(error.errorDescription?.contains("(0)") ?? true, error.errorDescription ?? "")
        }
    }

    func testEmptyAndTruncatedRepliesMapToFailures() {
        XCTAssertEqual(RemoteAIError(.openRouter, .emptyResponse).failure, .emptyReply)
        XCTAssertEqual(RemoteAIError(.openRouter, .truncatedBeforeAnswer).failure, .truncated)
        XCTAssertEqual(RemoteAIError(.openRouter, .notConfigured).failure, .notConfigured)
    }

    func testCheckConnectionReportsOpenRoutersOwnMessage() async throws {
        OpenRouterURLProtocolStub.reset(status: 401, body: ["error": ["code": 401, "message": "No auth credentials found"]])

        do {
            try await makeProvider().checkConnection()
            XCTFail("Expected failure")
        } catch let error as RemoteAIError {
            XCTAssertEqual(error.reason, .requestFailed(status: 401, message: "No auth credentials found"))
            XCTAssertEqual(error.errorDescription, "OpenRouter rejected the API key. No auth credentials found")
        }
        let body = try XCTUnwrap(OpenRouterURLProtocolStub.recordedRequests.first).openRouterJSONBody()
        XCTAssertEqual(body["max_tokens"] as? Int, 2_048)
    }

    func testCheckConnectionExplainsReasoningModelThatRanOutOfTokens() async throws {
        OpenRouterURLProtocolStub.reset(status: 200, body: ["choices": [[
            "message": ["role": "assistant", "content": "", "reasoning": "The user wants OK..."],
            "finish_reason": "length",
        ]]])

        do {
            try await makeProvider().checkConnection()
            XCTFail("Expected failure")
        } catch let error as RemoteAIError {
            XCTAssertEqual(error.reason, .truncatedBeforeAnswer)
        }
    }

    func testGenerateReadsContentReturnedAsTextParts() async throws {
        OpenRouterURLProtocolStub.reset(status: 200, body: ["choices": [[
            "message": ["role": "assistant", "content": [
                ["type": "text", "text": "Tuesday "],
                ["type": "image_url", "image_url": ["url": "x"]],
                ["type": "text", "text": "works."],
            ]],
            "finish_reason": "stop",
        ]]])

        let response = try await makeProvider().generate(AIGenerationRequest(prompt: "When?"))

        XCTAssertEqual(response.text, "Tuesday works.")
    }

    func testResolverReadsStoredConfigurationAndRejectsIncompleteOne() throws {
        let store = InMemoryRemoteAIConfigurationStore(configuration)
        let provider = try LocalAIProviderResolver.resolve(
            LocalAIProviderSelection(providerID: "openrouter"), remoteStore: { _ in store }
        )
        XCTAssertEqual(provider.id, "openrouter")
        XCTAssertEqual(provider.chatModelID, "openrouter:meta-llama/llama-3.3-70b-instruct:free")
        XCTAssertFalse(provider.capabilities.runsLocally)
        XCTAssertTrue(provider.isPermittedMailProcessor)

        try store.save(RemoteAIConfiguration(apiKey: "key", modelID: ""))
        XCTAssertThrowsError(try LocalAIProviderResolver.resolve(
            LocalAIProviderSelection(providerID: "openrouter"), remoteStore: { _ in store }
        ))
        XCTAssertThrowsError(try LocalAIProviderResolver.resolve(
            LocalAIProviderSelection(providerID: "openrouter"),
            remoteStore: { _ in InMemoryRemoteAIConfigurationStore() }
        ))
    }

    func testOnlyLocalProvidersAndOpenRouterMayProcessMail() {
        XCTAssertTrue(DeterministicAIProvider().isPermittedMailProcessor)
        XCTAssertTrue(FoundationModelsAIProvider().isPermittedMailProcessor)
        XCTAssertFalse(UnknownRemoteProvider().isPermittedMailProcessor)
    }

    func testStatusSnapshotReflectsConfiguration() {
        XCTAssertEqual(AIProviderStatusService.remote(.openRouter, configuration: nil).state, .unavailable)
        let ready = AIProviderStatusService.remote(.openRouter, configuration: configuration)
        XCTAssertEqual(ready.state, .ready)
        XCTAssertEqual(ready.chatModelID, "meta-llama/llama-3.3-70b-instruct:free")
        XCTAssertFalse(ready.localOnly)
    }

    private func makeProvider() -> RemoteAIProvider {
        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.protocolClasses = [OpenRouterURLProtocolStub.self]
        return RemoteAIProvider(vendor: .openRouter, configuration: configuration, session: URLSession(configuration: sessionConfiguration))
    }
    /// Settings saved before Ask Mail had a model of its own still load, with none.
    func testAConfigurationSavedWithoutAnAskMailModelLoads() throws {
        let saved = try JSONDecoder().decode(RemoteAIConfiguration.self, from: Data(#"{"apiKey":"k","modelID":"m"}"#.utf8))
        XCTAssertNil(saved.askMailModelID)
        XCTAssertEqual(saved.forAskMail.modelID, "m")
    }

    /// Ask Mail uses its own model when one is set, and the main one otherwise.
    func testAskMailUsesItsOwnModel() {
        let both = RemoteAIConfiguration(apiKey: "k", modelID: "small/model", askMailModelID: " big/model ")
        XCTAssertEqual(both.askMailModelID, "big/model")
        XCTAssertEqual(both.forAskMail, RemoteAIConfiguration(apiKey: "k", modelID: "big/model"))
        XCTAssertEqual(RemoteAIConfiguration(apiKey: "k", modelID: "m", askMailModelID: "  ").askMailModelID, nil)
    }
}


private struct UnknownRemoteProvider: AIProvider {
    let id = "remote"
    let displayName = "Remote"
    let chatModelID = "remote"
    let capabilities = AICapabilities(
        supportsChat: true, supportsEmbeddings: false, supportsJSONMode: false,
        supportsStreaming: false, maxContextTokens: 1, runsLocally: false
    )
    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse { throw AIProviderError.unavailable }
    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse { throw AIProviderError.unavailable }
    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse { throw AIProviderError.unavailable }
}

private extension URLRequest {
    func openRouterJSONBody() throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: XCTUnwrap(httpBody)) as? [String: Any])
    }
}

private final class OpenRouterURLProtocolStub: URLProtocol, @unchecked Sendable {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var requests: [URLRequest] = []
    nonisolated(unsafe) private static var status = 200
    nonisolated(unsafe) private static var body: [String: Any] = [:]
    nonisolated(unsafe) private static var failure: Error?

    static var recordedRequests: [URLRequest] { lock.withLock { requests } }

    static func reset(content: String) {
        reset(status: 200, body: ["choices": [["message": ["role": "assistant", "content": content]]]])
    }

    static func reset(status: Int, body: [String: Any]) {
        lock.withLock {
            requests = []
            self.status = status
            self.body = body
            self.failure = nil
        }
    }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    static func reset(failure: Error) {
        lock.withLock {
            requests = []
            self.failure = failure
        }
    }

    override func startLoading() {
        let (status, body, failure) = Self.lock.withLock {
            Self.requests.append(Self.materializingBody(in: request))
            return (Self.status, Self.body, Self.failure)
        }
        if let failure {
            client?.urlProtocol(self, didFailWithError: failure)
            return
        }
        let data = try! JSONSerialization.data(withJSONObject: body)
        let response = HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1",
                                       headerFields: ["Content-Type": "application/json"])!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: data)
        client?.urlProtocolDidFinishLoading(self)
    }

    override func stopLoading() {}

    private static func materializingBody(in request: URLRequest) -> URLRequest {
        guard request.httpBody == nil, let stream = request.httpBodyStream else { return request }
        stream.open()
        defer { stream.close() }
        var data = Data()
        var buffer = [UInt8](repeating: 0, count: 4_096)
        while stream.hasBytesAvailable {
            let count = stream.read(&buffer, maxLength: buffer.count)
            guard count > 0 else { break }
            data.append(contentsOf: buffer.prefix(count))
        }
        var materialized = request
        materialized.httpBody = data
        return materialized
    }
}
