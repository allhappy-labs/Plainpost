import Foundation
@testable import PlainpostAI
import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Callers name their feature, and the gateway's records carry the account and run where known.
final class ModelCallContextTests: XCTestCase {
    override func setUp() {
        super.setUp()
        RemoteAIEffortMemory.reset()
        RemoteAIStub.reset()
    }

    private let account = AccountID("acct-1")

    private func anthropicReply(_ text: String) -> [String: Any] {
        ["type": "message", "role": "assistant", "stop_reason": "end_turn",
         "content": [["type": "text", "text": text]],
         "usage": ["input_tokens": 10, "output_tokens": 3, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0]]
    }

    private func gateway() -> (LocalModelGateway, InMemoryModelUsageStore) {
        let store = InMemoryModelUsageStore()
        return (LocalModelGateway(store: store), store)
    }

    private func provider(_ gateway: any ModelGateway) -> RemoteAIProvider {
        RemoteAIProvider(vendor: .anthropic, configuration: RemoteAIConfiguration(apiKey: "sk-test", modelID: "m"),
                         session: RemoteAIStub.session(), gateway: gateway)
    }

    private func onlyRecord(_ store: InMemoryModelUsageStore, file: StaticString = #filePath, line: UInt = #line) async throws -> ModelUsage {
        let records = await store.records()
        return try XCTUnwrap(records.first, file: file, line: line)
    }

    // MARK: - Features

    func testEachFeatureHasTheActorAndPriorityItsCallerHas() {
        XCTAssertEqual(ModelFeature.askMail.defaultActor, .agent)
        for feature in [ModelFeature.smartInbox, .autoDraft, .writingStyle, .embed] {
            XCTAssertEqual(feature.defaultActor, .system, "\(feature)")
        }
        for feature in [ModelFeature.summary, .translate, .draftReply, .writingHelp, .generate, .structured, .connectionCheck] {
            XCTAssertEqual(feature.defaultActor, .person, "\(feature)")
        }
        XCTAssertEqual([ModelFeature.autoDraft, .writingStyle, .embed].map(\.defaultPriority), [.bulk, .bulk, .bulk])
        XCTAssertEqual(ModelFeature.smartInbox.defaultPriority, .direct)
        XCTAssertEqual(ModelFeature.summary.defaultPriority, .interactive)
    }

    func testAGenerateRequestRecordsTheFeatureItNames() async throws {
        RemoteAIStub.enqueue(json: anthropicReply("Short."))
        let (gateway, store) = gateway()

        _ = try await provider(gateway).generate(AIGenerationRequest(prompt: "Summarize", feature: .summary))

        let record = try await onlyRecord(store)
        XCTAssertEqual(record.feature, .summary)
        XCTAssertEqual(record.actor, .person)
        XCTAssertEqual(record.priority, .interactive)
        XCTAssertNil(record.accountID)
        XCTAssertNil(record.runID)
    }

    func testARequestThatNamesNothingStillRecordsGenerate() async throws {
        RemoteAIStub.enqueue(json: anthropicReply("x"))
        RemoteAIStub.enqueue(json: anthropicReply("{}"))
        let (gateway, store) = gateway()

        _ = try await provider(gateway).generate(AIGenerationRequest(prompt: "x"))
        _ = try await provider(gateway).generateStructured(AIStructuredGenerationRequest(prompt: "x", schema: .object(name: "O", description: nil, properties: [])))

        let records = await store.records()
        XCTAssertEqual(records.map(\.feature), [.generate, .structured])
    }

    func testAStructuredRequestRecordsItsFeatureAccountAndTheFeaturesActor() async throws {
        RemoteAIStub.enqueue(json: anthropicReply("{}"))
        let (gateway, store) = gateway()

        _ = try await provider(gateway).generateStructured(AIStructuredGenerationRequest(
            prompt: "x", schema: .object(name: "O", description: nil, properties: []), feature: .autoDraft, accountID: account
        ))

        let record = try await onlyRecord(store)
        XCTAssertEqual(record.feature, .autoDraft)
        XCTAssertEqual(record.accountID, account)
        XCTAssertEqual(record.actor, .system)
        XCTAssertEqual(record.priority, .bulk)
    }

    func testTheDefaultStructuredPathPassesTheContextToGenerate() async throws {
        let provider = ContextRecordingProvider()
        let request = AIStructuredGenerationRequest(prompt: "x", schema: .object(name: "O", description: nil, properties: []),
                                                    feature: .autoDraft, accountID: account, runID: "run-1")

        _ = try await provider.generateStructured(request)

        let contexts = await provider.contexts
        XCTAssertEqual(contexts, [ModelCallContext(feature: .autoDraft, accountID: account, runID: "run-1")])
    }

    // MARK: - Run and account

    func testTheAmbientRunAndAccountAreRecordedWithoutBeingPassedDown() async throws {
        RemoteAIStub.enqueue(json: anthropicReply("x"))
        let (gateway, store) = gateway()
        let provider = provider(gateway)

        _ = try await ModelCallContext.$current.withValue(ModelCallContext(accountID: account, runID: "run-7")) {
            try await provider.generate(AIGenerationRequest(prompt: "x", feature: .askMail))
        }

        let record = try await onlyRecord(store)
        XCTAssertEqual(record.runID, "run-7")
        XCTAssertEqual(record.accountID, account)
        XCTAssertEqual(record.feature, .askMail)
    }

    func testARequestsOwnAccountWinsOverTheAmbientOne() async throws {
        RemoteAIStub.enqueue(json: anthropicReply("x"))
        let (gateway, store) = gateway()
        let provider = provider(gateway)

        _ = try await ModelCallContext.$current.withValue(ModelCallContext(accountID: AccountID("other"), runID: "run-7")) {
            try await provider.generate(AIGenerationRequest(prompt: "x", feature: .askMail, accountID: self.account))
        }

        let record = try await onlyRecord(store)
        XCTAssertEqual(record.accountID, account)
        XCTAssertEqual(record.runID, "run-7")
    }

    func testTheAmbientContextReachesTheChildTasksOfARun() async throws {
        RemoteAIStub.enqueue(json: anthropicReply("x"))
        let (gateway, store) = gateway()
        let provider = provider(gateway)

        try await ModelCallContext.$current.withValue(ModelCallContext(runID: "run-8")) {
            try await withThrowingTaskGroup(of: Void.self) { group in
                group.addTask { _ = try await provider.generate(AIGenerationRequest(prompt: "x")) }
                try await group.waitForAll()
            }
        }

        let record = try await onlyRecord(store)
        XCTAssertEqual(record.runID, "run-8")
    }

    func testTheContextAppliedToACallKeepsWhatTheCallAlreadyHas() {
        var call = ModelCall.mailContent(.generate)
        call.runID = "own"
        let applied = call.applying(ModelCallContext(feature: .writingStyle, accountID: account, runID: "other"))
        XCTAssertEqual(applied.feature, .writingStyle)
        XCTAssertEqual(applied.actor, .system)
        XCTAssertEqual(applied.priority, .bulk)
        XCTAssertEqual(applied.runID, "own")
        XCTAssertEqual(applied.accountID, account)
    }

    // MARK: - Callers

    func testEachCallerNamesItsFeature() async throws {
        let provider = ContextRecordingProvider(reply: "Better text.")

        _ = try await ComposeAIRewriter(provider: provider)
            .rewriteText("Hello there", action: .shorten, actor: PlainpostFixtures.guiUser)
        _ = try await WriteWithAIDemo.draft(provider: provider, profile: nil)
        _ = await AskMailCardExtractor(provider: provider, now: Date(), calendar: .current).card(for: MessageSummary(
            id: MessageID("m1"), threadID: nil, from: EmailAddress("a@example.com"), subject: "Hi", preview: "Hi", smartCategory: .unknown
        ))

        let features = await provider.contexts.map(\.feature)
        XCTAssertEqual(features, [.writingHelp, .writingHelp, .askMail])
    }
}

/// Keeps the context of each request it gets, and answers with `reply`.
private actor ContextRecordingProvider: AIProvider {
    nonisolated let id = "recording"
    nonisolated let displayName = "Recording"
    nonisolated let chatModelID = "recording-1"
    nonisolated let capabilities = AICapabilities(supportsChat: true, supportsEmbeddings: false, supportsJSONMode: false,
                                                  supportsStreaming: false, maxContextTokens: 4096, runsLocally: true)
    private(set) var contexts: [ModelCallContext] = []
    private let reply: String

    init(reply: String = "{}") { self.reply = reply }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        contexts.append(request.context)
        return AIGenerationResponse(text: reply, modelID: chatModelID, localOnly: true)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse { throw AIProviderError.unavailable }
    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse { throw AIProviderError.unavailable }
    func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse { throw AIProviderError.unavailable }
}
