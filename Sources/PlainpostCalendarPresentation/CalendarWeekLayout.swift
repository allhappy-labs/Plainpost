import Foundation
import PlainpostNodeTransport

package enum CalendarWeekLayout {
    package static func interval(containing date: Date, calendar: Calendar) -> DateInterval? {
        calendar.dateInterval(of: .weekOfYear, for: date)
    }

    /// The days `interval` covers (a week, three days, a month's grid), by calendar days so a DST day counts once.
    package static func dayCount(_ interval: DateInterval, calendar: Calendar) -> Int {
        max(calendar.dateComponents([.day], from: calendar.startOfDay(for: interval.start), to: interval.end).day ?? 0, 0)
    }

    /// The days from `start`, `count` of them.
    package static func days(from start: Date, count: Int, calendar: Calendar) -> [Date] {
        (0..<max(count, 0)).compactMap { calendar.date(byAdding: .day, value: $0, to: calendar.startOfDay(for: start)) }
    }

    /// The placements of the days in `interval` (a week, or the three-day view's days), by the instants the core
    /// resolved in `calendar`'s zone (decision 11): an all-day event's are its days' starts there. An all-day event's
    /// `columnIndex` is its lane in the all-day row, `columnCount` the row's lanes: events that don't share a day
    /// share a lane.
    package static func placements(events: [CalendarTimedEvent], interval: DateInterval, calendar: Calendar) -> [CalendarEventPlacement] {
        let count = dayCount(interval, calendar: calendar)
        let days = (0...count).compactMap { calendar.date(byAdding: .day, value: $0, to: interval.start) }
        guard count > 0, days.count == count + 1 else { return [] }
        var result: [CalendarEventPlacement] = []
        for timed in events {
            let event = timed.event, start = timed.start, end = timed.end
            guard end >= start, start < interval.end, end > interval.start || start == end && start >= interval.start else { continue }
            if timed.times.isAllDay {
                let indices = (0..<count).filter { start < days[$0 + 1] && end > days[$0] }
                if let first = indices.first {
                    result.append(.init(eventID: event.id, dayIndex: first, columnIndex: 0, columnCount: 1, startMinute: 0, endMinute: 1440, allDaySpan: indices.count))
                }
            } else {
                for day in 0..<count where start < days[day + 1] && (end > days[day] || start == end && start >= days[day]) {
                    let clippedStart = max(start, days[day]), clippedEnd = min(end, days[day + 1])
                    let first = minute(clippedStart, calendar: calendar)
                    let last = clippedEnd == days[day + 1] ? 1440 : minute(clippedEnd, calendar: calendar)
                    // A fold can make the end's wall minute precede the start.
                    let displayEnd = min(1440, max(first + 15, last < first ? first + clippedEnd.timeIntervalSince(clippedStart) / 60 : last))
                    result.append(.init(eventID: event.id, dayIndex: day, columnIndex: 0, columnCount: 1, startMinute: first, endMinute: displayEnd, allDaySpan: 0))
                }
            }
        }
        let timed = (0..<count).flatMap { day in columned(result.filter { $0.dayIndex == day && $0.allDaySpan == 0 }) }
        return laned(result.filter { $0.allDaySpan > 0 }) + timed
    }

    /// All-day spans in lanes: by first day, the longer first, each in the first lane free over all its days. Sorted
    /// by lane, then day.
    package static func laned(_ spans: [CalendarEventPlacement]) -> [CalendarEventPlacement] {
        let sorted = spans.sorted {
            if $0.dayIndex != $1.dayIndex { return $0.dayIndex < $1.dayIndex }
            if $0.allDaySpan != $1.allDaySpan { return $0.allDaySpan > $1.allDaySpan }
            return $0.eventID < $1.eventID
        }
        var laneEnds: [Int] = []
        var placed: [CalendarEventPlacement] = []
        for var item in sorted {
            let lane = laneEnds.firstIndex { $0 <= item.dayIndex } ?? laneEnds.count
            if lane == laneEnds.count { laneEnds.append(0) }
            laneEnds[lane] = item.dayIndex + max(item.allDaySpan, 1)
            item.columnIndex = lane
            placed.append(item)
        }
        return placed
            .map { var copy = $0; copy.columnCount = laneEnds.count; return copy }
            .sorted { ($0.columnIndex, $0.dayIndex, $0.eventID) < ($1.columnIndex, $1.dayIndex, $1.eventID) }
    }

    /// How many all-day events cover each of `count` days: what a collapsed all-day row says.
    package static func allDayCounts(_ placements: [CalendarEventPlacement], days count: Int) -> [Int] {
        (0..<max(count, 0)).map { day in
            placements.filter { $0.allDaySpan > 0 && day >= $0.dayIndex && day < $0.dayIndex + $0.allDaySpan }.count
        }
    }

    /// One day's timed events with overlapping ones sharing columns.
    package static func columned(_ placements: [CalendarEventPlacement]) -> [CalendarEventPlacement] {
        var timed: [CalendarEventPlacement] = []
        let sorted = placements.sorted {
            if $0.startMinute != $1.startMinute { return $0.startMinute < $1.startMinute }
            if $0.endMinute != $1.endMinute { return $0.endMinute < $1.endMinute }
            return $0.eventID < $1.eventID
        }
        var group: [CalendarEventPlacement] = [], columnEnds: [Double] = [], groupEnd: Double = -1
        func flush() {
            timed += group.map { item in var copy = item; copy.columnCount = columnEnds.count; return copy }
            group = []; columnEnds = []; groupEnd = -1
        }
        for var item in sorted {
            if item.startMinute >= groupEnd { flush() }
            let column = columnEnds.firstIndex(where: { $0 <= item.startMinute }) ?? columnEnds.count
            if column == columnEnds.count { columnEnds.append(item.endMinute) } else { columnEnds[column] = item.endMinute }
            item.columnIndex = column; group.append(item); groupEnd = max(groupEnd, item.endMinute)
        }
        flush()
        return timed
    }

    package static func minute(_ date: Date, calendar: Calendar) -> Double {
        let parts = calendar.dateComponents([.hour, .minute, .second], from: date)
        return Double((parts.hour ?? 0) * 60 + (parts.minute ?? 0)) + Double(parts.second ?? 0) / 60
    }
}

package struct CalendarEventPlacement: Equatable, Sendable {
    package let eventID: String
    package let dayIndex: Int
    package var columnIndex: Int
    package var columnCount: Int
    package let startMinute: Double
    package let endMinute: Double
    /// Zero for timed events; otherwise the number of visible days (exclusive end).
    package let allDaySpan: Int
}
