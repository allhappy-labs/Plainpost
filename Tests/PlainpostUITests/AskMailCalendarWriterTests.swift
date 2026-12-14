import EventKit
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostNodeTransport
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

final class AskMailCalendarWriterTests: XCTestCase {
    func testEventMappingDefaultsToOneHour() {
        let start = Date(timeIntervalSince1970: 1_790_000_000)
        let event = EventKitAskMailCalendarWriter.makeEvent(
            AskMailCalendarItem(title: "LX 318", start: start, end: nil, location: "ZRH", notes: "Booking"),
            store: EKEventStore())
        XCTAssertEqual(event.title, "LX 318")
        XCTAssertEqual(event.startDate, start)
        XCTAssertEqual(event.endDate, start.addingTimeInterval(3_600))
        XCTAssertEqual(event.location, "ZRH")
        XCTAssertEqual(event.notes, "Booking")
    }

    func testReminderMappingSetsDueComponents() {
        let due = Date(timeIntervalSince1970: 1_790_000_000)
        let reminder = EventKitAskMailCalendarWriter.makeReminder(
            AskMailReminderItem(title: "Pay Marco", due: due, notes: nil), store: EKEventStore())
        XCTAssertEqual(reminder.title, "Pay Marco")
        XCTAssertEqual(reminder.dueDateComponents?.date, Calendar.current.dateComponents(in: .current, from: due).date)
    }

    func testEventStoreIsCreatedOnFirstUseNotAtInit() {
        let writer = EventKitAskMailCalendarWriter()
        XCTAssertFalse(writer.hasCreatedEventStore)
    }
}

/// What Ask Mail's Add to Calendar does, with no real calendar anywhere: the fake server and a
/// recording stand-in for Apple Calendar.
@MainActor
final class RoutingAskMailCalendarWriterTests: XCTestCase {
    private final class RecordingEventKit: AskMailCalendarWriting, @unchecked Sendable {
        var events: [AskMailCalendarItem] = []
        var reminders: [AskMailReminderItem] = []
        func addEvent(_ item: AskMailCalendarItem) async throws { events.append(item) }
        func addReminder(_ item: AskMailReminderItem) async throws { reminders.append(item) }
    }

    private let start = Date(timeIntervalSince1970: 1_800_000_000)
    private final class Clock: @unchecked Sendable { var value = Date(timeIntervalSince1970: 1_800_000_000) }
    private let clock = Clock()
    private let eventKit = RecordingEventKit()
    private let records = TransientCalendarRecords()
    private let parked: @Sendable (Duration) async throws -> Void = { _ in try await Task.sleep(for: .seconds(60)) }

    private func item(notes: String? = nil) -> AskMailCalendarItem {
        AskMailCalendarItem(title: "LX 318", start: start, end: nil, location: "ZRH", notes: notes)
    }

    private func writer(_ service: (any CalendarServing)?, isMember: Bool = false) -> (RoutingAskMailCalendarWriter, CalendarCreateCoordinator?) {
        let coordinator = service.map { CalendarCreateCoordinator(service: $0, stores: CalendarRecordStores(preferences: records, links: records), clock: { [clock] in clock.value }, sleep: parked) }
        let plainpost = coordinator.flatMap { coordinator in service.map { PlainpostCalendarAskMailWriter(service: $0, coordinator: coordinator, timezoneID: { "Europe/Zurich" }) } }
        nonisolated(unsafe) let held = plainpost
        return (RoutingAskMailCalendarWriter(plainpost: { held }, isMember: { isMember }, eventKit: eventKit), coordinator)
    }

    func testRoutesToPlainpostCalendarWhenWritableCalendarExists() async throws {
        let service = CreateModelService()
        records.save(CalendarPreferences(defaultCalendarID: "dav", lastCalendarID: "google-meet", lastMeeting: .googleMeet, updatedAt: start))
        let (writer, coordinator) = writer(service)
        let route = await writer.eventRoute()
        XCTAssertEqual(route, .plainpost(calendarID: "dav", name: "Home", connectionID: "d"), "the approval names the default calendar and its account's connection")

        try await writer.addEvent(item(notes: "Booking ABC"))

        let creates = await service.commands.compactMap(\.create)
        XCTAssertEqual(creates.count, 1)
        XCTAssertEqual(creates.first?.calendarID, "dav")
        XCTAssertEqual(creates.first?.title, "LX 318")
        XCTAssertEqual(creates.first?.location, "ZRH")
        XCTAssertEqual(creates.first?.notes, "Booking ABC")
        XCTAssertEqual(creates.first?.guests, [])
        XCTAssertEqual(creates.first?.conference, NodeCalendarConference.none, "no meeting link, whatever was last used")
        XCTAssertEqual(eventKit.events, [])
        XCTAssertEqual(records.load().lastCalendarID, "google-meet", "the last-used choices are the form's")
        XCTAssertNil(coordinator?.form, "no form opens")
        XCTAssertEqual(coordinator?.pendingCreates.map(\.title), ["LX 318"], "it is followed like any new event")
    }

    func testAnEventWithNoEndIsAnHour() throws {
        let draft = PlainpostCalendarAskMailWriter.draft(item(), timezoneID: "Europe/Zurich")
        XCTAssertEqual(draft.end.timeIntervalSince(draft.start), 3_600)
    }

    func testFallsBackToEventKitWithoutCalendar() async throws {
        let (noSync, _) = writer(nil)
        try await noSync.addEvent(item())
        XCTAssertEqual(eventKit.events.count, 1, "no Plainpost Sync")

        let empty = CreateModelService()
        await empty.setConnections([])
        let (noCalendar, _) = writer(empty)
        try await noCalendar.addEvent(item())
        XCTAssertEqual(eventKit.events.count, 2, "no writable calendar")
        let sent = await empty.commands
        XCTAssertEqual(sent, [])
        let route = await noCalendar.eventRoute()
        XCTAssertEqual(route, .appleCalendar, "the approval says Calendar")
    }

    func testRemindersStayOnEventKit() async throws {
        let service = CreateModelService()
        let (writer, _) = writer(service)
        try await writer.addReminder(AskMailReminderItem(title: "Pay Marco", due: start, notes: nil))
        XCTAssertEqual(eventKit.reminders.map(\.title), ["Pay Marco"])
        let sent = await service.commands
        XCTAssertEqual(sent, [])
    }

    func testARefusedEventSaysWhyAndGoesNowhereElse() async throws {
        let service = CreateModelService()
        await service.setFirst(.failed, code: "invitation_limit")
        let (writer, coordinator) = writer(service)
        do {
            try await writer.addEvent(item())
            XCTFail("the refusal reaches the chat")
        } catch {
            XCTAssertEqual(error as? AskMailCalendarError, .plainpostCalendar(CalendarEventCreateCopy.failure(code: "invitation_limit")))
        }
        XCTAssertEqual(eventKit.events, [], "never Apple Calendar instead")
        XCTAssertNil(coordinator?.toast, "the chat has said it")
    }

    func testALostSendIsAskedAgainUnderTheSameOperation() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.unavailable])
        let (writer, _) = writer(service)
        do {
            try await writer.addEvent(item())
            XCTFail("the chat hears about it")
        } catch {
            XCTAssertEqual(error as? AskMailCalendarError, .plainpostCalendar("Couldn't reach Plainpost Sync. Try again."))
        }
        try await writer.addEvent(item())
        let commands = await service.commands
        XCTAssertEqual(Set(commands.map(\.operationID)).count, 1, "a retry can't make a second event: \(commands.count)")
        XCTAssertEqual(eventKit.events, [])
    }

    func testAnUnreachableServerIsAnErrorNotAppleCalendar() async throws {
        let service = CreateModelService()
        await service.setConnectionsFailure(.unavailable)
        let (writer, _) = writer(service)
        do {
            try await writer.addEvent(item())
            XCTFail("the chat hears about it")
        } catch {
            XCTAssertEqual(error as? AskMailCalendarError, .plainpostCalendar("Couldn't reach Plainpost Sync. Try again."))
        }
        XCTAssertEqual(eventKit.events, [])
    }

    func testAMemberWithNoAuthorityGetsAnErrorNotAppleCalendar() async throws {
        let (writer, _) = writer(nil, isMember: true)
        do {
            try await writer.addEvent(item())
            XCTFail("the chat hears about it")
        } catch {
            XCTAssertEqual(error as? AskMailCalendarError, .plainpostCalendar("Plainpost Sync is still connecting."))
        }
        XCTAssertEqual(eventKit.events, [], "EventKit is for devices not on Plainpost Sync")
    }

    func testAnApprovedRouteThatChangedIsNotUsed() async throws {
        let service = CreateModelService()
        let (writer, _) = writer(service)
        do {
            try await writer.addEvent(item(), expecting: .appleCalendar)
            XCTFail("it would land somewhere else")
        } catch {
            XCTAssertEqual(error as? AskMailCalendarError, .routeChanged)
        }
        XCTAssertEqual(eventKit.events, [])
        let sent = await service.commands
        XCTAssertEqual(sent, [])
    }

    func testARefusalWhileFollowedHasItsOwnToastAndNeverTouchesATypedForm() async throws {
        let service = CreateModelService()
        let (writer, coordinator) = writer(service)
        let coordinatorValue = try XCTUnwrap(coordinator)
        try await writer.addEvent(item())
        let connections = try await service.connections()
        let automatic = try XCTUnwrap(coordinatorValue.models.last)
        await service.setReads([.success(.init(calendar: .failed, delivery: .notNeeded))])
        await automatic.checkAgain()
        let typing = try XCTUnwrap(coordinatorValue.begin(draft: CalendarEventDraft(start: start, end: start.addingTimeInterval(1_800), timezoneID: "UTC"), connections: connections))
        typing.draft.title = "Mine"

        let toast = try XCTUnwrap(coordinatorValue.toast)
        XCTAssertEqual(toast.toast.title, "Event not created")
        XCTAssertNil(toast.toast.action, "the chat can retry; there is no form to reopen")
        coordinatorValue.perform(.tryAgain, on: automatic)
        XCTAssertTrue(coordinatorValue.form === typing)
        XCTAssertFalse(typing.showDiscardConfirmation)

        automatic.dismissToast()
        XCTAssertNil(coordinatorValue.toast)
        XCTAssertFalse(automatic.hasOperation, "nothing of it is left")
    }

    func testARewordedRetryAfterAPossibleArrivalMakesNoSecondEvent() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.deliveryUncertain])
        await service.setReads([.failure(.unavailable), .success(.init(calendar: .confirmed, delivery: .notNeeded))])
        let (writer, coordinator) = writer(service)
        do {
            try await writer.addEvent(item())
            XCTFail("the chat hears it can't tell")
        } catch {
            XCTAssertEqual(error as? AskMailCalendarError, .plainpostCalendar(CalendarEventCreateCopy.automaticUncertain))
        }
        XCTAssertNotNil(coordinator?.pendingCreates.first, "it goes on being followed")
        var reworded = item()
        reworded.title = "Flight LX 318"
        try await writer.addEvent(reworded)
        let sent = await service.commands
        XCTAssertEqual(sent.count, 1, "the first one stands")
        XCTAssertEqual(coordinator?.toast?.toast.title, "Created with your earlier details")
    }

    func testAnUncertainSendThatNeverArrivedLetsTheRetryGo() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.deliveryUncertain])
        await service.setReads([.failure(.unavailable), .failure(.unknownOperation)])
        let (writer, _) = writer(service)
        try? await writer.addEvent(item())
        clock.value = clock.value.addingTimeInterval(31)
        try await writer.addEvent(item())
        let sent = await service.commands
        XCTAssertEqual(sent.count, 2)
        XCTAssertNotEqual(sent[0].operationID, sent[1].operationID)
    }

    func testAnUnanswerableEarlierSendHoldsBackANewOne() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.deliveryUncertain])
        await service.setReads([.failure(.unavailable), .failure(.unavailable)])
        let (writer, _) = writer(service)
        try? await writer.addEvent(item())
        do {
            try await writer.addEvent(AskMailCalendarItem(title: "Other", start: start, end: nil, location: nil, notes: nil))
            XCTFail("nothing new until the first is known")
        } catch {
            XCTAssertEqual(error as? AskMailCalendarError, .plainpostCalendar(CalendarEventCreateCopy.automaticUncertain))
        }
        let sent = await service.commands
        XCTAssertEqual(sent.count, 1)
    }

    func testAConcurrentSameEventWaitsForTheFirstSend() async throws {
        let service = CreateModelService()
        await service.holdNextSubmit()
        await service.setSubmitFailures([.unavailable])
        let (writer, coordinator) = writer(service)
        let first = Task { try await writer.addEvent(self.item()) }
        await service.waitUntilHeld()
        let second = Task { try await writer.addEvent(self.item()) }
        // The second add has found the first and is waiting for it.
        while coordinator?.sharedAutomaticAdds == 0 { await Task.yield() }
        await service.release()
        var failures = 0
        do { try await first.value } catch { failures += 1 }
        do { try await second.value } catch { failures += 1 }
        XCTAssertEqual(failures, 2, "neither reports success before the send has an answer")
        let sent = await service.commands
        XCTAssertEqual(sent.count, 1)
    }

    func testAToolTitleTheDraftCannotTakeIsTheToolsError() async throws {
        let service = CreateModelService()
        let (writer, _) = writer(service)
        do {
            try await writer.addEvent(AskMailCalendarItem(title: "", start: start, end: nil, location: nil, notes: nil))
            XCTFail("an event with no title isn't sent")
        } catch {
            XCTAssertNotNil(error as? AskMailCalendarError)
        }
        let sent = await service.commands
        XCTAssertEqual(sent, [])
    }
}
