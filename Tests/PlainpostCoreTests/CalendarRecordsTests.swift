import Foundation
import XCTest
@testable import PlainpostCore

final class CalendarRecordsTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private func link(eventID: String = "event-1", subject: String = "Budget") -> CalendarEventLink {
        CalendarEventLink(eventID: eventID, messageID: "<m@x.com>", accountID: "acc", subject: subject, createdAt: now)
    }

    func testPreferencesPayloadIsCanonical() throws {
        let preferences = CalendarPreferences(zoomLink: "https://zoom.us/j/1", defaultCalendarID: "main", lastCalendarID: "cal", lastMeeting: .googleMeet, updatedAt: now)
        let payload = try CalendarPreferencesRecordV1.encode(preferences)
        XCTAssertEqual(
            String(decoding: payload, as: UTF8.self),
            #"{"defaultCalendarID":"main","kind":"calendar_preferences.v1","lastCalendarID":"cal","lastMeeting":"google_meet","updatedAt":"2027-01-15T08:00:00Z"}"#,
            "the last-used choices don't carry the Zoom link: a stale device's save can't overwrite it"
        )
        XCTAssertEqual(try CalendarPreferencesRecordV1.decode(payload).lastCalendarID, "cal")
        XCTAssertEqual(try CalendarPreferencesRecordV1.decode(payload).defaultCalendarID, "main")
        let zoom = try CalendarPreferencesRecordV1.encodeZoomLink(preferences.zoomLink, updatedAt: now)
        XCTAssertEqual(
            String(decoding: zoom, as: UTF8.self),
            #"{"kind":"calendar_preferences.v1","updatedAt":"2027-01-15T08:00:00Z","zoomLink":"https://zoom.us/j/1"}"#
        )
        XCTAssertEqual(try CalendarPreferencesRecordV1.decodeZoomLink(zoom), "https://zoom.us/j/1")
    }

    func testEventLinkPayloadIsCanonical() throws {
        let payload = try CalendarEventLinkRecordV1.encode(link())
        XCTAssertEqual(
            String(decoding: payload, as: UTF8.self),
            #"{"accountID":"acc","createdAt":"2027-01-15T08:00:00Z","eventID":"event-1","kind":"calendar_event_link.v1","messageID":"<m@x.com>","subject":"Budget"}"#
        )
        XCTAssertEqual(try CalendarEventLinkRecordV1.decode(payload), link())
    }

    func testEventLinkRecordIDMatchesPattern() throws {
        let id = link().recordID
        XCTAssertEqual(id.count, 64)
        XCTAssertNotNil(id.range(of: "^e_[0-9a-f]{62}$", options: .regularExpression), id)
        XCTAssertEqual(id, link(subject: "Other").recordID, "only the event names it")
        XCTAssertNotEqual(id, link(eventID: "event-2").recordID)
    }

    func testLongSubjectStillFitsTheNodesPayloadLimit() throws {
        let long = link(subject: String(repeating: "é", count: 100_000))
        XCTAssertLessThanOrEqual(long.subject.utf8.count, CalendarEventLink.maximumSubjectBytes)
        XCTAssertGreaterThan(long.subject.utf8.count, CalendarEventLink.maximumSubjectBytes - 2)
        XCTAssertTrue(long.subject.allSatisfy { $0 == "é" }, "cut between characters")
        XCTAssertNoThrow(try CalendarEventLinkRecordV1.encode(long))
    }

    func testOverlongMessageIDIsRefused() {
        let long = CalendarEventLink(eventID: "e", messageID: "<" + String(repeating: "m", count: 1000) + ">", accountID: "a", subject: "", createdAt: now)
        XCTAssertThrowsError(try CalendarEventLinkRecordV1.encode(long))
        let json = #"{"accountID":"a","createdAt":"2027-01-15T08:00:00Z","eventID":"e","kind":"calendar_event_link.v1","messageID":"\#(long.messageID)","subject":""}"#
        XCTAssertThrowsError(try CalendarEventLinkRecordV1.decode(Data(json.utf8)))
    }

    func testBadPayloadsAreRefused() {
        for json in [
            "{}",
            #"{"defaultCalendarID":"","kind":"other.v1","lastCalendarID":"","lastMeeting":"none","updatedAt":"2027-01-15T08:00:00Z"}"#,
            #"{"defaultCalendarID":"","kind":"calendar_preferences.v1","lastCalendarID":"","lastMeeting":"teams","updatedAt":"2027-01-15T08:00:00Z"}"#,
            #"{"defaultCalendarID":"","kind":"calendar_preferences.v1","lastCalendarID":"","lastMeeting":"none","updatedAt":"soon"}"#,
        ] {
            XCTAssertThrowsError(try CalendarPreferencesRecordV1.decode(Data(json.utf8)), json)
        }
        for json in [
            "{}",
            #"{"accountID":"","createdAt":"2027-01-15T08:00:00Z","eventID":"e","kind":"calendar_event_link.v1","messageID":"<m>","subject":""}"#,
            #"{"accountID":"a","createdAt":"2027-01-15T08:00:00Z","eventID":"","kind":"calendar_event_link.v1","messageID":"<m>","subject":""}"#,
            #"{"accountID":"a","createdAt":"2027-01-15T08:00:00Z","eventID":"e","kind":"calendar_event_link.v1","messageID":"","subject":""}"#,
        ] {
            XCTAssertThrowsError(try CalendarEventLinkRecordV1.decode(Data(json.utf8)), json)
        }
    }
}
