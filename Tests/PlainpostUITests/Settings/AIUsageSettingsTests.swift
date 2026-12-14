import Foundation
import PlainpostAI
import PlainpostCore
import XCTest
@testable import PlainpostUI

/// Settings › AI › Usage: the presenter both apps share.
@MainActor
final class AIUsageSettingsTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private func record(
        _ feature: ModelFeature, provider: String = "anthropic", model: String = "claude-haiku-5-5", daysAgo: Double = 1,
        tokens: ModelTokenUsage? = ModelTokenUsage(inputTokens: 900, outputTokens: 100)
    ) -> ModelUsage {
        ModelUsage(at: now.addingTimeInterval(-daysAgo * 86_400), feature: feature, dataClass: .mailContent, priority: .interactive,
                   provider: provider, model: model, tokens: tokens, durationMilliseconds: 5, actor: .person,
                   runID: nil, accountID: nil, billing: .byok, outcome: .completed)
    }

    private func model(_ store: InMemoryModelUsageStore) -> AIUsageSettingsModel {
        AIUsageSettingsModel(store: store, now: { [now] in now })
    }

    func testNothingIsShownAsUsageBeforeTheRecordsAreRead() {
        let presentation = AIUsageSettingsModel(store: InMemoryModelUsageStore()).presentation
        XCTAssertEqual(presentation.linkValue, "")
    }

    func testAnEmptyStoreSaysSoPlainly() async {
        let model = model(InMemoryModelUsageStore())

        await model.refresh()

        XCTAssertTrue(model.presentation.isEmpty)
        XCTAssertEqual(model.presentation.linkValue, "None yet")
        XCTAssertEqual(model.presentation.metrics, [])
        XCTAssertEqual(model.presentation.tokenRows, [])
        XCTAssertEqual(AIUsagePresentation.noneValue, "None")
    }

    func testTheLast30DaysAreShownPerModelAndPerFeature() async {
        let store = InMemoryModelUsageStore()
        for usage in [
            record(.summary), record(.summary),
            record(.askMail, provider: "openrouter", model: "vendor/model", tokens: ModelTokenUsage(inputTokens: 2_000_000, outputTokens: 500_000)),
            record(.translate, provider: "foundation", model: "apple-foundation-system", tokens: nil),
            record(.summary, daysAgo: 45),
        ] { await store.append(usage) }
        let model = model(store)

        await model.refresh()

        let presentation = model.presentation
        XCTAssertEqual(presentation.linkValue, "4 requests")
        XCTAssertEqual(presentation.metrics.map(\.title), ["Requests", "Tokens", "Completed"])
        XCTAssertEqual(presentation.metrics.map(\.value), ["4", "2.5M", "100%"])
        XCTAssertEqual(presentation.metrics.map(\.detail), ["Under 1 a day", "≈834K a request", "All of them"])
        XCTAssertEqual(presentation.tokenRows.map(\.title), ["Sent", "Received"])
        XCTAssertEqual(presentation.tokenRows.map(\.value), ["2M", "500.2K"])
        XCTAssertEqual(presentation.chartMeasures, [.requests, .tokens])
        // The model is the row's name; who runs it, its requests and its share go under it, so a long name never squeezes the figure.
        XCTAssertEqual(presentation.modelRows.map(\.title), ["vendor/model", "claude-haiku-5-5", "apple-foundation-system"])
        XCTAssertEqual(presentation.modelRows.map(\.subtitle), [
            "OpenRouter · 1 request · 99%", "Anthropic · 2 requests · 1%", "Apple Intelligence · 1 request · 0%",
        ])
        XCTAssertEqual(presentation.modelRows.map(\.value), ["2.5M tokens", "2K tokens", "1 request"])
        XCTAssertEqual(presentation.featureRows.map(\.title), ["Ask Mail", "Summaries", "Translation"])
        XCTAssertEqual(presentation.featureRows.map(\.subtitle), ["1 request · 99%", "2 requests · 1%", "1 request · 0%"])
        XCTAssertEqual(presentation.featureRows.first?.share ?? 0, 2_500_000.0 / 2_502_000.0, accuracy: 0.0001)
    }

    func testClearingDeletesEveryRecordIncludingOldOnesAndShowsTheEmptyState() async {
        let store = InMemoryModelUsageStore()
        await store.append(record(.summary))
        await store.append(record(.summary, daysAgo: 60))
        let model = model(store)
        await model.refresh()
        XCTAssertFalse(model.presentation.isEmpty)

        await model.clear()

        let records = await store.records()
        XCTAssertEqual(records, [])
        XCTAssertTrue(model.presentation.isEmpty)
        XCTAssertFalse(model.isClearing)
    }

    func testFailedAndCachedCallsAreReportedWhenThereAreAny() {
        let usage = ModelUsage(at: now, feature: .summary, dataClass: .mailContent, priority: .interactive, provider: "openai", model: "m",
                               tokens: ModelTokenUsage(inputTokens: 10, outputTokens: 5, cacheReadTokens: 400, cacheWriteTokens: 0),
                               durationMilliseconds: 1, actor: .person, runID: nil, accountID: nil, billing: .byok, outcome: .failed)
        let presentation = AIUsagePresentation.make(summary: ModelUsageSummary.make(records: [usage], now: now))

        XCTAssertEqual(presentation.tokenRows.map(\.title), ["Sent", "Received", "Cached"])
        XCTAssertEqual(presentation.metrics.last?.value, "0%")
        XCTAssertEqual(presentation.metrics.last?.detail, "1 unfinished")
    }

    func testTheChartHasEveryDayAndItsHeadingIsTheAverageOrThePickedDay() {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "UTC")!
        let records = [record(.summary, daysAgo: 1), record(.summary, daysAgo: 1), record(.askMail, daysAgo: 3)]
        let presentation = AIUsagePresentation.make(summary: ModelUsageSummary.make(records: records, now: now, calendar: calendar))

        XCTAssertEqual(presentation.days.count, 31, "the day 30 days back reaches into, through today")
        XCTAssertEqual(presentation.days.map(\.requests).reduce(0, +), 3)
        XCTAssertEqual(presentation.days.filter { $0.requests > 0 }.map(\.requests), [1, 2])
        XCTAssertEqual(AIUsagePresentation.chartHeading(.requests, days: presentation.days, selected: nil, calendar: calendar).caption, "Daily average")
        XCTAssertEqual(AIUsagePresentation.chartHeading(.requests, days: presentation.days, selected: nil, calendar: calendar).value, "0 requests")
        let busy = now.addingTimeInterval(-86_400)
        XCTAssertEqual(AIUsagePresentation.chartHeading(.requests, days: presentation.days, selected: busy, calendar: calendar).value, "2 requests")
        XCTAssertEqual(AIUsagePresentation.chartHeading(.tokens, days: presentation.days, selected: busy, calendar: calendar).value, "2K tokens")
        XCTAssertEqual(AIUsagePresentation.chartAverage(.requests, days: presentation.days) ?? 0, 3.0 / 31.0, accuracy: 0.0001)
        XCTAssertNil(AIUsagePresentation.chartAverage(.requests, days: presentation.days.map { .init(day: $0.day, requests: 0, tokens: 0) }))
        // Dates a week apart, the one three days before the end left out so it isn't cut off.
        XCTAssertEqual(AIUsagePresentation.axisDays(presentation.days), [0, 7, 14, 21].map { presentation.days[$0].day })
    }

    func testOnlyRequestsAreChartedWhenNoProviderReportsTokens() {
        let presentation = AIUsagePresentation.make(summary: ModelUsageSummary.make(records: [record(.translate, tokens: nil)], now: now))

        XCTAssertEqual(presentation.chartMeasures, [.requests])
        XCTAssertEqual(presentation.metrics.map(\.title), ["Requests", "Completed"])
        XCTAssertEqual(presentation.featureRows.first?.value, "1 request")
        XCTAssertEqual(presentation.featureRows.first?.share, 1)
    }

    func testSharesAndPercentagesNeverOverstateOrHideAPart() {
        XCTAssertEqual(AIUsagePresentation.percent(0.996), "99%", "not 100% while a part is elsewhere")
        XCTAssertEqual(AIUsagePresentation.percent(0.004), "1%", "a little is not none")
        XCTAssertEqual(AIUsagePresentation.percent(0), "0%")
        XCTAssertEqual(AIUsagePresentation.percent(1), "100%")
        XCTAssertEqual(AIUsagePresentation.percent(1, of: 0), "–")
        XCTAssertEqual(AIUsagePresentation.perDay(21.8), "≈22 a day")
    }

    func testTokenCountsReadTheSameInEveryRegion() {
        XCTAssertEqual([0, 999, 1_000, 1_260, 99_960, 1_000_000, 3_400_000].map(AIUsagePresentation.compact),
                       ["0", "999", "1K", "1.3K", "100K", "1M", "3.4M"])
    }

    func testEveryFeatureHasATitleAndTheCopyKeepsRecordsOnTheDevice() {
        for feature in ModelFeature.allCases { XCTAssertFalse(AIUsagePresentation.featureTitle(feature).isEmpty, "\(feature)") }
        XCTAssertTrue(AIUsagePresentation.footer.hasPrefix("Usage is recorded on this device only and is never sent anywhere."))
        XCTAssertTrue(AIUsagePresentation.clearConfirmationMessage.contains("older than 30 days"))
    }
}
