import Foundation
import XCTest
@testable import PlainpostAI
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperationRuntime
@testable import PlainpostOperations
import PlainpostSecrets
import PlainpostTestSupport
import GRDB

final class WritingStyleLearningOperationTests: XCTestCase {
    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("writing-style-job")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    private func seedSent(_ store: SQLiteMailStore, count: Int) throws {
        for index in 0..<count {
            try store.cacheOwnedTestMessage(MessageSummary(
                id: MessageID("sent_\(index)"), threadID: ThreadID("thr_sent_\(index)"),
                from: PlainpostFixtures.personalAccount.email, subject: "Plan \(index)", preview: "Hi",
                smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "Sent", isDeleted: false,
                body: "Hi Tom,\n\nTuesday at ten works for me, see you then.\n\nBest,\nOleh",
                sentAt: Date(timeIntervalSince1970: Double(1_000 + index))
            ))
        }
    }

    private func makeClient(_ store: SQLiteMailStore, provider: any AIProvider) -> (LocalOperationClient, LocalOperationRuntime) {
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        return (LocalOperationClient(runtime: runtime), runtime)
    }

    private var learnInput: PlainpostAIOperationInput {
        PlainpostAIOperationInput(operation: .learnWritingStyle, recordID: WritingStyle.recordID, providerID: "deterministic", enqueueOnly: true)
    }

    private func waitForTerminal(_ store: SQLiteMailStore, jobID: String) async throws -> PlainpostDurableJob {
        for _ in 0..<500 {
            let job = try store.job(id: jobID)
            if ([.completed, .failed, .cancelled] as [PlainpostOperationState]).contains(job.state) { return job }
            try await Task.sleep(for: .milliseconds(10))
        }
        XCTFail("job \(jobID) did not finish")
        return try store.job(id: jobID)
    }

    func testLearningSavesALearnedStyleWithItsSampleCountAndProvider() async throws {
        let store = try makeStore()
        try seedSent(store, count: 6)
        let (client, _) = makeClient(store, provider: DeterministicAIProvider())
        let jobID = try await client.enqueueWritingStyleLearning(learnInput)
        let job = try await waitForTerminal(store, jobID: jobID)
        XCTAssertEqual(job.state, .completed, job.errorMessage ?? "")
        let style = try XCTUnwrap(try store.writingStyle())
        XCTAssertEqual(style.origin, .learned)
        XCTAssertEqual(style.sampleCount, 6)
        XCTAssertEqual(style.provider, "deterministic")
        XCTAssertTrue(style.text.hasPrefix("Writes short, friendly emails."))
        XCTAssertNotNil(style.learnedAt)
    }

    func testNotEnoughSentMailFailsAndKeepsThePreviousStyle() async throws {
        let store = try makeStore()
        try seedSent(store, count: 2)
        try store.saveWritingStyle(WritingStyle(text: "Old style.", origin: .edited, updatedAt: Date()))
        let (client, _) = makeClient(store, provider: DeterministicAIProvider())
        let jobID = try await client.enqueueWritingStyleLearning(learnInput)
        let job = try await waitForTerminal(store, jobID: jobID)
        XCTAssertEqual(job.state, .failed)
        XCTAssertEqual(job.errorMessage, "There isn't enough sent mail to learn your writing style from yet.")
        XCTAssertEqual(try store.writingStyle()?.text, "Old style.")
        XCTAssertEqual(try store.writingStyleState().lastFailure, .notEnoughMail)
    }

    func testCancellingMarksTheRunInterruptedAndKeepsThePreviousStyle() async throws {
        let store = try makeStore()
        try seedSent(store, count: 12)
        try store.saveWritingStyle(WritingStyle(text: "Old style.", origin: .edited, updatedAt: Date()))
        let provider = HookedStyleProvider(maxContextTokens: 1_024) {
            if let job = try? store.activeWritingStyleLearningJob() { try? store.requestJobCancellation(id: job.id) }
        }
        let (client, _) = makeClient(store, provider: provider)
        let jobID = try await client.enqueueWritingStyleLearning(learnInput)
        let job = try await waitForTerminal(store, jobID: jobID)
        XCTAssertEqual(job.state, .cancelled)
        XCTAssertEqual(try store.writingStyle()?.text, "Old style.")
        XCTAssertEqual(try store.writingStyleState().lastFailure, .interrupted)
    }

    func testASecondEnqueueWhileLearningReturnsTheSameJob() async throws {
        let store = try makeStore()
        try seedSent(store, count: 6)
        let gate = Gate()
        let provider = HookedStyleProvider(maxContextTokens: 32_768) { await gate.wait() }
        let (client, _) = makeClient(store, provider: provider)
        let first = try await client.enqueueWritingStyleLearning(learnInput)
        let second = try await client.enqueueWritingStyleLearning(learnInput)
        XCTAssertEqual(first, second)
        XCTAssertEqual(try store.activeWritingStyleLearningJob()?.id, first)
        await gate.open()
        _ = try await waitForTerminal(store, jobID: first)
        XCTAssertNil(try store.activeWritingStyleLearningJob())
    }

    /// The app was killed mid-run: the job is left running under a lease nobody renews. The
    /// next request picks it up again instead of waiting on it forever.
    func testARunLeftBehindByAKilledAppIsPickedUpAgain() async throws {
        let store = try makeStore()
        try seedSent(store, count: 6)
        let stale = try enqueueWritingStyleLearningJob(learnInput, store: store)
        try await store.databasePool.write { database in
            try database.execute(
                sql: "UPDATE durable_jobs SET state = 'running', lease_token = 'gone', lease_expires_at = ? WHERE id = ?",
                arguments: [Date().addingTimeInterval(-60).timeIntervalSince1970, stale.id]
            )
        }
        let (client, _) = makeClient(store, provider: DeterministicAIProvider())
        let jobID = try await client.enqueueWritingStyleLearning(learnInput)
        XCTAssertEqual(jobID, stale.id)
        let job = try await waitForTerminal(store, jobID: jobID)
        XCTAssertEqual(job.state, .completed, job.errorMessage ?? "")
        XCTAssertNotNil(try store.writingStyle())
    }

    func testLearningReportsReadingProgress() async throws {
        let store = try makeStore()
        try seedSent(store, count: 6)
        let (client, _) = makeClient(store, provider: DeterministicAIProvider())
        let jobID = try await client.enqueueWritingStyleLearning(learnInput)
        let job = try await waitForTerminal(store, jobID: jobID)
        XCTAssertEqual(job.progress?.label?.hasPrefix("Reading "), true, job.progress?.label ?? "nil")
        XCTAssertEqual(job.progress?.total, 6)
    }

    func testDraftReplyJobUsesTheStoredWritingStyle() async throws {
        let store = try makeStore()
        try store.cacheOwnedTestMessage(MessageSummary(
            id: MessageID("msg_1"), threadID: ThreadID("thr_1"), from: EmailAddress("maria@example.org"),
            subject: "Termin", preview: "Geht Dienstag?", body: "Geht Dienstag?", smartCategory: .personal,
            sentAt: Date(timeIntervalSince1970: 1)
        ))
        try store.saveWritingStyle(WritingStyle(text: "Short and warm.", origin: .edited, updatedAt: Date()))
        let provider = HookedStyleProvider(maxContextTokens: 32_768) {}
        let (client, _) = makeClient(store, provider: provider)
        _ = try await client.executeAI(PlainpostAIOperationInput(
            operation: .draftReply, recordID: "msg_1", conversationReferenceKind: .message,
            accountID: PlainpostFixtures.personalAccount.id, providerID: provider.id, enqueueOnly: false
        ))
        let prompts = await provider.prompts
        let prompt = try XCTUnwrap(prompts.last)
        XCTAssertTrue(prompt.contains("Write the way this person writes:\nShort and warm."), prompt)
    }
}

private actor Gate {
    private var isOpen = false
    private var waiters: [CheckedContinuation<Void, Never>] = []
    func wait() async {
        if isOpen { return }
        await withCheckedContinuation { waiters.append($0) }
    }
    func open() {
        isOpen = true
        waiters.forEach { $0.resume() }
        waiters.removeAll()
    }
}

private actor HookedStyleProvider: AIProvider {
    nonisolated let id = "deterministic"
    nonisolated let displayName = "Hooked"
    nonisolated let capabilities: AICapabilities
    private let hook: @Sendable () async -> Void
    private(set) var prompts: [String] = []

    init(maxContextTokens: Int, hook: @escaping @Sendable () async -> Void) {
        capabilities = AICapabilities(
            supportsChat: true, supportsEmbeddings: false, supportsJSONMode: false, supportsStreaming: false,
            maxContextTokens: maxContextTokens, runsLocally: true
        )
        self.hook = hook
    }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        prompts.append(request.prompt)
        await hook()
        return AIGenerationResponse(text: "Notes.", modelID: "hooked", localOnly: true)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse { throw AIProviderError.unavailable }
    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse { throw AIProviderError.unavailable }
}
