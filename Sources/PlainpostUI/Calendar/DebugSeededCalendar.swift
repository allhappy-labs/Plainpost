#if DEBUG
import Foundation
import PlainpostAccountRuntime
import PlainpostProtocolTypes

/// The seeded apps' calendar (P7-seed, both apps): a writer core of the seeded app's own, opened with debug hooks,
/// seeded with `DebugSeedCalendar` (`core/ffi/debug_calendar.go`: a fake Node behind the account's Node route, the
/// week of today and the days ahead in this device's zone) and read through the same `CoreCalendarService` and merged
/// calendar as the installed apps. The host opens the core and hands its calls here as a `CoreCalendarTransport`, and
/// forwards the core's `calendarChanged` as a `CoreChangeSignal`. Nothing here reaches any network or real calendar.
public enum DebugSeededCalendar {
    /// The launch scenarios: the seeded calendar, or Settings › Calendars with no account yet (every setup fails with
    /// a cause) or with two; both Settings scenarios offer the Node's Google client.
    public enum Scenario: String, Sendable {
        case seeded
        case settingsEmpty = "settings-empty"
        case settingsConnected = "settings-connected"
        /// Settings › Calendars for a Direct account with no calendar yet (P7-u2): its own CalDAV form.
        case settingsDirect = "settings-direct"

        var seed: CoreAPIV1.DebugSeedCalendarScenario {
            switch self {
            case .seeded: .seeded
            case .settingsEmpty, .settingsDirect: .empty
            case .settingsConnected: .connected
            }
        }

        /// The route the scenario's account takes.
        var route: CoreAPIV1.CalendarRoute { self == .settingsDirect ? .direct : .node }

        /// The account's calendar ID: the seeded one, or Settings'.
        var accountID: String {
            switch self {
            case .seeded: "seeded-calendar"
            case .settingsDirect: "seeded-calendar-direct"
            case .settingsEmpty, .settingsConnected: "seeded-calendar-settings"
            }
        }

        /// Settings' scenarios have one sending mailbox (so the CalDAV form asks no choice); the seeded one none.
        var sendingMailboxes: [CalendarSendingMailbox] {
            self == .seeded || self == .settingsDirect ? [] : [.init(id: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", name: "Drafts")]
        }
    }

    /// The device account of a seeded launch: its calendar the seeded core's merged calendar (in a Node account, or a
    /// Direct account's own for `settingsDirect`).
    @MainActor
    public static func deviceAccount(
        _ scenario: Scenario, transport: CoreCalendarTransport,
        now: @escaping @Sendable () -> Date = Date.init, timeZone: TimeZone = .current
    ) -> DeviceAccountModel {
        let mailboxes = scenario.sendingMailboxes
        let service = CoreCalendarService(
            transport: transport, sendingMailboxes: .init(node: { _ in mailboxes }, direct: { _ in mailboxes }))
        let seeding = Seeding()
        return DeviceAccountModel(
            isNodeAccount: scenario.route == .node,
            calendarAuthorityFactory: {
                try await seeding.once { try await seed(scenario, transport: transport, now: now(), timeZone: timeZone) }
                return await service.merged(accounts: [.init(accountID: scenario.accountID, route: scenario.route)])
            },
            calendarSendingMailboxesFactory: { mailboxes },
            calendarService: service,
            // The seeded account isn't one of the core's Node-backed mail accounts: the merged calendar stays over it.
            calendarAccountIDs: { [scenario.accountID] }
        )
    }

    /// Seeds the scenario's account on the core (`DebugSeedCalendar`, on the scenario's route). `fetchRetry`: the Node
    /// route's least time between two background fetches of the same thing (`fetchRetryMs`; nil keeps 30 s), for tests
    /// that wait on the core's own re-ask.
    public static func seed(
        _ scenario: Scenario, transport: CoreCalendarTransport, now: Date, timeZone: TimeZone, fetchRetry: Duration? = nil
    ) async throws {
        let request = CoreAPIV1.Request.debugSeedCalendar(.init(
            scenario: scenario.seed, accounts: [.init(accountID: scenario.accountID, route: scenario.route)],
            now: Int((now.timeIntervalSince1970 * 1_000).rounded()), timeZone: timeZone.identifier,
            fetchRetryMs: fetchRetry.map { Int(($0 / .milliseconds(1)).rounded()) }))
        let response = try await transport.submit(request)
        guard response.ok else { throw SeedFailure(message: response.error?.message ?? "DebugSeedCalendar failed") }
    }

    public struct SeedFailure: Error, Equatable { public let message: String }

    /// The seed runs once per launch, whoever asks first; a failure lets the next ask try again.
    private actor Seeding {
        private var done = false
        func once(_ body: @Sendable () async throws -> Void) async throws {
            guard !done else { return }
            try await body()
            done = true
        }
    }
}
#endif
