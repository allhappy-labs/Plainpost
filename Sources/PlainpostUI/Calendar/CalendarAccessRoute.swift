import Foundation
import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostNodeTransport
import SwiftUI

/// Where a calendar entry point leads. Calendar on the rail, B and ⌘K are always there; this says
/// what pressing them does. A Node-backed account's calendar runs on Plainpost Sync; a Direct account's runs on this
/// device, on its own CalDAV server (P7-u2, decision 1). Nothing asked for is held to run later: the request ends with
/// the sheet.
enum CalendarAccessRoute: Equatable, Identifiable {
    case ready
    /// No mail account with a calendar, and no Plainpost Sync: only then does Calendar ask for it.
    case needsSync
    /// On Plainpost Sync, with its calendar service not started yet.
    case connecting
    case serverNeedsUpdate
    case serverWithoutCalendar
    /// Couldn't read the calendars, and none is known from before.
    case unreachable
    /// Nothing to add events to. Also a Direct account (one just moved off the Node included, decision 6) with no
    /// calendar of its own yet.
    case connectCalendar
    /// Nothing to add events to, and a Direct Google account's Google Calendar isn't connected yet (or its grant went):
    /// it connects on its own Google sign-in, for the calendar alone (SPEC-H 8.1).
    case needsCalendarAccess
    /// Nothing to add events to yet because the device calendar file is being restored (a storage reset's carry-over,
    /// R7): the connections come back on their own, so Connect isn't offered as if nothing were set up.
    case restoring

    var id: Self { self }

    /// `connections` is nil until they have been read once. `hasDirectAccount`: the calendar covers a Direct account,
    /// whose calendar is this device's own, so a Node without Calendar (or one out of date) doesn't take the week away.
    /// `googleAccessNeeded`: a Direct Google account's calendar waits for Google's consent (`CalendarGoogleAccess`).
    /// `storeRestoring`: the device calendar file's carry-over is still pending (`CalendarStoreNotice.restoring`).
    static func resolve(
        hasAuthority: Bool, isMember: Bool, availability: CalendarAvailability, connections: [NodeCalendarConnection]?,
        hasDirectAccount: Bool = false, googleAccessNeeded: Bool = false, storeRestoring: Bool = false
    ) -> CalendarAccessRoute {
        guard hasAuthority else { return isMember ? .connecting : .needsSync }
        if !hasDirectAccount {
            switch availability {
            case .disabled: return .serverWithoutCalendar
            case .updateRequired: return .serverNeedsUpdate
            case .enabled, .unknown: break
            }
        }
        guard let connections else { return .unreachable }
        if connections.contains(where: { $0.enabled && $0.calendars.contains(where: \.writable) }) { return .ready }
        if storeRestoring && hasDirectAccount { return .restoring }
        return googleAccessNeeded && hasDirectAccount ? .needsCalendarAccess : .connectCalendar
    }

    /// The route of `authority` (the device's calendar, nil without one).
    static func resolve(
        authority: (any AccountCalendar)?, isMember: Bool, availability: CalendarAvailability, connections: [NodeCalendarConnection]?,
        googleAccessNeeded: [String] = [], storeRestoring: Bool = false
    ) -> CalendarAccessRoute {
        resolve(
            hasAuthority: authority != nil, isMember: isMember, availability: availability, connections: connections,
            hasDirectAccount: authority.map { !$0.directAccountIDs.isEmpty } ?? false,
            googleAccessNeeded: authority.map { calendar in googleAccessNeeded.contains(where: calendar.directAccountIDs.contains) } ?? false,
            storeRestoring: storeRestoring)
    }

    /// In place of the week: these have no week to show. The rest keep it, with its own states.
    var replacesWeek: Bool {
        switch self {
        case .needsSync, .serverNeedsUpdate, .serverWithoutCalendar: true
        case .ready, .connecting, .unreachable, .connectCalendar, .needsCalendarAccess, .restoring: false
        }
    }
}

/// The words and buttons of a route's sheet, and of the page that replaces the week.
struct CalendarAccessCopy: Equatable {
    enum Action: Equatable {
        case turnOn, ownServer, connect, allowCalendarAccess, retry, ok, notNow

        var title: String {
            switch self {
            case .turnOn: "Turn on Plainpost Sync"
            case .ownServer: "Use my own server"
            case .connect: "Connect a calendar"
            case .allowCalendarAccess: "Connect Google Calendar"
            case .retry: "Retry"
            case .ok: "OK"
            case .notNow: "Not now"
            }
        }

        var identifier: String {
            switch self {
            case .turnOn: "calendar.access.turnOn"
            case .ownServer: "calendar.access.ownServer"
            case .connect: "calendar.access.connect"
            case .allowCalendarAccess: "calendar.access.allowCalendarAccess"
            case .retry: "calendar.access.retry"
            case .ok: "calendar.access.ok"
            case .notNow: "calendar.access.notNow"
            }
        }
    }

    let title: String
    var body: String?
    /// Primary first.
    let actions: [Action]

    /// `turnOnOffered`: this build can turn Plainpost Sync on, so needing it offers that first. `onlyDirect`: every
    /// account's calendar is this device's own (no Node account), so the words never mention Plainpost Sync.
    init?(route: CalendarAccessRoute, turnOnOffered: Bool = false, onlyDirect: Bool = false) {
        switch route {
        case .ready:
            return nil
        case .needsSync:
            title = "Calendar needs Plainpost Sync"
            body = "It connects your Google or CalDAV calendars and sends invitations, even when your devices are off."
            actions = (turnOnOffered ? [.turnOn] : []) + [.ownServer, .notNow]
        case .connecting:
            title = "Plainpost Sync is still connecting."
            actions = [.retry, .notNow]
        case .serverNeedsUpdate:
            title = "Your server needs an update for Calendar."
            actions = [.ok]
        case .serverWithoutCalendar:
            title = "Your server doesn't offer Calendar."
            actions = [.ok]
        case .unreachable:
            title = onlyDirect ? "Your calendars couldn't be read right now." : "Plainpost Sync isn't reachable right now."
            body = "Try again in a moment."
            actions = [.ok]
        case .connectCalendar:
            title = "Connect a calendar"
            body = onlyDirect ? Self.directConnectBody : "Add Google Calendar or CalDAV to create events from your mail."
            actions = [.connect, .notNow]
        case .needsCalendarAccess:
            title = "Connect Google Calendar"
            body = Self.googleAccessBody
            actions = [.allowCalendarAccess, .notNow]
        case .restoring:
            title = CalendarStoreNotice.restoringTitle
            body = CalendarStoreNotice.restoringMessage
            actions = [.retry, .notNow]
        }
    }
}

extension CalendarAccessCopy {
    /// A Direct account's calendar: its own CalDAV server, user name and password (decision 5).
    static let directConnectBody = "Add your calendar’s CalDAV server to create events from your mail. It uses its own user name and password, not your mail password."
    /// A Direct Google account's calendar runs on its own Google sign-in, for the calendar alone (SPEC-H 8.1).
    static let googleAccessBody = "Sign in with Google to show your Google Calendar here. Plainpost asks only for your calendars; your mail stays as it is."

    /// Every calendar entry point on both apps builds its copy here: needing Plainpost Sync
    /// offers turning it on wherever this build can.
    @MainActor init?(route: CalendarAccessRoute, host: PlainpostSettingsHost, authority: (any AccountCalendar)? = nil) {
        self.init(route: route, turnOnOffered: host.plainpostSync?.allows(.settings) == true, onlyDirect: Self.onlyDirect(authority))
    }

    /// Every account the calendar covers is Direct.
    static func onlyDirect(_ authority: (any AccountCalendar)?) -> Bool {
        guard let authority else { return false }
        let direct = authority.directAccountIDs
        return !direct.isEmpty && authority.calendarAccountIDs.allSatisfy(direct.contains)
    }

    /// What a button does, on both apps. `openSettings` opens a section of the app's Settings;
    /// `retry` tries what was asked again.
    @MainActor static func perform(
        _ action: Action, host: PlainpostSettingsHost, openSettings: (PlainpostSettingsSection) -> Void, retry: () -> Void
    ) {
        switch action {
        case .turnOn:
            if let sync = host.plainpostSync { sync.present(.settings) } else { openSettings(.syncNode) }
        case .ownServer: openSettings(.syncNode)
        case .connect: openSettings(.calendars)
        case .allowCalendarAccess:
            // Settings › Calendars asks Google as it opens, where the outcome shows (Connect Google Calendar).
            CalendarGoogleAccessRequest.shared.request()
            openSettings(.calendars)
        case .retry: retry()
        case .ok, .notNow: break
        }
    }
}

/// A route's sheet over the mail: the title, the body, then the buttons stacked.
struct CalendarAccessSheet: View {
    let copy: CalendarAccessCopy
    let perform: (CalendarAccessCopy.Action) -> Void

    var body: some View {
        ActionPrompt(
            title: copy.title, message: copy.body, layout: .sheet,
            actions: copy.actions.map { action in PlainpostPromptAction(action.title, identifier: action.identifier) { perform(action) } }
        )
        .padding(PlainpostTokens.Spacing.xxl)
        #if os(macOS)
        .frame(width: 420)
        #endif
        // Esc, whichever button is primary.
        .background {
            Button("") { perform(copy.actions.last ?? .ok) }
                .keyboardShortcut(.cancelAction)
                .opacity(0)
                .accessibilityHidden(true)
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("calendar.access.sheet")
    }
}

/// What Calendar on the rail shows when there is no week: the same words, on the page.
struct CalendarAccessPage: View {
    let copy: CalendarAccessCopy
    let perform: (CalendarAccessCopy.Action) -> Void
    /// A page with no action of its own still offers another try.
    var offersRetry = true

    var body: some View {
        ActionPrompt(
            systemImage: "calendar", title: copy.title, message: copy.body, layout: .page,
            actions: pageActions.map { action in PlainpostPromptAction(action.title, identifier: action.identifier) { perform(action) } }
        )
        .accessibilityIdentifier("calendar.access.page")
    }

    private var pageActions: [CalendarAccessCopy.Action] {
        let actions = copy.actions.filter { $0 != .notNow && $0 != .ok }
        return actions.isEmpty && offersRetry ? [.retry] : actions
    }
}
