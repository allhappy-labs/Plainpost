#if DEBUG
import Foundation
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// P7-g2's UI acceptance on both apps (SPEC-H 8.1's Connect Google Calendar): a Direct Gmail account whose calendar
/// waits for its own Google sign-in, with a fake consent in place of Google's page. The calendar is an in-memory one
/// that answers as the core does (`CalendarAccess` connect, then needsCalendarAccess after a refused setup;
/// `CalendarConfigure{googleExistingGrant}` `access_not_granted` while no calendar grant is kept, and a setup with the
/// consent's code connecting it unless the fake consent left the calendar out). Nothing reaches Google or a core.
/// iPhone: `PLAINPOST_UI_TEST_CALENDAR=google-direct`; Mac seeded store: `PLAINPOST_SEEDED_CALENDAR=google-direct`.
/// `PLAINPOST_UI_TEST_GOOGLE_CONSENT=partial`: the consent leaves the calendar out (the user unticked it).
public enum DebugGoogleConsentCalendar {
    public static let scenario = "google-direct"
    public static let accountID = "seeded-calendar-google"

    /// The fake consent both hosts and Settings use while the scenario runs.
    @MainActor public private(set) static var consent: CalendarGoogleConsent?

    /// The scenario's device account, its fake consent installed.
    @MainActor
    public static func deviceAccount(environment: [String: String] = ProcessInfo.processInfo.environment) -> DeviceAccountModel {
        let calendar = Calendar()
        let grants = environment["PLAINPOST_UI_TEST_GOOGLE_CONSENT"] != "partial"
        consent = CalendarGoogleConsent(
            isGoogleAccount: { $0 == accountID },
            authorize: { _ in
                // Google's page, answered: a moment, then a code granting the calendar (or leaving it out).
                try await Task.sleep(for: .milliseconds(300))
                return GmailAuthorizationCode(
                    code: grants ? "granted" : "partial", verifier: String(repeating: "v", count: 43),
                    redirectURI: "http://127.0.0.1:53682/oauth/mail/google")
            })
        return DeviceAccountModel(
            isNodeAccount: false,
            calendarAuthorityFactory: { calendar },
            calendarSendingMailboxesFactory: { [] },
            calendarAccountIDs: { [accountID] })
    }

    /// The scenario's calendar: one Direct account, no connection until Google allows it.
    actor Calendar: AccountCalendar {
        nonisolated let accountID = DebugGoogleConsentCalendar.accountID
        nonisolated var calendarAccountIDs: [String] { [accountID] }
        nonisolated var directAccountIDs: Set<String> { [accountID] }
        /// A calendar grant is kept (the consent's code granted the calendar).
        private var granted = false
        private var refused = false
        private var list: [NodeCalendarConnection] = []
        private var next = 0

        func calendarAccess(accountID id: String) async throws -> CoreCalendarAccess? {
            guard id == accountID else { return nil }
            let state: CoreAPIV1.CalendarAccessState = list.contains(where: \.enabled) ? .ready : refused ? .needsCalendarAccess : .connect
            return CoreCalendarAccess(accountID: id, route: .direct, state: state)
        }

        func configure(_ command: NodeCalendarConnectionCommand, accountID id: String) async throws -> NodeCalendarConnectionResult {
            try await configure(command)
        }

        func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult {
            guard command.kind == .google else { throw NodeCalendarError.unavailable }
            next += 1
            if let code = command.configuration.google { granted = code.authorizationCode == "granted" }
            guard granted else {
                refused = true
                let failed = connection(id: "google-attempt-\(next)", enabled: false)
                list.append(failed)
                return .init(connection: failed, operationID: command.operationID, state: .failed, code: .accessNotGranted)
            }
            refused = false
            let connected = connection(id: "google-\(next)", enabled: true)
            list.append(connected)
            return .init(connection: connected, operationID: command.operationID, state: .confirmed)
        }

        func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult {
            let gone = list.first { $0.id == command.connectionID } ?? connection(id: command.connectionID, enabled: false)
            list.removeAll { $0.id == command.connectionID }
            return .init(connection: gone, operationID: command.operationID, state: .confirmed)
        }

        private func connection(id: String, enabled: Bool) -> NodeCalendarConnection {
            NodeCalendarConnection(
                id: id, generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "seeded@gmail.com", delivery: .google,
                enabled: enabled,
                calendars: enabled ? [.init(id: "primary", name: "seeded@gmail.com", color: "#4A78DF", timezone: TimeZone.current.identifier,
                                            writable: true, scheduling: true, meet: true)] : [])
        }

        func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google, .caldav], enabled: true) }
        func connections() async throws -> [NodeCalendarConnection] { list }
        func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
            .init(events: [], window: request.window, coverage: "complete", refreshedAt: ISO8601DateFormatter().string(from: Date()), failures: [:], nextCursor: "")
        }
        func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
        func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
        func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
        func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
        func invalidate() async {}
        func currentSendingMailboxes() async -> [CalendarSendingMailbox] { [] }
        func calendarChanges() async -> AsyncStream<CoreCalendarChange> { AsyncStream { $0.finish() } }
        func followOperation(_ command: NodeCalendarCommand, operation: CalendarFollowedOperation) async throws -> Bool { false }
        func accountID(ofConnection connectionID: String) async -> String { accountID }
    }
}
#endif
