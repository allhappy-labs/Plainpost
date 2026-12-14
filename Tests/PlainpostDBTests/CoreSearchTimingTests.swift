import Foundation
import GRDB
import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
import XCTest

/// Search timing through the core (phase 5 plan, G2; P5-S2b), on whatever platform runs it: the iOS simulator
/// D17101C9 for G2, interleaved with the pinned baseline build's `SwiftSearchTimingBaselineTests` (decision 17). The
/// dataset and workloads are the benchmark's (`MailSearchBenchmarkDataset`): 30 iterations after 3 warm-ups, p50 and
/// p95 of the warm calls, the cold first page apart. The mail is in a test store's core file and every search is a
/// `CoreMailSearchService` submit on its reader core, as the apps search. The reader core opens before the clock
/// starts (the apps hold theirs open); its open is reported on its own.
///
/// Opt-in, so suite runs (and G7's suite times) don't pay for it:
///   macOS:  PLAINPOST_SEARCH_TIMING=1 swift test --filter CoreSearchTimingTests
///   iOS:    TEST_RUNNER_PLAINPOST_SEARCH_TIMING=1 … -only-testing:PlainpostDBTests/CoreSearchTimingTests
/// It prints one `CORE_SEARCH_TIMING {json}` line per workload, the baseline's `SWIFT_SEARCH_TIMING` shape, and one
/// `CORE_FIELD_GRAMMAR_TIMING {json}` line per query for the search field's synchronous grammar.
final class CoreSearchTimingTests: XCTestCase {
    private static let messageCount = 10_000
    private static let iterations = 30
    private static let warmups = 3

    private static var optedIn: Bool {
        ProcessInfo.processInfo.environment["PLAINPOST_SEARCH_TIMING"] == "1"
            || ProcessInfo.processInfo.environment["TEST_RUNNER_PLAINPOST_SEARCH_TIMING"] == "1"
    }

    private static var platform: String {
        #if os(iOS)
        "ios"
        #else
        "macos"
        #endif
    }

    private var directory: URL!

    override func tearDownWithError() throws {
        if let directory { try? FileManager.default.removeItem(at: directory) }
    }

    /// A test store whose core file holds the benchmark's dataset, loaded over a plain connection to the file.
    private func seededStore(messages: Int) throws -> SQLiteMailStore {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("core-search-timing-\(UUID().uuidString.lowercased())", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let path = directory.appendingPathComponent("synthetic.sqlite").path
        let store = try SQLiteMailStore(path: path)
        try store.migrate()
        let dataset = MailSearchBenchmarkDataset(messageCount: messages)
        let file = try DatabaseQueue(path: TestCoreStore.path(forDatabaseAt: path))
        try file.write { try $0.execute(sql: dataset.coreFileSQL) }
        let counts = try file.read { try Row.fetchOne($0, sql: MailSearchBenchmarkDataset.checkSQL) }
        XCTAssertEqual(counts?["messages"], messages)
        XCTAssertEqual(counts?["fts_rows"], messages)
        try file.close()
        return store
    }

    private static func report(_ prefix: String, _ fields: [String: Any]) {
        let data = try! JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys])
        print(prefix + " " + String(decoding: data, as: UTF8.self))
    }

    private static func percentile(_ samples: [Double], _ p: Double) -> Double {
        let sorted = samples.sorted()
        return sorted[min(sorted.count - 1, max(0, Int((Double(sorted.count) * p).rounded(.up)) - 1))]
    }

    private static func milliseconds(since start: UInt64) -> Double {
        Double(DispatchTime.now().uptimeNanoseconds - start) / 1_000_000
    }

    func testCoreSearchTimingOver10kSyntheticMessages() async throws {
        guard Self.optedIn else {
            throw XCTSkip("Opt-in: set PLAINPOST_SEARCH_TIMING=1 (TEST_RUNNER_ prefix for the iOS simulator)")
        }
        let store = try seededStore(messages: Self.messageCount)
        let anchor = MailSearchBenchmarkDataset.fixedAnchor
        let service = CoreMailSearchService(store: store, now: { anchor }, timeZone: { TimeZone(identifier: "UTC")! })
        let openStart = DispatchTime.now().uptimeNanoseconds
        _ = try store.coreReads()
        let openMilliseconds = Self.milliseconds(since: openStart)

        func report(_ workload: String, _ samples: [Double]) {
            Self.report("CORE_SEARCH_TIMING", [
                "platform": Self.platform, "messages": Self.messageCount, "workload": workload,
                "p50Ms": Self.percentile(samples, 0.50), "p95Ms": Self.percentile(samples, 0.95), "samplesMs": samples,
            ])
        }
        func measure(_ operation: () async throws -> Void) async throws -> [Double] {
            for _ in 0 ..< Self.warmups { try await operation() }
            var samples: [Double] = []
            for _ in 0 ..< Self.iterations {
                let start = DispatchTime.now().uptimeNanoseconds
                try await operation()
                samples.append(Self.milliseconds(since: start))
            }
            return samples
        }

        report("reader_open", [openMilliseconds])
        let coldStart = DispatchTime.now().uptimeNanoseconds
        let cold = try await service.search(.init(query: "project", mode: .messages, limit: 50))
        report("cold_first_page", [Self.milliseconds(since: coldStart)])
        XCTAssertEqual(cold.hits.count, 50)

        for workload in MailSearchBenchmarkDataset.workloads {
            let request = MailSearchRequest(
                query: workload.query, mode: workload.conversations ? .conversations : .messages, limit: 50
            )
            report(workload.name, try await measure { _ = try await service.search(request) })
        }
        report("paged_message", try await measure {
            let first = try await service.search(.init(query: "project", mode: .messages, limit: 25))
            if let cursor = first.nextCursor {
                _ = try await service.search(.init(query: "project", mode: .messages, limit: 25, cursor: cursor))
            }
        })
    }

    /// The search field's synchronous grammar (P5-S2a made it a `ParseSearchQuery` call on the main thread): the
    /// suggestion context at the caret and the chips' tokens, per typical query, as the view model asks them while
    /// the user types. Its p95 decides whether the call has to leave the main thread (P5-S2b: over 2 ms).
    func testFieldGrammarTimingForTypicalQueries() throws {
        guard Self.optedIn else {
            throw XCTSkip("Opt-in: set PLAINPOST_SEARCH_TIMING=1 (TEST_RUNNER_ prefix for the iOS simulator)")
        }
        let store = try seededStore(messages: 1)
        let service = CoreMailSearchService(store: store)
        _ = try store.coreReads()
        let queries = [
            "p", "project", "from:ali", "from:alice project", "is:unread in:inbox",
            "\"quarterly project\" has:attachment", "subject:(budget OR forecast) -from:newsletter before:2026-11-01",
            "from:\"Alex Rivera\" to:max cc:finance filename:forecast after:2026-01-01 is:flagged",
        ]
        var all: [Double] = []
        for query in queries {
            let caret = MailSearchTextRange(location: query.utf16.count, length: 0)
            for _ in 0 ..< 20 {
                _ = service.suggestionContext(in: query, selection: caret)
                _ = service.presentationTokens(in: query)
            }
            var context: [Double] = []
            var tokens: [Double] = []
            for _ in 0 ..< 200 {
                var start = DispatchTime.now().uptimeNanoseconds
                _ = service.suggestionContext(in: query, selection: caret)
                context.append(Self.milliseconds(since: start))
                start = DispatchTime.now().uptimeNanoseconds
                _ = service.presentationTokens(in: query)
                tokens.append(Self.milliseconds(since: start))
            }
            all += context + tokens
            Self.report("CORE_FIELD_GRAMMAR_TIMING", [
                "platform": Self.platform, "query": query,
                "contextP50Ms": Self.percentile(context, 0.50), "contextP95Ms": Self.percentile(context, 0.95),
                "tokensP50Ms": Self.percentile(tokens, 0.50), "tokensP95Ms": Self.percentile(tokens, 0.95),
            ])
        }
        Self.report("CORE_FIELD_GRAMMAR_TIMING", [
            "platform": Self.platform, "query": "(all)", "p50Ms": Self.percentile(all, 0.50),
            "p95Ms": Self.percentile(all, 0.95), "p99Ms": Self.percentile(all, 0.99),
        ])
    }
}
