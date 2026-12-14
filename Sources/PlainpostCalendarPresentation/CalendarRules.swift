import Foundation
import PlainpostCore
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// An event's (or an invitation's, or the editor's) start and end placed in a view zone (phase 7 decision 11): the
/// instants and, for a date, its days in the view (end exclusive). The core resolves them
/// (`core/calendar.ResolveTimes`, pinned by calendar-time-v1); the apps draw by these, never by a date rule of
/// their own.
public struct CalendarResolvedTimes: Equatable, Hashable, Sendable {
    public let start: Date
    public let end: Date
    /// `YYYY-MM-DD` for a date (all-day) start, else nil.
    public let startDay: String?
    public let endDay: String?

    public init(start: Date, end: Date, startDay: String? = nil, endDay: String? = nil) {
        self.start = start
        self.end = end
        self.startDay = startDay
        self.endDay = endDay
    }

    /// A date (all-day) span.
    public var isAllDay: Bool { startDay != nil }
}

/// A window's event with its resolved times: what the week, the day and the agenda lay out.
public struct CalendarTimedEvent: Equatable, Sendable {
    public let event: NodeCalendarEvent
    public let times: CalendarResolvedTimes

    public init(event: NodeCalendarEvent, times: CalendarResolvedTimes) {
        self.event = event
        self.times = times
    }

    public var id: String { event.id }
    public var start: Date { times.start }
    public var end: Date { times.end }
}

/// What a draft is saved as: the wire create, or the first problem in the editor's order.
public enum CalendarDraftVerdict: Equatable, Sendable {
    case create(NodeCalendarCreate)
    case problem(CalendarEventDraftProblem)
}

/// The core couldn't be asked (no core installed, or it failed): nothing is saved and nothing is drawn by a guess.
public struct CalendarRulesUnavailable: Error, Equatable, Sendable {
    public let reason: String
    public init(_ reason: String) { self.reason = reason }
}

/// The twinned calendar rules the apps ask the core for (decision 11): the editor's validation and wire create
/// (`ValidateCalendarDraft`) and the one date rule (`ResolveCalendarTimes`). Injected: the hosts install a
/// `CoreCalendarRules` over their core (`CalendarRulesHost.install`), tests theirs.
public protocol CalendarRules: Sendable {
    /// The draft's wire create or first problem. `calendar` is the chosen calendar (nil: none). Throws
    /// `CalendarRulesUnavailable` when the core can't answer.
    func validate(_ draft: CalendarEventDraft, zoomLink: String?, calendar: NodeCalendarCollection?, now: Date) throws -> CalendarDraftVerdict
    /// Each span placed in `viewTimeZone`, in order; nil for a span the core refuses (or can't be asked about).
    func resolve(_ spans: [(start: NodeCalendarTime, end: NodeCalendarTime)], viewTimeZone: TimeZone) -> [CalendarResolvedTimes?]
}

#if DEBUG
/// A test target's rules, found by name under XCTest (as PlainpostDB's test reader bootstrap is): the class
/// `PlainpostCoreTestCalendarRules` in PlainpostCoreTestSupport answers through a test reader core.
@objc public protocol CalendarRulesTestBootstrapping {
    static func installCalendarRules()
}
#endif

/// The rules the shared views and models use. Both hosts install a core-backed one when their runtime starts
/// (`PlainpostAppRuntime`); until then nothing resolves and nothing validates.
public enum CalendarRulesHost {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var installed: (any CalendarRules)?

    public static func install(_ rules: any CalendarRules) {
        lock.withLock { installed = rules }
    }

    public static var current: any CalendarRules {
        if let rules = lock.withLock({ installed }) { return rules }
        #if DEBUG
        if NSClassFromString("XCTestCase") != nil,
           let bootstrap = NSClassFromString("PlainpostCoreTestCalendarRules") as? CalendarRulesTestBootstrapping.Type {
            bootstrap.installCalendarRules()
            if let rules = lock.withLock({ installed }) { return rules }
        }
        #endif
        return UnavailableCalendarRules()
    }
}

private struct UnavailableCalendarRules: CalendarRules {
    func validate(_ draft: CalendarEventDraft, zoomLink: String?, calendar: NodeCalendarCollection?, now: Date) throws -> CalendarDraftVerdict {
        throw CalendarRulesUnavailable("No core answers the calendar's rules.")
    }

    func resolve(_ spans: [(start: NodeCalendarTime, end: NodeCalendarTime)], viewTimeZone: TimeZone) -> [CalendarResolvedTimes?] {
        Array(repeating: nil, count: spans.count)
    }
}

/// Resolving through the installed rules.
public enum CalendarTimes {
    /// The events whose times resolve in `calendar`'s zone, in order (one request for those not yet known).
    public static func timed(_ events: [NodeCalendarEvent], calendar: Calendar, rules: any CalendarRules = CalendarRulesHost.current) -> [CalendarTimedEvent] {
        let times = rules.resolve(events.map { ($0.start, $0.end) }, viewTimeZone: calendar.timeZone)
        return zip(events, times).compactMap { event, times in times.map { CalendarTimedEvent(event: event, times: $0) } }
    }

    /// `timed`, with the times a window already carries (the core resolved them for the window, P7-u1): only the
    /// events `known` lacks are asked of the rules. `known` is keyed by `spanKey` in `zone`, the view zone's name as
    /// the window named it (Foundation may name a zone otherwise: "UTC" is "GMT").
    public static func timed(
        _ events: [NodeCalendarEvent], calendar: Calendar, known: [String: CalendarResolvedTimes], zone: String,
        rules: any CalendarRules = CalendarRulesHost.current
    ) -> [CalendarTimedEvent] {
        guard !known.isEmpty else { return timed(events, calendar: calendar, rules: rules) }
        let missing = events.filter { known[spanKey(start: $0.start, end: $0.end, zone: zone)] == nil }
        let asked = missing.isEmpty ? [] : rules.resolve(missing.map { ($0.start, $0.end) }, viewTimeZone: calendar.timeZone)
        var resolved = known
        for (event, times) in zip(missing, asked) {
            if let times { resolved[spanKey(start: event.start, end: event.end, zone: zone)] = times }
        }
        return events.compactMap { event in
            resolved[spanKey(start: event.start, end: event.end, zone: zone)].map { CalendarTimedEvent(event: event, times: $0) }
        }
    }

    /// What a span's resolution is known by in a zone: the times depend on the span and the zone alone.
    public static func spanKey(start: NodeCalendarTime, end: NodeCalendarTime, zone: String) -> String {
        [zone, start.kind.rawValue, start.value, start.timezone, end.kind.rawValue, end.value, end.timezone].joined(separator: "\u{1F}")
    }

    /// Resolves `events`' times in `zone` off the calling actor, so that the next `timed` or `resolve` of them answers
    /// from the rules' cache: a window or page is resolved before it is published, and the views never wait for the
    /// core while they draw.
    public static func prepare(_ events: [NodeCalendarEvent], zone: TimeZone, rules: any CalendarRules = CalendarRulesHost.current) async {
        await prepare(spans: events.map { ($0.start, $0.end) }, zone: zone, rules: rules)
    }

    /// `prepare` for spans (a time alone, as `instant` asks: the span from it to itself).
    public static func prepare(
        spans: [(start: NodeCalendarTime, end: NodeCalendarTime)], zone: TimeZone, rules: any CalendarRules = CalendarRulesHost.current
    ) async {
        guard !spans.isEmpty else { return }
        await Task.detached(priority: .userInitiated) { _ = rules.resolve(spans, viewTimeZone: zone) }.value
    }

    /// A start and end in `calendar`'s zone, or nil when the core refuses either.
    public static func resolve(start: NodeCalendarTime, end: NodeCalendarTime, calendar: Calendar, rules: any CalendarRules = CalendarRulesHost.current) -> CalendarResolvedTimes? {
        rules.resolve([(start, end)], viewTimeZone: calendar.timeZone).first ?? nil
    }

    /// One time's instant in `calendar`'s zone (a date: its first instant there), or nil when the core refuses it.
    public static func instant(_ time: NodeCalendarTime, calendar: Calendar, rules: any CalendarRules = CalendarRulesHost.current) -> Date? {
        resolve(start: time, end: time, calendar: calendar, rules: rules)?.start
    }
}

/// The rules answered by a core (`ValidateCalendarDraft`, `ResolveCalendarTimes`; pure calls, any role). `callRaw`
/// takes and answers core-api-v1 envelopes: the host's reader core (`SQLiteMailStore.coreReads(_:).reader`), or a
/// test's core. Resolutions are kept per span and zone for the process (the views ask on every layout pass): the rule
/// is pure, so every core answers a span alike, and a host that installs new rules (a new runtime, another test's
/// store) keeps what was resolved instead of asking again from a view's body. The last verdict per draft is kept
/// per instance (the form asks while the user types).
public final class CoreCalendarRules: CalendarRules, @unchecked Sendable {
    private let callRaw: @Sendable (Data) throws -> Data
    private let lock = NSLock()
    private var lastVerdict: (key: VerdictKey, verdict: CalendarDraftVerdict)?
    private static let timesLock = NSLock()
    nonisolated(unsafe) private static var times: [String: CalendarResolvedTimes?] = [:]
    private static let maximumKeptTimes = 8192

    private struct VerdictKey: Equatable {
        let draft: CalendarEventDraft
        let zoomLink: String?
        let calendar: NodeCalendarCollection?
    }

    public init(callRaw: @escaping @Sendable (Data) throws -> Data) {
        self.callRaw = callRaw
    }

    private func call(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        let raw = try callRaw(try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request)))
        let response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        guard response.ok, let result = response.result else {
            throw CalendarRulesUnavailable(response.error.map { "\($0.code.rawValue): \($0.message)" } ?? "The core gave no answer.")
        }
        return result
    }

    // MARK: ValidateCalendarDraft

    public func validate(_ draft: CalendarEventDraft, zoomLink: String?, calendar: NodeCalendarCollection?, now: Date) throws -> CalendarDraftVerdict {
        let key = VerdictKey(draft: draft, zoomLink: zoomLink, calendar: calendar)
        if let last = lock.withLock({ lastVerdict }), last.key == key { return last.verdict }
        let request = CoreAPIV1.ValidateCalendarDraft(draft: Self.wire(draft, zoomLink: zoomLink, calendar: calendar), now: Self.milliseconds(now))
        guard case .validateCalendarDraftResult(let result) = try call(.validateCalendarDraft(request)) else {
            throw CalendarRulesUnavailable("The core answered ValidateCalendarDraft with another result.")
        }
        let verdict: CalendarDraftVerdict
        if let problem = result.problem {
            verdict = .problem(try Self.problem(problem))
        } else if let create = result.create {
            verdict = .create(try Self.create(create))
        } else {
            throw CalendarRulesUnavailable("The core answered ValidateCalendarDraft with neither a create nor a problem.")
        }
        lock.withLock { lastVerdict = (key, verdict) }
        return verdict
    }

    private static func milliseconds(_ date: Date) -> Int {
        Int((date.timeIntervalSince1970 * 1000).rounded(.down))
    }

    private static func wire(_ draft: CalendarEventDraft, zoomLink: String?, calendar: NodeCalendarCollection?) -> CoreAPIV1.CalendarDraft {
        let meeting: CoreAPIV1.CalendarDraftMeeting = switch draft.meeting {
        case .none: .none
        case .googleMeet: .googleMeet
        case .zoom: .zoom
        }
        return CoreAPIV1.CalendarDraft(
            title: draft.title, guests: draft.guests, location: draft.location, notes: draft.notes,
            startInstant: milliseconds(draft.start), endInstant: milliseconds(draft.end), allDay: draft.isAllDay,
            timeZone: draft.timezoneID, repeat: CoreAPIV1.CalendarWireRepeat(rawValue: draft.repeat.rawValue) ?? .none,
            meeting: meeting, calendarID: draft.calendarID,
            calendar: calendar.map {
                CoreAPIV1.CalendarWireCollection(
                    id: $0.id, name: $0.name, color: $0.color, timezone: $0.timezone, writable: $0.writable,
                    scheduling: $0.scheduling, meet: $0.meet)
            },
            zoomLink: zoomLink)
    }

    /// core-api-v1's calendarDraftProblem, as the editor names it.
    private static func problem(_ problem: CoreAPIV1.CalendarDraftProblem) throws -> CalendarEventDraftProblem {
        switch problem.code {
        case .missingTitle: return .missingTitle
        case .tooLong: return .tooLong(try field(problem))
        case .invalidCharacters: return .invalidCharacters(try field(problem))
        case .endBeforeStart: return .endBeforeStart
        case .dateOutOfRange: return .dateOutOfRange
        case .tooManyGuests: return .tooManyGuests
        case .invalidGuest:
            guard let guest = problem.guest else { throw CalendarRulesUnavailable("invalidGuest without its guest") }
            return .invalidGuest(guest)
        case .noCalendar: return .noCalendar
        case .meetUnavailable: return .meetUnavailable
        case .noZoomLink: return .noZoomLink
        case .invalidTimeZone: return .invalidTimeZone
        }
    }

    private static func field(_ problem: CoreAPIV1.CalendarDraftProblem) throws -> String {
        guard let field = problem.field else { throw CalendarRulesUnavailable("\(problem.code.rawValue) without its field") }
        return field.rawValue
    }

    private static func create(_ create: CoreAPIV1.CalendarWireCreate) throws -> NodeCalendarCreate {
        func time(_ time: CoreAPIV1.CalendarWireTime) throws -> NodeCalendarTime {
            guard let kind = NodeCalendarTimeKind(rawValue: time.kind.rawValue) else { throw CalendarRulesUnavailable("time kind \(time.kind)") }
            return NodeCalendarTime(kind: kind, value: time.value, timezone: time.timezone)
        }
        guard let repeatRule = NodeCalendarRepeat(rawValue: create.repeat.rawValue),
              let conference = NodeCalendarConference(rawValue: create.conference.rawValue) else {
            throw CalendarRulesUnavailable("an unknown repeat or conference")
        }
        return NodeCalendarCreate(
            calendarID: create.calendarID, title: create.title, location: create.location, notes: create.notes,
            start: try time(create.start), end: try time(create.end), repeat: repeatRule, guests: create.guests,
            conference: conference)
    }

    // MARK: ResolveCalendarTimes

    public func resolve(_ spans: [(start: NodeCalendarTime, end: NodeCalendarTime)], viewTimeZone: TimeZone) -> [CalendarResolvedTimes?] {
        let zone = viewTimeZone.identifier
        let keys = spans.map { Self.key($0.start, $0.end, zone) }
        var known = Self.timesLock.withLock { keys.map { Self.times[$0] } }
        var missing: [Int] = []
        var seen = Set<String>()
        for index in known.indices where known[index] == nil && seen.insert(keys[index]).inserted { missing.append(index) }
        if !missing.isEmpty {
            // At most the request's bound per call.
            var answered: [String: CalendarResolvedTimes?] = [:]
            for batch in stride(from: 0, to: missing.count, by: 2000).map({ Array(missing[$0..<min($0 + 2000, missing.count)]) }) {
                guard let answers = try? ask(batch.map { spans[$0] }, zone: zone), answers.count == batch.count else { continue }
                for (index, answer) in zip(batch, answers) { answered[keys[index]] = .some(answer) }
            }
            Self.timesLock.withLock {
                if Self.times.count + answered.count > Self.maximumKeptTimes { Self.times.removeAll(keepingCapacity: true) }
                Self.times.merge(answered) { $1 }
            }
            for index in known.indices where known[index] == nil { known[index] = answered[keys[index]] }
        }
        return known.map { $0 ?? nil }
    }

    private func ask(_ spans: [(start: NodeCalendarTime, end: NodeCalendarTime)], zone: String) throws -> [CalendarResolvedTimes?] {
        func value(_ time: NodeCalendarTime) -> CoreAPIV1.CalendarTimeValue {
            CoreAPIV1.CalendarTimeValue(kind: time.kind == .date ? .date : .dateTime, value: time.value, timezone: time.timezone)
        }
        let request = CoreAPIV1.ResolveCalendarTimes(
            viewTimeZone: zone, spans: spans.map { CoreAPIV1.CalendarTimeSpan(start: value($0.start), end: value($0.end)) })
        guard case .resolveCalendarTimesResult(let result) = try call(.resolveCalendarTimes(request)) else {
            throw CalendarRulesUnavailable("The core answered ResolveCalendarTimes with another result.")
        }
        return result.spans.map { span in
            guard span.refused == nil, let start = span.startInstant, let end = span.endInstant else { return nil }
            return CalendarResolvedTimes(
                start: Date(timeIntervalSince1970: Double(start) / 1000), end: Date(timeIntervalSince1970: Double(end) / 1000),
                startDay: span.startDay, endDay: span.endDay)
        }
    }

    private static func key(_ start: NodeCalendarTime, _ end: NodeCalendarTime, _ zone: String) -> String {
        [zone, start.kind.rawValue, start.value, start.timezone, end.kind.rawValue, end.value, end.timezone].joined(separator: "\u{1F}")
    }
}
