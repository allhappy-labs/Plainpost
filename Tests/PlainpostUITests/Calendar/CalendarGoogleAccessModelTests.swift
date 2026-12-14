#if os(macOS)
import AppKit
#endif
import SwiftUI
import XCTest
@testable import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostDB
@_spi(DesignPreview) @testable import PlainpostUI

/// "Connect Google Calendar" for a Direct Google account (SPEC-H 8.1: the calendar's own Google sign-in, whatever the
/// mail signs in with), one model for both apps: the calendar grant the account holds is tried first (no prompt when
/// one is kept), then Google's calendar-only consent, whose code the setup carries (`googleGrant`); whether the
/// calendar was granted is the core's answer (`access_not_granted` stays needsCalendarAccess), and a failed attempt's
/// row doesn't stay behind.
@MainActor
final class CalendarGoogleAccessModelTests: XCTestCase {
    /// A scripted core: a Direct Google account with a calendar grant once `granted` is set (a grant kept from before),
    /// or once a setup carries a consent's code naming the calendar (`codeGrants`); and its connections.
    final class Core: @unchecked Sendable {
        private let lock = NSLock()
        private var sources: [(id: String, source: String)]
        private var connections: [String: [CoreAPIV1.CalendarWireConnection]] = [:]
        private var grantsCalendar: Set<String> = []
        private var refused: Set<String> = []
        /// The codes whose consent granted the calendar.
        var codeGrants: Set<String> = ["granted"]
        /// The codes another Google account answered (the core's account_mismatch: nothing kept).
        var otherAccountCodes: Set<String> = ["other-account"]
        /// The setups' commands, in order: nil for one on the grant held, else the code it carried.
        private var setupCodes: [String?] = []
        private var log: [CoreAPIV1.Request] = []
        private var next = 0

        init(_ sources: [(id: String, source: String)]) { self.sources = sources }

        var requests: [CoreAPIV1.Request] { lock.withLock { log } }
        var codes: [String?] { lock.withLock { setupCodes } }
        /// The connection each setup named (nil: a new one).
        var setupConnections: [String?] {
            requests.compactMap {
                guard case .calendarConfigure(let configure) = $0 else { return nil }
                switch configure.command {
                case .googleExistingGrant(let google): return .some(google.connectionID)
                case .googleGrant(let google): return .some(google.connectionID)
                default: return nil
                }
            }
        }
        var configures: Int { requests.filter { if case .calendarConfigure = $0 { true } else { false } }.count }
        var disconnected: [String] {
            requests.compactMap { if case .calendarDisconnect(let d) = $0 { d.connectionID } else { nil } }
        }
        func grant(_ account: String) { _ = lock.withLock { grantsCalendar.insert(account) } }
        func setConnections(_ list: [CoreAPIV1.CalendarWireConnection], for account: String) { lock.withLock { connections[account] = list } }
        func visible(_ account: String) -> [CoreAPIV1.CalendarWireConnection] { lock.withLock { connections[account] ?? [] } }

        private func route(_ account: String) -> CoreAPIV1.CalendarRoute {
            sources.first { $0.id == account }?.source == "node_backed" ? .node : .direct
        }

        func answer(_ request: CoreAPIV1.Request) -> CoreAPIV1.ResponseEnvelope {
            lock.withLock {
                log.append(request)
                switch request {
                case .mailSources:
                    return .init(ok: true, result: .mailSourcesResult(.init(sources: sources.map {
                        .init(accountID: $0.id, source: $0.source, generation: 1)
                    })))
                case .calendarAccess(let read):
                    let id = read.accountID
                    let state: CoreAPIV1.CalendarAccessState = if connections[id]?.contains(where: \.enabled) == true {
                        .ready
                    } else if refused.contains(id) {
                        .needsCalendarAccess
                    } else {
                        .connect
                    }
                    return .init(ok: true, result: .calendarAccessResult(.init(accountID: id, route: route(id), state: state)))
                case .calendarCapabilities:
                    return .init(ok: true, result: .calendarCapabilitiesResult(.init(
                        enabled: true, version: 1, providers: [.caldav, .google], google: .init(configured: false))))
                case .calendarConnections(let read):
                    return .init(ok: true, result: .calendarConnectionsResult(.init(accounts: read.accountIDs.map {
                        .init(accountID: $0, route: route($0), connections: connections[$0] ?? [])
                    })))
                case .calendarConfigure(let configure):
                    let operationID: String
                    let connectionID: String?
                    switch configure.command {
                    case .googleExistingGrant(let google):
                        (operationID, connectionID) = (google.operationID, google.connectionID)
                        setupCodes.append(nil)
                    case .googleGrant(let google):
                        (operationID, connectionID) = (google.operationID, google.connectionID)
                        setupCodes.append(google.authorization.authorizationCode)
                        if otherAccountCodes.contains(google.authorization.authorizationCode) {
                            next += 1
                            let failed = Self.google(id: "mismatch-\(configure.accountID)-\(next)", enabled: false)
                            connections[configure.accountID, default: []].append(failed)
                            return .init(ok: true, result: .calendarConnectionResult(.init(
                                operationID: operationID, connection: failed, state: .failed, code: .accountMismatch)))
                        }
                        // The core redeems the code: the grant is kept only when the consent granted the calendar.
                        if codeGrants.contains(google.authorization.authorizationCode) { grantsCalendar.insert(configure.accountID) }
                    default:
                        return .init(ok: false, error: .init(code: .invalidRequest, message: "not scripted"))
                    }
                    next += 1
                    let account = configure.accountID
                    if grantsCalendar.contains(account) {
                        refused.remove(account)
                        if let connectionID, let index = connections[account]?.firstIndex(where: { $0.id == connectionID }) {
                            // A reconnect sets the listed connection up again in place.
                            let connection = connections[account]![index]
                            return .init(ok: true, result: .calendarConnectionResult(.init(operationID: operationID, connection: connection, state: .confirmed)))
                        }
                        let connection = Self.google(id: "google-\(account)-\(next)", enabled: true)
                        connections[account, default: []].append(connection)
                        return .init(ok: true, result: .calendarConnectionResult(.init(operationID: operationID, connection: connection, state: .confirmed)))
                    }
                    if let connectionID, connections[account]?.contains(where: { $0.id == connectionID && $0.enabled }) == true {
                        // A reconnect refused: the listed connection stays as it was.
                        refused.insert(account)
                        let kept = connections[account]!.first { $0.id == connectionID }!
                        return .init(ok: true, result: .calendarConnectionResult(.init(
                            operationID: operationID, connection: kept, state: .failed, code: .accessNotGranted)))
                    }
                    // The core's access_not_granted: a setup-failed row stays listed, and the account needs access.
                    refused.insert(account)
                    let failed = Self.google(id: "failed-\(account)-\(next)", enabled: false)
                    connections[account, default: []].append(failed)
                    return .init(ok: true, result: .calendarConnectionResult(.init(
                        operationID: operationID, connection: failed, state: .failed, code: .accessNotGranted)))
                case .calendarDisconnect(let disconnect):
                    for key in connections.keys { connections[key]?.removeAll { $0.id == disconnect.connectionID } }
                    let gone = Self.google(id: disconnect.connectionID, enabled: false)
                    return .init(ok: true, result: .calendarConnectionResult(.init(operationID: disconnect.operationID, connection: gone, state: .confirmed)))
                default:
                    return .init(ok: false, error: .init(code: .invalidRequest, message: "not scripted"))
                }
            }
        }

        static func google(id: String, enabled: Bool) -> CoreAPIV1.CalendarWireConnection {
            .init(id: id, generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "ada@gmail.com", delivery: .google, enabled: enabled,
                  calendars: enabled ? [.init(id: "primary", name: "ada@gmail.com", color: "#3366ff", timezone: "UTC", writable: true, scheduling: true, meet: true)] : [])
        }

        static func caldav(id: String) -> CoreAPIV1.CalendarWireConnection {
            .init(id: id, generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "ada@gmail.com", delivery: .email, enabled: true,
                  calendars: [.init(id: "home", name: "Home", color: "#3366ff", timezone: "UTC", writable: true, scheduling: false, meet: false)])
        }
    }

    /// The consent: records each ask and answers Google's code (`code`: "granted" names the calendar), or throws.
    @MainActor final class Consent: Sendable {
        nonisolated(unsafe) var asked: [String] = []
        nonisolated(unsafe) var code = "granted"
        nonisolated(unsafe) var effect: @Sendable (String) throws -> Void = { _ in }
        func value(google: Set<String> = ["gmail"]) -> CalendarGoogleConsent {
            CalendarGoogleConsent(
                isGoogleAccount: { google.contains($0) },
                authorize: { [self] in
                    asked.append($0)
                    try effect($0)
                    return GmailAuthorizationCode(code: code, verifier: String(repeating: "v", count: 43), redirectURI: "http://127.0.0.1:5000/oauth/mail/google")
                })
        }
    }

    private func calendar(_ core: Core) async throws -> CoreMergedCalendar {
        let service = CoreCalendarService(transport: .init(call: { core.answer($0) }, submit: { core.answer($0) }))
        let merged = try await service.mergedOverAllAccounts()
        return try XCTUnwrap(merged)
    }

    /// A calendar grant kept from before (the migration's, or one whose connection was removed meanwhile).
    func testACalendarGrantAlreadyKeptConnectsWithoutAPrompt() async throws {
        let core = Core([("gmail", "direct")])
        core.grant("gmail")
        let consent = Consent()
        let model = CalendarGoogleAccessModel(calendar: try await calendar(core), consent: consent.value())

        let outcome = await model.connect(accountID: "gmail")

        XCTAssertEqual(outcome, .connected)
        XCTAssertEqual(consent.asked, [])
        XCTAssertEqual(core.configures, 1)
        XCTAssertEqual(model.message?.text, CalendarGoogleAccessModel.connectedMessage)
        XCTAssertEqual(model.message?.isError, false)
    }

    /// No calendar grant (an app-password Gmail account, or one whose mail signs in with Google): Google's
    /// calendar-only consent, then the setup carries its code; the first attempt's row doesn't stay.
    func testWithoutACalendarGrantAsksGoogleThenConnectsWithTheCodeAndLeavesNoFailedRow() async throws {
        let core = Core([("gmail", "direct")])
        let consent = Consent()
        let model = CalendarGoogleAccessModel(calendar: try await calendar(core), consent: consent.value())

        let outcome = await model.connect(accountID: "gmail")

        XCTAssertEqual(outcome, .connected)
        XCTAssertEqual(consent.asked, ["gmail"])
        XCTAssertEqual(core.codes, [nil, "granted"])
        XCTAssertEqual(core.disconnected, ["failed-gmail-1"])
        XCTAssertEqual(core.visible("gmail").map(\.id), ["google-gmail-2"])
    }

    /// A listed Google connection whose grant went (or the migration's, refused): set up again in place, not beside a
    /// new one.
    func testAConnectedGoogleCalendarIsSetUpAgainInPlace() async throws {
        let core = Core([("gmail", "direct")])
        core.setConnections([Core.google(id: "google-old", enabled: true)], for: "gmail")
        let consent = Consent()
        let model = CalendarGoogleAccessModel(calendar: try await calendar(core), consent: consent.value())

        let outcome = await model.connect(accountID: "gmail")

        XCTAssertEqual(outcome, .connected)
        XCTAssertEqual(core.setupConnections, ["google-old", "google-old"])
        XCTAssertEqual(core.disconnected, [])
        XCTAssertEqual(core.visible("gmail").map(\.id), ["google-old"])
    }

    /// The user unticked calendar on Google's screen: the core still answers access_not_granted, the account stays
    /// needsCalendarAccess (mail is the account setup's, untouched here), and neither attempt stays listed.
    func testAPartialGrantStaysNeedsCalendarAccess() async throws {
        let core = Core([("gmail", "direct")])
        let consent = Consent()
        consent.code = "partial"
        let authority = try await calendar(core)
        let model = CalendarGoogleAccessModel(calendar: authority, consent: consent.value())

        let outcome = await model.connect(accountID: "gmail")

        XCTAssertEqual(outcome, .notAllowed)
        XCTAssertEqual(consent.asked, ["gmail"])
        XCTAssertEqual(Set(core.disconnected), ["failed-gmail-1", "failed-gmail-2"])
        XCTAssertEqual(core.visible("gmail"), [])
        XCTAssertEqual(model.message?.text, CalendarGoogleAccessModel.notAllowedMessage)
        XCTAssertEqual(model.message?.isError, true)
        let access = try await authority.calendarAccess(accountID: "gmail")
        XCTAssertEqual(access?.state, .needsCalendarAccess)
        let needing = await CalendarGoogleAccess.accountsNeedingAccess(authority, connections: [], isGoogleAccount: consent.value().isGoogleAccount)
        XCTAssertEqual(needing, ["gmail"])
    }

    func testClosingTheBrowserSaysNothingAndLeavesNoRow() async throws {
        let core = Core([("gmail", "direct")])
        let consent = Consent()
        consent.effect = { _ in throw GmailOAuthAuthorizer.Error.cancelled }
        let model = CalendarGoogleAccessModel(calendar: try await calendar(core), consent: consent.value())

        let outcome = await model.connect(accountID: "gmail")

        XCTAssertEqual(outcome, .cancelled)
        XCTAssertNil(model.message)
        XCTAssertEqual(core.configures, 1)
        XCTAssertEqual(core.visible("gmail"), [])
    }

    func testDenyingOnGooglesScreenIsNotAllowed() async throws {
        let core = Core([("gmail", "direct")])
        let consent = Consent()
        consent.effect = { _ in throw GmailOAuthAuthorizer.Error.denied }
        let model = CalendarGoogleAccessModel(calendar: try await calendar(core), consent: consent.value())

        let outcome = await model.connect(accountID: "gmail")

        XCTAssertEqual(outcome, .notAllowed)
        XCTAssertEqual(model.message?.text, CalendarGoogleAccessModel.notAllowedMessage)
    }

    /// Another Google account answered Google's screen: the core keeps nothing (account_mismatch), and the words name
    /// the mail address to sign in with; no attempt's row stays.
    func testAnotherGoogleAccountIsRefusedWithTheMailAddress() async throws {
        let core = Core([("gmail", "direct")])
        let consent = Consent()
        consent.code = "other-account"
        var value = consent.value()
        value.address = { _ in "ada@gmail.com" }
        let model = CalendarGoogleAccessModel(calendar: try await calendar(core), consent: value)

        let outcome = await model.connect(accountID: "gmail")

        XCTAssertEqual(outcome, .failed("Sign in with ada@gmail.com to connect its calendar."))
        XCTAssertEqual(core.visible("gmail"), [])
        XCTAssertEqual(CalendarSettingsModel.setupFailureMessage(kind: .google, code: .accountMismatch, direct: true),
                       CalendarGoogleConsent.accountMismatchMessage(address: nil))
    }

    func testAFailedSignInSaysSoAndSetsNothingUp() async throws {
        let core = Core([("gmail", "direct")])
        let consent = Consent()
        consent.effect = { _ in throw GmailOAuthAuthorizer.Error.timedOut }
        let model = CalendarGoogleAccessModel(calendar: try await calendar(core), consent: consent.value())

        let outcome = await model.connect(accountID: "gmail")

        XCTAssertEqual(outcome, .failed("Google sign-in timed out. Try again."))
        XCTAssertEqual(core.configures, 1)
        XCTAssertEqual(core.visible("gmail"), [])
    }

    /// Who is asked: a Direct Google account with no Google calendar connected (or whose grant went); never another
    /// provider's account, one that chose CalDAV, or a Node account.
    func testWhoNeedsCalendarAccess() async throws {
        let core = Core([("node", "node_backed"), ("gmail", "direct"), ("caldav-gmail", "direct"), ("imap", "direct")])
        core.setConnections([Core.caldav(id: "home")], for: "caldav-gmail")
        let authority = try await calendar(core)
        let connections = try await authority.connections()
        let consent = Consent()

        let needing = await CalendarGoogleAccess.accountsNeedingAccess(
            authority, connections: connections, isGoogleAccount: consent.value(google: ["node", "gmail", "caldav-gmail"]).isGoogleAccount)

        XCTAssertEqual(needing, ["gmail"])
        let none = await CalendarGoogleAccess.accountsNeedingAccess(authority, connections: connections, isGoogleAccount: nil)
        XCTAssertEqual(none, [])
    }

    // MARK: The entry points

    /// First opening Calendar with nothing connected and a Google account waiting: "Connect Google Calendar", on both
    /// apps' sheet and page; a CalDAV calendar already connected keeps the week.
    func testTheRouteAsksForCalendarAccess() async throws {
        let core = Core([("gmail", "direct")])
        let authority = try await calendar(core)
        let read = await CalendarAvailability.read(authority, cache: nil, previous: nil)
        let route = CalendarAccessRoute.resolve(
            authority: authority, isMember: false, availability: read.availability, connections: read.connections, googleAccessNeeded: ["gmail"])
        XCTAssertEqual(route, .needsCalendarAccess)
        XCTAssertFalse(route.replacesWeek)
        let copy = try XCTUnwrap(CalendarAccessCopy(route: route, onlyDirect: true))
        XCTAssertEqual(copy.title, "Connect Google Calendar")
        XCTAssertEqual(copy.actions, [.allowCalendarAccess, .notNow])
        XCTAssertFalse((copy.body ?? "").contains("Plainpost Sync"))

        let none = CalendarAccessRoute.resolve(
            authority: authority, isMember: false, availability: read.availability, connections: read.connections, googleAccessNeeded: [])
        XCTAssertEqual(none, .connectCalendar)

        core.setConnections([Core.caldav(id: "home")], for: "gmail")
        let connected = try await authority.connections()
        XCTAssertEqual(CalendarAccessRoute.resolve(
            authority: authority, isMember: false, availability: .enabled, connections: connected, googleAccessNeeded: ["gmail"]), .ready)
    }

    func testAllowingFromCalendarOpensSettingsWhichAsksOnce() async throws {
        let requests = CalendarGoogleAccessRequest()
        var opened: [PlainpostSettingsSection] = []
        CalendarAccessCopy.perform(.allowCalendarAccess, host: PlainpostSettingsHost(), openSettings: { opened.append($0) }, retry: {})
        XCTAssertEqual(opened, [.calendars])
        XCTAssertTrue(CalendarGoogleAccessRequest.shared.take())
        XCTAssertFalse(CalendarGoogleAccessRequest.shared.take())

        // Settings › Calendars takes the request as it loads and asks Google for the waiting account, once.
        let core = Core([("gmail", "direct")])
        let consent = Consent()
        let settings = CalendarSettingsModel(
            service: try await calendar(core), accountNames: ["gmail": "ada@gmail.com"], googleConsent: consent.value(), googleRequests: requests)
        XCTAssertEqual(settings.directAccounts, [CalendarDirectAccount(id: "gmail", title: "ada@gmail.com", isGoogleAccount: true, isGmail: true)])
        await settings.load()
        XCTAssertEqual(settings.googleAccessNeeded, ["gmail"])
        XCTAssertEqual(consent.asked, [])

        requests.request()
        await settings.load()
        XCTAssertEqual(consent.asked, ["gmail"])
        XCTAssertEqual(settings.googleAccessNeeded, [])
        XCTAssertEqual(settings.connections.map(\.id), ["google-gmail-2"])
        await settings.load()
        XCTAssertEqual(consent.asked, ["gmail"])
    }

    /// A Direct Google account's connected calendar: Reconnect goes through the account's own Google sign-in (the
    /// Node's Google client is never needed), and reconnects in place; once connected the account has no section of its
    /// own, and it is never offered CalDAV.
    func testAConnectedDirectGoogleCalendarReconnectsOnItsOwnSignInAndOffersNoCalDAV() async throws {
        let core = Core([("gmail", "direct")])
        let consent = Consent()
        let settings = CalendarSettingsModel(
            service: try await calendar(core), accountNames: ["gmail": "ada@gmail.com"], googleConsent: consent.value(),
            googleRequests: CalendarGoogleAccessRequest())
        let account = try XCTUnwrap(settings.directAccounts.first)
        XCTAssertFalse(account.offersCalDAV)
        await settings.connectGoogleCalendar(account)
        let connection = try XCTUnwrap(settings.connections.first)
        XCTAssertNil(settings.googleSetup.clientID, "no Node Google client")
        XCTAssertTrue(settings.canReconnectGoogle(connection))

        let configures = core.configures
        await settings.reconnectGoogle(connection)
        XCTAssertGreaterThan(core.configures, configures)
        XCTAssertEqual(settings.connections.map(\.id), [connection.id], "reconnected in place, not beside a new one")

        let reopened = CalendarSettingsModel(
            service: try await calendar(core), accountNames: ["gmail": "ada@gmail.com"], googleConsent: consent.value(),
            googleRequests: CalendarGoogleAccessRequest())
        await reopened.load()
        XCTAssertFalse(reopened.showsSection(for: account), "a connected Google Calendar is listed under Accounts only")
    }

    /// A Gmail account on a build that can't sign in to Google (the Mac today): still no CalDAV (Google's takes no
    /// password); its section says Google sign-in isn't available.
    func testAGmailAccountWithoutGoogleSignInIsOfferedNoCalDAV() async throws {
        let core = Core([("gmail", "direct")])
        let consent = CalendarGoogleConsent(
            isGoogleAccount: { _ in false }, authorize: { _ in throw CancellationError() }, isGmail: { $0 == "gmail" })
        let settings = CalendarSettingsModel(
            service: try await calendar(core), accountNames: ["gmail": "ada@gmail.com"], googleConsent: consent,
            googleRequests: CalendarGoogleAccessRequest())
        let account = try XCTUnwrap(settings.directAccounts.first)
        XCTAssertFalse(account.offersCalDAV)
        XCTAssertTrue(account.googleUnavailable)
        XCTAssertTrue(settings.showsSection(for: account))
    }

    #if os(macOS)
    /// The Mac's Settings › Calendars (the iPhone's is `MobileMailUITests.testAGoogleDirectAccountAllowsCalendarAccess`):
    /// the Direct Google account's "Connect Google Calendar", pressed, asks Google and connects; the button goes.
    func testTheMacAllowsCalendarAccessFromSettings() async throws {
        let core = Core([("gmail", "direct")])
        let consent = Consent()
        let model = CalendarSettingsModel(
            service: try await calendar(core), accountNames: ["gmail": "ada@gmail.com"], googleConsent: consent.value(),
            googleRequests: CalendarGoogleAccessRequest())
        let page = AcceptanceHost(NavigationStack { CalendarSettingsView(model: model) }, size: NSSize(width: 640, height: 720))
        defer { page.close() }
        let shown = await page.waitFor { $0.contains { HostedAX.identifier($0) == "calendar.direct.google.allow.gmail" } }
        XCTAssertTrue(shown, page.axDump().joined(separator: "\n"))
        XCTAssertNil(page.element(identifier: "calendar.direct.caldav.add.gmail"), "Google Calendar takes no CalDAV password")
        try await page.press(identifier: "calendar.direct.google.allow.gmail")
        let connected = await page.waitFor { $0.contains { HostedAX.identifier($0) == "calendar.direct.google.message" } }
        XCTAssertTrue(connected, page.axDump().joined(separator: "\n"))
        XCTAssertEqual(consent.asked, ["gmail"])
        let gone = await page.waitFor { !$0.contains { HostedAX.identifier($0) == "calendar.direct.google.allow.gmail" } }
        XCTAssertTrue(gone, page.axDump().joined(separator: "\n"))
        XCTAssertTrue(page.allTexts().contains { $0.contains(CalendarGoogleAccessModel.connectedMessage) }, page.allTexts().joined(separator: "|"))
    }
    #endif

    func testAStaleRequestIsDropped() {
        var now = Date(timeIntervalSince1970: 1_000)
        let requests = CalendarGoogleAccessRequest(clock: { now })
        requests.request()
        now += 121
        XCTAssertFalse(requests.take())
    }

    func testTheWeekSaysWhatWaitsForGoogle() {
        XCTAssertEqual(CalendarStatusLine.lines(
            isLoading: false, hasSnapshot: true, error: nil, connectionErrors: [:], notice: nil,
            hasConnections: false, onlyDirect: true, googleAccessNeeded: true), [.needsCalendarAccess(alone: true)])
        XCTAssertEqual(CalendarStatusLine.lines(
            isLoading: false, hasSnapshot: true, error: nil, connectionErrors: [:], notice: nil,
            hasConnections: true, googleAccessNeeded: true), [.needsCalendarAccess(alone: false)])
        XCTAssertEqual(CalendarStatusLine.lines(
            isLoading: false, hasSnapshot: true, error: nil, connectionErrors: [:], notice: nil,
            hasConnections: false, onlyDirect: true), [.empty(onlyDirect: true)])
    }

    /// The week model reads who waits for Google over its calendar, both apps' week.
    func testTheWeekModelReadsWhoWaits() async throws {
        let core = Core([("gmail", "direct")])
        let model = CalendarWeekViewModel(service: try await calendar(core), clock: { Date(timeIntervalSince1970: 1_800_000_000) })
        await model.refreshGoogleAccess(isGoogleAccount: { $0 == "gmail" })
        XCTAssertEqual(model.googleAccessNeeded, ["gmail"])
        await model.refreshGoogleAccess(isGoogleAccount: nil)
        XCTAssertEqual(model.googleAccessNeeded, [])
    }

    // MARK: The account setup's consent

    /// Settings' consent over the account setup: a Gmail account is a Google account whatever its mail signs in with
    /// (here an app password), and Connect Google Calendar opens the calendar-only consent for its address; another
    /// provider's account, or a build without Google sign-in, is never offered it.
    func testTheAccountSetupConsentIsTheCalendarOnlySignIn() async throws {
        let gmail = Account(
            id: AccountID("gmail"), displayName: "Ada", email: EmailAddress("ada@gmail.com"), username: "ada@gmail.com",
            sentMailbox: "[Gmail]/Sent Mail", imapHost: "imap.gmail.com", imapPort: 993, smtpHost: "smtp.gmail.com", smtpPort: 465)
        let fastmail = Account(
            id: AccountID("fm"), displayName: "Ada", email: EmailAddress("ada@fastmail.com"), username: "ada@fastmail.com",
            sentMailbox: "Sent", imapHost: "imap.fastmail.com", imapPort: 993, smtpHost: "smtp.fastmail.com", smtpPort: 465)
        var asked: [(String, GoogleOAuthConsent)] = []
        let model = AccountSetupViewModel(
            setup: ReauthorizingSetup(), account: gmail, accounts: [gmail, fastmail],
            googleAuthorization: { hint, consent in
                asked.append((hint, consent))
                return GmailAuthorizationCode(code: "c", verifier: String(repeating: "v", count: 43), redirectURI: "http://127.0.0.1:5000/oauth/mail/google")
            },
            accountAuthenticationProvider: { _ in AccountAuthenticationSummary(method: .password, state: .ready) })
        let consent = CalendarGoogleConsent.accountSetup(model)
        XCTAssertTrue(consent.isGoogleAccount("gmail"))
        XCTAssertFalse(consent.isGoogleAccount("fm"))
        XCTAssertFalse(consent.isGoogleAccount("gone"))

        let code = try await consent.authorize("gmail")

        XCTAssertEqual(code.code, "c")
        XCTAssertEqual(asked.map(\.0), ["ada@gmail.com"])
        XCTAssertEqual(asked.map(\.1), [.calendar])
        XCTAssertEqual(GoogleOAuthConsent.calendar.scopes, GoogleOAuthScopes.calendar)
        XCTAssertFalse(GoogleOAuthConsent.calendar.includeGrantedScopes)

        let unavailable = CalendarGoogleConsent.accountSetup(AccountSetupViewModel(setup: ReauthorizingSetup(), account: gmail, accounts: [gmail]))
        XCTAssertFalse(unavailable.isGoogleAccount("gmail"))
    }

    /// An app-password Gmail account (its mail switched off Google sign-in, feat/gmail-app-password) connects Google
    /// Calendar through Settings' consent: only the calendar-only code reaches the core's configure, and the mail's
    /// sign-in is never touched (no Google grant install, no reauthorization, the method stays password).
    func testAnAppPasswordGmailAccountConnectsGoogleCalendarWithoutTouchingItsMail() async throws {
        let gmail = Account(
            id: AccountID("gmail"), displayName: "Ada", email: EmailAddress("ada@gmail.com"), username: "ada@gmail.com",
            sentMailbox: "[Gmail]/Sent Mail", imapHost: "imap.gmail.com", imapPort: 993, smtpHost: "smtp.gmail.com", smtpPort: 465)
        let setup = ReauthorizingSetup()
        var asked: [GoogleOAuthConsent] = []
        let accountSetup = AccountSetupViewModel(
            setup: setup, account: gmail, accounts: [gmail],
            googleAuthorization: { _, consent in
                asked.append(consent)
                return GmailAuthorizationCode(code: "granted", verifier: String(repeating: "v", count: 43), redirectURI: "http://127.0.0.1:5000/oauth/mail/google")
            },
            accountAuthenticationProvider: { _ in AccountAuthenticationSummary(method: .password, state: .ready) })
        accountSetup.refreshAccountAuthentications()
        let core = Core([("gmail", "direct")])
        let consent = CalendarGoogleConsent.accountSetup(accountSetup)
        XCTAssertTrue(consent.isGoogleAccount("gmail"), "Google Calendar is offered whatever the mail signs in with")
        let model = CalendarGoogleAccessModel(calendar: try await calendar(core), consent: consent)

        let outcome = await model.connect(accountID: "gmail")

        XCTAssertEqual(outcome, .connected)
        XCTAssertEqual(asked, [.calendar])
        XCTAssertEqual(core.codes, [nil, "granted"], "the code goes to the core's configure (its own calendar grant)")
        XCTAssertEqual(setup.reauthorized, [], "no Google grant install for the mail")
        XCTAssertEqual(accountSetup.accountAuthentications[AccountID("gmail")]?.method, .password)
        XCTAssertNil(accountSetup.reauthorizingAccountID)
    }

    func testCalendarConsentWords() {
        XCTAssertNil(CalendarGoogleConsent.consentMessage(for: CancellationError()))
        XCTAssertNil(CalendarGoogleConsent.consentMessage(for: GmailOAuthAuthorizer.Error.cancelled))
        XCTAssertEqual(CalendarGoogleConsent.consentMessage(for: GmailOAuthAuthorizer.Error.denied), CalendarGoogleConsent.notAllowedMessage)
        XCTAssertEqual(CalendarGoogleConsent.consentMessage(for: GoogleOAuthError.notConfigured), AccountSetupViewModel.googleSignInUnavailableMessage)
        XCTAssertFalse(CalendarGoogleConsent.consentMessage(for: GoogleOAuthError.unavailable)?.contains("Gmail") ?? true)
    }

    // MARK: (account, calendar) keys

    func testCalendarChoiceKeysNameTheAccount() {
        let key = CalendarChoiceKey(accountID: "acc_ada_gmail_com", calendarID: "primary")
        XCTAssertEqual(key.stored, "account:acc_ada_gmail_com:calendar:primary")
        XCTAssertEqual(CalendarChoiceKey(stored: key.stored), key)
        XCTAssertEqual(CalendarChoiceKey(stored: "primary"), CalendarChoiceKey(accountID: "", calendarID: "primary"))
        XCTAssertEqual(CalendarChoiceKey(stored: "/calendars/ada/home/"), CalendarChoiceKey(accountID: "", calendarID: "/calendars/ada/home/"))
        XCTAssertNil(CalendarChoiceKey(stored: ""))
        XCTAssertEqual(CalendarChoiceKey(accountID: "", calendarID: "x").stored, "x")
        XCTAssertTrue(CalendarChoiceKey(stored: "primary")!.names(calendarID: "primary", accountID: "anyone"))
        XCTAssertFalse(key.names(calendarID: "primary", accountID: "acc_bob_gmail_com"))
    }

    /// Two Direct Google accounts both have `primary`: the saved choice and the last used pick the right account's.
    func testTheDefaultCalendarPicksTheSavedAccounts() {
        let ada = NodeCalendarConnection(id: "c-ada", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "ada@gmail.com", delivery: .google, enabled: true,
                                         calendars: [.init(id: "primary", name: "Ada", color: "#000000", timezone: "UTC", writable: true, scheduling: true)])
        let bob = NodeCalendarConnection(id: "c-bob", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "bob@gmail.com", delivery: .google, enabled: true,
                                         calendars: [.init(id: "primary", name: "Bob", color: "#000000", timezone: "UTC", writable: true, scheduling: true)])
        let accounts = ["c-ada": "ada", "c-bob": "bob"]
        let bobKey = CalendarChoiceKey(accountID: "bob", calendarID: "primary").stored
        XCTAssertEqual(CalendarDefaultCalendar.chooseCalendar(chosen: bobKey, lastUsed: nil, connections: [ada, bob], accounts: accounts)?.connection.id, "c-bob")
        XCTAssertEqual(CalendarDefaultCalendar.chooseCalendar(chosen: "", lastUsed: bobKey, connections: [ada, bob], accounts: accounts)?.connection.id, "c-bob")
        // A value from before names the first.
        XCTAssertEqual(CalendarDefaultCalendar.chooseCalendar(chosen: "primary", lastUsed: nil, connections: [ada, bob], accounts: accounts)?.connection.id, "c-ada")

        // Settings' picker offers both, keyed by account, and says whose each is when the names alike.
        let choices = CalendarMeetingSettingsModel.writableCalendars([ada, bob], accounts: accounts)
        XCTAssertEqual(choices.map(\.stored), [CalendarChoiceKey(accountID: "ada", calendarID: "primary").stored, bobKey])
        XCTAssertEqual(CalendarMeetingSettingsModel.selection(bobKey, in: choices), bobKey)
        XCTAssertEqual(CalendarMeetingSettingsModel.selection("primary", in: choices), choices[0].stored)
        XCTAssertEqual(CalendarMeetingSettingsModel.selection("gone", in: choices), "")
    }

    /// The form offers both `primary`s apart and creates on the chosen one's connection.
    func testTheFormKeysItsChoiceByConnection() async throws {
        let core = Core([("ada", "direct"), ("bob", "direct")])
        core.setConnections([Self.wire(id: "c-ada", owner: "ada@gmail.com")], for: "ada")
        core.setConnections([Self.wire(id: "c-bob", owner: "bob@gmail.com")], for: "bob")
        let authority = try await calendar(core)
        let records = TransientCalendarRecords()
        records.save(CalendarPreferences(defaultCalendarID: CalendarChoiceKey(accountID: "bob", calendarID: "primary").stored, updatedAt: Date(timeIntervalSince1970: 0)))
        let form = CalendarEventCreateModel(
            draft: .slot(.init(start: Date(timeIntervalSince1970: 1_800_000_000), end: Date(timeIntervalSince1970: 1_800_001_800), isAllDay: false), timezoneID: "UTC"),
            service: authority, preferences: records, links: records)
        await form.load()

        XCTAssertEqual(form.calendars.map(\.id), ["c-ada/primary", "c-bob/primary"])
        XCTAssertEqual(form.chosenChoice?.connection.id, "c-bob")
        XCTAssertEqual(form.draft.connectionID, "c-bob")
        form.choose(form.calendars[0])
        XCTAssertEqual(form.chosenChoice?.connection.id, "c-ada")
        XCTAssertEqual(form.draft.calendarID, "primary")
    }

    /// Ask Mail's Add to Calendar follows the same saved choice as the form: a default or last used stored by
    /// (account, calendar) names that calendar there too, not the first one.
    func testAskMailFollowsTheAccountKeyedDefault() async throws {
        let core = Core([("ada", "direct")])
        let calendars: [CoreAPIV1.CalendarWireCollection] = ["work", "home"].map {
            .init(id: $0, name: $0.capitalized, color: "#3366ff", timezone: "UTC", writable: true, scheduling: true, meet: true)
        }
        core.setConnections([.init(id: "c-ada", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "ada@gmail.com",
                                   delivery: .google, enabled: true, calendars: calendars)], for: "ada")
        let authority = try await calendar(core)
        let records = TransientCalendarRecords()
        let stores = CalendarRecordStores(preferences: records, links: records)
        let writer = PlainpostCalendarAskMailWriter(
            service: authority, coordinator: CalendarCreateCoordinator(service: authority, stores: stores), timezoneID: { "UTC" })
        let connections = try await authority.connections()

        records.save(CalendarPreferences(defaultCalendarID: CalendarChoiceKey(accountID: "ada", calendarID: "home").stored, updatedAt: Date(timeIntervalSince1970: 0)))
        var chosen = await writer.defaultCalendar(in: connections)
        XCTAssertEqual(chosen?.calendar.id, "home", "the default chosen in Settings")

        records.save(CalendarPreferences(lastCalendarID: CalendarChoiceKey(accountID: "ada", calendarID: "home").stored, updatedAt: Date(timeIntervalSince1970: 1)))
        chosen = await writer.defaultCalendar(in: connections)
        XCTAssertEqual(chosen?.calendar.id, "home", "the last used, as the form's effects store it")
    }

    /// Two accounts each have `primary`: Ask Mail's default goes to the saved account's, on that account's connection.
    func testAskMailKeepsTwoAccountsSameIDCalendarsApart() async throws {
        let core = Core([("ada", "direct"), ("bob", "direct")])
        core.setConnections([Self.wire(id: "c-ada", owner: "ada@gmail.com")], for: "ada")
        core.setConnections([Self.wire(id: "c-bob", owner: "bob@gmail.com")], for: "bob")
        let authority = try await calendar(core)
        let records = TransientCalendarRecords()
        records.save(CalendarPreferences(defaultCalendarID: CalendarChoiceKey(accountID: "bob", calendarID: "primary").stored, updatedAt: Date(timeIntervalSince1970: 0)))
        let writer = PlainpostCalendarAskMailWriter(
            service: authority, coordinator: CalendarCreateCoordinator(service: authority, stores: CalendarRecordStores(preferences: records, links: records)),
            timezoneID: { "UTC" })
        let chosen = await writer.defaultCalendar(in: try await authority.connections())
        XCTAssertEqual(chosen?.connection.id, "c-bob")
    }

    private static func wire(id: String, owner: String) -> CoreAPIV1.CalendarWireConnection {
        .init(id: id, generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: owner, delivery: .google, enabled: true,
              calendars: [.init(id: "primary", name: "Calendar", color: "#3366ff", timezone: "UTC", writable: true, scheduling: true, meet: true)])
    }
}

private final class ReauthorizingSetup: AccountSetupHandling, @unchecked Sendable {
    var reauthorized: [String] = []
    func addAccount(_ request: AccountSetupRequest, progress: @escaping @Sendable (AccountSetupProgress) async -> Void) async throws -> AccountSetupResult {
        throw AccountSetupHandlingError.unsupported
    }
    func syncInbox(for account: Account, progress: @escaping @Sendable (IMAPSyncProgress) async -> Void) async throws -> IMAPSyncResult {
        throw AccountSetupHandlingError.unsupported
    }
    func reauthorizeGoogleAccount(accountID: AccountID, email: EmailAddress, authorization: GmailAuthorizationCode) async throws {
        reauthorized.append(accountID.rawValue)
    }
}
