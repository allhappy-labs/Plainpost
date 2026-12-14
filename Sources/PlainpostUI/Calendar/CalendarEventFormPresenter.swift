import Foundation
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport

/// What the event form says, on both apps: the event's zone and calendar, its days and times
/// in words, an all-day event's last day, the calendar menu's groups and the meeting link's
/// line. Pure, so one test covers the Mac's popover and the iPhone's sheet.
struct CalendarEventFormPresenter {
    let zone: TimeZone
    let calendar: Calendar

    init(timezoneID: String) {
        zone = TimeZone(identifier: timezoneID) ?? .current
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = zone
        self.calendar = calendar
    }

    /// "23:30" (or "11:30 PM"), in the event's zone.
    func timeTitle(_ date: Date) -> String {
        var style = Date.FormatStyle.dateTime.hour().minute()
        style.timeZone = zone
        return date.formatted(style)
    }

    /// "Fri, 6 Nov", with the year when it isn't this one.
    func dayTitle(_ date: Date, now: Date = Date()) -> String {
        var style = Date.FormatStyle.dateTime.weekday(.abbreviated).day().month(.abbreviated)
        if calendar.component(.year, from: date) != calendar.component(.year, from: now) { style = style.year() }
        style.timeZone = zone
        return date.formatted(style)
    }

    /// What the times come to, in words: "All day, 6 Nov 2026" or "6 Nov 2026, 09:00 – 09:30",
    /// for VoiceOver and the iPhone's summary row.
    func summary(_ draft: CalendarEventDraft) -> String {
        var day = Date.FormatStyle(date: .abbreviated, time: .omitted)
        day.timeZone = zone
        if draft.isAllDay { return "All day, " + draft.start.formatted(day) }
        return draft.start.formatted(day) + ", " + CalendarText.time(draft.start, calendar: calendar)
            + " – " + CalendarText.time(draft.end, calendar: calendar)
    }

    /// The zone's name under the times, when it isn't the one this device is in.
    func zoneCaption(current: TimeZone = .current) -> String? {
        zone.identifier == current.identifier ? nil : zone.identifier.replacingOccurrences(of: "_", with: " ")
    }

    /// An all-day end is exclusive; the form shows, and sets, the last day.
    func lastDay(forEnd end: Date) -> Date {
        calendar.date(byAdding: .day, value: -1, to: end) ?? end
    }

    func end(forLastDay day: Date) -> Date {
        calendar.date(byAdding: .day, value: 1, to: calendar.startOfDay(for: day)) ?? day
    }

    /// The hour and minute a timed event had, kept while All day is on so turning it off
    /// puts them back.
    func timedStart(of date: Date) -> (hour: Int, minute: Int) {
        let parts = calendar.dateComponents([.hour, .minute], from: date)
        return (parts.hour ?? 9, parts.minute ?? 0)
    }

    /// One calendar-menu group per account, in the order the calendars come.
    struct CalendarGroup: Equatable, Identifiable {
        let id: String
        let title: String
        let choices: [CalendarEventCalendarChoice]
    }

    static func calendarGroups(_ calendars: [CalendarEventCalendarChoice]) -> [CalendarGroup] {
        var order: [String] = []
        var byConnection: [String: [CalendarEventCalendarChoice]] = [:]
        for choice in calendars {
            let id = choice.connection.id
            if byConnection[id] == nil { order.append(id) }
            byConnection[id, default: []].append(choice)
        }
        return order.map { id in
            let choices = byConnection[id] ?? []
            return CalendarGroup(id: id, title: choices.first.map { connectionName($0.connection) } ?? "", choices: choices)
        }
    }

    /// An account's name in the calendar menu: the address invitations go out from, else its kind.
    static func connectionName(_ connection: NodeCalendarConnection) -> String {
        connection.attendeeAddress.isEmpty ? (connection.kind == .google ? "Google Calendar" : "CalDAV") : connection.attendeeAddress
    }

    static let chooseCalendar = "Choose a calendar"
    static let googleMeetDetail = "Link added when saved"

    /// The line under the meeting menu: Meet's promise, or where the personal meeting link goes (its host).
    static func meetingDetail(_ meeting: CalendarMeetingChoice, zoomLink: String) -> String? {
        switch meeting {
        case .googleMeet: googleMeetDetail
        case .zoom: PersonalMeetingLink.host(zoomLink)
        case .none: nil
        }
    }

    /// The source email's chip: its subject, or "Email" when it has none.
    static func emailChipTitle(_ source: CalendarEventSourceEmail) -> String {
        source.subject.isEmpty ? "Email" : source.subject
    }
}
