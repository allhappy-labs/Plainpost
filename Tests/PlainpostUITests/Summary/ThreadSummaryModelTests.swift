import Foundation
import GRDB
import PlainpostCore
import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

/// The line under the subject: generated once per thread version, nothing with AI off.
@MainActor
final class ThreadSummaryModelTests: XCTestCase {
    private let account = AccountID("acc")

    private final class Calls: @unchecked Sendable {
        private let lock = NSLock()
        private var _count = 0
        private var _cancelled = 0
        var count: Int { lock.withLock { _count } }
        var cancelled: Int { lock.withLock { _cancelled } }
        func hit() { lock.withLock { _count += 1 } }
        func cancel() { lock.withLock { _cancelled += 1 } }

        final class Box: @unchecked Sendable {
            var value: String
            init(_ value: String) { self.value = value }
        }
    }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("summary-model")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccount("acc", displayName: "Me", email: "me@x.example")
        try insert("m1", in: store)
        return store
    }

    private func insert(_ id: String, in store: SQLiteMailStore) throws {
        try store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category)
                VALUES (?, 'acc', 't1', 'a@x.example', 'S', '', '', 'personal')
                """, arguments: [id])
        }
    }

    private func model(
        _ store: SQLiteMailStore, calls: Calls, enabled: @escaping () -> Bool = { true }, text: String = "Anna asks for the invoice."
    ) -> ThreadSummaryModel {
        ThreadSummaryModel(store: store, isEnabled: enabled) { _, _ in
            calls.hit()
            return (text: text, providerID: "fake", modelID: "fake-1")
        }
    }

    private func load(_ model: ThreadSummaryModel, latest: String = "m1") async {
        await model.load(accountID: account, threadKey: "t1", threadID: ThreadID("t1"), latestMessageID: MessageID(latest))
    }

    /// J/K past a conversation pays for nothing: the call waits, in the cancellable task.
    func testPassingAConversationMakesNoCall() async throws {
        let store = try makeStore()
        let calls = Calls()
        let summary = model(store, calls: calls)
        let passing = Task { await load(summary) }
        try await Task.sleep(for: .milliseconds(100))
        passing.cancel()
        await passing.value
        XCTAssertEqual(calls.count, 0)
    }

    /// Another translation language writes the summary again in it; going back reads nothing stale.
    func testAnotherTranslationLanguageWritesTheSummaryAgain() async throws {
        let store = try makeStore()
        let calls = Calls()
        let language = Calls.Box("en")
        let summary = ThreadSummaryModel(store: store, isEnabled: { true }, callDelay: .zero, languageID: { language.value }) { _, _ in
            calls.hit()
            return (text: "Summary in \(language.value)", providerID: "fake", modelID: "fake-1")
        }
        await load(summary)
        XCTAssertEqual(summary.line, .text("Summary in en"))
        await load(summary)
        XCTAssertEqual(calls.count, 1, "same language: read from the store")

        language.value = "uk"
        await load(summary)
        XCTAssertEqual(summary.line, .text("Summary in uk"))
        XCTAssertEqual(calls.count, 2)
    }

    func testCachedPerVersionAndNoCallWhenOff() async throws {
        let store = try makeStore()
        let calls = Calls()
        let first = model(store, calls: calls)
        await load(first)
        XCTAssertEqual(first.line, .text("Anna asks for the invoice."))
        XCTAssertEqual(calls.count, 1)

        // Reopened, and after a relaunch (a new model): no provider call.
        await load(first)
        let relaunched = model(store, calls: calls)
        await load(relaunched)
        XCTAssertEqual(relaunched.line, .text("Anna asks for the invoice."))
        XCTAssertEqual(calls.count, 1)

        // A new message makes exactly one.
        try insert("m2", in: store)
        await load(first, latest: "m2")
        await load(first, latest: "m2")
        XCTAssertEqual(calls.count, 2)

        // AI off: nothing shows and nothing is asked, even with a new version.
        try insert("m3", in: store)
        let off = model(store, calls: calls, enabled: { false })
        await load(off, latest: "m3")
        XCTAssertNil(off.line)
        XCTAssertEqual(calls.count, 2)
    }

    func testModelOutputIsKeptAsReturned() async throws {
        let store = try makeStore()
        let text = "  Summary: two\nlines, as the model wrote them. "
        let model = model(store, calls: Calls(), text: text)
        await load(model)
        XCTAssertEqual(model.line, .text(text))
        let version = ThreadSummaryModel.storedVersion(
            messages: try store.threadVersion(accountID: account, threadKey: "t1"), languageID: TranslationLanguageOption.saved().id
        )
        XCTAssertEqual(try store.threadSummary(accountID: account, threadKey: "t1", version: version), text)
    }

    func testEmptyResultShowsNothingAndIsNotKept() async throws {
        let store = try makeStore()
        let calls = Calls()
        let model = model(store, calls: calls, text: " \n")
        await load(model)
        XCTAssertNil(model.line)
        await load(model)
        XCTAssertEqual(calls.count, 2, "nothing cached: the next open asks again")
    }

    func testFailureHidesLineWithoutRetryLoop() async throws {
        let store = try makeStore()
        let calls = Calls()
        struct Failed: Error {}
        let model = ThreadSummaryModel(store: store, isEnabled: { true }) { _, _ in
            calls.hit()
            throw Failed()
        }
        await load(model)
        XCTAssertNil(model.line)
        XCTAssertEqual(calls.count, 1, "one try")
        await load(model)
        XCTAssertEqual(calls.count, 2, "the next open tries once more")
    }

    func testSettingOffHidesLine() async throws {
        let store = try makeStore()
        var enabled = true
        let model = model(store, calls: Calls(), enabled: { enabled })
        await load(model)
        XCTAssertNotNil(model.line)
        enabled = false
        await load(model)
        XCTAssertNil(model.line)
    }

    func testNavigatingAwayCancels() async throws {
        let store = try makeStore()
        let calls = Calls()
        let model = ThreadSummaryModel(store: store, isEnabled: { true }) { _, _ in
            calls.hit()
            do {
                try await Task.sleep(for: .seconds(30))
            } catch {
                calls.cancel()
                throw error
            }
            return (text: "Too late", providerID: "fake", modelID: "fake-1")
        }
        let task = Task { await self.load(model) }
        for _ in 0..<400 where calls.count == 0 { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertEqual(model.line, .loading)
        task.cancel()
        _ = await task.value
        XCTAssertEqual(calls.cancelled, 1)
        XCTAssertNotEqual(model.line, .text("Too late"))
        XCTAssertNil(model.line, "no shimmer left behind")
    }

    /// Ask about one conversation, move on: the first answer mustn't show on the second.
    func testALateAnswerDoesNotShowOnTheNextConversation() async throws {
        let store = try makeStore()
        try await store.databasePool.write { database in
            try database.executeAppMail(sql: """
                INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, body_text, smart_category)
                VALUES ('other', 'acc', 't2', 'a@x.example', 'S', '', '', 'personal')
                """)
        }
        let model = ThreadSummaryModel(store: store, isEnabled: { true }) { threadID, _ in
            if threadID?.rawValue == "t1" {
                try? await Task.sleep(for: .milliseconds(300))   // doesn't stop for cancellation
                return (text: "About t1", providerID: "fake", modelID: "fake-1")
            }
            return (text: "About t2", providerID: "fake", modelID: "fake-1")
        }
        let slow = Task { await self.load(model) }
        try await Task.sleep(for: .milliseconds(50))
        await model.load(accountID: account, threadKey: "t2", threadID: ThreadID("t2"), latestMessageID: MessageID("other"))
        await slow.value
        XCTAssertEqual(model.line, .text("About t2"))
    }

    /// B never shows A's line, not even while B's own is read.
    func testSwitchingClearsTheOldLineAtOnce() async throws {
        let store = try makeStore()
        let model = model(store, calls: Calls())
        await load(model)
        XCTAssertNotNil(model.line)
        let task = Task { await model.load(accountID: self.account, threadKey: "other", threadID: nil, latestMessageID: MessageID("m1")) }
        await Task.yield()
        XCTAssertNotEqual(model.line, .text("Anna asks for the invoice."))
        _ = await task.value
    }

    func testNoSummaryInTrashOrSpam() async throws {
        let store = try makeStore()
        try await store.databasePool.write { try $0.execute(sql: "UPDATE messages SET mailbox_path = 'Trash' WHERE id = 'm1'") }
        let calls = Calls()
        let model = model(store, calls: calls)
        await load(model)
        XCTAssertNil(model.line)
        XCTAssertEqual(calls.count, 0)
    }

    func testTheSummaryDoesNotReadTheWholeMailbox() throws {
        var url = URL(fileURLWithPath: #filePath)
        while url.lastPathComponent != "Tests" { url.deleteLastPathComponent() }
        let source = try String(contentsOf: url.deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostTemporalAdapters.swift"), encoding: .utf8)
        let start = try XCTUnwrap(source.range(of: "messageID: MessageID, style: SummaryStyle?, language: TranslationLanguageOption"))
        let end = try XCTUnwrap(source.range(of: "func draftReply(messageID", range: start.upperBound..<source.endIndex))
        XCTAssertFalse(source[start.upperBound..<end.lowerBound].contains("store.messages"))
    }

    func testSettingFooterNamesTheProvider() {
        XCTAssertEqual(ThreadSummarySetting.footer(providerID: "foundation", modelID: "", device: "Mac"), "Written on this Mac. Your mail doesn't leave it.")
        XCTAssertEqual(ThreadSummarySetting.footer(providerID: "foundation", modelID: "", device: "iPhone"),
                       "Written on this iPhone. Your mail doesn't leave it.")
        XCTAssertEqual(ThreadSummarySetting.footer(providerID: "anthropic", modelID: "claude-opus-5-5"),
                       "Each conversation you open is sent to Anthropic (claude-opus-5-5) for its summary.")
        XCTAssertEqual(
            ThreadSummarySetting.footer(providerID: "openrouter", modelID: "x/y"),
            "Each conversation you open is sent to OpenRouter (x/y) for its summary."
        )
    }

    func testSettingDefaultsOn() {
        let defaults = UserDefaults(suiteName: "summary-\(UUID().uuidString)")!
        XCTAssertTrue(ThreadSummarySetting.isOn(defaults))
        defaults.set(false, forKey: ThreadSummarySetting.key)
        XCTAssertFalse(ThreadSummarySetting.isOn(defaults))
    }
}
