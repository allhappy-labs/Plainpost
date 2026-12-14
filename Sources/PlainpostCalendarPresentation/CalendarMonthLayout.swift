import Foundation
import PlainpostNodeTransport

/// A month as whole weeks, on both apps: each week's events in lanes, an all-day event or one over several days as a
/// bar across its days, a timed one on its day by start. A day with more than fits says how many more.
package enum CalendarMonthLayout {
    /// The month's grid: whole weeks, from the one its first day is in to the one its last day is in (5 or 6, 4 for
    /// a February that starts the week).
    package static func interval(containing date: Date, calendar: Calendar) -> DateInterval? {
        guard let month = calendar.dateInterval(of: .month, for: date),
              let first = calendar.dateInterval(of: .weekOfYear, for: month.start),
              let lastDay = calendar.date(byAdding: .day, value: -1, to: month.end),
              let last = calendar.dateInterval(of: .weekOfYear, for: lastDay) else { return nil }
        return DateInterval(start: first.start, end: last.end)
    }

    /// One event in one week.
    package struct Item: Equatable, Sendable {
        package let eventID: String
        /// Its first day in the week, 0 to 6.
        package let dayIndex: Int
        /// The days it covers in the week.
        package let span: Int
        package var lane: Int
        /// A bar across its days (all-day, or over several days); else a timed event on its day.
        package let isBar: Bool
        /// A timed event's start, minutes into its day, for its order.
        package let startMinute: Double

        package init(eventID: String, dayIndex: Int, span: Int, lane: Int, isBar: Bool, startMinute: Double) {
            self.eventID = eventID; self.dayIndex = dayIndex; self.span = span; self.lane = lane; self.isBar = isBar; self.startMinute = startMinute
        }

        package func covers(_ day: Int) -> Bool { day >= dayIndex && day < dayIndex + span }
    }

    package struct Week: Equatable, Sendable {
        package let start: Date
        package let days: [Date]
        package let items: [Item]

        package init(start: Date, days: [Date], items: [Item]) {
            self.start = start; self.days = days; self.items = items
        }
    }

    /// The grid's weeks with their events laned: bars first (by first day, the longer first), then each day's timed
    /// events by start, each in the first lane free over its days.
    package static func weeks(events: [CalendarTimedEvent], interval: DateInterval, calendar: Calendar) -> [Week] {
        let count = CalendarWeekLayout.dayCount(interval, calendar: calendar)
        return stride(from: 0, to: count, by: 7).compactMap { offset in
            guard let start = calendar.date(byAdding: .day, value: offset, to: interval.start),
                  let end = calendar.date(byAdding: .day, value: min(7, count - offset), to: start) else { return nil }
            let week = DateInterval(start: start, end: end)
            let days = CalendarWeekLayout.days(from: start, count: CalendarWeekLayout.dayCount(week, calendar: calendar), calendar: calendar)
            return Week(start: start, days: days, items: items(CalendarWeekLayout.placements(events: events, interval: week, calendar: calendar)))
        }
    }

    /// A week's placements as month items, laned.
    package static func items(_ placements: [CalendarEventPlacement]) -> [Item] {
        var bars: [Item] = placements.filter { $0.allDaySpan > 0 }.map {
            Item(eventID: $0.eventID, dayIndex: $0.dayIndex, span: $0.allDaySpan, lane: 0, isBar: true, startMinute: 0)
        }
        var singles: [Item] = []
        let timed = placements.filter { $0.allDaySpan == 0 }
        for id in Set(timed.map(\.eventID)).sorted() {
            let parts = timed.filter { $0.eventID == id }.sorted { $0.dayIndex < $1.dayIndex }
            guard let first = parts.first, let last = parts.last else { continue }
            if parts.count > 1 {
                bars.append(Item(eventID: id, dayIndex: first.dayIndex, span: last.dayIndex - first.dayIndex + 1, lane: 0, isBar: true, startMinute: first.startMinute))
            } else {
                singles.append(Item(eventID: id, dayIndex: first.dayIndex, span: 1, lane: 0, isBar: false, startMinute: first.startMinute))
            }
        }
        bars.sort { ($0.dayIndex, -$0.span, $0.startMinute, $0.eventID) < ($1.dayIndex, -$1.span, $1.startMinute, $1.eventID) }
        singles.sort { ($0.dayIndex, $0.startMinute, $0.eventID) < ($1.dayIndex, $1.startMinute, $1.eventID) }
        var taken: [Set<Int>] = []
        return (bars + singles).map { item in
            var item = item
            let days = Set(item.dayIndex..<(item.dayIndex + item.span))
            let lane = taken.firstIndex { $0.isDisjoint(with: days) } ?? taken.count
            if lane == taken.count { taken.append([]) }
            taken[lane].formUnion(days)
            item.lane = lane
            return item
        }
    }

    /// What a week shows with room for `lanes` lanes: the items that fit, and each day's count of those that don't.
    /// A day with more than fits gives its last lane to "N more"; a bar shows only where none of its days does.
    package static func visible(_ week: Week, lanes: Int) -> (items: [Item], more: [Int]) {
        let count = week.days.count
        let overflows = (0..<count).map { day in week.items.contains { $0.covers(day) && $0.lane >= lanes } }
        let limit = (0..<count).map { overflows[$0] ? max(lanes - 1, 0) : lanes }
        let shown = week.items.filter { item in
            (item.dayIndex..<(item.dayIndex + item.span)).allSatisfy { item.lane < limit[$0] }
        }
        let more = (0..<count).map { day in
            week.items.filter { $0.covers(day) }.count - shown.filter { $0.covers(day) }.count
        }
        return (shown, more)
    }
}
