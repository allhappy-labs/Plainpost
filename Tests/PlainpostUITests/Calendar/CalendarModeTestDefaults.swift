import Foundation
@testable import PlainpostUI

/// The calendar remembers its view (Day, Week, Agenda) in `UserDefaults.standard` under `CalendarViewMode.storageKey`
/// (`@AppStorage` in `CalendarWeekView` and `MobileCalendarScreen`). Under `swift test` and `xcodebuild test` that is
/// the test runner's own domain, shared by every run: a hosted test that switched to Day left the next run's week
/// tests opening on a day. Hosted calendar tests start from the app's default view and put back what was there.
@MainActor
enum CalendarModeTestDefaults {
    private static var depth = 0
    private static var saved: Any?

    /// Clears the remembered view; the matching `restore()` puts the first caller's value back once the last one
    /// is done. Calls nest (a test opening a second window, a class's setUp and its hosts).
    static func isolate() {
        let defaults = UserDefaults.standard
        if depth == 0 { saved = defaults.object(forKey: CalendarViewMode.storageKey) }
        depth += 1
        defaults.removeObject(forKey: CalendarViewMode.storageKey)
    }

    static func restore() {
        guard depth > 0 else { return }
        depth -= 1
        guard depth == 0 else { return }
        if let saved { UserDefaults.standard.set(saved, forKey: CalendarViewMode.storageKey) } else {
            UserDefaults.standard.removeObject(forKey: CalendarViewMode.storageKey)
        }
        saved = nil
    }
}
