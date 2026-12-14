import Foundation
import PlainpostCore
import PlainpostNodeTransport

/// The email a new event came from (the chip in the form). Only the synced link to the email
/// uses it; nothing of it goes into the provider event.
public struct CalendarEventSourceEmail: Codable, Equatable, Sendable {
    public let messageID: String
    public let accountID: String
    public let subject: String

    public init(messageID: String, accountID: String, subject: String) {
        self.messageID = messageID
        self.accountID = accountID
        self.subject = subject
    }
}

/// Why a draft can't be saved.
public enum CalendarEventDraftProblem: Error, Equatable, Sendable {
    case missingTitle
    /// Over the limit of a field (`title`, `location` or `notes`).
    case tooLong(String)
    /// A control character in a one-line field (`title` or `location`).
    case invalidCharacters(String)
    case endBeforeStart
    /// A start outside 1970...2100, or longer than the Sync Node allows.
    case dateOutOfRange
    case tooManyGuests
    case invalidGuest(String)
    case noCalendar
    case meetUnavailable
    case noZoomLink
    case invalidTimeZone
}

/// What the event form edits. Pure: slots, the conversation prefill, repeat presets. Its validation and the
/// conversion to the wire `create` are the core's (an injected `CalendarRules`). Shared by both apps.
public struct CalendarEventDraft: Codable, Equatable, Sendable {
    /// What the Sync Node takes (`create_service.go`), tighter than the wire's own bounds: the form's copy. The core
    /// checks them (`ValidateCalendarDraft`).
    public static let maximumGuests = 50
    public static let maximumConversationGuests = 50
    public static let maximumTitle = 1024
    public static let maximumLocation = 4096
    public static let maximumNotes = 16_000
    /// In UTF-8 bytes, as the Node counts (the conversation prefill's filter; the core checks what is saved).
    private static let maximumGuestLength = 320

    public var title: String
    public var guests: [String]
    public var location: String
    public var notes: String
    public var start: Date
    public var end: Date
    public var isAllDay: Bool
    public var timezoneID: String
    public var `repeat`: NodeCalendarRepeat
    public var meeting: CalendarMeetingChoice
    public var calendarID: String
    /// The connection `calendarID` is on: two accounts can name a calendar alike (a Google calendar ID, P7-g2), so the
    /// form keys its choice by both. Nil: the first writable calendar of that ID (a draft from before, Ask Mail's).
    public var connectionID: String?
    public var sourceEmail: CalendarEventSourceEmail?
    /// Its guests came from a conversation, with or without a link back to it.
    public var isFromConversation = false

    public init(
        title: String = "", guests: [String] = [], location: String = "", notes: String = "",
        start: Date, end: Date, isAllDay: Bool = false, timezoneID: String,
        repeat: NodeCalendarRepeat = .none, meeting: CalendarMeetingChoice = .none, calendarID: String = "",
        sourceEmail: CalendarEventSourceEmail? = nil
    ) {
        self.title = title
        self.guests = guests
        self.location = location
        self.notes = notes
        self.start = start
        self.end = end
        self.isAllDay = isAllDay
        self.timezoneID = timezoneID
        self.repeat = `repeat`
        self.meeting = meeting
        self.calendarID = calendarID
        self.sourceEmail = sourceEmail
    }

    public static func slot(_ slot: CalendarSlot, timezoneID: String) -> CalendarEventDraft {
        CalendarEventDraft(start: slot.start, end: slot.end, isAllDay: slot.isAllDay, timezoneID: timezoneID)
    }

    /// B in a conversation: the subject without reply and forward prefixes, the thread's people
    /// without any address of the user's, the next half hour. Notes stay empty: no mail text
    /// goes into a provider event.
    public static func fromConversation(
        subject: String, participants: [String], ownAddresses: Set<String>,
        messageID: String, accountID: String, now: Date, timezoneID: String
    ) -> CalendarEventDraft {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: timezoneID) ?? .current
        let own = Set(ownAddresses.map(EmailAddress.normalized))
        let others = unique(participants.map(EmailAddress.normalized)).filter { !own.contains($0) && isValidGuest($0) && !AutomatedAddress.isNotAPerson($0) }
        var draft = Self.slot(.nextHalfHour(after: now, calendar: calendar), timezoneID: timezoneID)
        draft.title = title(fromSubject: subject)
        draft.guests = Array(others.prefix(maximumConversationGuests))
        draft.sourceEmail = CalendarEventSourceEmail(messageID: messageID, accountID: accountID, subject: subject)
        draft.isFromConversation = true
        return draft
    }

    /// The subject with any run of leading `Re:`, `Fwd:`, `Fw:`, `AW:` or `WG:` removed.
    /// (`MailThreading.normalizedSubject` lowercases and knows only the English prefixes.)
    public static func title(fromSubject subject: String) -> String {
        // Folded headers leave line breaks and tabs; other control characters are noise.
        subject.replacingOccurrences(of: #"\s*\p{Cc}+\s*"#, with: " ", options: .regularExpression)
            .replacingOccurrences(of: "  ", with: " ")
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .replacingOccurrences(
                of: #"^(?:(?:re|fwd?|aw|wg)\s*(?:\[[0-9]+\])?\s*:\s*)+"#, with: "",
                options: [.regularExpression, .caseInsensitive]
            )
            .trimmingCharacters(in: .whitespacesAndNewlines)
    }

    /// One address, already normalized or not, that can be invited: a dot-atom on each side of the @ with a dotted
    /// domain. The core's guest rule (admission's validDraftGuest) decides what is saved; this local copy filters the
    /// conversation prefill and marks chips on every render, and CalendarDraftVectorTests'
    /// testVectorGuestRuleAgreesWithTheCore pins it to the core's answer on calendar-draft-v1's guests.
    public static func isValidGuest(_ value: String) -> Bool {
        let address = EmailAddress.normalized(value)
        let parts = address.split(separator: "@", omittingEmptySubsequences: false)
        guard address.utf8.count <= maximumGuestLength, parts.count == 2, parts[1].contains(".") else { return false }
        let atext = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "!#$%&'*+-/=?^_`{|}~"))
        func isDotAtom(_ text: Substring, allowed: CharacterSet) -> Bool {
            text.split(separator: ".", omittingEmptySubsequences: false).allSatisfy { atom in
                !atom.isEmpty && atom.unicodeScalars.allSatisfy { !$0.isASCII || allowed.contains($0) }
            }
        }
        return isDotAtom(parts[0], allowed: atext) && isDotAtom(parts[1], allowed: atext)
    }

    /// The first problem in the way of saving, or nil. The rules are the core's (`ValidateCalendarDraft`, phase 7
    /// decision 11: the Sync Node's create admission, pinned by calendar-draft-v1). When the core can't be asked,
    /// `noCalendar`: the form can't save, and says so.
    public func problem(
        zoomLink: String?, calendars: [NodeCalendarCollection], rules: any CalendarRules = CalendarRulesHost.current, now: Date = Date()
    ) -> CalendarEventDraftProblem? {
        do {
            _ = try wireCreate(zoomLink: zoomLink, calendars: calendars, rules: rules, now: now)
            return nil
        } catch let problem as CalendarEventDraftProblem {
            return problem
        } catch {
            return .noCalendar
        }
    }

    /// The meeting links a calendar offers: Google Meet only where Google allows it.
    public static func meetingChoices(for calendar: NodeCalendarCollection?) -> [CalendarMeetingChoice] {
        calendar?.meet == true ? [.none, .googleMeet, .zoom] : [.none, .zoom]
    }

    /// Picks the calendar (on `connectionID`, when known); a meeting link it doesn't offer falls back to none.
    public mutating func choose(calendar: NodeCalendarCollection, connectionID: String? = nil) {
        calendarID = calendar.id
        self.connectionID = connectionID
        if !Self.meetingChoices(for: calendar).contains(meeting) { meeting = .none }
    }

    /// The repeat menu, in order, for this draft's start in its own zone.
    public func repeatChoices(calendar: Calendar) -> [(NodeCalendarRepeat, String)] {
        var calendar = calendar
        calendar.locale = Locale(identifier: "en_US_POSIX")
        if let zone = TimeZone(identifier: timezoneID) { calendar.timeZone = zone }
        let parts = calendar.dateComponents([.weekday, .day], from: start)
        let weekday = calendar.weekdaySymbols[(parts.weekday ?? 1) - 1]
        return [(.none, "Does not repeat"), (.daily, "Every day")]
            + (isOnAWeekend ? [] : [(.weekdays, "Every weekday")])
            + [
            (.weekly, "Every week on \(weekday)"),
            (.monthly, "Every month on day \(parts.day ?? 1)"),
            (.yearly, "Every year"),
        ]
    }

    private var isOnAWeekend: Bool {
        var calendar = Calendar(identifier: .gregorian)
        if let zone = TimeZone(identifier: timezoneID) { calendar.timeZone = zone }
        return [1, 7].contains(calendar.component(.weekday, from: start))
    }

    /// The wire `create`, through the core (`ValidateCalendarDraft`): the trimmed text, whole-second times or an
    /// all-day draft's whole days, normalised guests; Zoom adds its link to an empty Location and as the first notes
    /// line, Google Meet is requested from the Node. Throws `CalendarEventDraftProblem`, or `CalendarRulesUnavailable`
    /// when the core can't be asked.
    public func wireCreate(
        zoomLink: String?, calendars: [NodeCalendarCollection], rules: any CalendarRules = CalendarRulesHost.current, now: Date = Date()
    ) throws -> NodeCalendarCreate {
        switch try rules.validate(self, zoomLink: zoomLink, calendar: calendars.first { $0.id == calendarID }, now: now) {
        case .create(let create): return create
        case .problem(let problem): throw problem
        }
    }

    /// Whether the event runs past its start's day, in its own time zone. An all-day end and a
    /// timed end at midnight are exclusive: 23:30 – 00:00 and a one-day all-day event stay on
    /// one day.
    public var spansDays: Bool {
        guard let zone = CalendarTimeZone.named(timezoneID) else { return false }
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = zone
        let lastInstant = end > start ? end.addingTimeInterval(-1) : end
        return !calendar.isDate(start, inSameDayAs: lastInstant)
    }

    /// A new start keeps the event's length.
    public mutating func moveStart(to newStart: Date) {
        end = newStart.addingTimeInterval(end.timeIntervalSince(start))
        start = newStart
        if `repeat` == .weekdays, isOnAWeekend { `repeat` = .none }
    }

    /// All day covers the start's day; back from all day, the event is 30 minutes from `time`,
    /// the wall time it had before.
    public mutating func setAllDay(_ allDay: Bool, restoring time: (hour: Int, minute: Int)? = nil) {
        guard allDay != isAllDay, let zone = TimeZone(identifier: timezoneID) else { return }
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = zone
        isAllDay = allDay
        let day = calendar.startOfDay(for: start)
        if allDay {
            start = day
            end = calendar.date(byAdding: .day, value: 1, to: day) ?? day.addingTimeInterval(86_400)
        } else {
            let wall = time ?? (hour: 9, minute: 0)
            start = calendar.date(bySettingHour: wall.hour, minute: wall.minute, second: 0, of: day) ?? day
            end = start.addingTimeInterval(30 * 60)
        }
    }

    private static func unique(_ values: [String]) -> [String] {
        var seen = Set<String>()
        return values.filter { seen.insert($0).inserted }
    }
}

/// A calendar as the synced preferences name it (`CalendarPreferences.defaultCalendarID`, `lastCalendarID`): by its
/// account and its ID, since two accounts can name a calendar alike (Google calendar IDs, P7-g2). A connection ID
/// would not do: a Direct account's connections are each device's own, the account is the same on every device.
/// Stored as `account:<accountID>:calendar:<calendarID>`; a value from before is the bare calendar ID, which still
/// names the first writable calendar of that ID.
public struct CalendarChoiceKey: Equatable, Hashable, Sendable {
    /// Empty for a value from before (any account).
    public var accountID: String
    public var calendarID: String

    public init(accountID: String, calendarID: String) {
        self.accountID = accountID
        self.calendarID = calendarID
    }

    private static let accountPrefix = "account:"
    private static let calendarMarker = ":calendar:"

    /// Reads a stored value; empty is no choice.
    public init?(stored: String) {
        guard !stored.isEmpty else { return nil }
        if stored.hasPrefix(Self.accountPrefix),
           let marker = stored.range(of: Self.calendarMarker, range: stored.index(stored.startIndex, offsetBy: Self.accountPrefix.count)..<stored.endIndex) {
            let account = String(stored[stored.index(stored.startIndex, offsetBy: Self.accountPrefix.count)..<marker.lowerBound])
            let calendar = String(stored[marker.upperBound...])
            if !account.isEmpty, !calendar.isEmpty {
                self.init(accountID: account, calendarID: calendar)
                return
            }
        }
        self.init(accountID: "", calendarID: stored)
    }

    /// The stored form: the account and the calendar, or the bare ID when the account isn't known.
    public var stored: String {
        accountID.isEmpty || accountID.contains(":") ? calendarID : Self.accountPrefix + accountID + Self.calendarMarker + calendarID
    }

    /// Whether `calendarID` on a connection of `accountID` is this calendar.
    public func names(calendarID: String, accountID: String) -> Bool {
        self.calendarID == calendarID && (self.accountID.isEmpty || self.accountID == accountID)
    }
}

/// The calendar a new event starts on.
public enum CalendarDefaultCalendar {
    /// One writable calendar and the connection it is on.
    public struct Choice: Equatable, Sendable {
        public let connection: NodeCalendarConnection
        public let collection: NodeCalendarCollection
    }

    /// Among writable calendars of enabled connections: the one chosen in Settings, else the last used, else the Google
    /// primary, else the first. `chosen` and `lastUsed` are stored `CalendarChoiceKey`s; `accounts` says each
    /// connection's account (a connection missing from it is the empty account, matched only by a bare ID). The wire
    /// has no "primary" flag: Google names the primary calendar after the account until someone renames it, so that is
    /// what is matched.
    public static func chooseCalendar(
        chosen: String? = nil, lastUsed: String?, connections: [NodeCalendarConnection], accounts: [String: String] = [:]
    ) -> Choice? {
        let enabled = connections.filter(\.enabled)
        let writable = enabled.flatMap { connection in connection.calendars.filter(\.writable).map { Choice(connection: connection, collection: $0) } }
        for stored in [chosen, lastUsed] {
            guard let key = stored.flatMap(CalendarChoiceKey.init(stored:)) else { continue }
            if let choice = writable.first(where: { key.names(calendarID: $0.collection.id, accountID: accounts[$0.connection.id] ?? "") }) {
                return choice
            }
        }
        for connection in enabled where connection.kind == .google {
            let owner = EmailAddress.normalized(connection.attendeeAddress)
            if let primary = connection.calendars.first(where: { $0.writable && !owner.isEmpty && EmailAddress.normalized($0.name) == owner }) {
                return Choice(connection: connection, collection: primary)
            }
        }
        return writable.first
    }

    /// `chooseCalendar`'s calendar alone.
    public static func choose(
        chosen: String? = nil, lastUsed: String?, connections: [NodeCalendarConnection], accounts: [String: String] = [:]
    ) -> NodeCalendarCollection? {
        chooseCalendar(chosen: chosen, lastUsed: lastUsed, connections: connections, accounts: accounts)?.collection
    }
}
