import Foundation
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// Ask Mail's "Add to Calendar" on the device's calendar: the merged calendar over every mail account with one (the
/// Node's and each Direct account's own, P7-u2). The event goes the way the form's does, without the form: the call
/// returns once the calendar has admitted it, and the create's toast and "Saving…" block follow it from there.
@MainActor
final class PlainpostCalendarAskMailWriter {
    /// Where the next event goes.
    enum Target {
        /// Nothing to add to here: no calendar connected, or a Node without Calendar and no Direct account.
        case appleCalendar
        /// The calendar is the place and can't be read now: an event is never sent somewhere else because of a moment
        /// offline.
        case unavailable(String)
        /// Decision 4's default calendar, on the connection (and so the account) that holds it, with every connection
        /// read.
        case calendar(NodeCalendarCollection, connection: NodeCalendarConnection, connections: [NodeCalendarConnection])
    }

    private let service: any CalendarServing
    private let coordinator: CalendarCreateCoordinator
    private let timezoneID: () -> String

    init(service: any CalendarServing, coordinator: CalendarCreateCoordinator, timezoneID: @escaping () -> String = { TimeZone.current.identifier }) {
        self.service = service
        self.coordinator = coordinator
        self.timezoneID = timezoneID
    }

    /// The route Calendar's entry points would take (`CalendarAccessRoute`), turned into Ask Mail's: ready → the
    /// default calendar; nothing to add to → Apple Calendar; unreachable → an error in the calendar's own words.
    func target() async -> Target {
        let calendar = service as? any AccountCalendar
        let hasDirectAccount = !(calendar?.directAccountIDs.isEmpty ?? true)
        let availability = await CalendarAvailability.probe(service, lastKnownEnabled: nil)
        var connections: [NodeCalendarConnection]?
        var readFailure: (any Error)?
        if availability.showsCalendar || availability == .unknown || hasDirectAccount {
            do { connections = try await service.connections() } catch { readFailure = error }
        }
        var restoring = false
        // A state that can't be read isn't a restore Ask Mail knows of (it has none from before).
        if hasDirectAccount { restoring = await CalendarStoreNotice.read(calendar).state?.carryOverPending == true }
        let route = CalendarAccessRoute.resolve(
            hasAuthority: true, isMember: true, availability: availability, connections: connections,
            hasDirectAccount: hasDirectAccount, storeRestoring: restoring)
        switch route {
        case .ready:
            guard let connections, let chosen = await defaultCalendar(in: connections) else { return .appleCalendar }
            return .calendar(chosen.calendar, connection: chosen.connection, connections: connections)
        case .unreachable:
            if CalendarAccessCopy.onlyDirect(calendar), let copy = CalendarAccessCopy(route: .unreachable, onlyDirect: true) {
                return .unavailable([copy.title, copy.body].compactMap { $0 }.joined(separator: " "))
            }
            return .unavailable(CalendarEventCreateCopy.message(readFailure ?? NodeCalendarError.unavailable))
        case .connectCalendar, .needsCalendarAccess, .serverWithoutCalendar, .serverNeedsUpdate, .needsSync:
            return .appleCalendar
        case .connecting:
            return .unavailable(CalendarAccessCopy(route: .connecting)?.title ?? "")
        case .restoring:
            // Not Apple Calendar: the device's own calendars are coming back.
            return .unavailable(CalendarStoreNotice.restoring.text)
        }
    }

    /// The calendar a new event from Ask Mail goes on (decision 4), and the connection holding it: the form's saved
    /// choice, which names its account (`CalendarChoiceKey`, P7-g2), so two accounts' calendars of the same ID stay
    /// apart; else the Google primary, else the first writable, in the merged calendar's order (the Node's accounts,
    /// then each Direct account).
    func defaultCalendar(in connections: [NodeCalendarConnection]) async -> (calendar: NodeCalendarCollection, connection: NodeCalendarConnection)? {
        let saved = coordinator.stores.preferences.load()
        var accounts: [String: String] = [:]
        if let calendar = service as? any AccountCalendar {
            for connection in connections { accounts[connection.id] = await calendar.accountID(ofConnection: connection.id) }
        }
        guard let chosen = CalendarDefaultCalendar.chooseCalendar(
            chosen: saved.defaultCalendarID, lastUsed: saved.lastCalendarID, connections: connections, accounts: accounts)
        else { return nil }
        return (chosen.collection, chosen.connection)
    }

    /// Sends it on `calendarID` of `connectionID` only: the create can't land on another account's calendar of the
    /// same ID. The create is followed through the account owning that connection (`accountID(ofConnection:)`).
    func add(_ item: AskMailCalendarItem, calendarID: String, connectionID: String, connections: [NodeCalendarConnection]) async throws {
        var draft = Self.draft(item, timezoneID: timezoneID())
        draft.calendarID = calendarID
        let own = connections.filter { $0.id == connectionID }
        try await coordinator.add(draft, connections: own.isEmpty ? connections : own)
    }

    /// As the card or the tool gave it, with no end meaning an hour. No guests, no meeting link.
    static func draft(_ item: AskMailCalendarItem, timezoneID: String) -> CalendarEventDraft {
        CalendarEventDraft(
            title: item.title, location: item.location ?? "", notes: item.notes ?? "", start: item.start,
            end: item.end ?? item.start.addingTimeInterval(3_600), timezoneID: timezoneID
        )
    }
}
