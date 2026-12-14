import Foundation
import PlainpostCoreTestSupport
import PlainpostTestSupport
import XCTest
@testable import PlainpostAI
@testable import PlainpostCore
@testable import PlainpostDB

/// The AI services that walk the mailbox read it a page at a time, never every body in one core reply: on a large
/// mailbox that reply is over the core's bound (core-api-v1 reply_too_large, 256 MiB), and an iPhone's core once
/// aborted copying a 501 MB one. Each test fails if the service reads `messages` (every body) in one `MessagesQuery`
/// or reads bodies in a batch over `CoreReadClient.bodyRowIDsPerRequest`. Shared code: one test for both apps.
final class BoundedMailboxReadsTests: XCTestCase {
    private static let account = Account(
        id: AccountID("acc_bounded_reads"), displayName: "Bounded", email: EmailAddress("bounded@example.com"),
        imapHost: "imap.example.com", smtpHost: "smtp.example.com"
    )
    private static let count = 230 // over one page (MessagePaging.pageSize) and one body batch

    private var databaseURL: URL!

    override func setUp() {
        databaseURL = SQLiteTestFiles.databaseURL("bounded-mailbox-reads")
    }

    override func tearDown() {
        FileManager.default.removeSQLiteDatabase(at: databaseURL)
    }

    private func seededStore() throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheAccounts([Self.account])
        for index in 0 ..< Self.count {
            let id = String(format: "msg_bounded_%04d", index)
            try store.cacheThread(MailThread(
                id: ThreadID("thr_\(id)"), accountID: Self.account.id, subjectNormalized: "message \(index)",
                participantEmails: [EmailAddress("sender@example.com")]
            ))
            try store.cacheMessage(MessageSummary(
                id: MessageID(id), threadID: ThreadID("thr_\(id)"), from: EmailAddress("sender@example.com"),
                subject: "Message \(index) quote", preview: "Preview \(index)",
                body: "The quote for job \(index) is \(index * 10) euros.", smartCategory: .unknown,
                sentAt: Date(timeIntervalSince1970: 1_700_000_000 + Double(index))
            ))
        }
        return store
    }

    private func assertBounded(_ recorder: CoreRequestRecorder, _ what: String, file: StaticString = #filePath, line: UInt = #line) {
        XCTAssertEqual(recorder.bodyQueries, [], "\(what) read every body in one reply", file: file, line: line)
        XCTAssertTrue(recorder.batchSizes.allSatisfy { $0 <= CoreReadClient.bodyRowIDsPerRequest },
                      "\(what): \(recorder.batchSizes)", file: file, line: line)
    }

    func testRecategorizationReadsTheMailboxInPages() async throws {
        let store = try seededStore()
        let recorder = try CoreRequestRecorder.install(on: store)
        defer { recorder.uninstall() }

        let result = try await SmartInboxRecategorizationService(provider: DeterministicAIProvider(), store: store)
            .recategorizeMessages()

        XCTAssertEqual(result.categorizedMessageCount, Self.count)
        assertBounded(recorder, "recategorizeMessages")
        XCTAssertEqual(recorder.batchSizes.reduce(0, +), Self.count, "every message read whole once")
    }

    func testEmbeddingRebuildReadsTheMailboxInPages() async throws {
        let store = try seededStore()
        let recorder = try CoreRequestRecorder.install(on: store)
        defer { recorder.uninstall() }

        let indexed = try await DurableMailEmbeddingIndexer(provider: DeterministicAIProvider(), store: store).rebuild()

        XCTAssertEqual(indexed, Self.count)
        assertBounded(recorder, "DurableMailEmbeddingIndexer.rebuild")
        // Each stored chunk carries its message's body: the pages were read whole.
        let provider = DeterministicAIProvider()
        let modelID = try await provider.embed(AIEmbeddingRequest(text: "x")).modelID
        let chunks = try store.storedMailEmbeddingChunks(providerID: provider.id, modelID: modelID)
        XCTAssertEqual(Set(chunks.map(\.messageID)).count, Self.count)
        XCTAssertTrue(chunks.allSatisfy { $0.text.contains("euros") }, "the chunks lost the bodies")
    }

    func testMailboxQuestionReadsNoWholeMailbox() async throws {
        let store = try seededStore()
        _ = try await DurableMailEmbeddingIndexer(provider: DeterministicAIProvider(), store: store).rebuild()
        let recorder = try CoreRequestRecorder.install(on: store)
        defer { recorder.uninstall() }

        _ = try await LocalMailQuestionAnsweringService(provider: DeterministicAIProvider(), store: store).answer(
            AskMailboxQuestionInput(question: "What was the quote for job 12?", activeConversationKey: "thr_msg_bounded_0012"),
            actor: PlainpostFixtures.guiUser
        )

        assertBounded(recorder, "LocalMailQuestionAnsweringService.answer")
    }

    /// Issue 91: Ask Mail's list shows rows (sender, subject, preview), so its reads carry no body.
    func testAskMailListReadsRowsWithoutBodies() async throws {
        let store = try seededStore()
        let recorder = try CoreRequestRecorder.install(on: store)
        defer { recorder.uninstall() }

        let result = try await AskMailAnswerService(provider: DeterministicAIProvider(), store: store).answer(
            AskMailboxQuestionInput(question: "Group my unread emails"), actor: PlainpostFixtures.guiUser
        )

        let rows = try XCTUnwrap(result.askMailAnswer).blocks.compactMap { block -> [AskMailMessageRow]? in
            guard case .messages(let list) = block else { return nil }
            return list.sections.flatMap(\.rows)
        }.flatMap { $0 }
        XCTAssertFalse(rows.isEmpty)
        XCTAssertTrue(rows.allSatisfy { $0.snippet.hasPrefix("Preview ") }, "the rows keep their previews")
        XCTAssertTrue(recorder.lines.contains { $0.hasPrefix("MessagesQuery knowledge") }, "\(recorder.lines)")
        XCTAssertEqual(recorder.bodyQueries, [], "the list read bodies")
        XCTAssertEqual(recorder.batchSizes, [], "the list read bodies by id")
    }

    func testIndexRebuildAndServiceLookupsReadNoWholeMailbox() async throws {
        let store = try seededStore()
        let recorder = try CoreRequestRecorder.install(on: store)
        defer { recorder.uninstall() }

        let snapshot = try await LocalAIIndexService(provider: DeterministicAIProvider(), store: store)
            .rebuild(accountID: nil, actor: PlainpostFixtures.guiUser)
        XCTAssertEqual(snapshot.indexedMessageCount, Self.count)
        assertBounded(recorder, "LocalAIIndexService.rebuild")
        XCTAssertEqual(recorder.batchSizes, [], "the index reads subjects and previews: no body")

        // LocalAIService without selected messages looks its message up by id.
        recorder.reset()
        let summary = try await LocalAIService(provider: DeterministicAIProvider(), store: store).summarizeMessage(
            SummarizeMessageInput(messageID: MessageID("msg_bounded_0007"), style: .short), actor: PlainpostFixtures.guiUser
        )
        XCTAssertEqual(summary.messageID, MessageID("msg_bounded_0007"))
        assertBounded(recorder, "LocalAIService.summarizeMessage")
        XCTAssertEqual(recorder.batchSizes, [1])
    }
}
