import Foundation
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// What Calendar's entry points route on (B, ⌘K, the rail on the Mac; Calendar and New Event on the iPhone), read once
/// for both apps: the availability, the calendars as last read, the Direct Google accounts waiting for Google's consent,
/// and whether the device calendar file is being restored (R7). Each app's shell only holds it
/// (`PlainpostRootView`'s state, `MobileCalendarAccess`) and asks `route` of it.
struct CalendarAccessProbe {
    var availability: CalendarAvailability = .unknown
    /// Nil until they have been read once.
    var connections: [NodeCalendarConnection]?
    /// The Direct Google accounts whose calendar Google hasn't allowed yet (P7-g2).
    var googleAccessNeeded: [String] = []
    /// The device calendar file's carry-over is pending (`CalendarStoreNotice.restoring`): no Connect offered meanwhile.
    var storeRestoring = false

    /// The route of `authority` (nil without one) over what was read.
    func route(authority: (any AccountCalendar)?, isMember: Bool) -> CalendarAccessRoute {
        CalendarAccessRoute.resolve(
            authority: authority, isMember: isMember, availability: availability, connections: connections,
            googleAccessNeeded: googleAccessNeeded, storeRestoring: storeRestoring)
    }

    /// Reads it all for `authority`. Offline, `previous` (the last calendars seen) stands, and so does `wasRestoring`
    /// when the file's state can't be read; without an authority there is nothing to read. `isGoogleAccount` nil:
    /// Calendar never asks Google.
    @MainActor
    static func read(
        _ authority: (any AccountCalendar)?, cache: CalendarSnapshotCache?, previous: [NodeCalendarConnection]?,
        wasRestoring: Bool = false, isGoogleAccount: (@MainActor @Sendable (String) -> Bool)?
    ) async -> CalendarAccessProbe {
        guard let authority else { return CalendarAccessProbe() }
        let read = await CalendarAvailability.read(authority, cache: cache, previous: previous)
        let googleNeeded = await CalendarGoogleAccess.accountsNeedingAccess(
            authority, connections: read.connections, isGoogleAccount: isGoogleAccount)
        let restoring = switch await CalendarStoreNotice.read(authority) {
        case let .state(state): state?.carryOverPending == true
        case .unreadable: wasRestoring
        }
        return CalendarAccessProbe(
            availability: read.availability, connections: read.connections, googleAccessNeeded: googleNeeded,
            storeRestoring: restoring)
    }
}
