import Foundation
import PlainpostAccountRuntime
import PlainpostNodeTransport
import XCTest
@testable import PlainpostUI

/// A Google invitation Google put in the calendar answers from its details, both apps: its email isn't needed.
@MainActor
final class CalendarEventAnswersTests: XCTestCase {
    private let google = NodeCalendarConnection(id: "google", generation: 7, kind: .google, sendingMailbox: "", attendeeAddress: "me@example.test", delivery: .google, enabled: true)

    private func event(
        connection: String = "google", organizer: String = "fldeoze@example.test", attendee: String = "me@example.test",
        response: NodeCalendarParticipation = .needsAction, canRespond: Bool = true, messageID: String = "", cancelled: Bool = false
    ) -> NodeCalendarEvent {
        .init(
            id: "meet", connectionID: connection, calendarID: "primary", recurrenceID: "", organizer: organizer, revision: "etag-1", sequence: 0, stamp: "",
            title: "Oleg, Tanya meet with Arthur", location: "", notes: "", start: .init(kind: .dateTime, value: "2026-11-17T10:00:00+01:00", timezone: "Europe/Berlin"),
            end: .init(kind: .dateTime, value: "2026-11-17T11:00:00+01:00", timezone: "Europe/Berlin"), recurring: false, cancelled: cancelled,
            attendeeAddress: attendee, response: response, canEditOccurrence: false, canEditSeries: false, canRespond: canRespond,
            disabledReason: "", threadID: "", messageID: messageID, providerLink: "https://www.google.com/calendar/event?eid=meet")
    }

    /// The real cause of the missing buttons: answering waited on a linked invitation email (`messageID`), which a
    /// Google invitation in the calendar doesn't have until its email is opened here, while Google itself says the
    /// user may answer (`canRespond`).
    func testAGoogleInvitationWithoutItsEmailIsAnsweredFromItsDetails() {
        XCTAssertTrue(CalendarEventAnswers.offers(event(), connection: google))
        XCTAssertFalse(CalendarEventAnswers.offers(event(messageID: "m1"), connection: google), "its email's card answers it")
        XCTAssertFalse(CalendarEventAnswers.offers(event(canRespond: false), connection: google), "Google doesn't let them answer")
        XCTAssertFalse(CalendarEventAnswers.offers(event(cancelled: true), connection: google))
        XCTAssertFalse(CalendarEventAnswers.offers(event(organizer: "Me@example.test"), connection: google), "the user's own event")
        XCTAssertFalse(CalendarEventAnswers.offers(event(attendee: ""), connection: google))
        XCTAssertFalse(CalendarEventAnswers.offers(event(), connection: nil))
        var caldav = google
        caldav.kind = .caldav
        XCTAssertFalse(CalendarEventAnswers.offers(event(), connection: caldav), "CalDAV answers through the invitation email")
        XCTAssertFalse(CalendarEventAnswers.offers(event(connection: "other"), connection: google))
    }

    func testAnAnswerIsTheEventsOwnCommandWithNoInvitation() async {
        let service = AnswerService()
        var reloads = 0
        let model = CalendarEventAnswers(service: service) { reloads += 1 }
        let meeting = event()
        XCTAssertNil(model.selected(meeting))
        await model.respond(meeting, connection: google, response: .accepted)
        let command = await service.commands.first
        XCTAssertEqual(command?.eventID, "meet")
        XCTAssertEqual(command?.invitationID, "", "Google's own attendee: no invitation to name")
        XCTAssertEqual(command?.revision, "etag-1")
        XCTAssertEqual(command?.connectionID, "google")
        XCTAssertEqual(command?.generation, 7)
        XCTAssertEqual(command?.response, .accepted)
        XCTAssertNil(command?.targetCalendarID)
        XCTAssertEqual(model.selected(meeting), .accepted)
        XCTAssertEqual(model.shownResponse(meeting), .accepted)
        XCTAssertEqual(CalendarEventDetails.response(meeting, own: [], shown: model.shownResponse(meeting)), "You accepted")
        XCTAssertEqual(reloads, 1)
        XCTAssertTrue(model.canAnswer(meeting, .accepted), "the selected answer stays enabled")
        await model.respond(meeting, connection: google, response: .accepted)
        let count = await service.commands.count
        XCTAssertEqual(count, 1, "the same answer isn't sent twice")
    }

    func testAFailedAnswerKeepsTheOneBeforeAndSaysSo() async {
        let service = AnswerService()
        await service.fail()
        let model = CalendarEventAnswers(service: service)
        let meeting = event(response: .tentative)
        await model.respond(meeting, connection: google, response: .declined)
        XCTAssertEqual(model.selected(meeting), .tentative)
        XCTAssertNotNil(model.state(meeting).message)
        XCTAssertFalse(model.state(meeting).isSubmitting)
    }
}

private actor AnswerService: CalendarServing {
    var commands: [NodeCalendarCommand] = []
    var failing = false
    func fail() { failing = true }
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google], enabled: true, google: .init(clientID: "client")) }
    func connections() async throws -> [NodeCalendarConnection] { [] }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt {
        if failing { throw NodeCalendarError.unavailable }
        commands.append(command)
        return .init(operationID: command.operationID, owner: .google, calendar: .pending, delivery: .notNeeded, code: "", eventID: command.eventID, revision: command.revision)
    }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}
