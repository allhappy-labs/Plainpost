import Foundation
import GRDB
@testable import PlainpostAI
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperationRuntime
@testable import PlainpostOperations
import PlainpostSecrets
import PlainpostTestSupport
import XCTest

/// The Auto Draft job: checks again when it runs, pays through the cap, makes one structured
/// call and stores what came back. Every provider here is a local fake.
final class AutoDraftOperationTests: XCTestCase {
    private final class FakeProvider: AIProvider, @unchecked Sendable {
        let id: String
        let displayName = "Fake"
        let chatModelID = "fake-model"
        let capabilities = DeterministicAIProvider().capabilities
        private let lock = NSLock()
        private var _prompts: [String] = []
        var prompts: [String] { lock.withLock { _prompts } }
        var response: Result<Data, Error>
        var duringCall: () -> Void = {}

        init(id: String = "foundation", response: Result<Data, Error> = .success(FakeProvider.good)) {
            self.id = id
            self.response = response
        }

        static let good = Data(#"{"replies":[{"label":"Yes","body":"Friday works."},{"label":"No","body":"I can't."}]}"#.utf8)

        func generateStructured(_ request: AIStructuredGenerationRequest) async throws -> AIStructuredGenerationResponse {
            lock.withLock { _prompts.append(request.prompt) }
            duringCall()
            return AIStructuredGenerationResponse(json: try response.get(), modelID: chatModelID, localOnly: true)
        }

        private var _generated: [String] = []
        var generated: [String] { lock.withLock { _generated } }
        func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
            lock.withLock { _generated.append(request.prompt) }
            throw AIProviderError.unavailable
        }
        func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse { throw AIProviderError.unavailable }
        func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse { throw AIProviderError.unavailable }
        func classifyBatch(_ request: AIClassificationBatchRequest) async throws -> AIClassificationBatchResponse { throw AIProviderError.unavailable }
        func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse { throw AIProviderError.unavailable }
        func translate(_ request: AITranslationRequest, onSegment: @escaping @Sendable (AITranslatedSegment) -> Void) async throws -> AITranslationResponse { throw AIProviderError.unavailable }
    }

    private struct Transient: Error {}
    private final class OffBox: @unchecked Sendable { var off = false }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("auto-draft-job")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        // The account list is the core registry's (CR-6, CR-10).
        try store.seedRegistryAccount(Account(
            id: AccountID("acc"), displayName: "Me", email: EmailAddress("me@x.example"), imapHost: "imap", smtpHost: "smtp"))
        return store
    }

    private func insert(_ id: String, thread: String = "t1", age: TimeInterval = 3_600, in store: SQLiteMailStore) throws {
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category,
                    smart_requires_action, mailbox_path, sent_at)
                VALUES (?, 'acc', ?, 'anna@x.example', 'Plan', '', 'Can you do Friday?', 'personal', 1, 'INBOX', ?)
                """, arguments: [id, thread, Date().addingTimeInterval(-age).timeIntervalSince1970])
        }
    }

    private func makeRuntime(
        _ store: SQLiteMailStore, provider: FakeProvider, settings: AutoDraftSettings = .init(isEnabled: true, dailyCap: 30)
    ) -> LocalOperationRuntime {
        let runtime = LocalOperationRuntime(
            store: store, credentials: InMemoryCredentialVault(), allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        runtime.aiTurnedOff = { false }
        runtime.autoDraftSettings = { settings }
        runtime.isLowPowerMode = { false }
        return runtime
    }

    @discardableResult
    private func run(
        _ runtime: LocalOperationRuntime, message: String, providerID: String = "foundation"
    ) async throws -> PlainpostDurableJob {
        let job = try enqueueAutoDraftJob(messageID: MessageID(message), providerID: providerID, store: runtime.store)
        // It rethrows a job's failure; the job's state is what's asserted.
        _ = try? await runtime.runUntilTerminal(jobID: job.id)
        return try runtime.store.job(id: job.id)
    }

    private var today: String { AutoDraftBudget.day(for: Date(), calendar: .current) }

    func testSavesTheRepliesAsReturned() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider()
        let job = try await run(makeRuntime(store, provider: provider), message: "m1")
        XCTAssertEqual(job.state, .completed, job.errorMessage ?? "")
        let draft = try XCTUnwrap(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
        XCTAssertEqual(draft.replies.map(\.body), ["Friday works.", "I can't."])
        XCTAssertEqual(draft.providerID, "foundation")
        XCTAssertEqual(draft.modelID, "fake-model")
        XCTAssertEqual(provider.prompts.count, 1)
        XCTAssertTrue(provider.prompts[0].contains("Can you do Friday?"))
    }

    func testPromptCarriesTheStoredStyleAndProfile() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try store.saveWritingStyle(WritingStyle(text: "Terse, no greetings.", origin: .edited, updatedAt: Date()))
        try store.saveWriterProfile(WriterProfile(name: "Maryna", jobTitle: "", company: "Plainpost", companyDescription: "", updatedAt: Date()))
        let provider = FakeProvider()
        try await run(makeRuntime(store, provider: provider), message: "m1")
        XCTAssertTrue(provider.prompts[0].contains("Terse, no greetings."))
        XCTAssertTrue(provider.prompts[0].contains("Maryna"))
    }

    func testJobRechecksEligibility() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider()
        let runtime = makeRuntime(store, provider: provider)
        let job = try enqueueAutoDraftJob(messageID: MessageID("m1"), providerID: "foundation", store: store)
        try insert("m2", age: 60, in: store)  // a newer message arrived while it waited
        _ = try await runtime.runUntilTerminal(jobID: job.id)
        XCTAssertEqual(try store.job(id: job.id).state, .completed)
        XCTAssertEqual(provider.prompts, [])
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
    }

    func testAMessageArrivingDuringTheCallKeepsTheStaleDraftOut() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider()
        provider.duringCall = { [unowned self] in try? self.insert("m2", age: 60, in: store) }
        try await run(makeRuntime(store, provider: provider), message: "m1")
        XCTAssertEqual(provider.prompts.count, 1)
        XCTAssertNil(try store.autoDraft(threadKey: "t1", accountID: AccountID("acc")))
    }

    /// Nothing to read yet: no claim, no bill, and it stays a candidate for when text arrives.
    func testNoTextMakesNoCallAndNoClaim() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try await store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET body_text = '', preview = '', body_html = '<img src=\"x\">' WHERE id = 'm1'") }
        let provider = FakeProvider(id: "openrouter")
        try await run(makeRuntime(store, provider: provider), message: "m1", providerID: "openrouter")
        XCTAssertEqual(provider.prompts, [])
        XCTAssertEqual(try store.autoDraftUsage(day: today), 0)
        XCTAssertEqual(try store.autoDraftCandidates(now: Date(), limit: 10), [])
        // Unclaimed: the text arriving makes it a candidate.
        try await store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET body_html = '<p>Friday works?</p>' WHERE id = 'm1'") }
        XCTAssertEqual(try store.autoDraftCandidates(now: Date(), limit: 10), [MessageID("m1")])
    }

    func testTrashedSiblingIsNotSentToTheProvider() async throws {
        let store = try makeStore()
        try insert("old", age: 7_200, in: store)
        try await store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET mailbox_path = 'Trash', body_text = 'SECRET TRASHED' WHERE id = 'old'") }
        try insert("m1", in: store)
        let provider = FakeProvider()
        try await run(makeRuntime(store, provider: provider), message: "m1")
        XCTAssertEqual(provider.prompts.count, 1)
        XCTAssertFalse(provider.prompts[0].contains("SECRET TRASHED"))
    }

    func testAProviderChangeBeforeTheCallMakesNoCall() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider()
        let runtime = makeRuntime(store, provider: provider, settings: .init(isEnabled: true, dailyCap: 30, selectedProviderID: "openrouter"))
        try await run(runtime, message: "m1")
        XCTAssertEqual(provider.prompts, [])
        XCTAssertEqual(try store.autoDraftCandidates(now: Date(), limit: 10), [MessageID("m1")], "nothing claimed")
    }

    func testTurningOffDuringTheCallSavesNothing() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider()
        let box = OffBox()
        provider.duringCall = { box.off = true }
        let runtime = makeRuntime(store, provider: provider)
        runtime.aiTurnedOff = { box.off }
        try await run(runtime, message: "m1")
        XCTAssertEqual(provider.prompts.count, 1)
        XCTAssertNil(try store.autoDraft(messageID: MessageID("m1")))
    }

    func testTheSettingsKeyIsTheProviderChoice() {
        XCTAssertEqual(AutoDraftSettings.selectedProviderKey, LocalAIProviderResolver.selectedProviderDefaultsKey)
    }

    func testDraftReplyPromptLeavesOutTrash() async throws {
        let store = try makeStore()
        try insert("old", age: 7_200, in: store)
        try await store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET mailbox_path = 'Trash', body_text = 'SECRET TRASHED' WHERE id = 'old'") }
        try insert("m1", in: store)
        let provider = FakeProvider()
        let service = LocalAIService(provider: provider, store: store, selectedMessages: try store.conversationMessages(conversationKey: "t1", accountID: AccountID("acc")))
        let actor = Actor(id: "local-user", kind: .user, displayName: "Me", permissions: .guiUser)
        _ = try? await service.draftReply(
            DraftReplyInput(messageID: MessageID("m1"), accountID: AccountID("acc"), tone: .neutral, instructions: "", replyAll: false),
            actor: actor
        )
        let prompt = try XCTUnwrap(provider.generated.first)
        XCTAssertTrue(prompt.contains("Can you do Friday?"))
        XCTAssertFalse(prompt.contains("SECRET TRASHED"))
    }

    func testSmartInboxExcerptReadsHTMLOnlyMail() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try await store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET body_text = '', body_html = '<div>Friday works?</div>' WHERE id = 'm1'") }
        let inputs = try store.smartInboxClassificationInputs(scope: .allAccounts)
        XCTAssertEqual(inputs.first?.bodyExcerpt, "Friday works?")
    }

    func testSummaryLeavesOutTrashedSiblings() async throws {
        let store = try makeStore()
        try insert("old", age: 7_200, in: store)
        try await store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET mailbox_path = 'Trash', body_text = 'SECRET TRASHED' WHERE id = 'old'") }
        try insert("m1", in: store)
        let provider = FakeProvider()
        let runtime = makeRuntime(store, provider: provider)
        let input = PlainpostAIOperationInput(
            operation: .summarizeThread, recordID: "m1", conversationReferenceKind: .message,
            accountID: AccountID("acc"), providerID: "foundation", enqueueOnly: false
        )
        let job = try store.enqueueJob(PlainpostJobRequest(
            kind: .aiOperation, payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
            priority: PlainpostAIOperationKind.summarizeThread.priority, maxAttempts: 1, idempotencyKey: "summary-t1"
        ))
        _ = try? await runtime.runUntilTerminal(jobID: job.id)
        let prompt = try XCTUnwrap(provider.generated.first)
        XCTAssertTrue(prompt.contains("Can you do Friday?"))
        XCTAssertFalse(prompt.contains("SECRET TRASHED"))
    }

    func testSmartInboxExcerptTreatsWhitespaceBodyAsEmpty() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        try await store.databasePool.write { try $0.executeAppMail(sql: "UPDATE messages SET body_text = ' \n\t ', body_html = '<div>Friday works?</div>' WHERE id = 'm1'") }
        let inputs = try store.smartInboxClassificationInputs(scope: .allAccounts)
        XCTAssertEqual(inputs.first?.bodyExcerpt, "Friday works?")
    }

    func testOverCapSkipsWithoutCall() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        XCTAssertTrue(try store.consumeAutoDraftBudget(day: today, cap: 1))
        let provider = FakeProvider(id: "openrouter")
        let job = try await run(
            makeRuntime(store, provider: provider, settings: .init(isEnabled: true, dailyCap: 1)),
            message: "m1", providerID: "openrouter"
        )
        XCTAssertEqual(job.state, .completed)
        XCTAssertEqual(provider.prompts, [])
        XCTAssertEqual(try store.autoDraftUsage(day: today), 1)
        XCTAssertEqual(try store.autoDraftCandidates(now: Date(), limit: 10), [], "skipped, not deferred")
    }

    /// Review focus: a failed paid call counts; nothing counts for a free provider.
    func testCapCountsFailedCallsOnlyForThePaidProvider() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let failing = FakeProvider(id: "openrouter", response: .success(Data("{}".utf8)))
        let failed = try await run(makeRuntime(store, provider: failing), message: "m1", providerID: "openrouter")
        XCTAssertEqual(failed.state, .failed)
        XCTAssertEqual(failing.prompts.count, 1, "bad output isn't retried")
        XCTAssertEqual(try store.autoDraftUsage(day: today), 1)

        try insert("m2", thread: "t2", in: store)
        let free = FakeProvider()
        try await run(makeRuntime(store, provider: free), message: "m2")
        XCTAssertEqual(free.prompts.count, 1)
        XCTAssertEqual(try store.autoDraftUsage(day: today), 1)
    }

    func testEachRetryIsAnotherAttempt() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider(id: "openrouter", response: .failure(Transient()))
        let runtime = makeRuntime(store, provider: provider)
        let job = try enqueueAutoDraftJob(messageID: MessageID("m1"), providerID: "openrouter", store: store)
        XCTAssertEqual(job.maxAttempts, 2)
        _ = try? await runtime.processNextJob()
        XCTAssertEqual(provider.prompts.count, 1)
        XCTAssertEqual(try store.autoDraftUsage(day: today), 1)
        XCTAssertEqual(try store.autoDraftCandidates(now: Date(), limit: 10), [], "tried: a later pass doesn't pay again")
        try await store.databasePool.write { try $0.execute(sql: "UPDATE durable_jobs SET available_at = 0 WHERE id = ?", arguments: [job.id]) }
        _ = try? await runtime.processNextJob()
        XCTAssertEqual(provider.prompts.count, 2)
        XCTAssertEqual(try store.autoDraftUsage(day: today), 2)
        XCTAssertEqual(try store.job(id: job.id).state, .failed)
    }

    func testOffMakesNoCall() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider()
        let runtime = makeRuntime(store, provider: provider)
        runtime.aiTurnedOff = { true }
        let job = try await run(runtime, message: "m1")
        XCTAssertEqual(job.state, .cancelled)
        XCTAssertEqual(provider.prompts, [])
    }

    func testTheOffProviderIDMakesNoCall() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider()
        let job = try await run(makeRuntime(store, provider: provider), message: "m1", providerID: LocalAIProviderResolver.offProviderID)
        XCTAssertEqual(provider.prompts, [])
        XCTAssertNotEqual(job.state, .queued)
    }

    func testTurningAIOffCancelsQueuedAutoDrafts() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let job = try enqueueAutoDraftJob(messageID: MessageID("m1"), providerID: "foundation", store: store)
        XCTAssertEqual(try store.cancelUnfinishedAIJobs(), 1)
        XCTAssertEqual(try store.job(id: job.id).state, .cancelled)
    }

    func testToggledOffMakesNoCall() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider()
        let job = try await run(makeRuntime(store, provider: provider, settings: .init(isEnabled: false, dailyCap: 30)), message: "m1")
        XCTAssertEqual(job.state, .completed)
        XCTAssertEqual(provider.prompts, [])
    }

    func testIdempotentPerMessage() async throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let first = try enqueueAutoDraftJob(messageID: MessageID("m1"), providerID: "foundation", store: store)
        let second = try enqueueAutoDraftJob(messageID: MessageID("m1"), providerID: "foundation", store: store)
        XCTAssertEqual(first.id, second.id)
        XCTAssertEqual(first.idempotencyKey, "auto-draft:m1")

        let provider = FakeProvider()
        let runtime = makeRuntime(store, provider: provider)
        _ = try await runtime.runUntilTerminal(jobID: first.id)
        try store.consumeAutoDraft(messageID: MessageID("m1"))
        // Terminal jobs are pruned after an hour, so the store remembers the attempt.
        let later = try enqueueAutoDraftJob(messageID: MessageID("m1"), providerID: "foundation", store: store)
        _ = try await runtime.runUntilTerminal(jobID: later.id)
        XCTAssertEqual(provider.prompts.count, 1)
    }

    /// A job AI Off or the toggle cancelled can be queued again later: nothing was tried.
    func testACancelledJobIsReplaced() throws {
        let store = try makeStore()
        try insert("m1", in: store)
        let first = try enqueueAutoDraftJob(messageID: MessageID("m1"), providerID: "foundation", store: store)
        XCTAssertEqual(try store.cancelUnfinishedAutoDraftJobs(), 1)
        let second = try enqueueAutoDraftJob(messageID: MessageID("m1"), providerID: "foundation", store: store)
        XCTAssertNotEqual(first.id, second.id)
        XCTAssertEqual(second.state, .queued)
        XCTAssertEqual(try store.unfinishedAutoDraftJobCount(), 1)
    }

    /// Low Power Mode holds Auto Drafts back with no provider call and nothing lost: once it's
    /// over the message is still a candidate.
    func testBulkClassPausesInLowPower() async throws {
        XCTAssertEqual(PlainpostAIOperationKind.autoDraft.serviceClass, .bulk)
        let store = try makeStore()
        try insert("m1", in: store)
        let provider = FakeProvider()
        let runtime = makeRuntime(store, provider: provider)
        runtime.isLowPowerMode = { true }
        let job = try await run(runtime, message: "m1")
        XCTAssertEqual(job.state, .completed)
        XCTAssertEqual(provider.prompts, [])
        XCTAssertEqual(try store.autoDraftCandidates(now: Date(), limit: 10), [MessageID("m1")])
    }
}
