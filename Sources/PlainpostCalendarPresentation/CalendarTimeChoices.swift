import Foundation

/// The times a new event's start and end menus offer, every 15 minutes as Google Calendar's
/// do, beginning near the current value so the menu opens where the choice is. The current
/// value is always among them, on the grid or not.
public enum CalendarTimeChoices {
    public static let step: TimeInterval = 15 * 60
    /// How far before the current start the start menu begins.
    public static let startLead: TimeInterval = 2 * 3_600
    /// How far after the start the end menu runs.
    public static let endSpan: TimeInterval = 12 * 3_600

    /// Quarter hours from two hours before `current` (not before its day) to the day's end.
    public static func starts(current: Date, calendar: Calendar) -> [Date] {
        let midnight = calendar.startOfDay(for: current)
        let next = calendar.date(byAdding: .day, value: 1, to: midnight) ?? midnight.addingTimeInterval(86_400)
        let lead = current.addingTimeInterval(-startLead)
        let first = max(midnight, midnight.addingTimeInterval((lead.timeIntervalSince(midnight) / step).rounded(.down) * step))
        var times = stride(from: first.timeIntervalSince(midnight), to: next.timeIntervalSince(midnight), by: step)
            .map { midnight.addingTimeInterval($0) }
        if !times.contains(current) {
            times.append(current)
            times.sort()
        }
        return times
    }

    /// Quarter hours for 12 hours after `start`, plus `current` if it falls between them.
    public static func ends(after start: Date, current: Date) -> [Date] {
        var times = (1...Int(endSpan / step)).map { start.addingTimeInterval(Double($0) * step) }
        if current > start, !times.contains(current) {
            times.append(current)
            times.sort()
        }
        return times
    }

    /// "15 min", "1 hr", "1 hr 30 min", "2 hrs".
    public static func durationTitle(from start: Date, to end: Date) -> String {
        let minutes = Int((end.timeIntervalSince(start) / 60).rounded())
        let hours = minutes / 60, rest = minutes % 60
        let hourPart = hours == 1 ? "1 hr" : "\(hours) hrs"
        switch (hours, rest) {
        case (0, _): return "\(rest) min"
        case (_, 0): return hourPart
        default: return "\(hourPart) \(rest) min"
        }
    }
}
