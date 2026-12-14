import Combine
import Foundation
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import XCTest
import PlainpostTestSupport
@testable import PlainpostUI

private let googleMeet = NodeCalendarCollection(id: "google-meet", name: "Work", color: "#4A78DF", timezone: "Europe/Zurich", writable: true, scheduling: true, meet: true)
private let googlePlain = NodeCalendarCollection(id: "google-plain", name: "Team", color: "#4A78DF", timezone: "Europe/Zurich", writable: true, scheduling: true)
private let readOnly = NodeCalendarCollection(id: "read-only", name: "Holidays", color: "#4A78DF", timezone: "Europe/Zurich", writable: false, scheduling: false)
private let caldav = NodeCalendarCollection(id: "dav", name: "Home", color: "#488A78", timezone: "Europe/Zurich", writable: true, scheduling: false)
private let google = NodeCalendarConnection(id: "g", generation: 7, kind: .google, sendingMailbox: "", attendeeAddress: "me@example.test", delivery: .google, enabled: true, calendars: [readOnly, googlePlain, googleMeet])
private let dav = NodeCalendarConnection(id: "d", generation: 3, kind: .caldav, sendingMailbox: "m", attendeeAddress: "me+dav@example.test", delivery: .email, enabled: true, calendars: [caldav])
private let disabled = NodeCalendarConnection(id: "x", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "x@example.test", delivery: .google, enabled: false, calendars: [.init(id: "off", name: "Off", color: "#000000", timezone: "UTC", writable: true, scheduling: false)])

/// The Node as the model sees it: the first receipt is pending, reads follow a script.
actor CreateModelService: CalendarServing {
    var connectionList: [NodeCalendarConnection] = [google, dav, disabled]
    var commands: [NodeCalendarCommand] = []
    var reads: [[String]] = []
    var submitFailures: [NodeCalendarError] = []
    var connectionsFailure: NodeCalendarError?
    var readScript: [Result<NodeCalendarReceipt.Step, NodeCalendarError>] = []
    var firstCalendarState = NodeCalendarStepState.pending
    var firstCode = ""
    var abandonedRead = false
    func setAbandonedRead() { abandonedRead = true }
    private var held: CheckedContinuation<Void, Never>?
    private var holdNext = false
    private var heldObserver: CheckedContinuation<Void, Never>?

    func setSubmitFailures(_ failures: [NodeCalendarError]) { submitFailures = failures }
    func setConnections(_ connections: [NodeCalendarConnection]) { connectionList = connections }
    func setConnectionsFailure(_ failure: NodeCalendarError) { connectionsFailure = failure }
    func setReads(_ script: [Result<NodeCalendarReceipt.Step, NodeCalendarError>]) { readScript = script }
    func setFirst(_ state: NodeCalendarStepState, code: String) { firstCalendarState = state; firstCode = code }
    func holdNextSubmit() { holdNext = true }
    var readCancelled = false
    func setReadCancelled(_ value: Bool) { readCancelled = value }
    private var observers: [AsyncStream<NodeCalendarReceipt>.Continuation] = []
    func publish(_ receipt: NodeCalendarReceipt) { observers.forEach { $0.yield(receipt) } }
    func receiptUpdates() async -> AsyncStream<NodeCalendarReceipt> {
        let (stream, continuation) = AsyncStream<NodeCalendarReceipt>.makeStream()
        observers.append(continuation)
        return stream
    }
    func waitUntilHeld() async { if held == nil { await withCheckedContinuation { heldObserver = $0 } } }
    func release() { held?.resume(); held = nil }

    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google], enabled: true) }
    func connections() async throws -> [NodeCalendarConnection] {
        if let connectionsFailure { throw connectionsFailure }
        return connectionList
    }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        .init(events: [], window: request.window, coverage: "complete", refreshedAt: "", failures: [:], nextCursor: "")
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt {
        commands.append(command)
        if holdNext {
            holdNext = false
            await withCheckedContinuation { held = $0; heldObserver?.resume(); heldObserver = nil }
        }
        if !submitFailures.isEmpty { throw submitFailures.removeFirst() }
        return .init(operationID: command.operationID, owner: .google, calendar: firstCalendarState, delivery: .pending, code: firstCode, eventID: "event-1", revision: "")
    }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] {
        if abandonedRead { throw NodeCalendarError.deliveryUncertain }
        return try readReceipt(operationIDs)
    }
    func receiptSnapshot(operationIDs: [String]) async throws -> (receipts: [NodeCalendarReceipt], abandoned: [String]) {
        (try readReceipt(operationIDs), abandonedRead ? operationIDs : [])
    }
    private func readReceipt(_ operationIDs: [String]) throws -> [NodeCalendarReceipt] {
        reads.append(operationIDs)
        if readCancelled { throw CancellationError() }
        guard !readScript.isEmpty else { return [] }
        switch readScript.removeFirst() {
        case .success(let step):
            return [.init(operationID: operationIDs[0], owner: .google, calendar: step.calendar, delivery: step.delivery, code: step.code, eventID: "event-1", revision: "r1")]
        case .failure(let error):
            throw error
        }
    }
}

/// Reads for the sweep: the given-up operations answer `deliveryUncertain`, the rest are held.
actor SweepService: CalendarServing {
    let givenUp: Set<String>
    var reads: [[String]] = []
    init(givenUp: Set<String>) { self.givenUp = givenUp }
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google], enabled: true) }
    func connections() async throws -> [NodeCalendarConnection] { [] }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        .init(events: [], window: request.window, coverage: "complete", refreshedAt: "", failures: [:], nextCursor: "")
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unsupported }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] {
        reads.append(operationIDs)
        if operationIDs.contains(where: givenUp.contains) { throw NodeCalendarError.deliveryUncertain }
        return []
    }
}

extension NodeCalendarReceipt {
    struct Step: Sendable {
        var calendar: NodeCalendarStepState
        var delivery: NodeCalendarStepState
        var code = ""
    }
}

private struct CreateModelSilentService: CalendarServing {
    func capabilities() async throws -> NodeCalendarCapabilities { throw NodeCalendarError.unavailable }
    func connections() async throws -> [NodeCalendarConnection] { throw NodeCalendarError.unavailable }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { throw NodeCalendarError.unavailable }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { throw NodeCalendarError.unavailable }
}

private final class DurationLog: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [Duration] = []
    var values: [Duration] { lock.withLock { stored } }
    func append(_ value: Duration) { lock.withLock { stored.append(value) } }
}

/// Reads happen when the test says so.
private final class ManualSleep: @unchecked Sendable {
    private let lock = NSLock()
    private var waiting: [CheckedContinuation<Void, Error>] = []
    var isWaiting: Bool { lock.withLock { !waiting.isEmpty } }
    func sleep() async throws {
        try await withCheckedThrowingContinuation { continuation in lock.withLock { waiting.append(continuation) } }
    }
    func fire() { let next = lock.withLock { waiting.isEmpty ? nil : waiting.removeFirst() }; next?.resume() }
}

@MainActor
final class CalendarEventCreateModelTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private var records = TransientCalendarRecords()
    private let clockSleep = ManualSleep()

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("calendar-create")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }
    private func draft(_ change: (inout CalendarEventDraft) -> Void = { _ in }) -> CalendarEventDraft {
        var value = CalendarEventDraft(start: now, end: now.addingTimeInterval(1800), timezoneID: "Europe/Zurich")
        change(&value)
        return value
    }
    private func model(_ service: CreateModelService, _ change: (inout CalendarEventDraft) -> Void = { _ in }) -> CalendarEventCreateModel {
        let sleep = clockSleep
        return CalendarEventCreateModel(
            draft: draft(change), service: service, preferences: records, links: records, clock: { [now] in now },
            sleep: { _ in try await sleep.sleep() }
        )
    }
    private func loaded(_ service: CreateModelService, _ change: (inout CalendarEventDraft) -> Void = { _ in }) async -> CalendarEventCreateModel {
        let model = model(service, change)
        await model.load()
        model.draft.title = "Lunch"
        return model
    }
    /// Lets a scripted read happen and waits for the follower to sleep again or finish.
    private func readOnce() async {
        for _ in 0..<200 where !clockSleep.isWaiting { try? await Task.sleep(for: .milliseconds(2)) }
        clockSleep.fire()
        for _ in 0..<20 { await Task.yield(); try? await Task.sleep(for: .milliseconds(2)) }
    }

    func testLoadsWritableCalendarsAndDefault() async {
        let model = model(CreateModelService())
        await model.load()
        XCTAssertEqual(model.calendars.map(\.collection.id), ["google-plain", "google-meet", "dav"], "writable, of enabled connections")
        // Keyed by connection too: two accounts can name a calendar alike (P7-g2).
        XCTAssertEqual(model.calendars.map(\.id), ["g/google-plain", "g/google-meet", "d/dav"])
        XCTAssertEqual(model.draft.calendarID, "google-plain")
        XCTAssertEqual(model.draft.connectionID, "g")
        XCTAssertFalse(model.isDirty, "defaults aren't edits")

        records.save(CalendarPreferences(lastCalendarID: "dav", updatedAt: now))
        let remembered = self.model(CreateModelService())
        await remembered.load()
        XCTAssertEqual(remembered.draft.calendarID, "dav")
    }

    func testSavingAnEventKeepsTheChosenDefaultCalendar() async {
        records.save(CalendarPreferences(defaultCalendarID: "dav", lastCalendarID: "google-plain", updatedAt: now))
        let service = CreateModelService()
        let model = await loaded(service)
        XCTAssertEqual(model.draft.calendarID, "dav", "the default chosen in Settings comes first")
        model.choose(calendarID: "google-meet")
        model.draft.title = "Lunch"
        await model.save()
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .notNeeded))])
        await model.checkAgain()
        XCTAssertEqual(records.load().lastCalendarID, "google-meet")
        XCTAssertEqual(records.load().defaultCalendarID, "dav", "a saved event doesn't change the default")
    }

    func testMeetHiddenOnCalDAVAndOnGoogleWithoutMeet() async {
        records.save(CalendarPreferences(lastCalendarID: "google-meet", lastMeeting: .googleMeet, updatedAt: now))
        let model = await loaded(CreateModelService()) { $0.guests = ["a@x.com"] }
        XCTAssertEqual(model.draft.meeting, .googleMeet, "starts on the last used")
        XCTAssertEqual(model.meetingChoices, [.none, .googleMeet, .zoom])
        model.choose(calendarID: "dav")
        XCTAssertEqual(model.meetingChoices, [.none, .zoom])
        XCTAssertEqual(model.draft.meeting, .none, "falls back when not offered")
        model.choose(calendarID: "google-plain")
        XCTAssertEqual(model.meetingChoices, [.none, .zoom])
    }

    func testSaveSendsOneCreateWithStableOperationID() async throws {
        let service = CreateModelService()
        let model = await loaded(service)
        await model.save()
        await model.save()
        let commands = await service.commands
        XCTAssertEqual(commands.count, 1)
        let command = try XCTUnwrap(commands.first)
        XCTAssertEqual(command.connectionID, "g")
        XCTAssertEqual(command.generation, 7)
        XCTAssertEqual(command.eventID, "")
        XCTAssertEqual(command.revision, "")
        XCTAssertEqual(command.create?.title, "Lunch")
        XCTAssertFalse(model.isOpen, "the form closes once the Node admits it")
        XCTAssertEqual(model.operationID, command.operationID)
    }

    func testTransportFailureKeepsDraftOpen() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.unavailable])
        let model = await loaded(service)
        await model.save()
        XCTAssertTrue(model.isOpen)
        XCTAssertEqual(model.phase, .failed("Couldn't reach Plainpost Sync. Try again."))
        XCTAssertEqual(model.draft.title, "Lunch")
        await model.save()
        let commands = await service.commands
        XCTAssertEqual(commands.count, 2)
        XCTAssertEqual(commands[0], commands[1], "the lost send goes again, byte for byte")
        XCTAssertFalse(model.isOpen)
    }

    /// A draft edited after a send that never left: the Node never saw it, so the edit goes as a
    /// new operation. (One it did see keeps the earlier details: see below.)
    func testEditedDraftAfterAFailedSendAsksTheNodeFirst() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.unavailable])
        await service.setReads([.failure(.unknownOperation)])
        let model = await loaded(service)
        await model.save()
        model.draft.title = "Dinner"
        await model.save()
        let commands = await service.commands
        XCTAssertEqual(commands.count, 2)
        XCTAssertNotEqual(commands[0].operationID, commands[1].operationID)
        XCTAssertEqual(commands[1].create?.title, "Dinner")
    }

    /// The core answers a lost reply as unavailable (P7-n1 review): an edited draft after it, with the operation in
    /// neither receipt list, may still have arrived. It goes again as the same operation, never a second event, and
    /// says it was saved with the earlier details.
    func testEditedDraftAfterASendThatMayHaveArrivedKeepsItsOperation() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.unavailable])
        let model = await loaded(service)
        await model.save()
        model.draft.title = "Dinner"
        await model.save()
        let commands = await service.commands
        XCTAssertEqual(commands.count, 2)
        XCTAssertEqual(commands[0].operationID, commands[1].operationID, "a resave never makes a second event")
        XCTAssertEqual(commands[1], commands[0], "the earlier details, as first sent")
        let reads = await service.reads
        XCTAssertEqual(reads.first, [commands[0].operationID], "it asked first")
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .notNeeded))])
        await model.checkAgain()
        XCTAssertEqual(model.toast?.title, "Created with your earlier details")
    }

    /// Closing the window drops every reference but the shared one: a reopened window gets the
    /// same creates while anything is on its way.
    func testTheSharedCoordinatorOutlivesItsWindows() async throws {
        let authority = TestAccountCalendar(CreateModelSilentService(), accountID: "shared-test")
        let first = CalendarCreateCoordinator.shared(authority: authority, stores: .transient)
        first.begin(draft: draft(), connections: [google])
        let identity = ObjectIdentifier(first)
        XCTAssertEqual(ObjectIdentifier(CalendarCreateCoordinator.shared(authority: authority, stores: nil)), identity)
        await authority.invalidate()
    }

    /// An idle coordinator a window still holds is the one asked for next, whatever another
    /// authority's window asked meanwhile: it was dropped and replaced, so the B key's form opened
    /// on the window's coordinator and the next ask found another, without it (#16).
    func testAnIdleCoordinatorAWindowHoldsIsTheOneFoundAgain() async throws {
        let authority = TestAccountCalendar(CreateModelSilentService(), accountID: "held-test")
        let other = TestAccountCalendar(CreateModelSilentService(), accountID: "other-test")
        let held = CalendarCreateCoordinator.shared(authority: authority, stores: .transient)
        XCTAssertTrue(held.isIdle)
        _ = CalendarCreateCoordinator.shared(authority: other, stores: .transient)
        held.begin(draft: draft(), connections: [google])
        let again = CalendarCreateCoordinator.shared(authority: authority, stores: nil)
        XCTAssertEqual(ObjectIdentifier(again), ObjectIdentifier(held))
        XCTAssertNotNil(again.form, "the form the window opened")
        held.form?.discard()
        await authority.invalidate()
        await other.invalidate()
    }

    func testDismissDuringSaveKeepsOperationAndReconciles() async throws {
        let service = CreateModelService()
        await service.holdNextSubmit()
        await service.setReads([.success(.init(calendar: .uncertain, delivery: .pending))])
        let model = await loaded(service)
        let saving = Task { await model.save() }
        await service.waitUntilHeld()
        model.cancel()
        XCTAssertFalse(model.isOpen, "closing doesn't ask or stop the save")
        XCTAssertNil(model.toast, "saving says nothing")
        await service.release()
        await saving.value
        await readOnce()
        XCTAssertEqual(model.toast?.title, "Couldn't confirm the event yet")
        XCTAssertEqual(model.toast?.action, .checkAgain)
        let id = try XCTUnwrap(model.operationID)
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .notNeeded))])
        await model.checkAgain()
        XCTAssertEqual(model.receipt?.calendar, .confirmed)
        XCTAssertNil(model.toast, "a plain success says nothing")
        let reads = await service.reads
        XCTAssertTrue(reads.allSatisfy { $0 == [id] })
        let commands = await service.commands
        XCTAssertEqual(commands.count, 1, "Check again sends nothing")
    }

    func testCheckAgainReusesOperationID() async throws {
        let service = CreateModelService()
        let model = await loaded(service)
        await model.save()
        let id = try XCTUnwrap(model.operationID)
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .uncertain))])
        await model.checkAgain()
        XCTAssertEqual(model.operationID, id)
        XCTAssertEqual(model.toast?.action, .checkAgain)
        let commands = await service.commands
        XCTAssertEqual(commands.count, 1)
    }

    func testToastStates() async throws {
        func toast(_ step: NodeCalendarReceipt.Step, guests: [String] = []) async throws -> CalendarCreateToast? {
            let service = CreateModelService()
            let model = await loaded(service) { $0.guests = guests }
            await model.save()
            await service.setReads([.success(step)])
            await model.checkAgain()
            return model.toast
        }
        // Saving and a plain success say nothing: the week draws the event.
        var result = try await toast(.init(calendar: .pending, delivery: .pending))
        XCTAssertNil(result)
        result = try await toast(.init(calendar: .inFlight, delivery: .pending))
        XCTAssertNil(result)
        result = try await toast(.init(calendar: .confirmed, delivery: .notNeeded))
        XCTAssertNil(result)
        result = try await toast(.init(calendar: .confirmed, delivery: .confirmed))
        XCTAssertNil(result)
        result = try await toast(.init(calendar: .confirmed, delivery: .pending))
        XCTAssertEqual(result?.title, "Event created · sending invitations")
        result = try await toast(.init(calendar: .confirmed, delivery: .inFlight))
        XCTAssertEqual(result?.title, "Event created · sending invitations")
        result = try await toast(.init(calendar: .uncertain, delivery: .pending))
        XCTAssertEqual(result?.title, "Couldn't confirm the event yet")
        XCTAssertEqual(result?.action, .checkAgain)
        result = try await toast(.init(calendar: .failed, delivery: .notNeeded, code: "invitation_limit"))
        XCTAssertEqual(result?.title, "Event not created")
        XCTAssertEqual(result?.action, .tryAgain)
        XCTAssertEqual(result?.detail, "You've sent as many invitations as a day allows. Try again tomorrow.")

        // Delivery failed: the event stands, the guests are named, and nothing offers to resend.
        result = try await toast(.init(calendar: .confirmed, delivery: .failed), guests: ["a@x.com", "b@x.com"])
        XCTAssertEqual(result?.title, "Event created. Invitations couldn't be sent.")
        XCTAssertEqual(result?.detail, "a@x.com, b@x.com")
        XCTAssertNotEqual(result?.action, .tryAgain)
        XCTAssertEqual(result?.isSticky, true)
        result = try await toast(.init(calendar: .confirmed, delivery: .uncertain), guests: ["a@x.com"])
        XCTAssertEqual(result?.title, "Event created. Invitations may not have been sent.")
        XCTAssertEqual(result?.action, .checkAgain)

        result = try await toast(.init(calendar: .confirmed, delivery: .notNeeded, code: "meet_unavailable"))
        XCTAssertEqual(result?.title, "Event created without Google Meet.")
        result = try await toast(.init(calendar: .confirmed, delivery: .notNeeded, code: "invitation_past_event"))
        XCTAssertEqual(result?.title, "Event created. It has already ended, so no invitations went out.")
        result = try await toast(.init(calendar: .confirmed, delivery: .notNeeded, code: "invitation_already_sent"))
        XCTAssertEqual(result?.title, "Event created. Invitations had already gone out, so none were sent again.")
        XCTAssertEqual(result?.isSticky, false)
    }

    /// `calendar = failed`: nothing stands, so the form comes back and a new operation is safe.
    func testFailedCalendarReopensTheFormUnderANewOperation() async throws {
        let service = CreateModelService()
        let model = await loaded(service)
        await model.save()
        let first = try XCTUnwrap(model.operationID)
        await service.setReads([.success(.init(calendar: .failed, delivery: .notNeeded, code: "too_many_guests"))])
        await model.checkAgain()
        model.tryAgain()
        XCTAssertTrue(model.isOpen)
        XCTAssertEqual(model.message, "That's more guests than your plan allows. Remove some and try again.")
        await model.save()
        let commands = await service.commands
        XCTAssertEqual(commands.count, 2)
        XCTAssertNotEqual(commands[1].operationID, first)
    }

    /// `delivery = failed` offers no way to submit again: it would make a second event.
    func testFailedDeliveryNeverSubmitsAgain() async throws {
        let service = CreateModelService()
        let model = await loaded(service) { $0.guests = ["a@x.com"] }
        await model.save()
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .failed))])
        await model.checkAgain()
        XCTAssertEqual(model.toast?.action, .open)
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .failed))])
        await model.checkAgain()
        let commands = await service.commands
        XCTAssertEqual(commands.count, 1)
    }

    /// An answer asking again can't change ends the following: no "Saving event…" for ever.
    func testATerminalReadErrorStopsFollowingAndOffersCheckAgain() async throws {
        let service = CreateModelService()
        let model = await loaded(service)
        await model.save()
        await service.setReads([.failure(.unsupported)])
        await model.checkAgain()
        XCTAssertFalse(model.isFollowing)
        XCTAssertEqual(model.toast?.title, "Couldn't confirm the event yet")
        XCTAssertEqual(model.toast?.action, .checkAgain)
    }

    /// A pruned operation is done, quietly, and its ID is never submitted again.
    func testPrunedOperationEndsQuietly() async throws {
        let service = CreateModelService()
        let model = await loaded(service)
        await model.save()
        await service.setReads([.failure(.unknownOperation)])
        await model.checkAgain()
        XCTAssertNil(model.toast)
        XCTAssertNil(model.pendingCreate)
        let commands = await service.commands
        XCTAssertEqual(commands.count, 1)
    }

    /// P7-u1: the core gave the operation up (`deliveryUncertain` on a read). That is final: the toast says it may
    /// already be there, the dashed block goes, nothing is read or sent again.
    func testAGivenUpOperationShowsTheFinalUncertainStateAndStopsFollowing() async throws {
        let service = CreateModelService()
        let model = await loaded(service)
        await model.save()
        XCTAssertTrue(model.isFollowing)
        XCTAssertNotNil(model.pendingCreate)
        await service.setReads([.failure(.deliveryUncertain)])
        await readOnce()
        XCTAssertFalse(model.isFollowing, "still following a given-up operation")
        XCTAssertEqual(model.toast?.title, "Couldn't confirm the event")
        XCTAssertEqual(model.toast?.detail, CalendarEventCreateCopy.abandoned)
        XCTAssertNil(model.toast?.action)
        XCTAssertEqual(model.toast?.isSticky, true)
        XCTAssertNil(model.pendingCreate)
        let reads = await service.reads.count
        await readOnce()
        let after = await service.reads.count
        XCTAssertEqual(after, reads, "read again after the give-up")
        let commands = await service.commands
        XCTAssertEqual(commands.count, 1)
    }

    func testConfirmationAndAbandonmentInTheSameReadPreservesTheEvent() async throws {
        let service = CreateModelService()
        let model = await loaded(service)
        let effects = CalendarCreateEffects()
        model.effects = effects
        await model.save()
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .pending))])
        await service.setAbandonedRead()
        await readOnce()
        XCTAssertEqual(model.toast?.title, "Event created. Invitations may not have been sent.")
        XCTAssertEqual(model.toast?.action, .open)
        XCTAssertFalse(model.isFollowing)
        XCTAssertTrue(effects.pending.isEmpty)
        XCTAssertEqual(records.load().lastCalendarID, model.draft.calendarID)
    }

    /// Given up after the calendar confirmed: the event stands, its invitations can't be vouched for.
    func testAGivenUpConfirmedCreateSaysInvitationsMayNotHaveGone() async throws {
        let service = CreateModelService()
        let model = await loaded(service)
        await model.save()
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .pending)), .failure(.deliveryUncertain)])
        await readOnce()
        await readOnce()
        XCTAssertFalse(model.isFollowing)
        XCTAssertEqual(model.toast?.title, "Event created. Invitations may not have been sent.")
        XCTAssertEqual(model.toast?.action, .open)
    }

    /// The launch sweep drops a create the core gave up on: never confirmed here, and never read again.
    func testTheSweepDropsAGivenUpCreate() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("create-effects-\(UUID().uuidString)", isDirectory: true)
        addTeardownBlock { try? FileManager.default.removeItem(at: root) }
        let files = CalendarDeviceFiles(appDataRoot: root)
        let stores = CalendarRecordStores(preferences: records, links: records)
        let effects = CalendarCreateEffects(files: files)
        var given = draft()
        given.title = "Lunch"
        XCTAssertTrue(effects.add(.init(operationID: "op-given-up", accountID: "acc", draft: given, typedZoomLink: nil, addedAt: now)))
        XCTAssertTrue(effects.add(.init(operationID: "op-on-its-way", accountID: "acc", draft: given, typedZoomLink: nil, addedAt: now)))
        let service = SweepService(givenUp: ["op-given-up"])
        await effects.sweep(service, stores: stores, now: now)
        XCTAssertEqual(files.loadEffects().keys.sorted(), ["op-on-its-way"])
        XCTAssertEqual(records.load().lastCalendarID, "", "nothing recorded for a given-up create")
        let reads = await service.reads
        await effects.sweep(service, stores: stores, now: now)
        let again = await service.reads
        XCTAssertFalse(again.dropFirst(reads.count).contains { $0.contains("op-given-up") }, "a given-up create was read again")
    }

    func testConfirmationSavesPreferencesAndEmailLinkOnce() async throws {
        records.save(CalendarPreferences(zoomLink: "https://zoom.us/j/1", updatedAt: now))
        let service = CreateModelService()
        let model = await loaded(service) {
            $0.sourceEmail = CalendarEventSourceEmail(messageID: "<m@x.com>", accountID: "acc", subject: "Budget")
        }
        model.choose(calendarID: "google-meet")
        model.draft.meeting = .googleMeet
        await model.save()
        XCTAssertNil(records.link(eventID: "event-1"), "not before it is confirmed")
        XCTAssertEqual(records.load().lastCalendarID, "")
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .notNeeded))])
        await model.checkAgain()
        let saved = records.load()
        XCTAssertEqual(saved.lastCalendarID, "google-meet")
        XCTAssertEqual(saved.lastMeeting, .googleMeet)
        XCTAssertEqual(saved.zoomLink, "https://zoom.us/j/1", "the link stays")
        let link = try XCTUnwrap(records.link(eventID: "event-1"))
        XCTAssertEqual(link.messageID, "<m@x.com>")
        XCTAssertEqual(link.subject, "Budget")
    }

    func testARefusedCreateRecordsNothing() async throws {
        let service = CreateModelService()
        let model = await loaded(service) {
            $0.sourceEmail = CalendarEventSourceEmail(messageID: "<m@x.com>", accountID: "acc", subject: "Budget")
        }
        await model.save()
        await service.setReads([.success(.init(calendar: .failed, delivery: .notNeeded, code: "invitation_limit"))])
        await model.checkAgain()
        XCTAssertNil(records.link(eventID: "event-1"))
        XCTAssertEqual(records.load().lastCalendarID, "")
    }

    // MARK: A reply that never came

    func testALostReplyReadsTheReceiptInsteadOfCallingItFailed() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.deliveryUncertain])
        await service.setReads([.success(.init(calendar: .pending, delivery: .pending)), .success(.init(calendar: .confirmed, delivery: .notNeeded))])
        let model = await loaded(service)
        await model.save()
        XCTAssertFalse(model.isOpen)
        XCTAssertNil(model.toast)
        XCTAssertNotNil(model.pendingCreate)
        for _ in 0..<200 { if await service.reads.count >= 1 { break }; try? await Task.sleep(for: .milliseconds(2)) }
        await readOnce()
        let reads = await service.reads
        XCTAssertGreaterThanOrEqual(reads.count, 2)
        XCTAssertEqual(model.receipt?.calendar, .confirmed)
        XCTAssertNil(model.toast)
        let commands = await service.commands
        XCTAssertEqual(commands.count, 1, "nothing sent again")
    }

    func testClosingDuringALostSendStillReads() async throws {
        let service = CreateModelService()
        await service.holdNextSubmit()
        await service.setSubmitFailures([.deliveryUncertain])
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .notNeeded))])
        let model = await loaded(service)
        let saving = Task { await model.save() }
        await service.waitUntilHeld()
        model.cancel()
        await service.release()
        await saving.value
        for _ in 0..<200 where model.receipt?.calendar != .confirmed { try? await Task.sleep(for: .milliseconds(2)) }
        XCTAssertEqual(model.receipt?.calendar, .confirmed)
        XCTAssertNil(model.toast)
    }

    func testTheNodeNeverSawItIsNotSaved() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.deliveryUncertain])
        await service.setReads([.failure(.unknownOperation), .failure(.unknownOperation)])
        let box = ClockBox(now)
        let model = CalendarEventCreateModel(
            draft: draft { $0.title = "Lunch"; $0.calendarID = "google-plain" }, service: service, preferences: records, links: records,
            connections: [google], clock: { box.value }, sleep: { _ in try await Task.sleep(for: .seconds(60)) }
        )
        await model.save()
        box.value = now.addingTimeInterval(31)
        await model.checkAgain()
        XCTAssertEqual(model.toast?.title, "Event not saved")
        XCTAssertEqual(model.toast?.action, .tryAgain)
        XCTAssertNil(model.pendingCreate, "the block goes with it")
    }

    func testASendThatNeverLeftIsNotSavedAndDrawsNoBlock() async throws {
        let service = CreateModelService()
        await service.holdNextSubmit()
        await service.setSubmitFailures([.unavailable])
        let model = await loaded(service)
        let saving = Task { await model.save() }
        await service.waitUntilHeld()
        model.cancel()
        await service.release()
        await saving.value
        XCTAssertEqual(model.toast?.title, "Event not saved")
        XCTAssertNil(model.pendingCreate)
        let reads = await service.reads
        XCTAssertEqual(reads, [], "it never left: nothing to ask")

        let open = CreateModelService()
        await open.setSubmitFailures([.unavailable])
        let other = await loaded(open)
        await other.save()
        other.discard()
        XCTAssertNil(other.pendingCreate, "discarded")
        XCTAssertFalse(other.hasOperation)
    }

    func testEditsAfterALostReplyKeepTheEarlierDetailsAndSaySo() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.unavailable])
        let model = await loaded(service)
        await model.save()
        model.draft.title = "Dinner"
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .notNeeded))])
        await model.save()
        let commands = await service.commands
        XCTAssertEqual(commands.count, 1, "no second event")
        XCTAssertEqual(model.toast?.title, "Created with your earlier details")
        XCTAssertEqual(model.toast?.action, .open)
    }

    // MARK: Following to the end

    func testFollowingLastsUntilALateDeliveryFailure() async throws {
        let service = CreateModelService()
        let pending = NodeCalendarReceipt.Step(calendar: .confirmed, delivery: .pending)
        await service.setReads(Array(repeating: .success(pending), count: 18) + [.success(.init(calendar: .confirmed, delivery: .failed))])
        let model = await loaded(service) { $0.guests = ["a@x.com"] }
        await model.save()
        for _ in 0..<19 { await readOnce() }
        XCTAssertEqual(model.toast?.title, "Event created. Invitations couldn't be sent.")
        XCTAssertFalse(model.isFollowing)
    }

    func testAReceiptSeenElsewhereSettlesIt() async throws {
        let service = CreateModelService()
        let model = await loaded(service)
        await model.save()
        let id = try XCTUnwrap(model.operationID)
        for _ in 0..<50 { await Task.yield(); try? await Task.sleep(for: .milliseconds(2)) }
        await service.publish(.init(operationID: id, owner: .google, calendar: .confirmed, delivery: .notNeeded, code: "", eventID: "event-1", revision: "r"))
        for _ in 0..<200 where model.receipt?.calendar != .confirmed { try? await Task.sleep(for: .milliseconds(2)) }
        XCTAssertEqual(model.receipt?.calendar, .confirmed)
        XCTAssertNil(model.toast)
        XCTAssertFalse(model.isFollowing)
    }

    /// Client-runtime B4d: the receipt's move comes from the core's signal (`receiptUpdates()`, fed by
    /// `calendarChanged{receipts}`), with no read in between; the follow's own read waits a minute, as a safety net.
    func testTheReceiptSignalNotATimerMovesTheEvent() async throws {
        let service = CreateModelService()
        let waits = DurationLog()
        let parked = ManualSleep()
        let model = CalendarEventCreateModel(
            draft: draft { $0.guests = ["a@x.com"] }, service: service, preferences: records, links: records, clock: { [now] in now },
            sleep: { duration in waits.append(duration); try await parked.sleep() })
        await model.load()
        model.draft.title = "Lunch"
        await model.save()
        let id = try XCTUnwrap(model.operationID)
        for _ in 0..<200 where !parked.isWaiting { try? await Task.sleep(for: .milliseconds(2)) }
        XCTAssertEqual(waits.values, [.seconds(60)], "one safety read a minute, not a ladder of reads")
        let readsBefore = await service.reads.count

        await service.publish(.init(operationID: id, owner: .google, calendar: .confirmed, delivery: .pending, code: "", eventID: "event-1", revision: "r"))
        for _ in 0..<200 where model.receipt?.calendar != .confirmed { try? await Task.sleep(for: .milliseconds(2)) }
        XCTAssertEqual(model.receipt?.calendar, .confirmed)
        XCTAssertTrue(model.isFollowing, "the invitations are still on their way")
        await service.publish(.init(operationID: id, owner: .google, calendar: .confirmed, delivery: .confirmed, code: "", eventID: "event-1", revision: "r2"))
        for _ in 0..<200 where model.isFollowing { try? await Task.sleep(for: .milliseconds(2)) }
        XCTAssertFalse(model.isFollowing)
        let readsAfter = await service.reads.count
        XCTAssertEqual(readsAfter, readsBefore, "the signal moved it, not a read")
    }

    func testAnAuthorityGoneEndsTheStatus() async throws {
        let service = CreateModelService()
        await service.setReadCancelled(true)
        let model = await loaded(service)
        await model.save()
        await readOnce()
        XCTAssertNil(model.toast)
        XCTAssertNil(model.pendingCreate)
    }

    // MARK: Windows and quits

    /// The core follows the create after a quit (decision 12); what it owes the app (here, the email link) is on the
    /// effects ledger, and the launch sweep records it once the core confirms it.
    func testACreateConfirmedAfterAQuitStillSavesTheLink() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("create-effects-\(UUID().uuidString)", isDirectory: true)
        addTeardownBlock { try? FileManager.default.removeItem(at: root) }
        let files = CalendarDeviceFiles(appDataRoot: root)
        let stores = CalendarRecordStores(preferences: records, links: records)
        let service = CreateModelService()
        var first: CalendarCreateCoordinator? = CalendarCreateCoordinator(
            service: service, stores: stores, files: files, clock: { [now] in now }, sleep: { _ in try await Task.sleep(for: .seconds(600)) }
        )
        var draftValue = draft()
        draftValue.title = "Lunch"
        draftValue.sourceEmail = CalendarEventSourceEmail(messageID: "<m@x.com>", accountID: "acc", subject: "Budget")
        let form = try XCTUnwrap(first?.begin(draft: draftValue, connections: [google]))
        await form.save()
        let id = try XCTUnwrap(form.operationID)
        let calendarID = form.draft.calendarID
        XCTAssertEqual(files.loadEffects().keys.sorted(), [id], "on disk before it settles")
        first = nil

        await service.setReads([.success(.init(calendar: .confirmed, delivery: .notNeeded))])
        let relaunched = CalendarCreateEffects(files: files)
        await relaunched.sweep(service, stores: stores, now: now)
        XCTAssertEqual(records.link(eventID: "event-1")?.messageID, "<m@x.com>")
        XCTAssertEqual(records.load().lastCalendarID, calendarID)
        XCTAssertTrue(files.loadEffects().isEmpty, "recorded: nothing left owed")
        let commands = await service.commands
        XCTAssertEqual(commands.count, 1)
    }

    func testTryAgainAsksBeforeDiscardingAFormBeingTypedAndAsksForItsWeek() async throws {
        let service = CreateModelService()
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient, sleep: { _ in try await Task.sleep(for: .seconds(600)) })
        var value = draft()
        value.title = "Lunch"
        let failed = try XCTUnwrap(coordinator.begin(draft: value, connections: [google]))
        await failed.save()
        await service.setReads([.success(.init(calendar: .failed, delivery: .notNeeded))])
        await failed.checkAgain()

        let typing = try XCTUnwrap(coordinator.begin(draft: draft(), connections: [google]))
        typing.draft.title = "Mine"
        coordinator.perform(.tryAgain, on: failed)
        XCTAssertTrue(typing.isOpen)
        XCTAssertTrue(typing.showDiscardConfirmation)
        XCTAssertFalse(failed.isOpen, "not until asked")
        typing.keepEditing()
        XCTAssertFalse(failed.isOpen)
        XCTAssertNil(coordinator.formWeekRequest)

        coordinator.perform(.tryAgain, on: failed)
        typing.discard()
        XCTAssertTrue(failed.isOpen)
        XCTAssertEqual(coordinator.formWeekRequest, value.start)
    }

    // MARK: Final review

    func testRejectedAuthenticationOrAnUnreadableReplyKeepsTheOperation() async throws {
        for failure in [NodeCalendarError.unauthorized, .invalidResponse] {
            let service = CreateModelService()
            await service.setSubmitFailures([failure])
            let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            defer { try? FileManager.default.removeItem(at: directory) }
            let files = CalendarDeviceFiles(appDataRoot: directory)
            let coordinator = CalendarCreateCoordinator(service: service, stores: .transient, files: files, sleep: { _ in try await Task.sleep(for: .seconds(60)) })
            var value = draft()
            value.title = "Lunch"
            let form = try XCTUnwrap(coordinator.begin(draft: value, connections: [google]))
            await form.save()
            XCTAssertFalse(form.isOpen, "it may have been admitted: \(failure)")
            XCTAssertTrue(form.hasOperation)
            form.discard()
            XCTAssertTrue(form.hasOperation, "discard keeps what may have arrived")
            XCTAssertEqual(files.loadEffects().keys.sorted(), [form.operationID].compactMap { $0 }, "what it owes stays: \(failure)")
        }
    }

    func testAConflictOnCreateReadsTheReceiptAndOnlyGivesUpPastTheGrace() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.conflict])
        await service.setReads([.failure(.unknownOperation), .failure(.unknownOperation)])
        let box = ClockBox(now)
        let effects = CalendarCreateEffects()
        let form = CalendarEventCreateModel(
            draft: draft { $0.title = "Lunch"; $0.calendarID = "google-plain" }, service: service, preferences: records, links: records,
            connections: [google], clock: { box.value }, sleep: { _ in try await Task.sleep(for: .seconds(60)) }
        )
        form.effects = effects
        await form.save()
        XCTAssertFalse(form.isOpen, "a 409 can follow admission")
        let id = try XCTUnwrap(form.operationID)
        XCTAssertNotNil(effects.pending[id], "what it owes stays")
        await form.checkAgain()
        XCTAssertNotNil(effects.pending[id], "unknown inside the grace isn't an answer")
        XCTAssertNotEqual(form.toast?.title, "Event not saved")

        box.value = now.addingTimeInterval(31)
        await form.checkAgain()
        XCTAssertNil(effects.pending[id], "unknown past the grace: nothing stands")
        XCTAssertEqual(form.toast?.title, "Event not saved")
        let first = form.operationID
        form.tryAgain()
        XCTAssertTrue(form.isOpen)
        for _ in 0..<50 { await Task.yield() }
        await form.save()
        let sent = await service.commands
        XCTAssertEqual(sent.count, 2)
        XCTAssertNotEqual(sent[1].operationID, first, "its connection changed: a new operation")
    }

    func testAConflictThatArrivedIsFollowed() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.conflict])
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .notNeeded))])
        let form = await loaded(service) { $0.title = "Lunch" }
        await form.save()
        await form.checkAgain()
        XCTAssertEqual(form.receipt?.calendar, .confirmed)
        XCTAssertNil(form.toast)
    }

    func testTypingInTheFormDoesNotRedrawTheWeek() async throws {
        let service = CreateModelService()
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient)
        let week = CalendarWeekViewModel(service: service, clock: { [now] in now }, files: nil, creates: coordinator)
        let form = try XCTUnwrap(coordinator.begin(draft: draft(), connections: [google]))
        for _ in 0..<50 { await Task.yield() }
        var redraws = 0
        let watching = week.objectWillChange.sink { _ in redraws += 1 }
        form.draft.title = "L"
        form.draft.notes = "n"
        XCTAssertEqual(redraws, 0)
        form.discard()
        XCTAssertGreaterThan(redraws, 0, "closing it is the week's business")
        watching.cancel()
    }

    func testTwoCoordinatorsOfAnAccountKeepEachOthersOperations() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let files = CalendarDeviceFiles(appDataRoot: directory)
        let parked: @Sendable (Duration) async throws -> Void = { _ in try await Task.sleep(for: .seconds(60)) }
        let first = CalendarCreateCoordinator(service: CreateModelService(), stores: .transient, files: files, sleep: parked)
        let second = CalendarCreateCoordinator(service: CreateModelService(), stores: .transient, files: files, sleep: parked)
        var value = draft()
        value.title = "One"
        let one = try XCTUnwrap(first.begin(draft: value, connections: [google]))
        await one.save()
        value.title = "Two"
        let two = try XCTUnwrap(second.begin(draft: value, connections: [google]))
        await two.save()
        XCTAssertEqual(Set(files.loadEffects().keys), Set([one.operationID, two.operationID].compactMap { $0 }))
    }

    func testAnUnknownOperationRightAfterALostReplyIsNotYetNotSaved() async throws {
        let service = CreateModelService()
        await service.setSubmitFailures([.deliveryUncertain])
        await service.setReads([.failure(.unknownOperation), .failure(.unknownOperation)])
        let box = ClockBox(now)
        let parkedAfterOne: @Sendable (Duration) async throws -> Void = { _ in try await Task.sleep(for: .seconds(60)) }
        let form = CalendarEventCreateModel(draft: draft { $0.title = "Lunch"; $0.calendarID = "google-plain" }, service: service, preferences: records, links: records, connections: [google], clock: { box.value }, sleep: parkedAfterOne)
        await form.save()
        for _ in 0..<50 { await Task.yield() }
        XCTAssertNotEqual(form.toast?.title, "Event not saved", "the Node may still be working")
        box.value = now.addingTimeInterval(31)
        await form.checkAgain()
        XCTAssertEqual(form.toast?.title, "Event not saved")
    }

    func testOverAPlanLimitTheEventStandsAndNothingIsOfferedAgain() async throws {
        let service = CreateModelService()
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .failed, code: "recipient_limit"))])
        let model = await loaded(service) { $0.guests = ["a@x.com"] }
        await model.save()
        await model.checkAgain()
        XCTAssertEqual(model.toast?.title, "Event created. Invitations weren't sent: too many guests for your plan.")
        XCTAssertEqual(model.toast?.action, .open, "no retry")
    }

    func testAMeetingLinkStartsChosenOnlyWithGuestsAndForMeetOnItsCalendar() async {
        records.save(CalendarPreferences(lastCalendarID: "google-meet", lastMeeting: .googleMeet, updatedAt: now))
        let alone = await loaded(CreateModelService()) { $0.calendarID = "google-meet" }
        XCTAssertEqual(alone.draft.meeting, .none, "nobody to meet")
        let withGuest = await loaded(CreateModelService()) { $0.calendarID = "google-meet"; $0.guests = ["a@x.com"] }
        XCTAssertEqual(withGuest.draft.meeting, .googleMeet)
    }

    func testTheCommandKeyAsksThenDiscardsAndTheClickOnlyAsks() async {
        let model = await loaded(CreateModelService())
        model.draft.title = "Mine"
        model.cancel()
        model.cancel()
        XCTAssertTrue(model.isOpen, "a click while asked still only asks")
        model.cancelByKey()
        XCTAssertFalse(model.isOpen)
    }

    func testClickingAnEventWithAFormOpenIsAboutTheForm() throws {
        let service = CreateModelService()
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient)
        let week = CalendarWeekViewModel(service: service, clock: { [now] in now }, files: nil, creates: coordinator)
        XCTAssertFalse(week.closeFormBeforeSelecting())
        let form = try XCTUnwrap(coordinator.begin(draft: draft(), connections: [google]))
        form.draft.title = "Mine"
        XCTAssertTrue(week.closeFormBeforeSelecting())
        XCTAssertTrue(form.showDiscardConfirmation, "typed: it asks")
    }

    func testAMeetingLinkTypedInTheFormIsUsedAndSavedWithTheEvent() async throws {
        let service = CreateModelService()
        await service.setReads([.success(.init(calendar: .confirmed, delivery: .notNeeded))])
        let model = await loaded(service) { $0.title = "Lunch" }
        XCTAssertFalse(model.useZoomLink("zoom.us/j/1"), "a link starts with its scheme")
        XCTAssertTrue(model.useZoomLink(" https://zoom.us/j/1 "))
        XCTAssertEqual(model.draft.meeting, .zoom)
        XCTAssertEqual(records.load().zoomLink, "", "not until saved")
        model.reloadPreferences()
        XCTAssertEqual(model.zoomLink, "https://zoom.us/j/1", "a sync doesn't take it away")
        await model.save()
        await model.checkAgain()
        XCTAssertEqual(records.load().zoomLink, "https://zoom.us/j/1")
        let sent = await service.commands.compactMap(\.create).first
        XCTAssertTrue(sent?.notes.contains("https://zoom.us/j/1") == true)
    }

    func testOfflineWithNoCacheCantSayThereAreNoCalendars() async throws {
        let service = CreateModelService()
        await service.setConnectionsFailure(.unavailable)
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient)
        XCTAssertNotNil(coordinator.begin(draft: draft(), connections: []))
        for _ in 0..<200 where coordinator.notice == nil { try? await Task.sleep(for: .milliseconds(2)) }
        XCTAssertEqual(coordinator.notice, CalendarEventCreateCopy.calendarsUnknown)
    }

    func testOnlyTheWindowThatOpenedTheFormOwnsIt() async throws {
        let coordinator = CalendarCreateCoordinator(service: CreateModelService(), stores: .transient)
        let one = CalendarWeekViewModel(service: CreateModelService(), clock: { [now] in now }, files: nil, creates: coordinator)
        let two = CalendarWeekViewModel(service: CreateModelService(), clock: { [now] in now }, files: nil, creates: coordinator)
        coordinator.begin(draft: draft(), connections: [google], owner: one.formOwner)
        XCTAssertEqual(coordinator.formOwner, one.formOwner)
        XCTAssertNotEqual(coordinator.formOwner, two.formOwner)
        coordinator.claimForm(owner: two.formOwner)
        XCTAssertEqual(coordinator.formOwner, one.formOwner, "it has one")
    }

    func testWeekKeysDoNothingBehindAnOpenForm() async throws {
        let service = CreateModelService()
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient)
        let week = CalendarWeekViewModel(service: service, clock: { [now] in now }, files: nil, creates: coordinator)
        #if os(macOS)
        let commands = CalendarWorkspaceCommands()
        commands.model = week
        coordinator.begin(draft: draft(), connections: [google], owner: week.formOwner)
        let before = week.selectedDate
        commands.perform(.next)
        commands.perform(.today)
        commands.perform(.openSelected)
        let form = coordinator.form
        commands.perform(.newEvent)
        try? await Task.sleep(for: .milliseconds(20))
        XCTAssertEqual(week.selectedDate, before)
        XCTAssertTrue(coordinator.form === form)
        XCTAssertNil(week.selectedEventID)
        #endif
    }

    /// A link that can't be saved (its Message-ID is over the limit) leaves the create alone.
    func testAFailedLinkSaveIsNotAFailedCreate() async throws {
        let store = try makeStore()
        let records = SQLiteCalendarRecordStore(store: store)
        let service = CreateModelService()
        let model = CalendarEventCreateModel(
            draft: draft { $0.title = "Lunch"; $0.sourceEmail = CalendarEventSourceEmail(messageID: String(repeating: "m", count: 2000), accountID: "acc", subject: "S") },
            service: service, preferences: records, links: records, clock: { [now] in now }, sleep: { _ in try await Task.sleep(for: .seconds(60)) }
        )
        await model.load()
        await model.save()
        XCTAssertFalse(model.isOpen)
        XCTAssertTrue(model.isFollowing)
        XCTAssertNil(records.link(eventID: "event-1"))
    }

    func testConversationGuestsLoseEveryConnectionsAttendeeAddress() async {
        let model = await loaded(CreateModelService()) {
            $0.guests = ["anna@x.com", "ME@example.test", "me+dav@example.test", "x@example.test"]
            $0.isFromConversation = true
        }
        XCTAssertEqual(model.draft.guests, ["anna@x.com"])
        model.draft.title = ""
        XCTAssertFalse(model.isDirty, "that isn't an edit")
    }

    func testIdentityRequiredMessage() async {
        let service = CreateModelService()
        await service.setFirst(.failed, code: "identity_required")
        let model = await loaded(service)
        await model.save()
        XCTAssertTrue(model.isOpen)
        XCTAssertEqual(model.phase, .failed("Choose the address you send invitations from in Settings › Calendars."))
    }

    func testErrorsAndRefusalsInPlainWords() {
        XCTAssertEqual(CalendarEventCreateCopy.message(NodeCalendarError.unsupported), "Update Plainpost Sync to create events.")
        XCTAssertEqual(CalendarEventCreateCopy.message(NodeCalendarError.invalidResponse), "Update Plainpost Sync to create events.")
        XCTAssertEqual(CalendarEventCreateCopy.message(NodeCalendarError.unauthorized), "Calendar authorization expired. Reconnect in Settings.")
        for code in ["too_many_guests", "guest_address_unsupported", "invitation_limit", "meet_unavailable", "identity_required"] {
            XCTAssertNotEqual(CalendarEventCreateCopy.failure(code: code), CalendarEventCreateCopy.failure(code: "other"), code)
            XCTAssertFalse(CalendarEventCreateCopy.failure(code: code).contains("_"), code)
        }
    }

    func testFormEnforcesTheNodesLimits() async {
        let model = await loaded(CreateModelService())
        XCTAssertTrue(model.canSave)
        model.draft.notes = String(repeating: "a", count: 16_001)
        XCTAssertFalse(model.canSave)
        XCTAssertEqual(model.message, "Notes can be up to \(16_000.formatted()) characters.")
        model.draft.notes = ""
        model.draft.location = "a\nb"
        XCTAssertEqual(model.message, "The location has to be one line of plain text.")
        model.draft.location = ""
        model.draft.notes = "Agenda\u{1}"
        XCTAssertEqual(model.message, "The notes contain an invisible character that can't be saved. Remove it and try again.")
        model.draft.notes = "Agenda:\n\t- one"
        XCTAssertTrue(model.canSave)
        model.draft.notes = ""
        model.draft.guests = (0..<51).map { "g\($0)@x.com" }
        XCTAssertEqual(model.message, "Up to 50 guests.")
    }

    func testCancelAsksOnlyWhenDirty() async {
        let clean = await loaded(CreateModelService()) { $0.title = "" }
        clean.draft.title = ""
        clean.cancel()
        XCTAssertFalse(clean.showDiscardConfirmation)
        XCTAssertFalse(clean.isOpen)

        let dirty = await loaded(CreateModelService())
        dirty.cancel()
        XCTAssertTrue(dirty.showDiscardConfirmation)
        XCTAssertTrue(dirty.isOpen)
        dirty.discard()
        XCTAssertFalse(dirty.isOpen)
        XCTAssertFalse(dirty.hasOperation)
    }

    func testPendingCreatePlaceholderLifecycle() async throws {
        let service = CreateModelService()
        let coordinator = CalendarCreateCoordinator(
            service: service, stores: CalendarRecordStores(preferences: records, links: records), clock: { [now] in now },
            sleep: { _ in try await Task.sleep(for: .seconds(60)) }
        )
        let week = CalendarWeekViewModel(service: service, clock: { [now] in now }, files: nil, creates: coordinator)
        await week.load(refresh: true)
        XCTAssertTrue(week.pendingCreates.isEmpty)
        week.beginCreate(CalendarSlot(start: now, end: now.addingTimeInterval(1800), isAllDay: false))
        let form = try XCTUnwrap(week.creator)
        await form.load()
        form.draft.title = "Lunch"
        XCTAssertTrue(week.pendingCreates.isEmpty, "the form draws its own block")
        await form.save()
        XCTAssertNil(week.creator)
        XCTAssertEqual(week.pendingCreates.map(\.title), ["Lunch"])
        XCTAssertEqual(week.pendingCreates.first?.eventID, "event-1")

        await service.setReads([.success(.init(calendar: .failed, delivery: .notNeeded))])
        await form.checkAgain()
        XCTAssertTrue(week.pendingCreates.isEmpty, "removed after failed")
        week.stop()
    }

    func testBeginWithNoWritableCalendarSaysSoAndOpensNothing() async {
        let service = CreateModelService()
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient)
        let onlyReadOnly = NodeCalendarConnection(id: "g", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "", delivery: .google, enabled: true, calendars: [readOnly])
        XCTAssertNil(coordinator.begin(draft: draft(), connections: [onlyReadOnly]))
        XCTAssertNil(coordinator.form)
        XCTAssertEqual(coordinator.notice, "No calendar you can add events to. Connect one in Settings › Calendars.")
    }

    func testADirtyFormIsNotReplacedAndACleanOneIs() async throws {
        let coordinator = CalendarCreateCoordinator(service: CreateModelService(), stores: .transient)
        let first = try XCTUnwrap(coordinator.begin(draft: draft(), connections: [google]))
        let second = try XCTUnwrap(coordinator.begin(draft: draft(), connections: [google]))
        XCTAssertFalse(first === second)
        XCTAssertFalse(first.isOpen)
        second.draft.title = "Mine"
        XCTAssertTrue(coordinator.begin(draft: draft(), connections: [google]) === second)
    }

    func testCancelledEventLosesItsLink() async throws {
        let coordinator = CalendarCreateCoordinator(service: CreateModelService(), stores: CalendarRecordStores(preferences: records, links: records))
        records.save(CalendarEventLink(eventID: "gone", messageID: "<m>", accountID: "a", subject: "S", createdAt: now))
        records.save(CalendarEventLink(eventID: "series", messageID: "<m>", accountID: "a", subject: "S", createdAt: now))
        func event(_ id: String, cancelled: Bool, recurring: Bool) -> NodeCalendarEvent {
            let time = NodeCalendarTime(kind: .dateTime, value: "2026-10-25T09:00:00+01:00", timezone: "Europe/Zurich")
            return .init(id: id, connectionID: "g", calendarID: "c", recurrenceID: "", organizer: "", revision: "1", sequence: 0, stamp: "", title: "", location: "", notes: "", start: time, end: time, recurring: recurring, cancelled: cancelled, attendeeAddress: "", response: .accepted, canEditOccurrence: false, canEditSeries: false, canRespond: false, disabledReason: "", threadID: "", messageID: "", providerLink: "")
        }
        coordinator.forgetLinks(ofCancelled: [event("gone", cancelled: true, recurring: false), event("series", cancelled: true, recurring: true)])
        XCTAssertNil(records.link(eventID: "gone"))
        XCTAssertNotNil(records.link(eventID: "series"))
    }
}

private final class ClockBox: @unchecked Sendable {
    var value: Date
    init(_ value: Date) { self.value = value }
}
