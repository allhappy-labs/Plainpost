import Foundation

/// What a time-preset sheet chooses a time for. Remind Me (`snooze`) and compose follow-ups
/// (`reminder`) share one list; Send Later has its own.
public enum TimePresetPurpose: Sendable {
    case sendLater, reminder, snooze
}

public enum TimePresetID: String, Sendable {
    case laterToday, nextWeek
    /// Send Later only.
    case thisEvening, tomorrowMorning, weekend
    /// Remind Me and follow-ups only.
    case tomorrow, inTwoDays, inTwoWeeks
}

/// One row of the time-preset sheet: the instant it picks and the text at its trailing edge.
public struct TimePreset: Equatable, Sendable {
    public let id: TimePresetID
    public let title: String
    public let date: Date
    public let trailingText: String

    public init(id: TimePresetID, title: String, date: Date, trailingText: String) {
        self.id = id
        self.title = title
        self.date = date
        self.trailingText = trailingText
    }
}

/// The fixed presets, in the local time zone. Presets that land on the same instant are all
/// shown (no de-duplication).
/// - Send Later: Morning 09:00, Evening 20:00, Weekend is Sunday.
/// - Remind Me and follow-ups: Later today, then Tomorrow, In 2 days, Next week (the next Monday)
///   and In 2 weeks, all at 08:00.
public enum TimePresetResolver {
    static let morningHour = 9
    static let eveningHour = 20
    /// This Evening is hidden from 19:30.
    static let eveningCutoff = (hour: 19, minute: 30)
    /// On a Sunday before 08:30, Weekend is this morning.
    static let sundayMorningCutoff = (hour: 8, minute: 30)
    /// Gregorian weekday numbers, fixed whatever the locale's first weekday.
    static let sunday = 1
    static let monday = 2
    static let saturday = 7
    public static let remindHour = 8
    /// Remind Me's Later today: this hour until `laterTodayFixedUntilHour`, then three hours on.
    static let laterTodayFixedHour = 18
    static let laterTodayFixedUntilHour = 15
    /// Remind Me's Later today is hidden from this hour: three hours on would pass 22:00.
    static let laterTodayCutoffHour = 19

    public static func presets(now: Date, calendar: Calendar, locale: Locale, purpose: TimePresetPurpose) -> [TimePreset] {
        let picks = purpose == .sendLater
            ? sendLaterPicks(now: now, calendar: calendar)
            : remindMePicks(now: now, calendar: calendar)
        return picks.map { id, title, date in
            TimePreset(id: id, title: title, date: date,
                       trailingText: trailingText(for: date, now: now, calendar: calendar, locale: locale))
        }
    }

    private static func remindMePicks(now: Date, calendar: Calendar) -> [(TimePresetID, String, Date)] {
        let today = calendar.startOfDay(for: now)
        var picks: [(TimePresetID, String, Date)] = []
        if let later = remindLaterToday(now: now, today: today, calendar: calendar) {
            picks.append((.laterToday, "Later today", later))
        }
        let rows: [(TimePresetID, String, Int)] = [
            (.tomorrow, "Tomorrow", 1),
            (.inTwoDays, "In 2 days", 2),
            (.nextWeek, "Next week", nextMondayOffset(now: now, calendar: calendar)),
            (.inTwoWeeks, "In 2 weeks", 14),
        ]
        for (id, title, days) in rows {
            if let date = wallClock(remindHour, daysAfter: days, today: today, calendar: calendar) {
                picks.append((id, title, date))
            }
        }
        return picks
    }

    private static func sendLaterPicks(now: Date, calendar: Calendar) -> [(TimePresetID, String, Date)] {
        let today = calendar.startOfDay(for: now)
        var picks: [(TimePresetID, String, Date)] = []
        if let later = laterToday(now: now, calendar: calendar) {
            picks.append((.laterToday, "Later Today", later))
        }
        if !isAtOrAfter(now, eveningCutoff, calendar: calendar),
           let evening = wallClock(eveningHour, daysAfter: 0, today: today, calendar: calendar) {
            picks.append((.thisEvening, "This Evening", evening))
        }
        if let tomorrow = wallClock(morningHour, daysAfter: 1, today: today, calendar: calendar) {
            picks.append((.tomorrowMorning, "Tomorrow Morning", tomorrow))
        }
        if let weekend = wallClock(morningHour, daysAfter: weekendOffset(now: now, calendar: calendar), today: today, calendar: calendar) {
            picks.append((.weekend, "Weekend", weekend))
        }
        return picks
    }

    /// 18:00 before 15:00; from 15:00, three hours on, rounded up to the next half hour. Nil from
    /// 19:00.
    private static func remindLaterToday(now: Date, today: Date, calendar: Calendar) -> Date? {
        let hour = calendar.component(.hour, from: now)
        guard hour < laterTodayCutoffHour else { return nil }
        guard hour >= laterTodayFixedUntilHour else {
            return wallClock(laterTodayFixedHour, daysAfter: 0, today: today, calendar: calendar)
        }
        let target = now.addingTimeInterval(3 * 60 * 60)
        let intoHalfHour = secondsIntoHalfHour(target, calendar: calendar)
        let rounded = intoHalfHour == 0 ? target : target.addingTimeInterval(30 * 60 - intoHalfHour)
        return calendar.isDate(rounded, inSameDayAs: now) ? rounded : nil
    }

    private static func secondsIntoHalfHour(_ date: Date, calendar: Calendar) -> TimeInterval {
        let parts = calendar.dateComponents([.minute, .second, .nanosecond], from: date)
        return TimeInterval((parts.minute ?? 0) % 30 * 60 + (parts.second ?? 0))
            + TimeInterval(parts.nanosecond ?? 0) / 1_000_000_000
    }

    /// The time today; weekday and time within six days; weekday, day, month and time beyond.
    /// The hour cycle (12/24) follows the locale. Toasts and rows use this too, so every
    /// surface writes a time the same way.
    public static func trailingText(for date: Date, now: Date, calendar: Calendar, locale: Locale) -> String {
        let days = calendar.dateComponents([.day], from: calendar.startOfDay(for: now), to: calendar.startOfDay(for: date)).day ?? 0
        let formatter = DateFormatter()
        formatter.calendar = calendar
        formatter.timeZone = calendar.timeZone
        formatter.locale = locale
        formatter.setLocalizedDateFormatFromTemplate(days == 0 ? "jmm" : days > 6 ? "EEEdMMMjmm" : "EEEjmm")
        return formatter.string(from: date)
    }

    /// "Mon 8:00 AM": the Remind Me picker's preset rows, whose titles already say which day.
    public static func weekdayTimeText(for date: Date, calendar: Calendar, locale: Locale) -> String {
        let formatter = DateFormatter()
        formatter.calendar = calendar
        formatter.timeZone = calendar.timeZone
        formatter.locale = locale
        formatter.setLocalizedDateFormatFromTemplate("EEEjmm")
        return formatter.string(from: date)
    }

    /// Three hours from now, to the nearest half hour (18:34 gives 21:30; 18:50 gives 22:00).
    /// Nil once that is no longer today.
    static func laterToday(now: Date, calendar: Calendar) -> Date? {
        let target = now.addingTimeInterval(3 * 60 * 60)
        let intoHalfHour = secondsIntoHalfHour(target, calendar: calendar)
        let rounded = intoHalfHour >= 15 * 60
            ? target.addingTimeInterval(30 * 60 - intoHalfHour)
            : target.addingTimeInterval(-intoHalfHour)
        return calendar.isDate(rounded, inSameDayAs: now) ? rounded : nil
    }

    static func isAtOrAfter(_ now: Date, _ time: (hour: Int, minute: Int), calendar: Calendar) -> Bool {
        let parts = calendar.dateComponents([.hour, .minute], from: now)
        return (parts.hour ?? 0, parts.minute ?? 0) >= (time.hour, time.minute)
    }

    /// `hour`:00 on the day `days` after `today`, in the calendar's time zone.
    static func wallClock(_ hour: Int, daysAfter days: Int, today: Date, calendar: Calendar) -> Date? {
        guard let day = calendar.date(byAdding: .day, value: days, to: today) else { return nil }
        return calendar.date(bySettingHour: hour, minute: 0, second: 0, of: day)
    }

    /// Days from today to Weekend's Sunday: today only before 08:30 on a Sunday.
    static func weekendOffset(now: Date, calendar: Calendar) -> Int {
        let weekday = calendar.component(.weekday, from: now)
        guard weekday == sunday else { return (sunday - weekday + 7) % 7 }
        return isAtOrAfter(now, sundayMorningCutoff, calendar: calendar) ? 7 : 0
    }

    /// Days from today to the next Monday, never today.
    static func nextMondayOffset(now: Date, calendar: Calendar) -> Int {
        let offset = (monday - calendar.component(.weekday, from: now) + 7) % 7
        return offset == 0 ? 7 : offset
    }
}
