import Foundation
import PlainpostCalendarPresentation

/// The window header's title, in two parts on one baseline: what the view shows, primary, and the year after it, quieter.
/// The week and three days name their month, or both months when they run into the next ("Nov – Dec"); the day names
/// itself, as the Day view has no day header of its own; the month and the agenda name the month. `compact`, for a narrow
/// window, shortens the names ("Wed 18 Nov", "Nov").
struct CalendarHeaderTitle: Equatable, Sendable {
    let title: String
    let year: String

    /// "November 2026", for VoiceOver and a tooltip.
    var spoken: String { year.isEmpty ? title : title + " " + year }

    static func make(mode: CalendarViewMode, selected: Date, calendar: Calendar, compact: Bool = false) -> CalendarHeaderTitle {
        let year = format(selected, calendar: calendar) { $0.year() }
        switch mode {
        case .day:
            let day = compact
                ? format(selected, calendar: calendar) { $0.weekday(.abbreviated).day().month(.abbreviated) }
                : CalendarText.day(selected, calendar: calendar)
            return .init(title: day, year: year)
        case .week, .threeDay:
            guard let (first, last) = span(mode, selected: selected, calendar: calendar),
                  !calendar.isDate(first, equalTo: last, toGranularity: .month) else { return month(selected, calendar: calendar, compact: compact) }
            let short: (Date) -> String = { format($0, calendar: calendar) { $0.month(.abbreviated) } }
            let lastYear = format(last, calendar: calendar) { $0.year() }
            // Into the next year, the first month carries its own: "Dec 2026 – Jan" 2027.
            let firstPart = calendar.isDate(first, equalTo: last, toGranularity: .year)
                ? short(first) : short(first) + " " + format(first, calendar: calendar) { $0.year() }
            return .init(title: firstPart + " – " + short(last), year: lastYear)
        case .month, .agenda:
            return month(selected, calendar: calendar, compact: compact)
        }
    }

    private static func month(_ date: Date, calendar: Calendar, compact: Bool) -> CalendarHeaderTitle {
        .init(title: format(date, calendar: calendar) { $0.month(compact ? .abbreviated : .wide) }, year: format(date, calendar: calendar) { $0.year() })
    }

    /// The first and last day the view shows.
    private static func span(_ mode: CalendarViewMode, selected: Date, calendar: Calendar) -> (Date, Date)? {
        switch mode {
        case .threeDay:
            let first = calendar.startOfDay(for: selected)
            return calendar.date(byAdding: .day, value: 2, to: first).map { (first, $0) }
        case .week:
            guard let interval = CalendarWeekLayout.interval(containing: selected, calendar: calendar),
                  let last = calendar.date(byAdding: .day, value: 6, to: interval.start) else { return nil }
            return (interval.start, last)
        default: return nil
        }
    }

    private static func format(_ date: Date, calendar: Calendar, _ fields: (Date.FormatStyle) -> Date.FormatStyle) -> String {
        var style = fields(Date.FormatStyle(date: .omitted, time: .omitted))
        style.timeZone = calendar.timeZone
        return date.formatted(style)
    }
}
