import Foundation
@testable import PlainpostAI
import PlainpostCore
import XCTest

/// What the usage records of the last 30 days add up to, and the stores' clear.
final class ModelUsageSummaryTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let day: TimeInterval = 86_400

    private func record(
        daysAgo: Double = 1, _ feature: ModelFeature = .summary, provider: String = "anthropic", model: String = "m1",
        tokens: ModelTokenUsage? = ModelTokenUsage(inputTokens: 100, outputTokens: 10), outcome: ModelCallOutcome = .completed
    ) -> ModelUsage {
        ModelUsage(at: now.addingTimeInterval(-daysAgo * day), feature: feature, dataClass: .mailContent, priority: .interactive,
                   provider: provider, model: model, tokens: tokens, durationMilliseconds: 5, actor: .person,
                   runID: nil, accountID: nil, billing: .byok, outcome: outcome)
    }

    func testOnlyTheLast30DaysCount() {
        let summary = ModelUsageSummary.make(records: [
            record(daysAgo: 0.5), record(daysAgo: 29.9), record(daysAgo: 30.1), record(daysAgo: 90),
            ModelUsage(at: now.addingTimeInterval(60), feature: .summary, dataClass: .none, priority: .direct, provider: "p", model: "m",
                       tokens: nil, durationMilliseconds: 0, actor: .person, runID: nil, accountID: nil, billing: .byok, outcome: .completed),
        ], now: now)

        XCTAssertEqual(summary.totals.calls, 2, "a record from the future isn't counted either")
    }

    func testTotalsAddTheReportedTokensAndCountUnfinishedCalls() {
        let summary = ModelUsageSummary.make(records: [
            record(tokens: ModelTokenUsage(inputTokens: 100, outputTokens: 10, cacheReadTokens: 50, cacheWriteTokens: 5)),
            record(tokens: nil),
            record(tokens: ModelTokenUsage(inputTokens: 1, outputTokens: 2), outcome: .failed),
        ], now: now)

        XCTAssertEqual(summary.totals.calls, 3)
        XCTAssertEqual(summary.totals.reportedCalls, 2)
        XCTAssertEqual(summary.totals.unfinishedCalls, 1)
        XCTAssertEqual(summary.totals.inputTokens, 101)
        XCTAssertEqual(summary.totals.outputTokens, 12)
        XCTAssertEqual(summary.totals.cacheReadTokens, 50)
        XCTAssertEqual(summary.totals.cacheWriteTokens, 5)
        XCTAssertEqual(summary.totals.tokens, 168)
    }

    func testRowsGroupByProviderAndModelAndByFeatureBusiestFirst() {
        let summary = ModelUsageSummary.make(records: [
            record(.summary, provider: "anthropic", model: "a"),
            record(.summary, provider: "anthropic", model: "a"),
            record(.askMail, provider: "openai", model: "b", tokens: ModelTokenUsage(inputTokens: 1_000, outputTokens: 0)),
            record(.translate, provider: "foundation", model: "apple", tokens: nil),
            record(.askMail, provider: "anthropic", model: "b"),
        ], now: now)

        XCTAssertEqual(summary.byModel.map { "\($0.provider)/\($0.model)" }, ["openai/b", "anthropic/a", "anthropic/b", "foundation/apple"])
        XCTAssertEqual(summary.byModel.map(\.totals.calls), [1, 2, 1, 1])
        XCTAssertEqual(summary.byFeature.map(\.feature), [.askMail, .summary, .translate])
        XCTAssertEqual(summary.byFeature.first?.totals.calls, 2)
    }

    func testAnEmptyPeriodIsEmpty() {
        XCTAssertTrue(ModelUsageSummary.make(records: [], now: now).isEmpty)
        XCTAssertTrue(ModelUsageSummary.make(records: [record(daysAgo: 45)], now: now).isEmpty)
    }

    func testTheMemoryStoreForgetsEveryRecord() async {
        let store = InMemoryModelUsageStore()
        await store.append(record())

        await store.removeAll()

        let records = await store.records()
        XCTAssertEqual(records, [])
    }

    func testTheFileStoreForgetsEveryRecordAndKeepsWorking() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("usage-clear-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = FileModelUsageStore(fileURL: directory.appendingPathComponent("usage.jsonl"), limit: 2)
        await store.append(record())
        await store.append(record())

        await store.removeAll()
        let afterClear = await store.records()
        await store.append(record(.translate))
        let afterAppend = await store.records()
        let reread = await FileModelUsageStore(fileURL: store.fileURL, limit: 2).records()

        XCTAssertEqual(afterClear, [])
        XCTAssertEqual(afterAppend.map(\.feature), [.translate])
        XCTAssertEqual(reread.map(\.feature), [.translate])
    }

    func testEveryDayOfThePeriodIsListedOldestFirstWithItsOwnTotals() {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "UTC")!
        let summary = ModelUsageSummary.make(records: [record(daysAgo: 0.1), record(daysAgo: 2), record(daysAgo: 2), record(daysAgo: 40)],
                                             now: now, calendar: calendar)

        XCTAssertEqual(summary.byDay.count, 31)
        XCTAssertEqual(summary.byDay.first?.day, calendar.startOfDay(for: now.addingTimeInterval(-30 * day)))
        XCTAssertEqual(summary.byDay.last?.day, calendar.startOfDay(for: now))
        XCTAssertEqual(summary.byDay.map(\.totals.calls).reduce(0, +), summary.totals.calls)
        XCTAssertEqual(summary.byDay.first { $0.day == calendar.startOfDay(for: now.addingTimeInterval(-2 * day)) }?.totals.calls, 2)
        XCTAssertEqual(zip(summary.byDay, summary.byDay.dropFirst()).allSatisfy { $0.day < $1.day }, true)
    }
}
