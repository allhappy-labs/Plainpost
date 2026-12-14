import Foundation
import PlainpostCalendarPresentation
import PlainpostCoreBridge
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// Reads Protocol/calendar-time-v1 through the core (P7-t1, decision 11): an event's start and end CalendarTimes in a
/// view zone → instants and, for an all-day event, its days, as the apps resolve them (`CoreCalendarRules`, the
/// core's `ResolveCalendarTimes`), on macOS and the iOS simulator. The Go reader is core/calendar's
/// TestVectorCalendarTime (`ResolveTimes`, which the merged window uses too).
final class CalendarTimeVectorTests: CalendarCoreTestCase {
    private static let family = "calendar-time-v1"

    private struct Input: Decodable {
        let start: NodeCalendarTime
        let end: NodeCalendarTime
        let viewTimeZone: String
    }

    func testVectorTime() throws {
        let file = "time-v1.json"
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: file) { vector in
            let input = try vector.decodeInput(Input.self)
            // The core's own answer is the reader's: the span as ResolveCalendarTimes answers it.
            let actual = try coreSpan(input)
            try SwiftCapturedVectors.check(actual, vector, family: Self.family, file: file)
            // And the apps' rules read it the same: nil exactly when refused, else the same instants and days.
            let view = try SwiftCapturedVectors.timeZone(input.viewTimeZone)
            let times = rules.resolve([(input.start, input.end)], viewTimeZone: view).first ?? nil
            if case .object(let object) = actual, object["refused"] == nil {
                let expected = try XCTUnwrap(times, "[\(vector.id)] the rules refused what the core resolved")
                XCTAssertEqual(.integer(Self.milliseconds(expected.start)), object["startInstant"], vector.id)
                XCTAssertEqual(.integer(Self.milliseconds(expected.end)), object["endInstant"], vector.id)
                XCTAssertEqual(expected.startDay.map(ProtocolJSON.string), object["startDay"], vector.id)
                XCTAssertEqual(expected.endDay.map(ProtocolJSON.string), object["endDay"], vector.id)
            } else {
                XCTAssertNil(times, "[\(vector.id)] the rules resolved what the core refused")
            }
        }
        XCTAssertGreaterThan(result.ran, 0)
        print("\(Self.family)/\(file): \(result.ran) case(s) run, \(result.skipped) pending skipped \(result.pendingIDs)")
    }

    private static func milliseconds(_ date: Date) -> Int64 {
        Int64((date.timeIntervalSince1970 * 1000).rounded())
    }

    /// The span through the bridge, as JSON.
    private func coreSpan(_ input: Input) throws -> ProtocolJSON {
        func value(_ time: NodeCalendarTime) -> CoreAPIV1.CalendarTimeValue {
            CoreAPIV1.CalendarTimeValue(kind: time.kind == .date ? .date : .dateTime, value: time.value, timezone: time.timezone)
        }
        let result = try core.call(.resolveCalendarTimes(.init(
            viewTimeZone: input.viewTimeZone, spans: [.init(start: value(input.start), end: value(input.end))])))
        guard case .resolveCalendarTimesResult(let answer) = result, answer.spans.count == 1 else {
            throw SwiftCapturedVectors.Unreadable(description: "ResolveCalendarTimes answered \(result)")
        }
        return try JSONDecoder().decode(ProtocolJSON.self, from: JSONEncoder().encode(answer.spans[0]))
    }

}
