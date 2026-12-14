#if DEBUG
import Foundation
import PlainpostCalendarPresentation

/// The calendar's rules for test targets (P7-t1): `CalendarRulesHost.current` finds this class by name under XCTest
/// and installs a `CoreCalendarRules` over `TestCoreGrammar`'s reader core, so the views and models a test drives
/// resolve times and validate drafts through the core, as the apps do. A target that renders calendar times depends
/// on this target.
@objc(PlainpostCoreTestCalendarRules)
public final class PlainpostCoreTestCalendarRules: NSObject, CalendarRulesTestBootstrapping {
    public static func installCalendarRules() {
        CalendarRulesHost.install(TestCoreGrammar.calendarRules)
    }
}
#endif
