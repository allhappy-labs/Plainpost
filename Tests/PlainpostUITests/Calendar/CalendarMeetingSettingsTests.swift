import Foundation
import PlainpostCore
import PlainpostNodeTransport
import XCTest
@testable import PlainpostUI

@MainActor
final class CalendarMeetingSettingsTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    func testMeetingLinkValidationMessage() {
        let records = TransientCalendarRecords()
        let model = CalendarMeetingSettingsModel(preferences: records, clock: { [now] in now })
        model.zoomLink = "zoom.us/j/1"
        model.saveZoomLink()
        XCTAssertEqual(model.zoomLinkMessage, "That doesn't look like a meeting link. Paste the whole link, starting with https://.")
        XCTAssertEqual(records.load().zoomLink, "", "not saved")
        // Any service's personal room: Zoom, Meet, Teams, Whereby…
        for link in ["https://zoom.us/j/1", "https://meet.google.com/abc-defg-hij", "https://teams.microsoft.com/l/meetup-join/x",
                     "https://whereby.com/sam", "http://meet.jit.si/Sam"] {
            model.zoomLink = link
            XCTAssertNil(model.zoomLinkMessage, link)
        }
        model.saveZoomLink()
        XCTAssertEqual(records.load().zoomLink, "http://meet.jit.si/Sam")
    }

    func testZoomErrorClearsWhenValidAndSaveWaitsForIt() {
        let model = CalendarMeetingSettingsModel(preferences: TransientCalendarRecords(), clock: { [now] in now })
        model.zoomLink = "https://me@example.com/j/1"
        XCTAssertNotNil(model.zoomLinkMessage)
        XCTAssertFalse(model.canSaveZoomLink)
        model.zoomLink = "https://zoom.us/j/1"
        XCTAssertNil(model.zoomLinkMessage)
        XCTAssertTrue(model.canSaveZoomLink)
    }

    func testSavingZoomLinkUpdatesPreferences() {
        let records = TransientCalendarRecords()
        records.save(CalendarPreferences(lastCalendarID: "work", lastMeeting: .googleMeet, updatedAt: Date(timeIntervalSince1970: 0)))
        let model = CalendarMeetingSettingsModel(preferences: records, clock: { [now] in now })
        model.zoomLink = "  https://acme.zoom.us/my/sam "
        XCTAssertTrue(model.canSaveZoomLink)
        model.saveZoomLink()
        let saved = records.load()
        XCTAssertEqual(saved.zoomLink, "https://acme.zoom.us/my/sam")
        XCTAssertEqual(saved.lastCalendarID, "work", "the rest stays")
        XCTAssertEqual(saved.updatedAt, now)
        XCTAssertFalse(model.canSaveZoomLink)

        model.zoomLink = ""
        model.saveZoomLink()
        XCTAssertEqual(records.load().zoomLink, "", "an empty field removes it")
    }

    func testDefaultCalendarIsKeptApartFromTheLastUsed() {
        let records = TransientCalendarRecords()
        records.save(CalendarPreferences(lastCalendarID: "work", updatedAt: Date(timeIntervalSince1970: 0)))
        let model = CalendarMeetingSettingsModel(preferences: records, clock: { [now] in now })
        XCTAssertEqual(model.defaultCalendarID, "", "the last used isn't a chosen default")
        model.chooseDefaultCalendar("home")
        XCTAssertEqual(records.load().defaultCalendarID, "home")
        XCTAssertEqual(records.load().lastCalendarID, "work")
    }

    func testAnotherDevicesChangeDoesNotOverwriteWhatIsBeingTyped() {
        let records = TransientCalendarRecords()
        let model = CalendarMeetingSettingsModel(preferences: records, clock: { [now] in now })
        records.save(CalendarPreferences(zoomLink: "https://zoom.us/j/remote", updatedAt: now))
        model.reload()
        XCTAssertEqual(model.zoomLink, "https://zoom.us/j/remote")
        model.zoomLink = "https://zoom.us/j/typ"
        records.save(CalendarPreferences(zoomLink: "https://zoom.us/j/remote2", updatedAt: now))
        model.reload()
        XCTAssertEqual(model.zoomLink, "https://zoom.us/j/typ")
    }

    func testOnlyWritableCalendarsOfEnabledConnectionsAreOffered() {
        let open = NodeCalendarCollection(id: "w", name: "W", color: "", timezone: "UTC", writable: true, scheduling: false)
        let locked = NodeCalendarCollection(id: "r", name: "R", color: "", timezone: "UTC", writable: false, scheduling: false)
        let on = NodeCalendarConnection(id: "a", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "", delivery: .google, enabled: true, calendars: [open, locked])
        let off = NodeCalendarConnection(id: "b", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "", delivery: .google, enabled: false, calendars: [open])
        XCTAssertEqual(CalendarMeetingSettingsModel.writableCalendars([on, off]).map(\.id), ["w"])
    }
}
