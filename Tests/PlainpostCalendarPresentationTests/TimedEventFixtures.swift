import Foundation
import PlainpostCalendarPresentation
import PlainpostNodeTransport

/// A fixture event with the times the core would resolve for it in `calendar`'s zone (decision 11: the layouts read
/// resolved instants, never wire values). Only for the well-formed values these tests write: an RFC 3339 instant, a
/// wall time in the view zone, or a date (its day's start there). calendar-time-v1 pins the core's rule itself.
func fixtureTimed(_ event: NodeCalendarEvent, calendar: Calendar) -> CalendarTimedEvent {
    func instant(_ time: NodeCalendarTime) -> (Date, String?) {
        if time.kind == .date {
            let parts = time.value.split(separator: "-").compactMap { Int($0) }
            let day = calendar.date(from: DateComponents(year: parts[0], month: parts[1], day: parts[2]))!
            return (calendar.startOfDay(for: day), time.value)
        }
        if let date = ISO8601DateFormatter().date(from: time.value) { return (date, nil) }
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = calendar.timeZone
        formatter.dateFormat = "yyyy-MM-dd'T'HH:mm:ss"
        return (formatter.date(from: time.value)!, nil)
    }
    let (start, startDay) = instant(event.start), (end, endDay) = instant(event.end)
    return CalendarTimedEvent(event: event, times: CalendarResolvedTimes(start: start, end: end, startDay: startDay, endDay: endDay))
}
