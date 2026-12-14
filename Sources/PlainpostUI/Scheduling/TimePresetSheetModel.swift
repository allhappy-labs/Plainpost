import Combine
import Foundation
import PlainpostCore

/// The time-preset sheet's state. A pick is re-checked against the clock when it's
/// confirmed, so a sheet left open past 19:30 can't schedule This Evening in the past.
@MainActor
final class TimePresetSheetModel: ObservableObject {
    static let passedMessage = "That time has passed. Pick another."

    let purpose: TimePresetPurpose
    @Published private(set) var presets: [TimePreset] = []
    @Published var customDate: Date
    @Published var isPickingDate = false
    @Published private(set) var errorMessage: String?

    private let now: () -> Date
    private let calendar: Calendar
    private let locale: Locale

    init(
        purpose: TimePresetPurpose,
        now: @escaping () -> Date = Date.init,
        calendar: Calendar = .autoupdatingCurrent,
        locale: Locale = .autoupdatingCurrent
    ) {
        self.purpose = purpose
        self.now = now
        self.calendar = calendar
        self.locale = locale
        customDate = Self.wholeMinute(now().addingTimeInterval(60 * 60), calendar: calendar)
        refresh()
    }

    /// The Pick Date picker's lower bound: the next whole minute.
    var earliestCustomDate: Date {
        Self.wholeMinute(now().addingTimeInterval(60), calendar: calendar)
    }

    func refresh() {
        presets = TimePresetResolver.presets(now: now(), calendar: calendar, locale: locale, purpose: purpose)
        errorMessage = nil
    }

    /// `date` when it is still in the future; nil, with the reason shown and the rows
    /// refreshed, when it has passed.
    func confirm(_ date: Date) -> Date? {
        guard date > now() else {
            refresh()
            errorMessage = Self.passedMessage
            return nil
        }
        errorMessage = nil
        return date
    }

    private static func wholeMinute(_ date: Date, calendar: Calendar) -> Date {
        let parts = calendar.dateComponents([.year, .month, .day, .hour, .minute], from: date)
        return calendar.date(from: parts) ?? date
    }
}
