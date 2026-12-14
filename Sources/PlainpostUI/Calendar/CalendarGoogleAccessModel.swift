import Combine
import Foundation
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// What the calendar needs to connect a Direct account's Google Calendar on its own Google sign-in (SPEC-H 8.1: no CASA
/// at launch, so Gmail mail signs in with an app password and Google sign-in is for Calendar only): which accounts are
/// Google accounts (a Gmail account, whatever its mail signs in with, on a build with Google sign-in), and Google's
/// calendar-only consent, whose code the core redeems and keeps as the account's calendar grant. The mail's sign-in
/// is never asked or changed. Both apps build it: Settings › Calendars from its account setup
/// (`AccountSetupViewModel`'s Google sign-in), the Calendar entry points from the host (`PlainpostSettingsHost`, with
/// the runtime's Google sign-in, `PlainpostAppRuntime.makeGoogleCalendarAuthorization`).
public struct CalendarGoogleConsent: Sendable {
    /// Whether the account can connect Google Calendar on this device.
    public var isGoogleAccount: @MainActor @Sendable (String) -> Bool
    /// Whether the account's mail is Gmail, whatever this build can sign in to: its calendar is Google Calendar, which
    /// takes no CalDAV password, so it is never offered a CalDAV setup.
    public var isGmail: @MainActor @Sendable (String) -> Bool
    /// Google's calendar-only consent for the account (`GoogleOAuthConsent.calendar`, its address as the login hint):
    /// the authorization code. Throws a closed browser as a cancellation (`message` answers nil).
    public var authorize: @MainActor @Sendable (String) async throws -> GmailAuthorizationCode
    /// A failed `authorize` in words; nil for a choice (the browser closed).
    public var message: @MainActor @Sendable (any Error) -> String?
    /// The account's mail address: the Google account its calendar must be (the core refuses another one).
    public var address: @MainActor @Sendable (String) -> String?

    public init(
        isGoogleAccount: @escaping @MainActor @Sendable (String) -> Bool,
        authorize: @escaping @MainActor @Sendable (String) async throws -> GmailAuthorizationCode,
        message: @escaping @MainActor @Sendable (any Error) -> String? = { CalendarGoogleConsent.consentMessage(for: $0) },
        address: @escaping @MainActor @Sendable (String) -> String? = { _ in nil },
        isGmail: (@MainActor @Sendable (String) -> Bool)? = nil
    ) {
        self.isGoogleAccount = isGoogleAccount
        self.isGmail = isGmail ?? isGoogleAccount
        self.authorize = authorize
        self.message = message
        self.address = address
    }

    /// Another Google account answered the consent (the core's `account_mismatch`): nothing was kept.
    public static func accountMismatchMessage(address: String?) -> String {
        guard let address, !address.isEmpty else { return "Sign in with this account’s own Google address to connect its calendar." }
        return "Sign in with \(address) to connect its calendar."
    }

    /// Over a Settings workspace's account setup: its accounts and its Google sign-in.
    @MainActor public static func accountSetup(_ model: AccountSetupViewModel) -> CalendarGoogleConsent {
        #if DEBUG
        if let consent = DebugGoogleConsentCalendar.consent { return consent }
        #endif
        let account: @MainActor (AccountID) -> Account? = { [weak model] id in
            guard let model else { return nil }
            return model.accounts.first { $0.id == id } ?? (model.account?.id == id ? model.account : nil)
        }
        return CalendarGoogleConsent(
            isGoogleAccount: { [weak model] in
                model?.googleAuthorization != nil && account(AccountID($0)).map(MailProviderProfile.gmail.matches) == true
            },
            authorize: { [weak model] accountID in
                guard let authorization = model?.googleAuthorization else { throw GoogleOAuthError.notConfigured }
                guard let target = account(AccountID(accountID)) else { throw PlainpostError.notFound("Account not found.") }
                return try await authorization(target.email.rawValue, .calendar)
            },
            address: { account(AccountID($0))?.email.rawValue },
            isGmail: { account(AccountID($0)).map(MailProviderProfile.gmail.matches) == true })
    }

    /// For the hosts (both apps' Calendar entry points, `PlainpostSettingsHost`): the accounts from the mail store, the
    /// consent from the runtime's Google sign-in (nil: this build can't ask Google, and no account is offered it).
    @MainActor public static func host(
        store: SQLiteMailStore,
        authorization: (@MainActor @Sendable (String, GoogleOAuthConsent) async throws -> GmailAuthorizationCode)?
    ) -> CalendarGoogleConsent {
        #if DEBUG
        if let consent = DebugGoogleConsentCalendar.consent { return consent }
        #endif
        let account: @MainActor (String) -> Account? = { id in store.accounts.first { $0.id.rawValue == id } }
        return CalendarGoogleConsent(
            isGoogleAccount: { authorization != nil && account($0).map(MailProviderProfile.gmail.matches) == true },
            authorize: { accountID in
                guard let authorization else { throw GoogleOAuthError.notConfigured }
                guard let target = account(accountID) else { throw PlainpostError.notFound("Account not found.") }
                return try await authorization(target.email.rawValue, .calendar)
            },
            address: { account($0)?.email.rawValue },
            isGmail: { account($0).map(MailProviderProfile.gmail.matches) == true })
    }

    /// Google's screen was answered "Cancel" or "Deny", or the calendar was left out.
    public static let notAllowedMessage = "Google didn’t share your calendars. Connect Google Calendar again and, on Google’s screen, tick both calendar permissions."

    /// A failed consent, in words, on both apps; nil for a choice (the browser closed).
    @MainActor public static func consentMessage(for error: any Error) -> String? {
        if error is CancellationError { return nil }
        #if os(iOS)
        if let native = error as? IOSMailOAuthSession.Failure {
            switch native {
            case .cancelled: return nil
            case .denied: return notAllowedMessage
            case .busy: return "Google sign-in is already open. Finish or cancel it first."
            case .invalidConfiguration: return AccountSetupViewModel.googleSignInUnavailableMessage
            case .cannotStart, .invalidCallback: return "Plainpost couldn’t open Google sign-in. Try again."
            }
        }
        #endif
        switch error {
        case GmailOAuthAuthorizer.Error.cancelled: return nil
        case GmailOAuthAuthorizer.Error.denied: return notAllowedMessage
        case GmailOAuthAuthorizer.Error.busy: return "Google sign-in is already open. Finish or cancel it first."
        case GmailOAuthAuthorizer.Error.timedOut: return "Google sign-in timed out. Try again."
        case GmailOAuthAuthorizer.Error.invalidConfiguration, GoogleOAuthError.notConfigured:
            return AccountSetupViewModel.googleSignInUnavailableMessage
        default: return "Google Calendar wasn’t connected. Check your connection, then try again."
        }
    }
}

/// The Direct Google accounts whose Google Calendar isn't connected (SPEC-H 8.1): a Google account (whatever its mail
/// signs in with) that either has no Google calendar connected here yet (`CalendarAccess` says `connect`), had its
/// access removed or never granted (`needsCalendarAccess`), or whose calendar grant Google refused (`signInAgain`: the
/// calendar's own, never the mail's). An account that set up CalDAV instead isn't asked.
@MainActor
enum CalendarGoogleAccess {
    static func accountsNeedingAccess(
        _ authority: any AccountCalendar, connections: [NodeCalendarConnection]?,
        isGoogleAccount: (@MainActor @Sendable (String) -> Bool)?
    ) async -> [String] {
        guard let isGoogleAccount else { return [] }
        let direct = authority.directAccountIDs
        let candidates = authority.calendarAccountIDs.filter { direct.contains($0) && isGoogleAccount($0) }
        guard !candidates.isEmpty else { return [] }
        var googleConnected = Set<String>()
        for connection in connections ?? [] where connection.kind == .google && connection.enabled {
            googleConnected.insert(await authority.accountID(ofConnection: connection.id))
        }
        var needing: [String] = []
        for accountID in candidates {
            guard let access = try? await authority.calendarAccess(accountID: accountID) else { continue }
            switch access.state {
            case .needsCalendarAccess, .signInAgain: needing.append(accountID)
            case .connect where !googleConnected.contains(accountID): needing.append(accountID)
            default: break
            }
        }
        return needing
    }
}

/// "Connect Google Calendar" for a Direct Google account, on both apps (Settings › Calendars and the Calendar entry
/// points), SPEC-H 8.1: the calendar runs on its own Google grant, whatever the mail signs in with.
/// 1. the calendar is set up on the calendar grant the account already holds (`CalendarConfigure{googleExistingGrant}`):
///    one kept from before connects without a prompt;
/// 2. without one (`access_not_granted`, at once and without a request) Google is asked: the calendar-only consent,
///    whose code the core redeems and keeps as the calendar grant (`CalendarConfigure{googleGrant}`), setting the
///    calendar up on it. Whether the calendar was granted is the core's to say (the token answer's scopes): a consent
///    whose calendar the user unticked answers `access_not_granted` again, nothing is kept, and the account stays
///    `needsCalendarAccess`. Mail is never touched.
/// An account's Google connection already listed (one whose grant went, or the migration's) is set up again in place,
/// not beside a new one. A setup attempt that failed only for want of consent is removed again: the button, not a
/// failed row, says what is left to do.
@MainActor
final class CalendarGoogleAccessModel: ObservableObject {
    enum Outcome: Equatable {
        case connected
        /// The setup was accepted and is finishing.
        case finishing
        /// Google's answer left the calendar out (the user unticked it, or denied).
        case notAllowed
        /// The browser was closed: nothing to say.
        case cancelled
        case failed(String)
    }

    /// The account being connected right now.
    @Published private(set) var busyAccountID: String?
    /// The last outcome's words, for the account they belong to.
    @Published private(set) var message: (accountID: String, text: String, isError: Bool)?

    let consent: CalendarGoogleConsent
    private let calendar: any AccountCalendar

    init(calendar: any AccountCalendar, consent: CalendarGoogleConsent) {
        self.calendar = calendar
        self.consent = consent
    }

    var isBusy: Bool { busyAccountID != nil }

    func isGoogleAccount(_ accountID: String) -> Bool { consent.isGoogleAccount(accountID) }

    static let connectedMessage = "Google Calendar connected."
    static let notAllowedMessage = CalendarGoogleConsent.notAllowedMessage

    /// Runs the steps for `accountID`.
    @discardableResult
    func connect(accountID: String) async -> Outcome {
        guard busyAccountID == nil else { return .cancelled }
        busyAccountID = accountID
        message = nil
        defer { busyAccountID = nil }
        let outcome = await run(accountID: accountID)
        switch outcome {
        case .connected: message = (accountID, Self.connectedMessage, false)
        case .finishing: message = (accountID, CalendarSettingsModel.finishingSetupMessage, false)
        case .notAllowed: message = (accountID, Self.notAllowedMessage, true)
        case .failed(let text): message = (accountID, text, true)
        case .cancelled: break
        }
        return outcome
    }

    private func run(accountID: String) async -> Outcome {
        let existing = await googleConnection(of: accountID)
        let address = consent.address(accountID)
        let first: NodeCalendarConnectionResult
        do { first = try await setUp(accountID, on: existing, code: nil) } catch { return Self.failure(error) }
        if let settled = Self.settled(first, address: address) { return settled }
        let code: GmailAuthorizationCode
        do {
            code = try await consent.authorize(accountID)
        } catch {
            await remove(first.connection)
            guard let text = consent.message(error) else { return .cancelled }
            return text == CalendarGoogleConsent.notAllowedMessage ? .notAllowed : .failed(text)
        }
        let second: NodeCalendarConnectionResult
        do { second = try await setUp(accountID, on: existing, code: code) } catch {
            await remove(first.connection)
            return Self.failure(error)
        }
        await remove(first.connection)
        // Another Google account's sign-in kept nothing: its attempt's row doesn't stay either.
        if second.state == .failed, second.code == .accountMismatch { await remove(second.connection) }
        if let settled = Self.settled(second, address: address) { return settled }
        await remove(second.connection)
        return .notAllowed
    }

    /// The account's enabled Google connection, set up again in place (nil: a new one).
    private func googleConnection(of accountID: String) async -> NodeCalendarConnection? {
        guard let listed = try? await calendar.connections() else { return nil }
        for connection in listed where connection.kind == .google && connection.enabled {
            if await calendar.accountID(ofConnection: connection.id) == accountID { return connection }
        }
        return nil
    }

    /// A setup on the calendar grant the account holds (no code), or on the consent's new one.
    private func setUp(_ accountID: String, on existing: NodeCalendarConnection?, code: GmailAuthorizationCode?) async throws -> NodeCalendarConnectionResult {
        try await calendar.configure(
            NodeCalendarConnectionCommand(
                operationID: UUID().uuidString, connectionID: existing?.id, expectedGeneration: existing?.generation ?? 0,
                kind: .google,
                configuration: .init(google: code.map {
                    // The core redeems the code as its own registered client: the client ID isn't the command's.
                    .init(authorizationCode: $0.code, codeVerifier: $0.verifier, clientID: "", redirectURI: $0.redirectURI)
                })),
            accountID: accountID)
    }

    /// A result that ends the attempt; nil for a setup refused only for want of the calendar grant.
    private static func settled(_ result: NodeCalendarConnectionResult, address: String?) -> Outcome? {
        switch result.state {
        case .confirmed: return .connected
        case .failed:
            if result.code == .accessNotGranted { return nil }
            if result.code == .accountMismatch { return .failed(CalendarGoogleConsent.accountMismatchMessage(address: address)) }
            return .failed(CalendarSettingsModel.setupFailureMessage(kind: .google, code: result.code, direct: true))
        default: return .finishing
        }
    }

    private static func failure(_ error: any Error) -> Outcome {
        if error is CancellationError { return .cancelled }
        return .failed(CalendarSettingsModel.requestMessage(error, action: "connect Google Calendar", direct: true))
    }

    /// Removes a setup attempt that failed only for want of consent (never a connection that works).
    private func remove(_ connection: NodeCalendarConnection) async {
        guard !connection.enabled, !connection.id.isEmpty else { return }
        _ = try? await calendar.disconnect(.init(
            operationID: UUID().uuidString, connectionID: connection.id, expectedGeneration: connection.generation))
    }
}

/// "Connect Google Calendar" pressed where Calendar shows (the week's line, the route's sheet or page, on both apps):
/// Settings › Calendars opens and asks Google as it loads, where the button and the outcome are. One request, taken
/// once, and only shortly after it was made.
@MainActor
final class CalendarGoogleAccessRequest {
    static let shared = CalendarGoogleAccessRequest()
    private static let kept: TimeInterval = 120
    private var requestedAt: Date?
    private let clock: () -> Date

    init(clock: @escaping () -> Date = Date.init) { self.clock = clock }

    func request() { requestedAt = clock() }

    /// True once for a request made within the last two minutes.
    func take() -> Bool {
        defer { requestedAt = nil }
        guard let requestedAt else { return false }
        return clock().timeIntervalSince(requestedAt) <= Self.kept
    }
}
