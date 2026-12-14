import Foundation
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import SwiftUI
import XCTest
@testable import PlainpostUI

@MainActor
final class ConversationEventPrefillTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private func message(
        _ id: String, from: String, to: [String] = [], cc: [String] = [], subject: String = "Re: Budget",
        rfc: String? = nil, sentAt: TimeInterval
    ) -> MessageSummary {
        MessageSummary(
            id: MessageID(id), threadID: ThreadID("t"), from: EmailAddress(from), subject: subject, preview: "", smartCategory: .personal,
            labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false, body: "Private words", sentAt: Date(timeIntervalSince1970: sentAt),
            rfcMessageID: rfc, to: to.map { EmailAddress($0) }, cc: cc.map { EmailAddress($0) }
        )
    }

    func testPrefillFromThreadUsesAllParticipantsMinusOwnAddresses() throws {
        let draft = try XCTUnwrap(ConversationEventPrefill.draft(
            messages: [
                // Handed over newest first on purpose: first seen means oldest message first.
                message("2", from: "ME@Work.test", to: ["bob@example.test"], cc: ["Carol@Example.test", "other-me@home.test"], subject: "Re: Budget", rfc: "<new@x>", sentAt: 200),
                message("1", from: "ana@example.test", to: ["me@work.test", "BOB@example.test"], subject: "Budget", rfc: "<old@x>", sentAt: 100),
            ],
            accountID: "work", ownAddresses: ["me@work.test", "OTHER-ME@home.test"], now: now, timezoneID: "Europe/Zurich"
        ))
        XCTAssertEqual(draft.guests, ["ana@example.test", "bob@example.test", "carol@example.test"])
        XCTAssertEqual(draft.title, "Budget")
        XCTAssertEqual(draft.notes, "", "no mail text goes into a provider event")
        XCTAssertEqual(draft.sourceEmail, CalendarEventSourceEmail(messageID: "<new@x>", accountID: "work", subject: "Re: Budget"))
        XCTAssertEqual(draft.end.timeIntervalSince(draft.start), 30 * 60)
        XCTAssertGreaterThan(draft.start, now)
    }

    func testPrefillLeavesOutNoReplyAndNotificationSenders() throws {
        let draft = try XCTUnwrap(ConversationEventPrefill.draft(
            messages: [message("1", from: "notifications@github.example", to: ["reply@reply.github.example", "ana@example.test", "no-reply@x.test", "x+1@reply.y.test"], rfc: "<a@x>", sentAt: 100)],
            accountID: "a", ownAddresses: [], now: now, timezoneID: "UTC"
        ))
        XCTAssertEqual(draft.guests, ["ana@example.test"])
        let nobody = try XCTUnwrap(ConversationEventPrefill.draft(
            messages: [message("1", from: "notifications@github.example", rfc: "<a@x>", sentAt: 100)],
            accountID: "a", ownAddresses: [], now: now, timezoneID: "UTC"
        ))
        XCTAssertEqual(nobody.guests, [], "nobody left: no guests")
    }

    func testAQuotedNameIsKeptForTheChip() {
        var entry = CalendarGuestEntry(guests: [])
        entry.type("\"Cy Dee\" <cy@x.example>,")
        XCTAssertEqual(entry.addresses, ["cy@x.example"])
        XCTAssertEqual(entry.names["cy@x.example"], "Cy Dee")
    }

    func testNoLinkWithoutAMessageIDOrAccount() throws {
        let old = message("1", from: "ana@example.test", rfc: nil, sentAt: 100)
        let withID = message("1", from: "ana@example.test", rfc: "<a@x>", sentAt: 100)
        XCTAssertNil(ConversationEventPrefill.draft(messages: [old], accountID: "work", ownAddresses: [], now: now, timezoneID: "UTC")?.sourceEmail)
        XCTAssertNil(ConversationEventPrefill.draft(messages: [withID], accountID: nil, ownAddresses: [], now: now, timezoneID: "UTC")?.sourceEmail)
        XCTAssertNil(ConversationEventPrefill.draft(messages: [], accountID: "work", ownAddresses: [], now: now, timezoneID: "UTC"))
    }

    // MARK: Which conversation B acts on

    #if os(macOS)
    func testBInReaderOpensFormOverConversation() {
        XCTAssertEqual(
            MailKeyDispatch.singleConversation(focus: .reader, selection: ["x", "y"], selectedMessageID: "x", orderedIDs: ["x", "y"], keyMessageID: "open"),
            "open", "the list's selection isn't what the reader acts on"
        )
    }
    #endif

    #if os(macOS)
    func testBInListActsOnFocusedRowOnly() {
        XCTAssertEqual(MailKeyDispatch.singleConversation(focus: .list, selection: [], selectedMessageID: "x", orderedIDs: ["x", "y"], keyMessageID: "x"), "x")
        XCTAssertEqual(MailKeyDispatch.singleConversation(focus: .list, selection: ["y"], selectedMessageID: "x", orderedIDs: ["x", "y"], keyMessageID: "x"), "y")
        XCTAssertNil(MailKeyDispatch.singleConversation(focus: .list, selection: [], selectedMessageID: "gone", orderedIDs: ["x"], keyMessageID: nil))
    }
    #endif

    #if os(macOS)
    func testBWithSelectionOfSeveralPasses() {
        XCTAssertNil(MailKeyDispatch.singleConversation(focus: .list, selection: ["x", "y"], selectedMessageID: "x", orderedIDs: ["x", "y"], keyMessageID: "x"))
    }
    #endif

    // MARK: Where calendars lead

    private func connection(writable: Bool) -> NodeCalendarConnection {
        NodeCalendarConnection(
            id: "c", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "me@x.test", delivery: .google, enabled: true,
            calendars: [.init(id: "w", name: "Work", color: "#4A78DF", timezone: "UTC", writable: writable, scheduling: true)]
        )
    }

    func testBWithoutCalendarShowsNeedsSync() throws {
        let route = CalendarAccessRoute.resolve(hasAuthority: false, isMember: false, availability: .unknown, connections: nil)
        XCTAssertEqual(route, .needsSync)
        XCTAssertTrue(route.replacesWeek, "Calendar on the rail says it too")
        let copy = try XCTUnwrap(CalendarAccessCopy(route: route))
        XCTAssertEqual(copy.title, "Calendar needs Plainpost Sync")
        XCTAssertEqual(copy.actions, [.ownServer, .notNow])
    }

    func testBWithNodeButNoConnectionOffersConnect() throws {
        for connections in [[], [connection(writable: false)]] {
            let route = CalendarAccessRoute.resolve(hasAuthority: true, isMember: true, availability: .enabled, connections: connections)
            XCTAssertEqual(route, .connectCalendar)
            XCTAssertFalse(route.replacesWeek, "the week has its own connect row")
            XCTAssertEqual(CalendarAccessCopy(route: route)?.actions, [.connect, .notNow])
        }
    }

    func testRoutesOfANodeThatCannotServeCalendar() {
        func route(_ availability: CalendarAvailability, _ connections: [NodeCalendarConnection]?) -> CalendarAccessRoute {
            .resolve(hasAuthority: true, isMember: true, availability: availability, connections: connections)
        }
        XCTAssertEqual(route(.updateRequired, nil), .serverNeedsUpdate)
        XCTAssertEqual(route(.disabled, nil), .serverWithoutCalendar)
        XCTAssertEqual(route(.unknown, nil), .unreachable)
        XCTAssertEqual(route(.unknown, [connection(writable: true)]), .ready, "the last calendars known stand while offline")
        XCTAssertEqual(route(.enabled, [connection(writable: true)]), .ready)
        XCTAssertEqual(
            CalendarAccessRoute.resolve(hasAuthority: false, isMember: true, availability: .unknown, connections: nil), .connecting,
            "a member isn't told to set Plainpost Sync up"
        )
    }

    // MARK: The event popover

    #if os(macOS)
    private func event(conference: String = "", cancelled: Bool = false) -> NodeCalendarEvent {
        var event = AcceptanceCalendarNode.event("e", "Budget", "work", now, now.addingTimeInterval(1_800))
        event.conferenceURL = conference
        event.cancelled = cancelled
        return event
    }
    #endif

    #if os(macOS)
    /// The popover itself, in a window, with its buttons pressed as a click does.
    private func hostedPopover(_ event: NodeCalendarEvent, openEmail: (() -> Void)?, openLink: @escaping @MainActor (URL) -> Void) async -> AcceptanceHost {
        let host = AcceptanceHost(
            CalendarEventPopover(event: event, calendarName: "Work", calendar: .current, openEmail: openEmail, openLink: openLink),
            size: NSSize(width: 360, height: 480)
        )
        await host.settle()
        return host
    }
    #endif

    #if os(macOS)
    func testJoinOpensTheMeetingLinkOnly() async throws {
        var opened: [URL] = []
        let host = await hostedPopover(event(conference: "https://meet.google.com/abc"), openEmail: nil, openLink: { opened.append($0) })
        defer { host.close() }
        XCTAssertNil(host.element(identifier: "calendar.popover.openEmail"), "no link, no button")
        try await host.press(identifier: "calendar.popover.join")
        XCTAssertEqual(opened.map(\.absoluteString), ["https://meet.google.com/abc"])
    }
    #endif

    #if os(macOS)
    func testJoinShowsItsHostAndRefusesLinksWithCredentials() async throws {
        XCTAssertNil(CalendarEventPopover.joinURL(event(conference: "https://meet.google.com@evil.example/abc")))
        XCTAssertNil(CalendarEventPopover.joinURL(event(conference: "https://me:pw@meet.google.com/abc")))
        let host = await hostedPopover(event(conference: "https://meet.google.com/abc"), openEmail: nil, openLink: { _ in })
        defer { host.close() }
        XCTAssertTrue(host.allTexts().contains("Join Google Meet"), host.allTexts().joined(separator: "|"))
        XCTAssertTrue(host.allTexts().contains("meet.google.com"), "where it goes, under the button: \(host.allTexts().joined(separator: "|"))")
    }
    #endif

    func testAThreadWithNoMessageIDStillDoesNotInviteMe() async throws {
        let draft = try XCTUnwrap(ConversationEventPrefill.draft(
            messages: [message("1", from: "ana@example.test", to: ["me+dav@example.test"], rfc: nil, sentAt: 100)],
            accountID: "work", ownAddresses: [], now: now, timezoneID: "UTC"
        ))
        XCTAssertNil(draft.sourceEmail)
        let connections = [NodeCalendarConnection(
            id: "c", generation: 1, kind: .caldav, sendingMailbox: "m", attendeeAddress: "me+dav@example.test", delivery: .email, enabled: true,
            calendars: [.init(id: "w", name: "Work", color: "#4A78DF", timezone: "UTC", writable: true, scheduling: false)]
        )]
        let form = CalendarEventCreateModel(draft: draft, service: CreateModelService(), preferences: TransientCalendarRecords(), links: TransientCalendarRecords(), connections: connections)
        XCTAssertEqual(form.draft.guests, ["ana@example.test"])
    }

    #if os(macOS)
    func testAllSevenDaysFitAndPopoversOpenTowardTheRoom() {
        XCTAssertEqual(CalendarWeekGrid.gridWidth(available: 1_160, gutter: 58, minimumDayWidth: 96), 1_160, "no sideways scroll however events overlap")
        XCTAssertEqual(CalendarWeekGrid.gridWidth(available: 400, gutter: 58, minimumDayWidth: 96), 730, "only a very narrow window scrolls")
        XCTAssertEqual(CalendarWeekGrid.popoverEdge(anchorMaxX: 300, anchorMinX: 150, gridWidth: 1_160, popoverWidth: 380), .trailing)
        XCTAssertEqual(CalendarWeekGrid.popoverEdge(anchorMaxX: 1_000, anchorMinX: 850, gridWidth: 1_160, popoverWidth: 380), .leading, "Friday opens to its left")
        XCTAssertEqual(CalendarWeekGrid.popoverEdge(anchorMaxX: 300, anchorMinX: 150, gridWidth: 500, popoverWidth: 380), .trailing, "no room either way: the system's call")
    }
    #endif

    #if os(macOS)
    func testOpenEmailButtonCallsBack() async throws {
        var pressed = 0
        let host = await hostedPopover(event(), openEmail: { pressed += 1 }, openLink: { _ in })
        defer { host.close() }
        XCTAssertNil(host.element(identifier: "calendar.popover.join"))
        try await host.press(identifier: "calendar.popover.openEmail")
        XCTAssertEqual(pressed, 1)
    }
    #endif

    #if os(macOS)
    func testPopoverShowsJoinForConferenceURL() {
        XCTAssertEqual(CalendarEventPopover.joinURL(event(conference: "https://meet.google.com/abc"))?.absoluteString, "https://meet.google.com/abc")
        XCTAssertNil(CalendarEventPopover.joinURL(event()))
        XCTAssertNil(CalendarEventPopover.joinURL(event(conference: "javascript:alert(1)")), "only what a browser can safely open")
        XCTAssertNil(CalendarEventPopover.joinURL(event(conference: "https://meet.google.com/abc", cancelled: true)))
    }
    #endif

    #if os(macOS)
    func testPopoverShowsOpenEmailForLinkedEvent() {
        let records = LinkedCalendarRecords(resolved: MessageID("local-1"))
        let stores = CalendarRecordStores(preferences: records, links: records)
        let service = CreateModelService()
        let model = CalendarWeekViewModel(service: service, clock: { [now] in now }, files: nil, creates: CalendarCreateCoordinator(service: service, stores: stores))
        XCTAssertNil(model.linkedMessageID(for: event()))
        records.save(CalendarEventLink(eventID: "e", messageID: "<m@x>", accountID: "a", subject: "Budget", createdAt: now))
        XCTAssertEqual(model.linkedMessageID(for: event()), "local-1")
    }
    #endif

    #if os(macOS)
    func testOpenEmailIsAbsentWhenTheEmailIsNotOnThisDevice() {
        let records = LinkedCalendarRecords(resolved: nil)
        records.save(CalendarEventLink(eventID: "e", messageID: "<m@x>", accountID: "a", subject: "Budget", createdAt: now))
        let service = CreateModelService()
        let model = CalendarWeekViewModel(service: service, clock: { [now] in now }, files: nil, creates: CalendarCreateCoordinator(service: service, stores: CalendarRecordStores(preferences: records, links: records)))
        XCTAssertNil(model.linkedMessageID(for: event()))
    }
    #endif

    func testToastOpenShowsEventInWeek() async throws {
        let service = CreateModelService()
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient, sleep: { _ in try await Task.sleep(for: .seconds(60)) })
        let start = now.addingTimeInterval(3_600)
        var draft = CalendarEventDraft(start: start, end: start.addingTimeInterval(1_800), timezoneID: "Europe/Zurich")
        draft.title = "Budget"
        let connections = try await service.connections()
        let form = try XCTUnwrap(coordinator.begin(draft: draft, connections: connections))
        await form.save()
        coordinator.perform(.open, on: form)
        XCTAssertEqual(coordinator.openRequest?.slot.start, start, "the week takes it, and shows that event")
        XCTAssertEqual(coordinator.openRequest?.title, "Budget")
    }

    #if os(macOS)
    func testOpeningASavedEventSelectsItAndBringsItIntoView() async throws {
        let week = try XCTUnwrap(CalendarWeekLayout.interval(containing: now, calendar: .current))
        let start = week.start.addingTimeInterval(25 * 3_600)
        let event = AcceptanceCalendarNode.event("saved", "Budget", "w", start, start.addingTimeInterval(1_800))
        let service = OpenSavedEventService(event: event)
        let model = CalendarWeekViewModel(service: service, clock: { [now] in now })
        model.open(CalendarPendingCreate(
            operationID: "o", eventID: "saved", slot: CalendarSlot(start: start, end: start.addingTimeInterval(1_800), isAllDay: false),
            title: "Budget", calendarID: "w", state: .confirmed
        ))
        // `open` loads by itself, and a slow machine can finish either load last.
        for _ in 0..<1_000 where model.selectedEventID == nil { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertEqual(model.selectedEventID, "saved")
        var zurich = Calendar.current
        zurich.timeZone = model.calendar.timeZone
        XCTAssertEqual(model.scrollRequest, zurich.component(.hour, from: start))
    }

    /// Show in calendar: the grid may already have opened on now (today's week) before the
    /// selection moves the week, so the selected occurrence asks for its hour too, or its
    /// popover has nothing on screen to open on.
    func testShowingAnOccurrenceSelectsItAndBringsItIntoView() async throws {
        let week = try XCTUnwrap(CalendarWeekLayout.interval(containing: now, calendar: .current))
        let start = week.start.addingTimeInterval(14 * 86_400 + 87 * 3_600)
        let event = AcceptanceCalendarNode.event("occurrence", "Product review", "w", start, start.addingTimeInterval(2_700))
        let model = CalendarWeekViewModel(service: OpenSavedEventService(event: event), clock: { [now] in now })
        model.focus(CalendarEventSelection(event: event))
        await model.load(refresh: true)
        XCTAssertEqual(model.selectedEventID, "occurrence")
        var zone = Calendar.current
        zone.timeZone = model.calendar.timeZone
        XCTAssertEqual(model.scrollRequest, zone.component(.hour, from: start))
    }
    #endif
}

private struct OpenSavedEventService: CalendarServing {
    let event: NodeCalendarEvent
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google], enabled: true) }
    func connections() async throws -> [NodeCalendarConnection] {
        [NodeCalendarConnection(
            id: "c", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "me@x.test", delivery: .google, enabled: true,
            calendars: [.init(id: "w", name: "Work", color: "#4A78DF", timezone: "UTC", writable: true, scheduling: true)]
        )]
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        NodeCalendarWindowSnapshot(events: [event], window: request.window, coverage: "complete", refreshedAt: "2027-01-15T08:00:00Z", failures: [:], nextCursor: "")
    }
    func event(id: String) async throws -> NodeCalendarEvent { event }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}

/// Keeps links in memory and finds every one of them, or none, on this device.
final class LinkedCalendarRecords: CalendarPreferencesStore, CalendarEventLinkStore, @unchecked Sendable {
    private let memory = TransientCalendarRecords()
    private let resolved: MessageID?
    init(resolved: MessageID?) { self.resolved = resolved }
    func load() -> CalendarPreferences { memory.load() }
    func save(_ preferences: CalendarPreferences) { memory.save(preferences) }
    func save(_ link: CalendarEventLink) { memory.save(link) }
    func link(eventID: String) -> CalendarEventLink? { memory.link(eventID: eventID) }
    func delete(eventID: String) { memory.delete(eventID: eventID) }
    func resolve(_ link: CalendarEventLink) -> (accountID: String, messageID: MessageID)? { resolved.map { (link.accountID, $0) } }
}
