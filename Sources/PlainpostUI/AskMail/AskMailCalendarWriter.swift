import EventKit
import Foundation
import PlainpostCore
import PlainpostNodeTransport

/// Errors surfaced when Ask Mail's "Add to Calendar" / "Remind me" actions cannot be completed.
public enum AskMailCalendarError: Error, Equatable {
    case accessDenied
    case noDefaultList
    /// Plainpost's calendar didn't take the event, in words the chat can show.
    case plainpostCalendar(String)
    /// The approved calendar isn't where the event would go any more.
    case routeChanged
}

/// Writes calendar events and reminders on behalf of Ask Mail cards (flight, event, booking,
/// invoice). Ask Mail never reads existing calendar/reminder data — only write access is
/// requested.
public protocol AskMailCalendarWriting: Sendable {
    func addEvent(_ item: AskMailCalendarItem) async throws
    func addReminder(_ item: AskMailReminderItem) async throws
    /// Where `addEvent` would put an event now.
    func eventRoute() async -> AskMailEventRoute
    /// Adds it only if that is still where it goes, else throws `routeChanged`: what the user
    /// approved is where it lands.
    func addEvent(_ item: AskMailCalendarItem, expecting route: AskMailEventRoute) async throws
}

/// Where Ask Mail's next event goes.
public enum AskMailEventRoute: Equatable, Sendable {
    case appleCalendar
    /// A calendar of the device's merged calendar: `connectionID` says whose (the account owning that connection), so
    /// two accounts' calendars sharing an ID never stand in for each other (P7-u3).
    case plainpost(calendarID: String, name: String, connectionID: String = "")
    /// Plainpost's calendar is the place, and can't take it now, for this reason.
    case unavailable(String)

    /// What an approval calls it.
    var calendarName: String {
        if case .plainpost(_, let name, _) = self { name } else { "Calendar" }
    }
}

extension AskMailCalendarWriting {
    public func eventRoute() async -> AskMailEventRoute { .appleCalendar }
    public func addEvent(_ item: AskMailCalendarItem, expecting route: AskMailEventRoute) async throws {
        try await addEvent(item)
    }
}

/// Events go to the device's calendar (the merged calendar over every mail account with one: the Node's, and each
/// Direct account's own, P7-u2) when it has a writable calendar: decision 4's default calendar, on its own account.
/// Where it goes is `CalendarAccessRoute`, the same answer Calendar's entry points give. Apple Calendar is for a device
/// whose accounts have no calendar, or none to add to; a calendar that can't take the event now (still connecting,
/// unreachable) gives an error, never an event somewhere else. Reminders stay with Apple Reminders.
struct RoutingAskMailCalendarWriter: AskMailCalendarWriting {
    /// Asked every time: accounts, their routes and Plainpost Sync can change while the app runs.
    let plainpost: @MainActor @Sendable () -> PlainpostCalendarAskMailWriter?
    /// Only for a device with no calendar yet: a Node member's is still connecting, anyone else's is Apple Calendar.
    let isMember: @MainActor @Sendable () -> Bool
    let eventKit: any AskMailCalendarWriting
    /// Brings the calendar up when it hasn't been built yet: the iPhone builds it on first need.
    var prepare: @MainActor @Sendable () async -> Void = {}

    func addEvent(_ item: AskMailCalendarItem) async throws {
        let target = await resolve()
        try await add(item, to: target)
    }

    func addEvent(_ item: AskMailCalendarItem, expecting route: AskMailEventRoute) async throws {
        let target = await resolve()
        guard target.route == route else { throw AskMailCalendarError.routeChanged }
        try await add(item, to: target)
    }

    func addReminder(_ item: AskMailReminderItem) async throws {
        try await eventKit.addReminder(item)
    }

    func eventRoute() async -> AskMailEventRoute { await resolve().route }

    private struct Target: @unchecked Sendable {
        let route: AskMailEventRoute
        var writer: PlainpostCalendarAskMailWriter?
        var connections: [NodeCalendarConnection] = []
    }

    @MainActor
    private func resolve() async -> Target {
        if plainpost() == nil { await prepare() }
        guard let writer = plainpost() else {
            switch CalendarAccessRoute.resolve(
                authority: nil, isMember: isMember(), availability: .unknown, connections: nil
            ) {
            case .connecting: return Target(route: .unavailable(CalendarAccessCopy(route: .connecting)?.title ?? ""))
            default: return Target(route: .appleCalendar)
            }
        }
        switch await writer.target() {
        case .appleCalendar:
            return Target(route: .appleCalendar)
        case .unavailable(let message):
            return Target(route: .unavailable(message))
        case .calendar(let calendar, let connection, let connections):
            return Target(
                route: .plainpost(calendarID: calendar.id, name: calendar.name, connectionID: connection.id),
                writer: writer, connections: connections)
        }
    }

    private func add(_ item: AskMailCalendarItem, to target: Target) async throws {
        switch target.route {
        case .appleCalendar:
            try await eventKit.addEvent(item)
        case .unavailable(let message):
            throw AskMailCalendarError.plainpostCalendar(message)
        case .plainpost(let calendarID, _, let connectionID):
            try await target.writer?.add(item, calendarID: calendarID, connectionID: connectionID, connections: target.connections)
        }
    }
}

/// `EventKitAskMailCalendarWriter` backs `AskMailCalendarWriting` with `EventKit`. Access is
/// requested lazily, once per call, matching the "Add to Calendar" / "Remind me" action taps.
public final class EventKitAskMailCalendarWriter: AskMailCalendarWriting, @unchecked Sendable {
    private let lock = NSLock()
    private var eventStore: EKEventStore?

    public init() {}

    /// Created on the first Add to Calendar / Remind me tap, not when Ask Mail loads.
    private var store: EKEventStore {
        lock.withLock {
            if let eventStore { return eventStore }
            let created = EKEventStore()
            eventStore = created
            return created
        }
    }

    var hasCreatedEventStore: Bool { lock.withLock { eventStore != nil } }

    public func addEvent(_ item: AskMailCalendarItem) async throws {
        guard try await store.requestWriteOnlyAccessToEvents() else { throw AskMailCalendarError.accessDenied }
        let event = Self.makeEvent(item, store: store)
        guard let calendar = store.defaultCalendarForNewEvents else { throw AskMailCalendarError.noDefaultList }
        event.calendar = calendar
        try store.save(event, span: .thisEvent, commit: true)
    }

    public func addReminder(_ item: AskMailReminderItem) async throws {
        guard try await store.requestFullAccessToReminders() else { throw AskMailCalendarError.accessDenied }
        let reminder = Self.makeReminder(item, store: store)
        guard let list = store.defaultCalendarForNewReminders() else { throw AskMailCalendarError.noDefaultList }
        reminder.calendar = list
        try store.save(reminder, commit: true)
    }

    /// Pure mapping from an Ask Mail calendar item to an `EKEvent`. An absent `end` defaults to
    /// one hour after `start`. Testable without triggering a permission prompt.
    static func makeEvent(_ item: AskMailCalendarItem, store: EKEventStore) -> EKEvent {
        let event = EKEvent(eventStore: store)
        event.title = item.title
        event.startDate = item.start
        event.endDate = item.end ?? item.start.addingTimeInterval(3_600)
        event.location = item.location
        event.notes = item.notes
        return event
    }

    /// Pure mapping from an Ask Mail reminder item to an `EKReminder`. Testable without
    /// triggering a permission prompt.
    static func makeReminder(_ item: AskMailReminderItem, store: EKEventStore) -> EKReminder {
        let reminder = EKReminder(eventStore: store)
        reminder.title = item.title
        reminder.notes = item.notes
        var components = Calendar.current.dateComponents(in: .current, from: item.due)
        // Set explicitly so `dueDateComponents.date` reliably round-trips to `item.due`.
        components.calendar = Calendar.current
        reminder.dueDateComponents = components
        return reminder
    }
}
