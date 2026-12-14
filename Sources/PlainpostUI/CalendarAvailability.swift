import Foundation
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport

/// What the Sync Node's calendar capability probe established. The week shows only
/// for an enabled Node; a Node without the calendar routes needs an update, and a
/// Node that has not assembled every calendar owner (`disabled`) has no calendar.
/// `CalendarAccessRoute` says what Calendar does in each case.
public enum CalendarAvailability: Equatable, Sendable {
    case unknown, enabled, disabled, updateRequired

    public var showsCalendar: Bool { self == .enabled }

    /// A transient probe failure keeps the last capability this account's Node
    /// reported, so cached calendars stay reachable while offline.
    static func probe(_ service: any CalendarServing, lastKnownEnabled: Bool?) async -> CalendarAvailability {
        await probeSetup(service, lastKnownEnabled: lastKnownEnabled).availability
    }

    /// What every calendar entry point reads before it resolves its route, one read for both apps: the availability
    /// (kept in `cache` for offline launches) and the connections. A Node without Calendar reads no connections, unless
    /// the calendar also covers a Direct account, whose calendar is this device's own (P7-u2). Offline, `previous`
    /// stands.
    static func read(
        _ authority: any AccountCalendar, cache: CalendarSnapshotCache?, previous: [NodeCalendarConnection]?
    ) async -> (availability: CalendarAvailability, connections: [NodeCalendarConnection]?) {
        let availability = await probe(authority, lastKnownEnabled: cache?.loadAvailability())
        switch availability {
        case .enabled: cache?.saveAvailability(true)
        case .disabled, .updateRequired: cache?.saveAvailability(false)
        case .unknown: break
        }
        guard availability.showsCalendar || availability == .unknown || !authority.directAccountIDs.isEmpty else {
            return (availability, nil)
        }
        return (availability, (try? await authority.connections()) ?? previous)
    }

    /// The capability probe together with the Node's Google client availability.
    /// Google is `unknown` whenever the Node's capability could not be read.
    static func probeSetup(_ service: any CalendarServing, lastKnownEnabled: Bool?) async -> (availability: CalendarAvailability, google: CalendarGoogleSetup) {
        do {
            let capabilities = try await service.capabilities()
            guard capabilities.enabled else { return (.disabled, .unknown) }
            return (.enabled, CalendarGoogleSetup(capabilities.google))
        } catch NodeCalendarError.unsupported {
            return (.updateRequired, .unknown)
        } catch {
            return (lastKnownEnabled == true ? .enabled : .unknown, .unknown)
        }
    }

    /// Settings explain a Node that offers no calendar; the week view and mail
    /// threads show nothing for it.
    var settingsMessage: String? {
        switch self {
        case .disabled: NodeWording.current.isHosted ? PlainpostSyncCopy.calendarNotNow : "Calendar isn’t available on your server."
        case .updateRequired: NodeWording.current.isHosted ? PlainpostSyncCopy.calendarNotNow : "Calendar unavailable. Update your server to use Calendar."
        case .unknown, .enabled: nil
        }
    }
}

/// Whether the Sync Node can complete Google Calendar consent. The client ID
/// comes from the Node; the user never types it.
public enum CalendarGoogleSetup: Equatable, Sendable {
    case unknown, notConfigured, configured(clientID: String)

    init(_ availability: NodeCalendarGoogleAvailability) {
        if availability.configured, let clientID = availability.clientID, !clientID.isEmpty {
            self = .configured(clientID: clientID)
        } else {
            self = .notConfigured
        }
    }

    var clientID: String? {
        if case .configured(let clientID) = self { return clientID }
        return nil
    }

    var settingsMessage: String? {
        guard self == .notConfigured else { return nil }
        return NodeWording.current.isHosted ? PlainpostSyncCopy.googleCalendarNotNow : "Your server has no Google Calendar client configured."
    }
}

extension CalendarSnapshotCache {
    func loadAvailability() -> Bool? { try? read("availability.json") }
    func saveAvailability(_ enabled: Bool) { try? write(enabled, name: "availability.json") }
}
