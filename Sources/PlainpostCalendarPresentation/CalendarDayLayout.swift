import Foundation
import PlainpostNodeTransport

/// One day's events on an hour grid, and the agenda's days, by the instants the core resolved (decision 11). The
/// week grid draws wall minutes; a day
/// grid draws real time from the day's start, so a day of 23 or 25 hours has that many rows and an
/// event sits under the row its time reads.
package enum CalendarDayLayout {
    package struct HourRow: Equatable, Sendable {
        package let date: Date
        /// Minutes since the day began.
        package let minute: Double
    }

    /// One agenda day that has something on it.
    package struct AgendaDay: Equatable, Sendable {
        package let day: Date
        package let allDay: [NodeCalendarEvent]
        package let timed: [NodeCalendarEvent]

        package init(day: Date, allDay: [NodeCalendarEvent], timed: [NodeCalendarEvent]) {
            self.day = day; self.allDay = allDay; self.timed = timed
        }
    }

    /// The day's hours in real time: 23 when the clocks go forward, 25 when they go back.
    package static func hours(of day: Date, calendar: Calendar) -> [HourRow] {
        let start = calendar.startOfDay(for: day)
        let end = nextDay(after: start, calendar: calendar)
        var rows: [HourRow] = []
        var date = start
        while date < end {
            rows.append(.init(date: date, minute: date.timeIntervalSince(start) / 60))
            date = date.addingTimeInterval(3_600)
        }
        return rows
    }

    /// How long the day is, in minutes.
    package static func length(of day: Date, calendar: Calendar) -> Double {
        let start = calendar.startOfDay(for: day)
        return nextDay(after: start, calendar: calendar).timeIntervalSince(start) / 60
    }

    /// Where a date falls on its day's grid.
    package static func minute(_ date: Date, day: Date, calendar: Calendar) -> Double {
        date.timeIntervalSince(calendar.startOfDay(for: day)) / 60
    }

    /// The day's events: timed ones clipped to it in minutes since it began, overlapping ones
    /// sharing columns, and all-day ones with a span of one.
    package static func placements(events: [CalendarTimedEvent], day: Date, calendar: Calendar) -> [CalendarEventPlacement] {
        let start = calendar.startOfDay(for: day)
        let end = nextDay(after: start, calendar: calendar)
        var allDay: [CalendarEventPlacement] = []
        var timed: [CalendarEventPlacement] = []
        for item in events {
            let event = item.event, from = item.start, to = item.end
            guard to >= from, covers(from: from, to: to, dayStart: start, dayEnd: end) else { continue }
            if item.times.isAllDay {
                allDay.append(.init(eventID: event.id, dayIndex: 0, columnIndex: 0, columnCount: 1, startMinute: 0, endMinute: 1440, allDaySpan: 1))
            } else {
                let first = max(from, start).timeIntervalSince(start) / 60
                let last = min(to, end).timeIntervalSince(start) / 60
                timed.append(.init(eventID: event.id, dayIndex: 0, columnIndex: 0, columnCount: 1, startMinute: first, endMinute: max(last, first + 15), allDaySpan: 0))
            }
        }
        return allDay.sorted { $0.eventID < $1.eventID } + CalendarWeekLayout.columned(timed)
    }

    /// A tap on the grid: thirty minutes, at the half hour under the finger.
    package static func slot(atMinute minute: Double, day: Date, calendar: Calendar) -> CalendarSlot {
        let start = calendar.startOfDay(for: day)
        let snapped = (max(minute, 0) / 30).rounded(.down) * 30
        let begin = start.addingTimeInterval(min(snapped, length(of: day, calendar: calendar) - 30) * 60)
        return CalendarSlot(start: begin, end: begin.addingTimeInterval(30 * 60), isAllDay: false)
    }

    /// The days from `from` up to `to` with something on them. An event shows on each day it
    /// covers: all-day ones first, then timed ones by start.
    package static func agenda(events: [CalendarTimedEvent], from: Date, to: Date, calendar: Calendar) -> [AgendaDay] {
        let dated = events.filter { $0.end >= $0.start && $0.start < to }
            .sorted { ($0.start, $0.event.id) < ($1.start, $1.event.id) }
        var days: [AgendaDay] = []
        var day = calendar.startOfDay(for: from)
        while day < to {
            let next = nextDay(after: day, calendar: calendar)
            let today = dated.filter { covers(from: $0.start, to: $0.end, dayStart: day, dayEnd: next) }
            if !today.isEmpty {
                days.append(.init(
                    day: day,
                    allDay: today.filter { $0.times.isAllDay }.map(\.event),
                    timed: today.filter { !$0.times.isAllDay }.map(\.event)
                ))
            }
            day = next
        }
        return days
    }

    private static func covers(from: Date, to: Date, dayStart: Date, dayEnd: Date) -> Bool {
        from < dayEnd && (to > dayStart || (from == to && from >= dayStart))
    }

    private static func nextDay(after start: Date, calendar: Calendar) -> Date {
        calendar.date(byAdding: .day, value: 1, to: start) ?? start.addingTimeInterval(86_400)
    }
}
