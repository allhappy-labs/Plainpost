#if os(iOS)
import Combine
import Foundation
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostNodeTransport

/// What the iPhone's Calendar and New Event can reach. Nothing here runs until something asks: the
/// mail never waits on it, and a Direct iPhone asks no server.
@MainActor
final class MobileCalendarAccess: ObservableObject {
    /// What the entry points route on, read by the shared probe (the Mac's root view holds the same).
    @Published private(set) var probe = CalendarAccessProbe()
    @Published private(set) var authority: (any AccountCalendar)?
    @Published private(set) var isMember = false
    /// True until the first look has finished: no state to show yet.
    @Published private(set) var isFirstLook = true
    /// Which accounts sign in with Google (the host's `calendarGoogleConsent`); nil: Calendar never asks Google.
    var isGoogleAccount: (@MainActor @Sendable (String) -> Bool)?
    /// A thread card's "Show in calendar": the shell opens the Calendar tab and the calendar shows this occurrence.
    @Published private(set) var revealRequest: CalendarEventSelection?

    private let deviceAccount: DeviceAccountModel?
    private let stores: CalendarRecordStores?
    private let appDataRoot: URL?
    private var observations: Set<AnyCancellable> = []

    init(deviceAccount: DeviceAccountModel?, stores: CalendarRecordStores?, appDataRoot: URL?) {
        self.deviceAccount = deviceAccount
        self.stores = stores
        self.appDataRoot = appDataRoot
        deviceAccount?.$calendarAuthority.removeDuplicates { $0 === $1 }.sink { [weak self] in self?.authority = $0 }.store(in: &observations)
        // Leaving the account wipes its cached calendar: `DeviceAccountModel` does that for both apps.
        deviceAccount?.$isNodeAccount.removeDuplicates().sink { [weak self] in self?.isMember = $0 }.store(in: &observations)
    }

    var availability: CalendarAvailability { probe.availability }
    /// Nil until they have been read once.
    var connections: [NodeCalendarConnection]? { probe.connections }
    /// The Direct Google accounts whose calendar Google hasn't allowed yet (P7-g2).
    var googleAccessNeeded: [String] { probe.googleAccessNeeded }

    var route: CalendarAccessRoute { probe.route(authority: authority, isMember: isMember) }

    /// Whether there is a calendar to look at, writable or not.
    var hasCalendars: Bool { connections?.contains { $0.enabled && !$0.calendars.isEmpty } ?? false }

    /// The device's calendar files (view settings, the create effects), when this runtime has a place for them.
    var files: CalendarDeviceFiles? { appDataRoot.map { CalendarDeviceFiles(appDataRoot: $0) } }

    /// The last known availability, kept with the account's calendar.
    private func availabilityFile(for authority: any AccountCalendar) -> CalendarSnapshotCache? {
        appDataRoot.map { CalendarSnapshotCache(accountID: authority.accountID, appDataRoot: $0) }
    }

    /// One per authority, shared with Ask Mail: what the app kept before the switch is handed to the core, and
    /// confirmed creates record their effects, as it is made.
    func coordinator(for authority: any AccountCalendar) -> CalendarCreateCoordinator {
        .shared(authority: authority, stores: stores, files: files)
    }

    /// Builds the authority if there can be one and reads what it offers. Offline, the last
    /// calendars seen stand.
    func refresh() async {
        defer { isFirstLook = false }
        if let deviceAccount {
            await deviceAccount.prepareCalendarAuthority()
            authority = deviceAccount.calendarAuthority
            isMember = deviceAccount.isNodeAccount
        }
        probe = await CalendarAccessProbe.read(
            authority, cache: authority.flatMap(availabilityFile(for:)), previous: connections,
            wasRestoring: probe.storeRestoring, isGoogleAccount: isGoogleAccount)
    }

    /// What the app kept before the switch goes to the core, and a create confirmed after the app quit records its
    /// effects, from launch, whichever tab shows. Only something left to do costs anything: the check is two files.
    /// True when there is nothing left to do; false when the calendar couldn't be built yet.
    @discardableResult
    func resumeSavedCreates() async -> Bool {
        // Legacy intents exist only for a Node account; pending effects for any account with a calendar (P7-u2).
        guard let appDataRoot, deviceAccount != nil else { return true }
        let effects = files.map(CalendarCreateEffects.shared)
        guard CalendarSwitchImport.hasPendingIntents(appDataRoot: appDataRoot) || effects?.pending.isEmpty == false else { return true }
        await deviceAccount?.prepareCalendarAuthority()
        guard let authority = deviceAccount?.calendarAuthority else { return false }
        _ = coordinator(for: authority)
        return true
    }

    /// A conversation is opening: its invitation cards need to know whether there is a calendar. The first one reads
    /// it; after that the Calendar tab keeps it current. The mail never waits on it.
    func prepareForInvitations() async {
        guard isFirstLook else { return }
        await refresh()
    }

    /// "Show in calendar" on an invitation card.
    func show(_ selection: CalendarEventSelection) { revealRequest = selection }

    /// The occurrence to show, once: the calendar takes it as it opens or while it shows.
    func takeRevealRequest() -> CalendarEventSelection? {
        defer { revealRequest = nil }
        return revealRequest
    }

    /// The Calendar tab was left without showing it (no calendar to show it in): it never comes back later.
    func dropRevealRequest() {
        if revealRequest != nil { revealRequest = nil }
    }

    /// A notification opened its message over Calendar. A form with nothing typed goes; one with
    /// something typed stays, and says what happened behind it.
    func messageOpenedBehind() {
        guard let authority, let form = coordinator(for: authority).form else { return }
        if form.isDirty { form.openedBehind = true } else { form.discard() }
    }
}
#endif
