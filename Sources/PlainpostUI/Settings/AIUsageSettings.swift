import Charts
import Combine
import Foundation
import PlainpostAI
import PlainpostCore
import SwiftUI

/// What Settings › AI › Usage says about the model usage records kept on this device, as plain
/// strings and numbers, so the Mac and the iPhone show the same words, figures and chart.
struct AIUsagePresentation: Equatable {
    struct Row: Equatable, Identifiable {
        let id: String
        let title: String
        let value: String
    }

    /// One figure of the period's headline: "Requests · 676 · ≈22 a day".
    struct Metric: Equatable, Identifiable {
        let id: String
        let title: String
        let value: String
        let detail: String
    }

    /// A feature's or a model's part of the period: its name, what it used, and its share of the whole
    /// (of the tokens where the providers report them, else of the requests), 0…1, for its bar.
    struct ShareRow: Equatable, Identifiable {
        let id: String
        let title: String
        let subtitle: String
        let value: String
        let share: Double
    }

    /// One bar of the activity chart.
    struct Day: Equatable, Identifiable {
        let day: Date
        let requests: Int
        let tokens: Int
        var id: Date { day }

        func value(_ measure: ChartMeasure) -> Int { measure == .requests ? requests : tokens }
    }

    /// What the activity chart counts.
    enum ChartMeasure: String, CaseIterable, Identifiable {
        case requests, tokens
        var id: String { rawValue }
        var title: String { self == .requests ? "Requests" : "Tokens" }
    }

    let isEmpty: Bool
    /// The AI page's row for the usage page: "None yet", or "42 requests".
    let linkValue: String
    /// The period at a glance: requests, tokens (where reported) and how many completed.
    let metrics: [Metric]
    /// Sent, received and cached tokens, under the chart.
    let tokenRows: [Row]
    /// Every day of the period, oldest first.
    let days: [Day]
    /// What the chart can count: requests, and tokens when a provider reported some.
    let chartMeasures: [ChartMeasure]
    let modelRows: [ShareRow]
    let featureRows: [ShareRow]

    static let title = "Usage"
    static let periodTitle = "Last 30 days"
    static let noneValue = "None"
    static let footer = "Usage is recorded on this device only and is never sent anywhere. Records hold counts, token numbers and timing, not your mail or what you asked."
    static let clearTitle = "Clear Usage Records…"
    static let clearConfirmationTitle = "Clear usage records?"
    static let clearConfirmationButton = "Clear Usage Records"
    static let clearConfirmationMessage = "Every usage record on this device is deleted, including the ones older than 30 days. This can’t be undone."

    static let loading = make(summary: ModelUsageSummary(), isLoaded: false)

    static func make(summary: ModelUsageSummary, isLoaded: Bool = true) -> AIUsagePresentation {
        let totals = summary.totals
        let dayCount = max(summary.byDay.count, 1)
        var metrics = [Metric(id: "requests", title: "Requests", value: totals.calls.formatted(),
                              detail: perDay(Double(totals.calls) / Double(dayCount)))]
        var tokenRows: [Row] = []
        if totals.reportedCalls > 0 {
            metrics.append(Metric(id: "tokens", title: "Tokens", value: compact(totals.tokens),
                                  detail: "≈\(compact(totals.tokens / totals.reportedCalls)) a request"))
            tokenRows.append(Row(id: "input", title: "Sent", value: compact(totals.inputTokens)))
            tokenRows.append(Row(id: "output", title: "Received", value: compact(totals.outputTokens)))
            if totals.cacheReadTokens + totals.cacheWriteTokens > 0 {
                tokenRows.append(Row(id: "cached", title: "Cached", value: compact(totals.cacheReadTokens + totals.cacheWriteTokens)))
            }
        }
        metrics.append(Metric(
            id: "completed", title: "Completed", value: percent(totals.calls - totals.unfinishedCalls, of: totals.calls),
            detail: totals.unfinishedCalls == 0 ? "All of them" : "\(totals.unfinishedCalls.formatted()) unfinished"
        ))
        let byTokens = totals.tokens > 0
        func share(_ part: ModelUsageSummary.Totals) -> Double {
            byTokens ? Double(part.tokens) / Double(totals.tokens) : Double(part.calls) / Double(max(totals.calls, 1))
        }
        func shareText(_ part: ModelUsageSummary.Totals) -> String {
            byTokens || totals.calls > 0 ? " · " + percent(share(part)) : ""
        }
        return AIUsagePresentation(
            isEmpty: summary.isEmpty,
            linkValue: !isLoaded || summary.isEmpty ? (isLoaded ? "None yet" : "") : count(totals.calls, "request"),
            metrics: summary.isEmpty ? [] : metrics,
            tokenRows: summary.isEmpty ? [] : tokenRows,
            days: summary.byDay.map { Day(day: $0.day, requests: $0.totals.calls, tokens: $0.totals.tokens) },
            chartMeasures: totals.reportedCalls > 0 ? [.requests, .tokens] : [.requests],
            modelRows: summary.byModel.map {
                ShareRow(id: "\($0.provider)|\($0.model)", title: $0.model,
                         subtitle: providerTitle($0.provider) + " · " + count($0.totals.calls, "request") + shareText($0.totals),
                         value: tokensValue($0.totals), share: share($0.totals))
            },
            featureRows: summary.byFeature.map {
                ShareRow(id: $0.feature.rawValue, title: featureTitle($0.feature),
                         subtitle: count($0.totals.calls, "request") + shareText($0.totals),
                         value: tokensValue($0.totals), share: share($0.totals))
            }
        )
    }

    /// The chart's caption and figure: the daily average, or the day under the pointer.
    static func chartHeading(_ measure: ChartMeasure, days: [Day], selected: Date?, calendar: Calendar = .current) -> (caption: String, value: String) {
        if let selected, let day = days.first(where: { calendar.isDate($0.day, inSameDayAs: selected) }) {
            return (day.day.formatted(.dateTime.weekday(.abbreviated).month(.abbreviated).day()), measureValue(day.value(measure), measure))
        }
        let total = days.reduce(0) { $0 + $1.value(measure) }
        return ("Daily average", measureValue(Int((Double(total) / Double(max(days.count, 1))).rounded()), measure))
    }

    /// The days the chart's dates sit under: a week apart from the first, none so close to the
    /// end that its date would run past the plot (an iPhone's last label was cut to "No…").
    static func axisDays(_ days: [Day], every step: Int = 7, clearOfEnd: Int = 5) -> [Date] {
        guard !days.isEmpty else { return [] }
        return stride(from: 0, to: days.count, by: step)
            .filter { $0 == 0 || days.count - 1 - $0 >= clearOfEnd }
            .map { days[$0].day }
    }

    /// The chart's average line, or nil when there's nothing to average.
    static func chartAverage(_ measure: ChartMeasure, days: [Day]) -> Double? {
        let total = days.reduce(0) { $0 + $1.value(measure) }
        return total == 0 ? nil : Double(total) / Double(max(days.count, 1))
    }

    static func measureValue(_ value: Int, _ measure: ChartMeasure) -> String {
        measure == .requests ? count(value, "request") : "\(compact(value)) tokens"
    }

    /// A row's trailing figure: its tokens where reported, else its requests.
    static func tokensValue(_ totals: ModelUsageSummary.Totals) -> String {
        totals.reportedCalls > 0 ? "\(compact(totals.tokens)) tokens" : count(totals.calls, "request")
    }

    static func perDay(_ average: Double) -> String {
        if average == 0 { return "None a day" }
        return average < 1 ? "Under 1 a day" : "≈\(Int(average.rounded()).formatted()) a day"
    }

    /// 0–100 %, whole numbers; never "100 %" while something is missing, never "0 %" for a little.
    static func percent(_ part: Int, of whole: Int) -> String {
        guard whole > 0 else { return "–" }
        return percent(Double(part) / Double(whole))
    }

    static func percent(_ fraction: Double) -> String {
        let value = fraction * 100
        let whole = value >= 99 && value < 100 ? 99 : value > 0 && value < 1 ? 1 : Int(value.rounded())
        return "\(whole)%"
    }

    static func count(_ number: Int, _ noun: String) -> String {
        "\(number.formatted()) \(noun)\(number == 1 ? "" : "s")"
    }

    /// 950, 1.2K, 3.4M: the same everywhere, whatever the region.
    static func compact(_ tokens: Int) -> String {
        func short(_ value: Double, _ unit: String) -> String {
            let text = String(format: "%.1f", value)
            return (text.hasSuffix(".0") ? String(text.dropLast(2)) : text) + unit
        }
        switch tokens {
        case ..<1_000: return "\(tokens)"
        case ..<1_000_000: return short(Double(tokens) / 1_000, "K")
        default: return short(Double(tokens) / 1_000_000, "M")
        }
    }

    static func featureTitle(_ feature: ModelFeature) -> String {
        switch feature {
        case .askMail: "Ask Mail"
        case .smartInbox: "Smart Inbox"
        case .summary: "Summaries"
        case .translate: "Translation"
        case .autoDraft: "Auto Drafts"
        case .writingStyle: "Writing Style"
        case .embed: "Search Index"
        case .draftReply: "Reply Drafts"
        case .writingHelp: "Writing Help"
        case .connectionCheck: "Connection Checks"
        case .generate, .structured: "Other"
        }
    }

    static func providerTitle(_ providerID: String) -> String {
        if let vendor = RemoteAIVendor(providerID: providerID) { return vendor.displayName }
        return providerID == "foundation" ? "Apple Intelligence" : providerID
    }
}

/// The shared presenter of Settings › AI › Usage: reads the records off the gateway's store,
/// adds up the last 30 days, and clears them on request.
@MainActor
final class AIUsageSettingsModel: ObservableObject {
    @Published private(set) var presentation = AIUsagePresentation.loading
    @Published private(set) var isClearing = false
    private let store: any ModelUsageStore
    private let now: @Sendable () -> Date

    init(store: any ModelUsageStore = ModelGateways.device.store, now: @escaping @Sendable () -> Date = Date.init) {
        self.store = store
        self.now = now
    }

    func refresh() async {
        let records = await store.records()
        presentation = .make(summary: .make(records: records, now: now()))
    }

    func clear() async {
        isClearing = true
        await store.removeAll()
        await refresh()
        isClearing = false
    }
}

/// Settings › AI › Usage: one page for the Mac and the iPhone. The period's figures and its
/// day-by-day chart first, then where the usage went: by feature, then by model.
struct AIUsageSettingsPage: View {
    @ObservedObject var model: AIUsageSettingsModel
    @State private var confirmsClear = false

    var body: some View {
        let presentation = model.presentation
        SettingsSubpage(AIUsagePresentation.title) {
            if presentation.isEmpty {
                FormSection(AIUsagePresentation.periodTitle, footer: AIUsagePresentation.footer) {
                    FormValueRow("Requests", value: AIUsagePresentation.noneValue)
                        .accessibilityIdentifier("settings.ai.usage.empty")
                }
            } else {
                FormSection(AIUsagePresentation.periodTitle) {
                    AIUsageMetricsRow(metrics: presentation.metrics)
                    AIUsageActivityChart(days: presentation.days, measures: presentation.chartMeasures)
                    ForEach(presentation.tokenRows) { FormValueRow($0.title, value: $0.value) }
                }
                FormSection("By feature") {
                    ForEach(presentation.featureRows) { AIUsageShareRow(row: $0) }
                }
                FormSection("By model") {
                    ForEach(presentation.modelRows) { AIUsageShareRow(row: $0) }
                }
                FormSection(footer: AIUsagePresentation.footer) {
                    FormActionRow {
                        FormButton(AIUsagePresentation.clearTitle, role: .destructive, isWorking: model.isClearing,
                                   identifier: "settings.ai.usage.clear") { confirmsClear = true }
                    }
                }
            }
        }
        .confirmationDialog(AIUsagePresentation.clearConfirmationTitle, isPresented: $confirmsClear) {
            Button(AIUsagePresentation.clearConfirmationButton, role: .destructive) { Task { await model.clear() } }
        } message: {
            Text(AIUsagePresentation.clearConfirmationMessage)
        }
        .task { await model.refresh() }
    }
}

/// The period's figures side by side, as Screen Time and Fitness show theirs: a caption, the
/// number, and what it means under it.
private struct AIUsageMetricsRow: View {
    let metrics: [AIUsagePresentation.Metric]

    var body: some View {
        HStack(alignment: .top, spacing: PlainpostTokens.Spacing.m) {
            ForEach(Array(metrics.enumerated()), id: \.element.id) { index, metric in
                if index > 0 { Divider() }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    Text(metric.title)
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    Text(metric.value)
                        .font(PlainpostTokens.Typography.sheetTitle)
                        .monospacedDigit()
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    Text(metric.detail)
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                }
                .lineLimit(1)
                .minimumScaleFactor(0.8)
                .frame(maxWidth: .infinity, alignment: .leading)
                .accessibilityElement(children: .combine)
                .accessibilityIdentifier("settings.ai.usage.metric.\(metric.id)")
            }
        }
        .fixedSize(horizontal: false, vertical: true)
        .padding(.vertical, PlainpostTokens.Spacing.xs)
    }
}

/// The period day by day: a bar per day, requests or tokens, with the daily average as a dashed
/// line. Touching (or hovering over) a bar names that day and its figure in the heading.
private struct AIUsageActivityChart: View {
    let days: [AIUsagePresentation.Day]
    let measures: [AIUsagePresentation.ChartMeasure]
    @State private var measure: AIUsagePresentation.ChartMeasure = .requests
    @State private var selected: Date?

    var body: some View {
        let heading = AIUsagePresentation.chartHeading(measure, days: days, selected: selected)
        let average = AIUsagePresentation.chartAverage(measure, days: days)
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            HStack(alignment: .center, spacing: PlainpostTokens.Spacing.m) {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    Text(heading.caption)
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    Text(heading.value)
                        .font(PlainpostTokens.Typography.headline)
                        .monospacedDigit()
                        .contentTransition(.numericText())
                }
                .accessibilityElement(children: .combine)
                Spacer(minLength: 0)
                if measures.count > 1 {
                    // form-kit-lint: allow (the chart's own measure switch, not a settings value)
                    Picker("Chart shows", selection: $measure.animation(.snappy)) {
                        ForEach(measures) { Text($0.title).tag($0) }
                    }
                    .pickerStyle(.segmented)
                    .labelsHidden()
                    .fixedSize()
                    .accessibilityIdentifier("settings.ai.usage.chartMeasure")
                }
            }
            Chart {
                ForEach(days) { day in
                    BarMark(
                        x: .value("Day", day.day, unit: .day),
                        y: .value(measure.title, day.value(measure))
                    )
                    .cornerRadius(2)
                    .foregroundStyle(barStyle(day))
                }
                if selected == nil, let average {
                    RuleMark(y: .value("Daily average", average))
                        .lineStyle(StrokeStyle(lineWidth: 1, dash: [3, 3]))
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                }
            }
            .chartXSelection(value: $selected)
            .chartXAxis {
                AxisMarks(values: AIUsagePresentation.axisDays(days)) { _ in
                    AxisGridLine()
                    AxisValueLabel(format: .dateTime.month(.abbreviated).day(), centered: false)
                }
            }
            .chartYAxis {
                AxisMarks(position: .trailing, values: .automatic(desiredCount: 3)) { value in
                    AxisGridLine()
                    AxisValueLabel {
                        if let number = value.as(Int.self) { Text(AIUsagePresentation.compact(number)) }
                    }
                }
            }
            .frame(height: 150)
            .accessibilityIdentifier("settings.ai.usage.chart")
        }
        .padding(.vertical, PlainpostTokens.Spacing.s)
    }

    private func barStyle(_ day: AIUsagePresentation.Day) -> Color {
        guard let selected else { return PlainpostTokens.Palette.accent }
        return Calendar.current.isDate(day.day, inSameDayAs: selected)
            ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.accent.opacity(0.3)
    }
}

/// A feature's or model's part: its name and figure on one line, its share as a bar, and its
/// requests and share under it. Names wrap rather than squeeze the figure.
private struct AIUsageShareRow: View {
    let row: AIUsagePresentation.ShareRow

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
            HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.m) {
                Text(row.title)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .fixedSize(horizontal: false, vertical: true)
                    .layoutPriority(1)
                Spacer(minLength: 0)
                Text(row.value)
                    .monospacedDigit()
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .lineLimit(1)
                    .fixedSize()
            }
            AIUsageShareBar(share: row.share)
            Text(row.subtitle)
                .font(PlainpostTokens.Typography.caption)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .fixedSize(horizontal: false, vertical: true)
        }
        .padding(.vertical, PlainpostTokens.Spacing.xxs)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("settings.ai.usage.row.\(row.id)")
    }
}

/// The AI page's section for the usage page: its total at a glance, kept current while the AI
/// page is open.
struct AIUsageSettingsSection: View {
    @StateObject private var model = AIUsageSettingsModel()

    var body: some View {
        FormSection(AIUsagePresentation.title, footer: "Recorded on this device only.") {
            FormLink(AIUsagePresentation.periodTitle, value: model.presentation.linkValue) {
                AIUsageSettingsPage(model: model).settingsPageChrome()
            }
            .accessibilityIdentifier("settings.ai.usage")
        }
        .task { await model.refresh() }
    }
}

/// A share as a short accent bar on a quiet track: the same in an active window, an inactive one
/// and on the iPhone (the Mac's own progress bar greys out with its window).
private struct AIUsageShareBar: View {
    let share: Double

    var body: some View {
        let fraction = min(max(share, 0), 1)
        Capsule()
            .fill(PlainpostTokens.Palette.secondaryText.opacity(0.18))
            .overlay(alignment: .leading) {
                GeometryReader { proxy in
                    Capsule()
                        .fill(PlainpostTokens.Palette.accent)
                        // A part that is there at all keeps a visible sliver.
                        .frame(width: fraction > 0 ? max(proxy.size.width * fraction, 4) : 0)
                }
            }
            .frame(height: 5)
            .accessibilityHidden(true)
    }
}
