import Foundation
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// Reads Protocol/calendar-draft-v1 through the core (P7-t1, decision 11): the event editor's draft → the wire create
/// or its first problem. The input and expect are core-api-v1's `ValidateCalendarDraft` request and result without
/// `kind`: each input goes through the bridge as it is, and the editor's own path
/// (`CalendarEventDraft.wireCreate(zoomLink:calendars:rules:)` over `CoreCalendarRules`) must answer the same. On
/// macOS and the iOS simulator. The Go reader is core/calendar/admission's TestVectorCalendarDraft.
final class CalendarDraftVectorTests: CalendarCoreTestCase {
    private static let family = "calendar-draft-v1"

    private struct Draft: Decodable {
        let title: String
        let guests: [String]
        let location: String
        let notes: String
        let startInstant: Int64
        let endInstant: Int64
        let allDay: Bool
        let timeZone: String
        let `repeat`: NodeCalendarRepeat
        let meeting: String
        let calendarID: String
        let calendar: NodeCalendarCollection?
        let zoomLink: String?
    }

    private struct Input: Decodable {
        let draft: Draft
        let now: Int64
    }

    func testVectorDraft() throws {
        let file = "draft-v1.json"
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: file) { vector in
            // The core's own answer is the reader's.
            let request = try JSONDecoder().decode(CoreAPIV1.ValidateCalendarDraft.self, from: Self.withKind(vector.input))
            guard case .validateCalendarDraftResult(let answer) = try core.call(.validateCalendarDraft(request)) else {
                throw SwiftCapturedVectors.Unreadable(description: "[\(vector.id)] ValidateCalendarDraft answered another result")
            }
            let actual = try JSONDecoder().decode(ProtocolJSON.self, from: JSONEncoder().encode(answer)).removingKind()
            // The editor's path through the rules answers the same.
            let input = try vector.decodeInput(Input.self).draft
            let meeting: CalendarMeetingChoice
            switch input.meeting {
            case "none": meeting = .none
            case "google_meet": meeting = .googleMeet
            case "zoom": meeting = .zoom
            default: throw SwiftCapturedVectors.Unreadable(description: "[\(vector.id)] unknown meeting \(input.meeting)")
            }
            let draft = CalendarEventDraft(
                title: input.title, guests: input.guests, location: input.location, notes: input.notes,
                start: Self.date(input.startInstant), end: Self.date(input.endInstant), isAllDay: input.allDay,
                timezoneID: input.timeZone, repeat: input.repeat, meeting: meeting, calendarID: input.calendarID
            )
            let editor: ProtocolJSON
            do {
                let create = try draft.wireCreate(zoomLink: input.zoomLink, calendars: input.calendar.map { [$0] } ?? [], rules: rules)
                editor = .object(["create": try ProtocolJSON.decode(from: JSONEncoder().encode(create))])
            } catch let problem as CalendarEventDraftProblem {
                editor = .object(["problem": Self.json(problem)])
            }
            XCTAssertEqual(editor, actual, "[\(vector.id)] the editor's path disagrees with the core's answer")
            try SwiftCapturedVectors.check(actual, vector, family: Self.family, file: file)
        }
        XCTAssertGreaterThan(result.ran, 0)
        print("\(Self.family)/\(file): \(result.ran) case(s) run, \(result.skipped) pending skipped \(result.pendingIDs)")
    }

    /// The guest chips' check and the conversation prefill's filter (`CalendarEventDraft.isValidGuest`) stay in Swift:
    /// they run per chip on every render, where a core round trip each isn't worth it. They must agree with the core's
    /// guest rule (admission's validDraftGuest) on every guest the vector names, normalization included: each is
    /// asked alone in an otherwise valid draft.
    func testVectorGuestRuleAgreesWithTheCore() throws {
        var guests: [String] = []
        var valid: CoreAPIV1.ValidateCalendarDraft?
        _ = try ProtocolVectors.forEachCase(family: Self.family, file: "draft-v1.json") { vector in
            let request = try JSONDecoder().decode(CoreAPIV1.ValidateCalendarDraft.self, from: Self.withKind(vector.input))
            guests += request.draft.guests
            guard valid == nil, case .object(let expect) = vector.expect, expect["create"] != nil else { return }
            valid = request
        }
        var request = try XCTUnwrap(valid, "the vector has a draft the core takes")
        var asked = Set<String>()
        for guest in guests + ["x@y.z", "a@b", "a.@example.com", ".a@example.com", "a@example..com", "a b@example.com", "\u{0}@example.com"]
        where asked.insert(guest).inserted {
            request.draft.guests = [guest]
            guard case .validateCalendarDraftResult(let answer) = try core.call(.validateCalendarDraft(request)) else {
                return XCTFail("ValidateCalendarDraft answered another result")
            }
            let coreTakes = answer.problem?.code != .invalidGuest
            XCTAssertEqual(CalendarEventDraft.isValidGuest(guest), coreTakes, "the guest rule disagrees on \(guest.debugDescription)")
        }
        XCTAssertGreaterThan(asked.count, 20)
    }

    /// Settings › Calendars and the event form check the personal meeting link in Swift as it is typed
    /// (`PersonalMeetingLink`), and save what it makes of it: the core must take exactly those links, and send each as
    /// Swift wrote it. Every link the vector names is asked alone in an otherwise valid draft.
    func testVectorMeetingLinkRuleAgreesWithTheCore() throws {
        var links: [String] = []
        var valid: CoreAPIV1.ValidateCalendarDraft?
        _ = try ProtocolVectors.forEachCase(family: Self.family, file: "draft-v1.json") { vector in
            let request = try JSONDecoder().decode(CoreAPIV1.ValidateCalendarDraft.self, from: Self.withKind(vector.input))
            if let link = request.draft.zoomLink { links.append(link) }
            guard valid == nil, request.draft.meeting == .zoom, request.draft.location.isEmpty,
                  case .object(let expect) = vector.expect, expect["create"] != nil else { return }
            valid = request
        }
        var request = try XCTUnwrap(valid, "the vector has a meeting-link draft the core takes")
        var asked = Set<String>()
        for link in links + ["https://meet.google.com/abc-defg-hij", "https://user:pw@zoom.us/j/1", "https://zoom.us:8443/j/1", "not a url"]
        where asked.insert(link).inserted {
            request.draft.zoomLink = link
            guard case .validateCalendarDraftResult(let answer) = try core.call(.validateCalendarDraft(request)) else {
                return XCTFail("ValidateCalendarDraft answered another result")
            }
            let swift = PersonalMeetingLink.validated(link)
            XCTAssertEqual(swift != nil, answer.problem?.code != .noZoomLink, "the meeting link rule disagrees on \(link.debugDescription)")
            if let swift, let create = answer.create {
                XCTAssertEqual(create.location, swift.absoluteString, "the link sent for \(link.debugDescription)")
            }
        }
        XCTAssertGreaterThan(asked.count, 20)
    }

    /// The vector's input with the request's kind.
    private static func withKind(_ input: ProtocolJSON) throws -> Data {
        guard case .object(var object) = input else { throw SwiftCapturedVectors.Unreadable(description: "input isn't an object") }
        object["kind"] = .string("ValidateCalendarDraft")
        return try ProtocolJSON.object(object).data()
    }

    private static func date(_ milliseconds: Int64) -> Date {
        Date(timeIntervalSince1970: Double(milliseconds) / 1000)
    }

    /// core-api-v1's calendarDraftProblem.
    private static func json(_ problem: CalendarEventDraftProblem) -> ProtocolJSON {
        func code(_ code: String, _ extra: [String: ProtocolJSON] = [:]) -> ProtocolJSON {
            .object(extra.merging(["code": .string(code)]) { $1 })
        }
        switch problem {
        case .missingTitle: return code("missingTitle")
        case let .tooLong(field): return code("tooLong", ["field": .string(field)])
        case let .invalidCharacters(field): return code("invalidCharacters", ["field": .string(field)])
        case .endBeforeStart: return code("endBeforeStart")
        case .dateOutOfRange: return code("dateOutOfRange")
        case .tooManyGuests: return code("tooManyGuests")
        case let .invalidGuest(guest): return code("invalidGuest", ["guest": .string(guest)])
        case .noCalendar: return code("noCalendar")
        case .meetUnavailable: return code("meetUnavailable")
        case .noZoomLink: return code("noZoomLink")
        case .invalidTimeZone: return code("invalidTimeZone")
        }
    }
}

private extension ProtocolJSON {
    static func decode(from data: Data) throws -> ProtocolJSON {
        try JSONDecoder().decode(ProtocolJSON.self, from: data)
    }

    func removingKind() -> ProtocolJSON {
        guard case .object(var object) = self else { return self }
        object["kind"] = nil
        return .object(object)
    }
}
