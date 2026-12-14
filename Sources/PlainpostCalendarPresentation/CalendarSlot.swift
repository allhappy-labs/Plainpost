import Foundation

/// The time a new event starts from: a click or drag in the week view, or "the next half hour".
/// Minutes are wall minutes of the day (0...1440) in `calendar`'s zone, as the week grid draws
/// them. An all-day `end` is exclusive.
public struct CalendarSlot: Equatable, Sendable {
    public let start: Date
    public let end: Date
    public let isAllDay: Bool

    public init(start: Date, end: Date, isAllDay: Bool) {
        self.start = start
        self.end = end
        self.isAllDay = isAllDay
    }

    private static let snap = 15.0

    /// The 15-minute slot under the click, 30 minutes long.
    public static func click(at minute: Double, day: Date, calendar: Calendar) -> CalendarSlot {
        let slotStart = min((clamped(minute) / snap).rounded(.down) * snap, 1440 - snap)
        let start = wallDate(day: day, minute: slotStart, calendar: calendar)
        return CalendarSlot(start: start, end: start.addingTimeInterval(30 * 60), isAllDay: false)
    }

    /// Every 15-minute slot the drag touched, in either direction. Wall times stay as dragged
    /// across a DST change; the result always lasts at least 15 minutes.
    public static func drag(
        from: (day: Date, minute: Double), to: (day: Date, minute: Double), calendar: Calendar
    ) -> CalendarSlot {
        func dayStart(_ date: Date) -> Date { calendar.startOfDay(for: date) }
        let forward = (dayStart(from.day), from.minute) <= (dayStart(to.day), to.minute)
        let (low, high) = forward ? (from, to) : (to, from)
        let lowMinute = min((clamped(low.minute) / snap).rounded(.down) * snap, 1440 - snap)
        let highMinute = (clamped(high.minute) / snap).rounded(.up) * snap
        let start = wallDate(day: low.day, minute: lowMinute, calendar: calendar)
        var end = wallDate(day: high.day, minute: highMinute, calendar: calendar)
        // A start in a DST gap lands after it; the block keeps the length that was dragged.
        let landed = calendar.dateComponents([.hour, .minute], from: start)
        if (landed.hour ?? 0) * 60 + (landed.minute ?? 0) != Int(lowMinute), calendar.isDate(low.day, inSameDayAs: high.day) {
            end = start.addingTimeInterval((highMinute - lowMinute) * 60)
        }
        if end.timeIntervalSince(start) < snap * 60 { end = start.addingTimeInterval(snap * 60) }
        return CalendarSlot(start: start, end: end, isAllDay: false)
    }

    /// The days from `from` to `to`, in either order, as an all-day range with an exclusive end.
    public static func allDay(from: Date, to: Date, calendar: Calendar) -> CalendarSlot {
        let first = calendar.startOfDay(for: min(from, to))
        let last = calendar.startOfDay(for: max(from, to))
        let end = calendar.date(byAdding: .day, value: 1, to: last) ?? last.addingTimeInterval(86_400)
        return CalendarSlot(start: first, end: end, isAllDay: true)
    }

    /// Thirty minutes from the next :00 or :30 strictly after `now`.
    public static func nextHalfHour(after now: Date, calendar: Calendar) -> CalendarSlot {
        let parts = calendar.dateComponents([.minute, .second, .nanosecond], from: now)
        let elapsed = Double((parts.minute ?? 0) % 30) * 60 + Double(parts.second ?? 0) + Double(parts.nanosecond ?? 0) / 1e9
        let start = now.addingTimeInterval(30 * 60 - elapsed)
        return CalendarSlot(start: start, end: start.addingTimeInterval(30 * 60), isAllDay: false)
    }

    private static func clamped(_ minute: Double) -> Double { min(max(minute, 0), 1440) }

    private static func wallDate(day: Date, minute: Double, calendar: Calendar) -> Date {
        let dayStart = calendar.startOfDay(for: day)
        guard minute < 1440 else {
            return calendar.date(byAdding: .day, value: 1, to: dayStart) ?? dayStart.addingTimeInterval(86_400)
        }
        var parts = calendar.dateComponents([.year, .month, .day], from: dayStart)
        parts.hour = Int(minute) / 60
        parts.minute = Int(minute) % 60
        return calendar.date(from: parts) ?? dayStart.addingTimeInterval(minute * 60)
    }
}
