import Foundation

/// What the usage records of a period add up to: the figures behind Settings › AI › Usage.
/// Pure arithmetic over `ModelUsage`, so both apps show the same numbers.
public struct ModelUsageSummary: Equatable, Sendable {
    /// What a group of calls used. `tokens` counts only the calls whose provider reported usage.
    public struct Totals: Equatable, Sendable {
        public var calls = 0
        /// Calls that ended without an answer (failed, refused or cancelled).
        public var unfinishedCalls = 0
        /// Calls with a token count: the on-device model and a reply without usage have none.
        public var reportedCalls = 0
        public var inputTokens = 0
        public var outputTokens = 0
        public var cacheReadTokens = 0
        public var cacheWriteTokens = 0

        /// The whole prompt plus the answer.
        public var tokens: Int { inputTokens + outputTokens + cacheReadTokens + cacheWriteTokens }

        public init() {}

        mutating func add(_ usage: ModelUsage) {
            calls += 1
            if usage.outcome != .completed { unfinishedCalls += 1 }
            guard let tokens = usage.tokens else { return }
            reportedCalls += 1
            inputTokens += tokens.inputTokens
            outputTokens += tokens.outputTokens
            cacheReadTokens += tokens.cacheReadTokens
            cacheWriteTokens += tokens.cacheWriteTokens
        }
    }

    public struct ModelRow: Equatable, Sendable {
        public var provider: String
        public var model: String
        public var totals: Totals
    }

    public struct FeatureRow: Equatable, Sendable {
        public var feature: ModelFeature
        public var totals: Totals
    }

    /// One calendar day of the period: its start (in the summary's calendar) and what it used.
    public struct DayRow: Equatable, Sendable {
        public var day: Date
        public var totals: Totals
    }

    /// How far back a summary reaches.
    public static let window: TimeInterval = 30 * 24 * 60 * 60

    public var totals: Totals
    /// Per provider and model, the busiest first.
    public var byModel: [ModelRow]
    /// Per feature, the busiest first.
    public var byFeature: [FeatureRow]
    /// Every day of the period, oldest first, the quiet ones too (zero), for the activity chart.
    public var byDay: [DayRow]

    public var isEmpty: Bool { totals.calls == 0 }

    public init(totals: Totals = Totals(), byModel: [ModelRow] = [], byFeature: [FeatureRow] = [], byDay: [DayRow] = []) {
        self.totals = totals
        self.byModel = byModel
        self.byFeature = byFeature
        self.byDay = byDay
    }

    /// The records made in the `window` before `now`, added up. Busiest means most tokens,
    /// then most calls, then name, so the order is the same every time.
    /// Days are `calendar`'s (the person's own by default), from the one `window` reaches into to today.
    public static func make(
        records: [ModelUsage], now: Date, window: TimeInterval = ModelUsageSummary.window, calendar: Calendar = .current
    ) -> ModelUsageSummary {
        let since = now.addingTimeInterval(-window)
        var all = Totals()
        var models: [String: ModelRow] = [:]
        var features: [ModelFeature: Totals] = [:]
        var days: [Date: Totals] = [:]
        for usage in records where usage.at >= since && usage.at <= now {
            all.add(usage)
            let key = usage.provider + "\u{1F}" + usage.model
            models[key, default: ModelRow(provider: usage.provider, model: usage.model, totals: Totals())].totals.add(usage)
            features[usage.feature, default: Totals()].add(usage)
            days[calendar.startOfDay(for: usage.at), default: Totals()].add(usage)
        }
        var byDay: [DayRow] = []
        var day = calendar.startOfDay(for: since)
        let today = calendar.startOfDay(for: now)
        while day <= today {
            byDay.append(DayRow(day: day, totals: days[day] ?? Totals()))
            guard let next = calendar.date(byAdding: .day, value: 1, to: day) else { break }
            day = next
        }
        return ModelUsageSummary(
            totals: all,
            byModel: models.values.sorted {
                if let busier = busier($0.totals, $1.totals) { return busier }
                return ($0.provider, $0.model) < ($1.provider, $1.model)
            },
            byFeature: features.map { FeatureRow(feature: $0.key, totals: $0.value) }.sorted {
                if let busier = busier($0.totals, $1.totals) { return busier }
                return $0.feature.rawValue < $1.feature.rawValue
            },
            byDay: byDay
        )
    }

    /// True when `a` is busier than `b`, false when `b` is busier, nil when they tie.
    private static func busier(_ a: Totals, _ b: Totals) -> Bool? {
        if a.tokens != b.tokens { return a.tokens > b.tokens }
        if a.calls != b.calls { return a.calls > b.calls }
        return nil
    }
}
