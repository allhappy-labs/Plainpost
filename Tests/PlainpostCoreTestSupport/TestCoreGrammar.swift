#if DEBUG
import Foundation
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostDB
import PlainpostTestSupport

/// The core's pure requests for tests that need one without a store of their own (P5-S2b): Remind Me's typed time
/// (`ParseReminderDate`) and the search field's (`ParseSearchQuery`), and mute and block (`CoreMailRulePolicy`), answered by a test reader core opened on an
/// empty store kept for the process's life (the reader closes with its last store).
public enum TestCoreGrammar {
    private static let store: SQLiteMailStore = {
        let directory = SQLiteTestFiles.directory("plainpost-test-core-grammar")
        let store = try! SQLiteMailStore(path: directory.appendingPathComponent("grammar.sqlite").path)
        try! store.migrate()
        return store
    }()

    /// Remind Me's typed time through the core.
    public static let reminderDateParser = CoreReminderDateParser(store: store)

    /// The calendar's validation and date rule through the core (`ValidateCalendarDraft`, `ResolveCalendarTimes`; P7-t1).
    public static let calendarRules = CoreCalendarRules(callRaw: { try store.coreReads("TestCoreGrammar").reader.callRaw($0) })

    /// Mute and block through the core (`RuleIndex`, `MakeMuteRule`, `MakeBlockRules`; P5-T2b).
    public static let mailRules = CoreMailRulePolicy(store: store)

    /// The search field's grammar through the core, with the given clock and zone.
    public static func searchQueryParser(
        now: @escaping @Sendable () -> Date = { Date() },
        timeZone: @escaping @Sendable () -> TimeZone = { TimeZone.autoupdatingCurrent }
    ) -> CoreMailSearchService {
        CoreMailSearchService(reader: { try store.coreReads("TestCoreGrammar").reader }, now: now, timeZone: timeZone)
    }
}
#endif
