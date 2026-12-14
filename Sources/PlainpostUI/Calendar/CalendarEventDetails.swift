import Foundation
import PlainpostCalendarPresentation
import PlainpostNodeTransport

/// What an event's details say and offer (`CalendarEventPopover`: the Mac's popover, the iPhone's sheet), decided
/// once for both apps.
enum CalendarEventDetails {
    // MARK: When

    /// The details' time rows: the day ("Monday, November 16"), the hours with their length ("16:00 – 17:00
    /// (1 h)", "All day"), and the same hours where the event was made, when that zone's clock differs.
    struct When: Equatable {
        let day: String
        let time: String
        let zone: String?
    }

    static func when(event: NodeCalendarEvent, calendar: Calendar, locale: Locale = .autoupdatingCurrent) -> When {
        guard let times = CalendarTimes.resolve(start: event.start, end: event.end, calendar: calendar) else {
            // The core refuses the span: the one line it can still say.
            return When(day: CalendarEventPopover.timeLabel(event: event, calendar: calendar), time: "", zone: nil)
        }
        let allDay = event.start.kind == .date
        return when(start: times.start, end: times.end, allDay: allDay, eventZone: allDay ? "" : event.start.timezone, calendar: calendar, locale: locale)
    }

    /// `end` is exclusive: an all-day event's is the day after its last.
    static func when(start: Date, end: Date, allDay: Bool, eventZone: String = "", calendar: Calendar, locale: Locale = .autoupdatingCurrent) -> When {
        if allDay {
            let last = calendar.date(byAdding: .day, value: -1, to: end).map { max($0, start) } ?? start
            guard !calendar.isDate(start, inSameDayAs: last) else { return When(day: day(start, calendar, locale), time: "All day", zone: nil) }
            let days = (calendar.dateComponents([.day], from: calendar.startOfDay(for: start), to: calendar.startOfDay(for: last)).day ?? 0) + 1
            return When(day: shortDay(start, calendar, locale) + " – " + shortDay(last, calendar, locale), time: "All day · \(days) days", zone: nil)
        }
        let hours = clock(start, calendar, locale) + " – " + clock(end, calendar, locale)
        let length = duration(end.timeIntervalSince(start)).map { " (\($0))" } ?? ""
        // An end at midnight closes its start's day.
        let lastInstant = end > start ? end.addingTimeInterval(-1) : start
        let days = calendar.isDate(start, inSameDayAs: lastInstant)
            ? day(start, calendar, locale)
            : shortDay(start, calendar, locale) + " – " + shortDay(lastInstant, calendar, locale)
        return When(day: days, time: hours + length, zone: zoneLine(start: start, end: end, eventZone: eventZone, calendar: calendar, locale: locale))
    }

    /// "30 min", "1 h", "1 h 30 min", "2 d 4 h"; nil for none.
    static func duration(_ seconds: TimeInterval) -> String? {
        let minutes = Int((seconds / 60).rounded())
        guard minutes > 0 else { return nil }
        let days = minutes / 1_440, hours = minutes % 1_440 / 60, rest = minutes % 60
        var parts: [String] = []
        if days > 0 { parts.append("\(days) d") }
        if hours > 0 { parts.append("\(hours) h") }
        if rest > 0, days == 0 { parts.append("\(rest) min") }
        return parts.joined(separator: " ")
    }

    /// The hours in the zone the event was made in, "07:00 – 08:00 Pacific Time", only when its clock reads
    /// otherwise than the calendar's (Zurich and Berlin read the same).
    static func zoneLine(start: Date, end: Date, eventZone: String, calendar: Calendar, locale: Locale = .autoupdatingCurrent) -> String? {
        guard !eventZone.isEmpty, let zone = TimeZone(identifier: eventZone),
              zone.secondsFromGMT(for: start) != calendar.timeZone.secondsFromGMT(for: start) else { return nil }
        var there = calendar
        there.timeZone = zone
        return clock(start, there, locale) + " – " + clock(end, there, locale) + " " + CalendarEventPopover.zoneName(eventZone)
    }

    private static func day(_ date: Date, _ calendar: Calendar, _ locale: Locale) -> String {
        format(date, Date.FormatStyle(date: .omitted, time: .omitted).weekday(.wide).month(.wide).day(), calendar, locale)
    }

    private static func shortDay(_ date: Date, _ calendar: Calendar, _ locale: Locale) -> String {
        format(date, Date.FormatStyle(date: .omitted, time: .omitted).weekday(.abbreviated).month(.abbreviated).day(), calendar, locale)
    }

    private static func clock(_ date: Date, _ calendar: Calendar, _ locale: Locale) -> String {
        format(date, Date.FormatStyle(date: .omitted, time: .shortened), calendar, locale)
    }

    private static func format(_ date: Date, _ style: Date.FormatStyle, _ calendar: Calendar, _ locale: Locale) -> String {
        var style = style
        style.timeZone = calendar.timeZone
        style.locale = locale
        return date.formatted(style)
    }

    // MARK: People

    /// The organizer worth naming: not a calendar's own address (a Google group, resource or holiday calendar, which
    /// means nothing to a person) and not the user.
    static func organizer(_ event: NodeCalendarEvent, own: [String]) -> String? {
        let address = plainAddress(event.organizer)
        guard address.contains("@") else { return nil }
        let domain = address.split(separator: "@").last.map(String.init) ?? ""
        guard domain != "calendar.google.com", !domain.hasSuffix(".calendar.google.com") else { return nil }
        let mine = (own + [event.attendeeAddress]).map(plainAddress).filter { !$0.isEmpty }
        return mine.contains(address) ? nil : event.organizer.replacingOccurrences(of: "mailto:", with: "", options: [.caseInsensitive, .anchored])
    }

    /// The user's answer to someone else's invitation: nil with no invitation to answer (their own event, a
    /// calendar's event with no guests, a cancelled one). `shown` is an answer just given over the event's own.
    static func response(_ event: NodeCalendarEvent, own: [String], shown: NodeCalendarParticipation? = nil) -> String? {
        guard !event.cancelled, !event.attendeeAddress.isEmpty else { return nil }
        let mine = (own + [event.attendeeAddress]).map(plainAddress)
        guard !mine.contains(plainAddress(event.organizer)) else { return nil }
        switch shown ?? event.response {
        case .needsAction: return "Needs your response"
        case .accepted: return "You accepted"
        case .tentative: return "You said maybe"
        case .declined: return "You declined"
        case .none: return nil
        }
    }

    /// Who the invitation went to, when that isn't the calendar's account itself.
    static func invitedAs(_ event: NodeCalendarEvent, account: String) -> String? {
        let address = plainAddress(event.attendeeAddress)
        guard !address.isEmpty, address != plainAddress(account) else { return nil }
        return event.attendeeAddress
    }

    private static func plainAddress(_ value: String) -> String {
        value.trimmingCharacters(in: .whitespaces).lowercased().replacingOccurrences(of: "mailto:", with: "", options: .anchored)
    }

    // MARK: Calendar

    /// The calendar row: the calendar's name, and the account it is in when that says something more. A Google
    /// account's own calendar is named after its address, which is then said once.
    struct CalendarLine: Equatable {
        let name: String
        let account: String?
    }

    static func calendarLine(name: String, account: String) -> CalendarLine {
        let name = name.trimmingCharacters(in: .whitespacesAndNewlines)
        let account = account.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !name.isEmpty else { return CalendarLine(name: account.isEmpty ? "Calendar" : account, account: nil) }
        guard !account.isEmpty, plainAddress(name) != plainAddress(account) else { return CalendarLine(name: name, account: nil) }
        return CalendarLine(name: name, account: account)
    }

    /// One token with nowhere to break (an address, a link): shown on one line, its middle truncated, so it is never
    /// hyphenated ("gmail.-com").
    static func isUnbreakable(_ text: String) -> Bool {
        let text = text.trimmingCharacters(in: .whitespacesAndNewlines)
        return !text.isEmpty && text.rangeOfCharacter(from: .whitespacesAndNewlines) == nil
    }

    // MARK: Where

    /// A video call: its link and the service's name.
    struct Meeting: Equatable {
        let url: URL
        let service: String?

        var title: String {
            switch service {
            case "Zoom": "Join Zoom meeting"
            case "Microsoft Teams": "Join Teams meeting"
            case let service?: "Join " + service
            case nil: "Join meeting"
            }
        }
    }

    /// The line the core starts a new event's notes with when it carries the person's own meeting link (any
    /// service's): "Join meeting: <link>".
    static let personalMeetingLinePrefix = "Join meeting: "

    /// The event's video call: its conference link, else a known service's link in its location or notes, else the
    /// personal meeting link Plainpost wrote into its notes (`personalMeetingLinePrefix`), whatever its service.
    static func meeting(_ event: NodeCalendarEvent) -> Meeting? {
        guard !event.cancelled else { return nil }
        if let url = safeLink(event.conferenceURL) { return Meeting(url: url, service: service(url)) }
        for text in [event.location, event.notes] {
            for url in links(in: text) { if let name = service(url) { return Meeting(url: url, service: name) } }
        }
        for line in event.notes.split(whereSeparator: \.isNewline) where line.hasPrefix(personalMeetingLinePrefix) {
            if let url = safeLink(String(line.dropFirst(personalMeetingLinePrefix.count))) {
                return Meeting(url: url, service: service(url))
            }
        }
        return nil
    }

    /// The video service a link is to ("Google Meet", "Zoom", "Microsoft Teams", "Webex", "Whereby", "Jitsi Meet");
    /// nil for anything else.
    static func service(_ url: URL) -> String? {
        guard let host = url.host?.lowercased() else { return nil }
        func on(_ domain: String) -> Bool { host == domain || host.hasSuffix("." + domain) }
        if host == "meet.google.com" { return "Google Meet" }
        if ZoomMeetingLink.validated(url.absoluteString) != nil { return "Zoom" }
        if ["teams.microsoft.com", "teams.live.com"].contains(host) { return "Microsoft Teams" }
        if on("webex.com") { return "Webex" }
        if on("whereby.com") { return "Whereby" }
        if host == "meet.jit.si" { return "Jitsi Meet" }
        return nil
    }

    /// An `https` link a browser can safely be sent to: a host, no username or password.
    static func safeLink(_ raw: String) -> URL? {
        guard let url = URL(string: raw.trimmingCharacters(in: .whitespacesAndNewlines)), url.scheme?.lowercased() == "https",
              url.host != nil, url.user == nil, url.password == nil else { return nil }
        return url
    }

    /// The location to show: none when it is only a link (the call's Join or a web page says it better).
    static func place(_ event: NodeCalendarEvent) -> String? {
        let location = event.location.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !location.isEmpty, safeLink(location) == nil else { return nil }
        return location
    }

    /// Where Maps finds a place: the Mac's Maps app, the iPhone's through Apple's link.
    static func mapsURL(_ place: String) -> URL? {
        guard !place.isEmpty, place.range(of: "://") == nil else { return nil }
        #if os(macOS)
        var parts = URLComponents(string: "maps://")
        #else
        var parts = URLComponents(string: "https://maps.apple.com/")
        #endif
        parts?.queryItems = [URLQueryItem(name: "q", value: place)]
        return parts?.url
    }

    // MARK: Notes

    /// Notes as text: a provider's HTML (Google's descriptions) loses its tags; line breaks and a link's address
    /// stay.
    static func notes(_ raw: String) -> String {
        var text = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard text.range(of: "<[a-zA-Z/][^>]*>", options: .regularExpression) != nil else { return text }
        // A link keeps its address when its words aren't it.
        text = text.replacingOccurrences(
            of: "<a\\s[^>]*href=\"([^\"]*)\"[^>]*>(.*?)</a>", with: "$2 ($1)", options: [.regularExpression, .caseInsensitive])
        text = text.replacingOccurrences(of: "(\\S+) \\(\\1\\)", with: "$1", options: .regularExpression)
        text = text.replacingOccurrences(of: "<br\\s*/?>|</p>|</div>|</li>|</h[1-6]>", with: "\n", options: [.regularExpression, .caseInsensitive])
        text = text.replacingOccurrences(of: "<li[^>]*>", with: "• ", options: [.regularExpression, .caseInsensitive])
        text = text.replacingOccurrences(of: "<[^>]+>", with: "", options: .regularExpression)
        for (entity, character) in [("&nbsp;", " "), ("&lt;", "<"), ("&gt;", ">"), ("&quot;", "\""), ("&#39;", "'"), ("&apos;", "'"), ("&amp;", "&")] {
            text = text.replacingOccurrences(of: entity, with: character)
        }
        text = text.replacingOccurrences(of: "\n{3,}", with: "\n\n", options: .regularExpression)
        return text.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    /// Notes fold to `collapsedLines` lines; More shows the rest.
    static let collapsedLines = 4

    /// Whether folded notes hide some of themselves (lines, or a paragraph too long for the folded lines).
    static func notesFold(_ text: String) -> Bool {
        text.split(separator: "\n", omittingEmptySubsequences: false).count > collapsedLines || text.count > 200
    }

    /// The notes with their web, mail and phone links tappable.
    static func linked(_ text: String) -> AttributedString {
        var result = AttributedString(text)
        for match in linkMatches(in: text) {
            guard let url = match.url, ["https", "http", "mailto", "tel"].contains(url.scheme?.lowercased() ?? ""),
                  let range = Range(match.range, in: text),
                  let lower = AttributedString.Index(range.lowerBound, within: result),
                  let upper = AttributedString.Index(range.upperBound, within: result) else { continue }
            result[lower..<upper].link = url
        }
        return result
    }

    private static func links(in text: String) -> [URL] {
        linkMatches(in: text).compactMap { $0.url.flatMap { safeLink($0.absoluteString) } }
    }

    private static func linkMatches(in text: String) -> [NSTextCheckingResult] {
        guard !text.isEmpty, let detector = try? NSDataDetector(types: NSTextCheckingResult.CheckingType.link.rawValue) else { return [] }
        return detector.matches(in: text, range: NSRange(text.startIndex..., in: text))
    }

    // MARK: Actions

    /// The buttons under the details, in order.
    enum Action: Equatable {
        case edit
        case openProvider(title: String, url: URL)
        case openEmail
        case showThread
        case backToThread

        var title: String {
            switch self {
            case .edit: "Edit"
            case let .openProvider(title, _): title
            case .openEmail, .showThread: "Open email"
            case .backToThread: "Back to thread"
            }
        }

        /// What VoiceOver says: the short title, with what it acts on where the title leaves it out.
        var accessibilityLabel: String { self == .edit ? "Edit event" : title }

        var systemImage: String {
            switch self {
            case .edit: "pencil"
            case .openProvider: "arrow.up.right.square"
            case .openEmail, .showThread: "envelope"
            case .backToThread: "arrow.uturn.backward"
            }
        }
    }

    /// Edit when the event can be (and isn't cancelled), its page at the provider, its email (the one it was made
    /// from, else its invitation's), and the way back to a thread.
    static func actions(_ event: NodeCalendarEvent, canEdit: Bool, opensEmail: Bool, opensThread: Bool, goesBack: Bool) -> [Action] {
        var actions: [Action] = []
        if canEdit, !event.cancelled, event.canEditOccurrence || event.canEditSeries { actions.append(.edit) }
        if let url = safeLink(event.providerLink) { actions.append(.openProvider(title: providerTitle(url), url: url)) }
        if opensEmail { actions.append(.openEmail) } else if opensThread, !event.threadID.isEmpty { actions.append(.showThread) }
        if goesBack { actions.append(.backToThread) }
        return actions
    }

    /// "Open in Google Calendar", "Open in Outlook", "Open in iCloud", else the site's own name.
    static func providerTitle(_ url: URL) -> String {
        let host = (url.host ?? "").lowercased()
        func on(_ domain: String) -> Bool { host == domain || host.hasSuffix("." + domain) }
        let name: String
        if on("google.com") { name = "Google Calendar" }
        else if on("outlook.live.com") || on("outlook.office.com") || on("outlook.office365.com") { name = "Outlook" }
        else if on("icloud.com") { name = "iCloud" }
        else if on("fastmail.com") { name = "Fastmail" }
        else { name = host.hasPrefix("www.") ? String(host.dropFirst(4)) : host }
        return "Open in " + name
    }
}
