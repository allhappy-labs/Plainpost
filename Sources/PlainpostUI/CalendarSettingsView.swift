#if os(macOS)
import AppKit
#else
import UIKit
#endif
import Combine
import SwiftUI
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostCore

/// Where a calendar setup goes (P7-u2): the Node's calendar (Google through the Node's client, or CalDAV that sends
/// invitations from a chosen mailbox), or one Direct account's own calendar on this device (its own CalDAV server, user
/// name and password, never the mail password: decision 5; invitations go out as the account).
enum CalendarSetupTarget: Equatable, Hashable, Sendable {
    case node
    case direct(accountID: String)

    var directAccountID: String? {
        if case .direct(let id) = self { return id }
        return nil
    }
}

/// A Direct account Settings › Calendars offers a calendar for.
struct CalendarDirectAccount: Equatable, Identifiable, Sendable {
    let id: String
    let title: String
    /// A Google account (whatever its mail signs in with): its Google Calendar connects on its own Google sign-in
    /// (SPEC-H 8.1).
    var isGoogleAccount = false
    /// A Gmail account, whether or not this build can sign in to Google: Google Calendar takes no CalDAV password, so
    /// it is never offered CalDAV.
    var isGmail = false
    var offersCalDAV: Bool { !isGmail && !isGoogleAccount }
    /// A Gmail account on a build that can't sign in to Google: its section says why nothing can be added.
    var googleUnavailable: Bool { isGmail && !isGoogleAccount }
}

/// A CalDAV server that keeps the calendars on another origin than the one entered (CAL-5; iCloud's partition hosts
/// are pre-approved): the person allows it, and the same setup goes again with it approved.
struct CalendarOriginApproval: Equatable, Identifiable {
    /// Exactly as the core sent it (`https://host[:port]`), and as it is sent back in `approvedRedirectOrigins`.
    let origin: String
    /// The host (and port) the question names.
    let host: String
    /// The setup the server answered: sent again, under a new operation ID, with `origin` added.
    let command: NodeCalendarConnectionCommand
    let target: CalendarSetupTarget
    var id: String { command.operationID }

    /// The most origins one setup may carry (`approvedRedirectOrigins`' maxItems).
    static let maximumOrigins = CoreAPIV1.calendarWireCalDAVConfigurationApprovedRedirectOriginsMaxItems

    /// The question for `result`, when it asks for an origin this setup can still approve: an HTTPS origin, not one
    /// already approved (asking again for the same one would loop), under the cap. Nil otherwise: the setup failed.
    init?(result: NodeCalendarConnectionResult, command: NodeCalendarConnectionCommand, target: CalendarSetupTarget) {
        guard result.state == .failed, result.code == .originApprovalRequired, command.kind == .caldav,
              let caldav = command.configuration.caldav, let origin = result.approvalOrigin,
              origin.count <= CoreAPIV1.calendarWireCalDAVConfigurationApprovedRedirectOriginsItemMaxLength,
              let parts = URLComponents(string: origin), parts.scheme == "https", let host = parts.host, !host.isEmpty,
              parts.user == nil, parts.password == nil, parts.path.isEmpty, parts.query == nil, parts.fragment == nil,
              !caldav.approvedRedirectOrigins.contains(origin), caldav.approvedRedirectOrigins.count < Self.maximumOrigins
        else { return nil }
        self.origin = origin
        self.host = parts.port.map { "\(host):\($0)" } ?? host
        self.command = command
        self.target = target
    }

    /// The setup again: a new operation ID, the same server, user name and password, the origins approved so far
    /// and this one.
    func approvedCommand(operationID: String = UUID().uuidString) -> NodeCalendarConnectionCommand {
        var next = command
        next.operationID = operationID
        next.configuration.caldav?.approvedRedirectOrigins.append(origin)
        return next
    }

    static let title = "Allow calendars on another server?"
    var message: String { "Your calendar server keeps your calendars at \(host). Plainpost will connect there with the same sign-in." }
    static let allowTitle = "Allow and Connect"
}

@MainActor
final class CalendarSettingsModel: ObservableObject {
    @Published var endpoint = ""
    @Published var username = ""
    @Published var password = ""
    @Published var sendingMailboxID = ""
    @Published var attendeeAddress = ""
    @Published private(set) var connections: [NodeCalendarConnection] = []
    @Published private(set) var errorMessage: String?
    @Published private(set) var statusMessage: String? {
        didSet { statusMessageKind = .info }
    }
    /// What `statusMessage` reports: a confirmed connection, or progress (info).
    @Published private(set) var statusMessageKind: StatusKind = .info
    @Published private(set) var isBusy = false
    @Published private(set) var reconnectingConnection: NodeCalendarConnection?
    /// The CalDAV server asks to use another origin (CAL-5): the page asks the person before the setup goes again.
    @Published private(set) var originApproval: CalendarOriginApproval?
    /// The provider being connected right now, for the row that shows progress.
    @Published private(set) var connectingKind: NodeCalendarProviderKind?
    /// The last Google consent ended with the browser closed: a choice, not a failure.
    private(set) var googleConsentWasCancelled = false
    /// Bumped each time a setup is confirmed, so a pushed form can close itself.
    @Published private(set) var confirmedSetups = 0
    /// A disabled or outdated Node offers no calendar setup.
    @Published private(set) var availability: CalendarAvailability = .unknown
    /// The Node's Google Desktop-app client, read from its capability.
    @Published private(set) var googleSetup: CalendarGoogleSetup = .unknown
    /// The Node offers calendar setup (a Direct account's own calendar is never the Node's to refuse).
    private var offersSetup: Bool { availability == .enabled || availability == .unknown }
    @Published private(set) var sendingMailboxes: [CalendarSendingMailbox]
    /// Where the CalDAV form sends its setup: the page sets it as it opens.
    @Published private(set) var caldavTarget: CalendarSetupTarget = .node
    /// Whose each listed connection is (Direct or the Node's), for Reconnect.
    private(set) var connectionAccounts: [String: String] = [:]
    /// Mail account names by account ID, for the Direct accounts' sections.
    private let accountNames: [String: String]
    /// "Connect Google Calendar" for a Direct Google account (SPEC-H 8.1); nil where the host can't ask Google.
    let google: CalendarGoogleAccessModel?
    /// The Direct Google accounts whose calendar Google hasn't allowed yet (`CalendarGoogleAccess`).
    @Published private(set) var googleAccessNeeded: [String] = []
    /// What the device calendar file has to say (R7, `CalendarStoreNotice`), all of it.
    @Published private(set) var storeNotices: [CalendarStoreNotice] = []
    /// Where a closed failed restore is remembered; tests give their own. A close here closes it over an open week too.
    var storeDismissals: CalendarStoreNoticeDismissals = .shared { didSet { observeStoreDismissals() } }
    private var storeDismissalsObservation: AnyCancellable?
    /// The calendars are being restored: the page says so in place of the empty state, and offers no new setup.
    var isRestoring: Bool { storeNotices.contains(.restoring) }
    /// Where the Calendar entry points' "Connect Google Calendar" waits for this page.
    private let googleRequests: CalendarGoogleAccessRequest
    private let service: any CalendarServing
    private var oauth: CalendarOAuthSession?
    private let openBrowser: @MainActor (URL) -> Bool
    /// Re-reads the sending-mailbox list (the list is captured once, at
    /// authority construction, so a stale empty list needs an explicit
    /// re-fetch). Non-destructive: it must not invalidate or replace the
    /// live calendar authority, which other calendar surfaces (week view,
    /// thread invitations) may still be using concurrently. `nil` where no
    /// such path is wired, e.g. design previews and tests.
    private let refreshSendingMailboxes: (@MainActor @Sendable () async -> [CalendarSendingMailbox])?
    init(
        service: any CalendarServing, openBrowser: @escaping @MainActor (URL) -> Bool = CalendarSettingsModel.openConsent,
        refreshSendingMailboxes: (@MainActor @Sendable () async -> [CalendarSendingMailbox])? = nil, accountNames: [String: String] = [:],
        googleConsent: CalendarGoogleConsent? = nil, googleRequests: CalendarGoogleAccessRequest = .shared
    ) {
        self.service = service
        self.refreshSendingMailboxes = refreshSendingMailboxes
        self.openBrowser = openBrowser
        self.accountNames = accountNames
        self.google = (service as? any AccountCalendar).flatMap { calendar in
            googleConsent.map { CalendarGoogleAccessModel(calendar: calendar, consent: $0) }
        }
        self.googleRequests = googleRequests
        self.sendingMailboxes = []
        if !hasNodeAccount, let first = directAccounts.first { caldavTarget = .direct(accountID: first.id) }
        observeStoreDismissals()
    }

    /// The Direct accounts the calendar covers, in its order, each with its own calendar setup.
    var directAccounts: [CalendarDirectAccount] {
        guard let calendar = service as? any AccountCalendar else { return [] }
        let direct = calendar.directAccountIDs
        return calendar.calendarAccountIDs.filter(direct.contains).map {
            CalendarDirectAccount(id: $0, title: accountNames[$0] ?? "Mail Account", isGoogleAccount: google?.isGoogleAccount($0) ?? false,
                                  isGmail: google?.consent.isGmail($0) ?? false)
        }
    }

    /// The calendar covers a Node-backed account (every calendar without Direct accounts is the Node's).
    var hasNodeAccount: Bool {
        guard let calendar = service as? any AccountCalendar else { return true }
        let direct = calendar.directAccountIDs
        return calendar.calendarAccountIDs.contains { !direct.contains($0) }
    }

    /// The Node's own message about its calendar (off, out of date) replaces the page only when nothing else is there.
    var replacesPageWithAvailability: Bool { availability.settingsMessage != nil && directAccounts.isEmpty }

    /// The CalDAV form opens for `target`: what another target's form held doesn't carry over, and the password is
    /// never kept from an earlier form (nor ever filled from the mail's).
    func beginCalDAV(_ target: CalendarSetupTarget) {
        guard !isBusy else { return }
        if target != caldavTarget { endpoint = ""; username = "" }
        caldavTarget = target
        password = ""
    }

    /// The setup target of a listed connection: its Direct account's, else the Node's.
    func target(of connection: NodeCalendarConnection) -> CalendarSetupTarget {
        guard let account = connectionAccounts[connection.id], let calendar = service as? any AccountCalendar,
              calendar.directAccountIDs.contains(account) else { return .node }
        return .direct(accountID: account)
    }
    /// The calendar's own list, the first time Settings reads (P7-u1: the core's calendar reads it each time).
    private var hasReadSendingMailboxes = false
    /// With exactly one mailbox there is nothing to choose: invitations go from it.
    private func chooseOnlySendingMailbox() {
        if sendingMailboxID.isEmpty, sendingMailboxes.count == 1 { sendingMailboxID = sendingMailboxes[0].id }
    }
    /// The escape hatch for an empty mailbox list. Guarded like every other
    /// control here (`isBusy`) so a second tap while a retry is in flight is
    /// a no-op, not a second concurrent fetch.
    func retryMailboxDiscovery() async {
        guard !isBusy else { return }
        isBusy = true; defer { isBusy = false }
        if let refreshSendingMailboxes { sendingMailboxes = await refreshSendingMailboxes() }
        chooseOnlySendingMailbox()
        await load()
    }
    /// Google refuses embedded web views for loopback clients; consent opens in
    /// the user's default browser.
    static func openInDefaultBrowser(_ url: URL) -> Bool {
        #if os(macOS)
        NSWorkspace.shared.open(url)
        #else
        UIApplication.shared.open(url)
        return true
        #endif
    }
    /// Where Google's consent opens. On iPhone, an in-app browser session: the loopback listener
    /// lives in this app, and iOS suspends an app soon after it opens Safari.
    static func openConsent(_ url: URL) -> Bool {
        #if os(iOS)
        IOSCalendarConsentBrowser.shared.open(url)
        #else
        openInDefaultBrowser(url)
        #endif
    }
    /// A listed connection that is not enabled is a setup that didn't finish;
    /// it is never shown as connected.
    /// A listed connection's name: the address its invitations come from, else the mail account it
    /// belongs to, else its provider ("CalDAV calendar"), never a bare "CalDAV Account".
    func accountTitle(_ connection: NodeCalendarConnection) -> String {
        if !connection.attendeeAddress.isEmpty { return connection.attendeeAddress }
        if let account = connectionAccounts[connection.id], let name = accountNames[account], !name.isEmpty { return name }
        return connection.kind == .google ? "Google Calendar" : "CalDAV calendar"
    }

    nonisolated static func connectionStatus(_ connection: NodeCalendarConnection) -> String {
        connection.enabled ? "Connected" : "Setup didn’t finish — connect again to retry"
    }
    /// The attendee address the user entered when connecting, never the
    /// listed mailbox's display name: a `CalendarSendingMailbox.name` is a
    /// Node display label (e.g. "Drafts"), not necessarily an email, so it
    /// is never a safe stand-in for the identity shown on sent invitations.
    nonisolated static func sendsAsLabel(_ connection: NodeCalendarConnection) -> String {
        "Sends as " + connection.attendeeAddress
    }
    var canConnectGoogle: Bool {
        hasNodeAccount && offersSetup && !isBusy && googleSetup.clientID != nil && (reconnectingConnection == nil || reconnectingConnection?.kind == .google)
    }
    /// What the person typed as the server, as the HTTPS URL the Node expects: a bare host
    /// ("caldav.example.com") means HTTPS.
    var normalizedEndpoint: String {
        let typed = endpoint.trimmingCharacters(in: .whitespacesAndNewlines)
        return typed.isEmpty || typed.contains("://") ? typed : "https://" + typed
    }
    var canConnectCalDAV: Bool {
        guard let url = URLComponents(string: normalizedEndpoint), url.scheme == "https", url.host?.isEmpty == false, url.user == nil, url.password == nil,
              !username.isEmpty, !password.isEmpty, !isBusy, reconnectingConnection == nil || reconnectingConnection?.kind == .caldav else { return false }
        // A Direct account's calendar asks only its server, user name and password: invitations go out as the account.
        if caldavTarget.directAccountID != nil { return true }
        guard !sendingMailboxID.isEmpty, attendeeAddress.contains("@"), !attendeeAddress.contains(where: { $0.isWhitespace }) else { return false }
        return offersSetup && (sendingMailboxes.isEmpty || sendingMailboxes.contains { $0.id == sendingMailboxID })
    }
    func beginReconnect(_ connection: NodeCalendarConnection) {
        guard !isBusy else { return }
        let target = target(of: connection)
        if target != caldavTarget { endpoint = ""; username = "" }
        caldavTarget = target
        reconnectingConnection = connection
        if connection.kind == .caldav { endpoint = ""; username = "" }
        sendingMailboxID = connection.sendingMailbox; attendeeAddress = connection.attendeeAddress
        password = ""; errorMessage = nil; statusMessage = "Reconnect " + (connection.kind == .google ? "Google Calendar" : "CalDAV") + " using its current credentials."
    }
    /// A form opening starts without the last action's outcome.
    func clearMessages() {
        guard !isBusy else { return }
        errorMessage = nil; statusMessage = nil
    }
    func cancelReconnect() {
        guard !isBusy else { return }
        reconnectingConnection = nil
        password = ""; statusMessage = nil; errorMessage = nil
    }
    func load() async {
        if !hasReadSendingMailboxes, sendingMailboxes.isEmpty, let calendar = service as? any AccountCalendar {
            hasReadSendingMailboxes = true
            sendingMailboxes = await calendar.currentSendingMailboxes()
            chooseOnlySendingMailbox()
        }
        (availability, googleSetup) = await CalendarAvailability.probeSetup(service, lastKnownEnabled: availability == .enabled ? true : nil)
        // The device file's state is the device's, whatever the accounts (the core says it on any account's access):
        // a deleted Direct account's leftovers show with no Direct account left.
        await readStoreNotices()
        // A Node that offers no calendar has nothing to list, unless an account has a calendar of its own (P7-u2).
        guard offersSetup || !directAccounts.isEmpty else { connections = []; errorMessage = nil; return }
        do {
            let listed = try await service.connections()
            if let calendar = service as? any AccountCalendar {
                var accounts: [String: String] = [:]
                for connection in listed { accounts[connection.id] = await calendar.accountID(ofConnection: connection.id) }
                connectionAccounts = accounts
            }
            connections = listed
            if isRestoring {
                googleAccessNeeded = []
            } else if let google, let calendar = service as? any AccountCalendar {
                googleAccessNeeded = await CalendarGoogleAccess.accountsNeedingAccess(
                    calendar, connections: listed, isGoogleAccount: google.isGoogleAccount)
                // Pressed where Calendar shows: ask Google for the first account waiting, once.
                if !isBusy, !google.isBusy, googleRequests.take(),
                   let first = directAccounts.first(where: { googleAccessNeeded.contains($0.id) }) {
                    await connectGoogleCalendar(first)
                }
            }
        } catch { errorMessage = Self.requestMessage(error, action: "list your calendar accounts", direct: !hasNodeAccount) }
    }

    /// The user closed a notice: a failed restore doesn't come back for that file, here or over an open week.
    func dismissStoreNotice(_ notice: CalendarStoreNotice) {
        guard notice.isDismissable else { return }
        storeDismissals.dismiss(notice)
        storeNotices.removeAll { $0 == notice }
    }

    private func readStoreNotices() async {
        let reading = await CalendarStoreNotice.read(service as? any AccountCalendar)
        let notices = CalendarStoreNotice.notices(after: reading, current: storeNotices, dismissed: storeDismissals.dismissed)
        if notices != storeNotices { storeNotices = notices }
    }

    /// The device file's state again (`calendarChanged{access}`, the minute tick while restoring). A restore that just
    /// ended reads the whole page again: its calendars are back, and setup is offered again.
    func refreshStoreState() async {
        let wasRestoring = isRestoring
        await readStoreNotices()
        if wasRestoring, !isRestoring { await load() }
    }

    /// While a restore shows, each minute (the week's tick): should nothing be announced when it ends.
    func storeTick() async {
        if isRestoring { await refreshStoreState() }
    }

    /// Keeps the notices current while the page shows: the core's `calendarChanged{access}` (a restore ending, one
    /// given up on, a kept file's erasure) and, while a restore shows, the minute tick. Returns once cancelled (the
    /// page's task ends as it goes).
    func followStoreState(tick: Duration = .seconds(60)) async {
        let calendar = service as? any AccountCalendar
        let changes = Task { [weak self] in
            guard let calendar else { return }
            for await change in await calendar.calendarChanges() where change.scope == .access {
                guard let self, !Task.isCancelled else { return }
                await self.refreshStoreState()
            }
        }
        defer { changes.cancel() }
        while !Task.isCancelled {
            do { try await Task.sleep(for: tick) } catch { return }
            await storeTick()
        }
    }

    private func observeStoreDismissals() {
        storeDismissalsObservation = storeDismissals.dismissedFiles.sink { [weak self] file in
            guard let self else { return }
            let notices = CalendarStoreNoticeDismissals.removing(file, from: self.storeNotices)
            if notices != self.storeNotices { self.storeNotices = notices }
        }
    }

    /// Whether `account` has a section of its own on the page: a calendar to add (CalDAV, or Google Calendar not yet
    /// allowed) or the last Google attempt's words. A Gmail account whose Google Calendar is connected has none: it is
    /// listed under Accounts.
    func showsSection(for account: CalendarDirectAccount) -> Bool {
        if account.offersCalDAV || account.googleUnavailable { return true }
        guard account.isGoogleAccount, let google else { return false }
        return googleAccessNeeded.contains(account.id) || google.message?.accountID == account.id
    }

    /// "Connect Google Calendar" for a Direct Google account (SPEC-H 8.1: its own Google sign-in), then the list again.
    func connectGoogleCalendar(_ account: CalendarDirectAccount) async {
        guard let google, !isBusy, !google.isBusy else { return }
        errorMessage = nil; statusMessage = nil
        isBusy = true; connectingKind = .google
        defer { isBusy = false; connectingKind = nil }
        await google.connect(accountID: account.id)
        await load()
    }
    func connectCalDAV() async {
        guard canConnectCalDAV else { return }
        let direct = caldavTarget.directAccountID != nil
        // A Direct account's calendar names no mailbox or address: the core sends its invitations as the account.
        let command = NodeCalendarConnectionCommand(
            operationID: UUID().uuidString, connectionID: reconnectingConnection?.id, expectedGeneration: reconnectingConnection?.generation ?? 0,
            kind: .caldav, configuration: .init(caldav: .init(endpoint: normalizedEndpoint, username: username, password: password, approvedRedirectOrigins: [])),
            sendingMailboxID: direct ? "" : sendingMailboxID, attendeeAddress: direct ? "" : attendeeAddress)
        password = ""
        await configure(command, target: caldavTarget)
    }
    func connectGoogle() async {
        guard canConnectGoogle, let clientID = googleSetup.clientID else { return }
        isBusy = true; errorMessage = nil; connectingKind = .google; googleConsentWasCancelled = false
        defer { connectingKind = nil }
        statusMessage = "Continue with Google…"
        let session = CalendarOAuthSession(clientID: clientID, openBrowser: openBrowser)
        oauth = session
        #if os(iOS)
        // Closing the browser ends the wait; the code arriving closes the browser.
        IOSCalendarConsentBrowser.shared.closed = { [weak session] in session?.cancel() }
        #endif
        do {
            let configuration = try await session.authorize()
            // The code is here: the browser closes before the server is asked to redeem it.
            #if os(iOS)
            IOSCalendarConsentBrowser.shared.finish()
            #endif
            if oauth === session { oauth = nil }
            isBusy = false; statusMessage = nil
            await configure(.init(operationID: UUID().uuidString, connectionID: reconnectingConnection?.id, expectedGeneration: reconnectingConnection?.generation ?? 0, kind: .google, configuration: .init(google: configuration)), target: .node)
        } catch {
            #if os(iOS)
            IOSCalendarConsentBrowser.shared.finish()
            #endif
            if oauth === session { oauth = nil }
            statusMessage = nil
            // Closing the browser is a choice, not a failure.
            if (error as? CalendarOAuthSession.Error) != .cancelled { errorMessage = Self.authorizationMessage(error) }
            else { googleConsentWasCancelled = true }
            isBusy = false
        }
    }
    /// Whether a listed Google connection can be reconnected here: a Direct account's on its own Google sign-in
    /// (SPEC-H 8.1), the Node's on the Node's Google client.
    func canReconnectGoogle(_ connection: NodeCalendarConnection) -> Bool {
        guard connection.kind == .google, !isBusy else { return false }
        if let account = target(of: connection).directAccountID {
            guard let google else { return false }
            return !google.isBusy && google.isGoogleAccount(account)
        }
        return googleSetup.clientID != nil
    }
    /// Reconnects a Google account in one step: consent again, then the calendar's credential is replaced in place.
    /// A Direct account's goes through its own Google sign-in, never the Node's client. Nothing stays half-started if
    /// consent doesn't finish.
    func reconnectGoogle(_ connection: NodeCalendarConnection) async {
        guard canReconnectGoogle(connection) else { return }
        if let account = target(of: connection).directAccountID {
            await connectGoogleCalendar(directAccounts.first { $0.id == account }
                ?? CalendarDirectAccount(id: account, title: accountNames[account] ?? "Mail Account", isGoogleAccount: true))
            return
        }
        beginReconnect(connection)
        statusMessage = nil
        await connectGoogle()
        reconnectingConnection = nil
    }
    nonisolated static func authorizationMessage(_ error: any Error) -> String {
        switch error as? CalendarOAuthSession.Error {
        case .denied?: "Google Calendar access was not allowed."
        case .timedOut?: "Google Calendar authorization timed out. Try connecting again."
        case .cannotStart?: "Couldn’t open your browser for Google Calendar authorization."
        default: "Google Calendar authorization was not completed."
        }
    }
    func disconnect(_ connection: NodeCalendarConnection) async {
        guard !isBusy else { return }; isBusy = true; defer { isBusy = false }
        errorMessage = nil; statusMessage = nil
        do { _ = try await service.disconnect(.init(operationID: UUID().uuidString, connectionID: connection.id, expectedGeneration: connection.generation)); await load() }
        catch { errorMessage = Self.requestMessage(error, action: "remove this account", direct: target(of: connection) != .node) }
    }
    func stop() { oauth?.cancel(); oauth = nil; password = ""; originApproval = nil }

    /// "Allow and Connect": the same setup again, with the origin approved. A later origin may ask again.
    func approveOrigin(_ approval: CalendarOriginApproval) async {
        guard !isBusy, originApproval == nil || originApproval == approval else { return }
        originApproval = nil
        await configure(approval.approvedCommand(), target: approval.target)
    }

    /// "Cancel": nothing is connected; the form stays as it was.
    func declineOrigin() {
        guard originApproval != nil else { return }
        originApproval = nil
        errorMessage = nil; statusMessage = nil
    }
    /// What a finished setup says when it worked, or is still finishing. A failure is an
    /// error (`setupFailureMessage`), never this status.
    nonisolated static func setupMessage(_ result: NodeCalendarConnectionResult, direct: Bool = false) -> String {
        switch result.state {
        case .confirmed: "Calendar connected."
        case .failed: setupFailureMessage(kind: result.connection.kind, code: result.code, direct: direct)
        default: finishingSetupMessage
        }
    }
    /// A setup the Node accepted but hasn't confirmed yet.
    nonisolated static let finishingSetupMessage = "Finishing setup… Refresh to check."

    /// Why a setup failed and what to do next, from the Node's bounded code. Google's own
    /// causes never name the server, so Plainpost Sync can show them as they are.
    /// `direct`: a Direct account's calendar, set up on this device: nothing names the Node.
    nonisolated static func setupFailureMessage(kind: NodeCalendarProviderKind, code: NodeCalendarConnectionCode, wording: NodeWording = .current, direct: Bool = false) -> String {
        if direct, let message = directSetupFailureMessage(kind: kind, code: code) { return message }
        let server = wording.yourName, serverPossessive = wording.yourNamePossessive
        switch (kind, code) {
        case (_, .calendarLimit):
            return "This account has more than 200 calendars, more than Plainpost can show. Remove or unsubscribe from some, then connect again."
        case (_, .calendarMetadataLimit):
            return "This account’s calendar names and details are too long to save. Shorten some calendar names, then connect again."
        case (.google, .accessNotGranted):
            return "Google didn’t share your calendars. Connect again and, on Google’s screen, allow both calendar permissions."
        case (.google, .authorizationRejected):
            return "Google didn’t accept the sign-in. Connect again and finish signing in within a few minutes."
        case (.google, .clientRejected):
            return "Google rejected \(serverPossessive) Google Calendar client. Check its client ID and secret, then connect again."
        case (.google, .apiDisabled):
            return "The Google Calendar API is turned off for \(serverPossessive) Google Cloud project. Turn it on in the Google Cloud console, then connect again."
        case (.google, .accessDenied):
            return "Google didn’t allow access to this account’s calendars. Check that the account uses Google Calendar, then connect again."
        case (.google, .unreachable):
            return "Google didn’t respond. Try connecting again in a moment."
        case (.google, _):
            return "Google sent an answer Plainpost didn’t expect. Try again; if it keeps happening, \(serverPossessive) log says why."
        case (.caldav, .accessDenied):
            return "The calendar server didn’t accept that user name and password. Check them (some services need an app password) and try again."
        case (.caldav, .unreachable):
            return "Couldn’t reach that calendar server from \(server). Check the server address and try again."
        case (.caldav, .addressNotAllowed):
            return "That server is on a private network. \(wording.yourNameCapitalized) only connects to calendar servers on the internet."
        case (.caldav, .noCalendars):
            return "No calendars were found at that address. Check the server address; some services need the full calendar address."
        case (.caldav, .originApprovalRequired):
            return originNotAllowedMessage
        case (.caldav, _):
            return "The calendar server sent an answer Plainpost didn’t expect. Check the server address and try again; \(serverPossessive) log says why."
        }
    }

    /// The server keeps the calendars on another server this setup couldn't allow (a question that can't be put: an
    /// origin that isn't HTTPS, one asked for twice, or too many).
    nonisolated static let originNotAllowedMessage = "Your calendar server keeps your calendars on another server that Plainpost couldn’t connect to. Check the server address; some services need the full calendar address."

    /// A Direct account's own failures (this device asked the server): the rest read as the Node's do.
    private nonisolated static func directSetupFailureMessage(kind: NodeCalendarProviderKind, code: NodeCalendarConnectionCode) -> String? {
        switch (kind, code) {
        case (.caldav, .accessDenied):
            "The calendar server didn’t accept that user name and password. Use the calendar’s own sign-in (some services need an app password), not your mail password."
        case (.caldav, .unreachable):
            "Couldn’t reach that calendar server. Check the server address and your connection, then try again."
        case (.caldav, .addressNotAllowed):
            "Plainpost can’t connect to that server address. Check it and try again."
        case (.caldav, .originApprovalRequired):
            originNotAllowedMessage
        case (.google, .accessNotGranted):
            CalendarGoogleConsent.notAllowedMessage
        case (.google, .accessDenied):
            "Google didn’t allow access to this account’s calendars. Check that the account uses Google Calendar, then connect Google Calendar again."
        case (.google, .unreachable):
            "Google didn’t respond. Try again in a moment."
        case (.google, .accountMismatch):
            CalendarGoogleConsent.accountMismatchMessage(address: nil)
        case (.google, .clientRejected):
            "Google didn’t accept Plainpost’s sign-in for Calendar. Try again later; if it keeps happening, this build’s Google sign-in needs fixing."
        case (.google, .apiDisabled):
            "The Google Calendar API is turned off for this build’s Google project, so Plainpost can’t read your calendars yet."
        case (.google, .providerError):
            "Google couldn’t open this account’s calendars. Try again, or connect Google Calendar again."
        case (.caldav, .noCalendars), (.caldav, .calendarLimit), (.caldav, .calendarMetadataLimit), (.google, .calendarLimit), (.google, .calendarMetadataLimit):
            nil
        case (.google, _):
            "Google sent an answer Plainpost didn’t expect. Try again in a moment."
        case (.caldav, _):
            "The calendar server sent an answer Plainpost didn’t expect. Check the server address and try again."
        }
    }

    /// A request the Node didn't answer with a setup result. `direct`: this device's own calendar, not the Node's.
    nonisolated static func requestMessage(_ error: any Error, action: String = "connect", wording: NodeWording = .current, direct: Bool = false) -> String {
        if direct {
            switch error as? NodeCalendarError {
            case .conflict?: return "Your calendar accounts changed meanwhile. Try again."
            case .deliveryUncertain?: return finishingSetupMessage
            default: return "Plainpost couldn’t \(action). Try again."
            }
        }
        return switch error as? NodeCalendarError {
        case .unsupported?: CalendarAvailability.updateRequired.settingsMessage ?? ""
        case .unauthorized?: "\(wording.yourNameCapitalized) didn’t accept this device. Check \(wording.yourName) in Settings, then try again."
        case .conflict?: "Your calendar accounts changed meanwhile. Try again."
        case .deliveryUncertain?: finishingSetupMessage
        case .invalidResponse?: "\(wording.yourNameCapitalized) couldn’t \(action). Update Plainpost and \(wording.yourName) so they match, then try again."
        default: "Couldn’t reach \(wording.yourName). Check your connection and try again."
        }
    }
    private func configure(_ command: NodeCalendarConnectionCommand, target: CalendarSetupTarget) async {
        isBusy = true; errorMessage = nil; statusMessage = nil; connectingKind = command.kind
        defer { isBusy = false; connectingKind = nil }
        let direct = target.directAccountID != nil
        do {
            let result: NodeCalendarConnectionResult
            if let account = target.directAccountID, let calendar = service as? any AccountCalendar {
                result = try await calendar.configure(command, accountID: account)
            } else {
                result = try await service.configure(command)
            }
            if let approval = CalendarOriginApproval(result: result, command: command, target: target) {
                // Asked, not failed: the page puts the question; nothing is listed or connected yet.
                originApproval = approval
                return
            }
            if result.state == .failed {
                errorMessage = Self.setupFailureMessage(kind: command.kind, code: result.code, direct: direct)
            } else {
                statusMessage = Self.setupMessage(result, direct: direct)
                if result.state == .confirmed { statusMessageKind = .success }
            }
            if result.state == .confirmed {
                reconnectingConnection = nil
                if command.kind == .caldav { endpoint = ""; username = "" }
                confirmedSetups += 1
            }
            await load()
        } catch NodeCalendarError.deliveryUncertain {
            statusMessage = Self.finishingSetupMessage
        } catch { errorMessage = Self.requestMessage(error, direct: direct) }
    }
}

/// Settings › Calendars, as a settings page: the calendar accounts on the Node first (or an
/// empty state), then Add Account (Google in one tap, any other calendar on its own form), then
/// meeting links. Progress and errors show inline, where the action was.
struct CalendarSettingsView: View {
    @StateObject private var model: CalendarSettingsModel
    init(
        service: any CalendarServing, refreshSendingMailboxes: (@MainActor @Sendable () async -> [CalendarSendingMailbox])? = nil,
        accountNames: [String: String] = [:], googleConsent: CalendarGoogleConsent? = nil
    ) {
        _model = StateObject(wrappedValue: CalendarSettingsModel(
            service: service, refreshSendingMailboxes: refreshSendingMailboxes, accountNames: accountNames, googleConsent: googleConsent))
    }
    init(model: CalendarSettingsModel) { _model = StateObject(wrappedValue: model) }
    @Environment(\.plainpostCalendarRecordStores) private var recordStores
    @State private var loaded = false

    var body: some View {
        SettingsPage(.calendars) {
            // What the device calendar file has to say, whatever else the page shows (no Direct account left included).
            if !model.storeNotices.isEmpty {
                FormSection {
                    ForEach(model.storeNotices) { notice in
                        CalendarStoreNoticeStrip(notice: notice, inSettings: true) { model.dismissStoreNotice(notice) }
                    }
                }
            }
            if model.replacesPageWithAvailability, let message = model.availability.settingsMessage {
                CalendarAvailabilitySection(message: message)
            } else {
                CalendarAccountsSection(model: model, loaded: loaded)
                if model.hasNodeAccount {
                    if let message = model.availability.settingsMessage {
                        CalendarAvailabilitySection(message: message)
                    } else {
                        CalendarAddAccountSection(model: model)
                    }
                }
                // A restore brings the Direct calendars back: a new setup meanwhile would set them up twice.
                if !model.isRestoring {
                    let accounts = model.directAccounts.filter(model.showsSection(for:))
                    if !accounts.isEmpty { CalendarDirectAccountsSection(model: model, accounts: accounts) }
                }
                if let recordStores, model.connections.contains(where: \.enabled) {
                    CalendarMeetingSettingsSection(stores: recordStores, connections: model.connections, accounts: model.connectionAccounts)
                        // Its model holds the store: a replaced runtime starts a new one.
                        .id(recordStores.identity)
                }
            }
        }
        #if os(iOS)
        .refreshable { await model.load() }
        #endif
        .task { await model.load(); loaded = true; await model.followStoreState() }
        .onDisappear { model.stop() }
        .accessibilityIdentifier("calendar.settings")
    }
}

/// Why the Node offers no calendar setup (switched off, or too old).
private struct CalendarAvailabilitySection: View {
    let message: String

    var body: some View {
        FormSection {
            FormStatus(.note, message).accessibilityIdentifier("calendar.availability")
        }
    }
}

/// Settings › Calendars' words, the same on both apps.
enum CalendarSettingsCopy {
    static let accountsHeader = "Accounts"
    static let addAccountHeader = "Add account"
    static let emptyTitle = "No calendar accounts"
    static let emptyDetail = "Add Google Calendar or another calendar account to see your events next to your mail."
    static let refresh = "Refresh"
    static let googleCalendar = "Google Calendar"
    static let otherAccount = "Other calendar account"
    static let caldavCalendar = "CalDAV calendar"
    static let caldavServers = "iCloud, Fastmail, Nextcloud and other CalDAV servers"
    static let connecting = "Connecting…"

    /// The Direct accounts' calendars to add, one row each (an account's address names its row).
    static let addCalendarHeader = "Add a calendar"
    static let caldavRowDetail = "CalDAV calendar · iCloud, Fastmail, Nextcloud and others"
    static let googleRowDetail = "Connect Google Calendar · a Google sign-in for your calendars only"

    /// What runs where, for the rows the section shows: a CalDAV calendar on its own sign-in, Google Calendar on a
    /// Google sign-in for the calendar alone; the mail stays as it is either way.
    static func directFooter(caldav: Bool, google: Bool) -> String {
        switch (caldav, google) {
        case (true, true): "These calendars run on this device: a CalDAV calendar with its own user name and password, Google Calendar with a Google sign-in for the calendar alone. Your mail stays as it is."
        case (true, false): "These calendars run on this device, with the calendar’s own user name and password, not your mail password."
        default: "Google Calendar runs on this device, with a Google sign-in for the calendar alone. Your mail stays as it is."
        }
    }
}

/// The accounts on the Node, each opening its calendars, or an empty state; then Refresh.
private struct CalendarAccountsSection: View {
    @ObservedObject var model: CalendarSettingsModel
    let loaded: Bool

    var body: some View {
        FormSection(CalendarSettingsCopy.accountsHeader) {
            if model.connections.isEmpty {
                if loaded, model.isRestoring {
                    // The notice above says why; nothing here reads as "no calendar".
                    FormStatus(.working, CalendarStoreNotice.restoringTitle + "…")
                } else if loaded {
                    FormRow(CalendarSettingsCopy.emptyTitle, subtitle: CalendarSettingsCopy.emptyDetail)
                        .accessibilityElement(children: .combine)
                        .accessibilityIdentifier("calendar.accounts.empty")
                } else {
                    FormStatus(.working, "Loading…")
                }
            }
            ForEach(model.connections, id: \.id) { connection in
                if connection.enabled {
                    FormLink(model.accountTitle(connection), subtitle: CalendarAccountRow.detail(connection)) { side in
                        CalendarProviderIcon(kind: connection.kind, side: side)
                    } destination: {
                        CalendarAccountPage(model: model, connectionID: connection.id)
                    }
                    .accessibilityIdentifier("calendar.account.\(connection.id)")
                } else {
                    // A setup that didn't finish is never shown as connected; adding the
                    // account again retries it, and Remove clears the row.
                    FormActionRow {
                        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                            FormRow(model.accountTitle(connection)) { side in
                                CalendarProviderIcon(kind: connection.kind, side: side)
                            }
                            FormStatus(.attention, CalendarSettingsModel.connectionStatus(connection))
                        }
                        .accessibilityElement(children: .combine)
                    } secondary: {
                        EmptyView()
                    } primary: {
                        FormButton("Remove", role: .destructive, identifier: "calendar.account.failed.remove") {
                            Task { await model.disconnect(connection) }
                        }
                        .disabled(model.isBusy)
                    }
                }
            }
            if loaded, !model.connections.isEmpty || !model.isRestoring {
                FormActionRow {
                    FormButton(CalendarSettingsCopy.refresh, isWorking: model.isBusy && model.connectingKind == nil,
                               identifier: "calendar.refresh") { Task { await model.load() } }
                        .disabled(model.isBusy)
                }
            }
        }
    }
}

/// What a listed connection's row says under its name.
enum CalendarAccountRow {
    static func providerName(_ kind: NodeCalendarProviderKind) -> String { kind == .google ? "Google" : "CalDAV" }
    static func detail(_ connection: NodeCalendarConnection) -> String {
        guard connection.enabled else { return CalendarSettingsModel.connectionStatus(connection) }
        let count = connection.calendars.count
        return providerName(connection.kind) + " · " + (count == 1 ? "1 calendar" : "\(count) calendars")
    }
}

/// A calendar provider's mark, as Add Account shows it: Google's own G (`ProviderMark`), or the
/// kit's tinted calendar tile for CalDAV, at `side` (`FormMetrics.rowIconSide`).
struct CalendarProviderIcon: View {
    let kind: NodeCalendarProviderKind?
    var side: CGFloat = FormMetrics.rowIconSide()

    var body: some View {
        Group {
            if kind == .google {
                ProviderMark(provider: .google, size: side)
            } else {
                IconTile(symbol: "calendar", size: FormMetrics.rowIconSize(), style: .tinted)
                    .frame(width: side, height: side)
            }
        }
        .accessibilityHidden(true)
    }
}

/// Add Account: Google connects in one step; any other calendar opens its own form.
private struct CalendarAddAccountSection: View {
    @ObservedObject var model: CalendarSettingsModel

    var body: some View {
        FormSection(CalendarSettingsCopy.addAccountHeader) {
            if model.googleSetup != .unknown {
                if let note = model.googleSetup.settingsMessage {
                    FormRow(CalendarSettingsCopy.googleCalendar, subtitle: note) { side in
                        CalendarProviderIcon(kind: .google, side: side)
                    }
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("calendar.google.unconfigured")
                } else {
                    FormLink(
                        CalendarSettingsCopy.googleCalendar,
                        value: model.connectingKind == .google ? CalendarSettingsCopy.connecting : nil
                    ) { side in
                        CalendarProviderIcon(kind: .google, side: side)
                    } action: {
                        Task { await model.connectGoogle() }
                    }
                    .disabled(!model.canConnectGoogle)
                    .accessibilityLabel("Add Google Calendar")
                    .accessibilityIdentifier("calendar.google.connect")
                }
            }
            FormLink(CalendarSettingsCopy.otherAccount, subtitle: CalendarSettingsCopy.caldavServers) { side in
                CalendarProviderIcon(kind: .caldav, side: side)
            } destination: {
                CalendarCalDAVPage(model: model)
            }
            .disabled(model.isBusy)
            .accessibilityIdentifier("calendar.caldav.add")
            CalendarSetupMessages(model: model)
        }
    }
}

/// The Direct accounts' own calendars to add (P7-u2), in one section: a row per account, named by its address. A
/// CalDAV row opens the account's CalDAV form (its server, user name and password: decision 5); a Google account's
/// row runs its own Google sign-in for the calendar (SPEC-H 8.1); a Gmail account on a build without Google sign-in
/// says why nothing can be added.
private struct CalendarDirectAccountsSection: View {
    @ObservedObject var model: CalendarSettingsModel
    let accounts: [CalendarDirectAccount]

    var body: some View {
        FormSection(
            CalendarSettingsCopy.addCalendarHeader,
            footer: CalendarSettingsCopy.directFooter(
                caldav: accounts.contains(where: \.offersCalDAV), google: accounts.contains { !$0.offersCalDAV })
        ) {
            ForEach(accounts) { account in
                if account.isGoogleAccount, let google = model.google {
                    CalendarDirectGoogleRow(model: model, google: google, account: account)
                }
                if account.googleUnavailable {
                    FormRow(account.title, subtitle: AccountSetupViewModel.googleSignInUnavailableMessage) { side in
                        CalendarProviderIcon(kind: .google, side: side)
                    }
                    .accessibilityElement(children: .combine)
                    .accessibilityIdentifier("calendar.direct.google.unavailable.\(account.id)")
                }
                if account.offersCalDAV {
                    FormLink(account.title, subtitle: CalendarSettingsCopy.caldavRowDetail) { side in
                        CalendarProviderIcon(kind: .caldav, side: side)
                    } destination: {
                        CalendarCalDAVPage(model: model, target: .direct(accountID: account.id))
                    }
                    .disabled(model.isBusy)
                    .accessibilityIdentifier("calendar.direct.caldav.add.\(account.id)")
                    if model.caldavTarget == .direct(accountID: account.id) { CalendarSetupMessages(model: model) }
                }
            }
        }
    }
}

/// A Direct Google account's Google Calendar (SPEC-H 8.1): "Connect Google Calendar" while it isn't connected (or its
/// grant went), then what the last attempt said.
private struct CalendarDirectGoogleRow: View {
    @ObservedObject var model: CalendarSettingsModel
    @ObservedObject var google: CalendarGoogleAccessModel
    let account: CalendarDirectAccount

    var body: some View {
        if model.googleAccessNeeded.contains(account.id) {
            FormLink(
                account.title, subtitle: CalendarSettingsCopy.googleRowDetail,
                value: google.busyAccountID == account.id ? CalendarSettingsCopy.connecting : nil
            ) { side in
                CalendarProviderIcon(kind: .google, side: side)
            } action: {
                Task { await model.connectGoogleCalendar(account) }
            }
            .disabled(model.isBusy || google.isBusy)
            .accessibilityLabel(CalendarAccessCopy.Action.allowCalendarAccess.title + ", " + account.title)
            .accessibilityIdentifier("calendar.direct.google.allow.\(account.id)")
        }
        if let message = google.message, message.accountID == account.id {
            FormStatus(message.isError ? .error : .ok, message.text)
                .accessibilityIdentifier("calendar.direct.google.message")
        }
    }
}

/// Progress, outcome and error of the last action, inline in the section that started it.
private struct CalendarSetupMessages: View {
    @ObservedObject var model: CalendarSettingsModel

    var body: some View {
        if let error = model.errorMessage {
            FormStatus(.error, error)
                .accessibilityIdentifier("calendar.setup.error")
        } else if let status = model.statusMessage {
            // A step still under way is working; a confirmed one shows the kind's check.
            FormStatus(model.statusMessageKind == .success ? .ok : .working, status)
                .accessibilityIdentifier("calendar.setup.status")
        }
    }
}

/// One account: its calendars, the address its invitations come from, Reconnect and Remove.
struct CalendarAccountPage: View {
    @ObservedObject var model: CalendarSettingsModel
    let connectionID: String
    @State private var confirmsRemoval = false
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        let connection = model.connections.first { $0.id == connectionID }
        SettingsSubpage(connection.map(model.accountTitle) ?? "Calendar Account") {
            if let connection {
                FormSection("Calendars") {
                    if connection.calendars.isEmpty {
                        FormStatus(.note, "No calendars in this account.")
                    }
                    ForEach(connection.calendars, id: \.id) { calendar in
                        FormRow(calendar.name) { _ in
                            Circle().fill(CalendarEventColor.color(calendar.color)).frame(width: 10, height: 10)
                        } trailing: {
                            if !calendar.writable { FormStatus(.note, "View only") }
                        }
                    }
                }
                if connection.kind == .caldav, !connection.attendeeAddress.isEmpty {
                    FormSection {
                        FormValueRow("Invitations from", value: connection.attendeeAddress)
                            .textSelection(.enabled)
                    }
                }
                FormSection(footer: connection.kind == .google
                            ? "Sign in to Google again if events stop updating."
                            : "Enter the password again if events stop updating.") {
                    if connection.kind == .google {
                        FormActionRow {
                            FormButton("Reconnect", isWorking: model.connectingKind == .google,
                                       identifier: "calendar.account.reconnect") {
                                Task { await model.reconnectGoogle(connection) }
                            }
                            .disabled(!model.canReconnectGoogle(connection))
                        }
                    } else {
                        FormLink("Reconnect") {
                            CalendarCalDAVPage(model: model, target: model.target(of: connection), reconnecting: connection)
                        }
                        .disabled(model.isBusy)
                        .accessibilityIdentifier("calendar.account.reconnect")
                    }
                    if connection.kind == .google, let account = model.target(of: connection).directAccountID,
                       let google = model.google, let message = google.message, message.accountID == account {
                        FormStatus(message.isError ? .error : .ok, message.text)
                    } else {
                        CalendarSetupMessages(model: model)
                    }
                }
                FormSection {
                    FormActionRow {
                        FormButton("Remove Account…", role: .destructive, identifier: "calendar.account.remove") {
                            confirmsRemoval = true
                        }
                        .disabled(model.isBusy)
                    }
                }
                .confirmationDialog("Remove this calendar account?", isPresented: $confirmsRemoval, titleVisibility: .visible) {
                    Button("Remove Account", role: .destructive) {
                        Task { await model.disconnect(connection); if !model.connections.contains(where: { $0.id == connectionID }) { dismiss() } }
                    }
                } message: {
                    Text("Its events leave Plainpost. Nothing is deleted from \(CalendarAccountRow.providerName(connection.kind)).")
                }
            } else {
                FormSection { FormStatus(.note, "This account was removed.") }
            }
        }
    }
}

/// Add or reconnect a CalDAV account: server, user name, password, and, for the Node's calendar, the address its
/// invitations go out from (the mailbox they're sent through is chosen only when there is a real choice). A Direct
/// account's calendar asks only its server, user name and password, never the mail password (decision 5): invitations
/// go out as the account.
struct CalendarCalDAVPage: View {
    @ObservedObject var model: CalendarSettingsModel
    var target: CalendarSetupTarget = .node
    var reconnecting: NodeCalendarConnection? = nil
    @Environment(\.dismiss) private var dismiss
    @State private var confirmedAtOpen = 0

    private var isDirect: Bool { target.directAccountID != nil }
    private var title: String { reconnecting == nil ? (isDirect ? "CalDAV Calendar" : "Other Calendar Account") : "Reconnect" }

    var body: some View {
        SettingsSubpage(title) {
            FormSection(footer: isDirect
                        ? "Use your calendar’s own user name and password, not your mail password. Some services, like iCloud, need an app-specific password."
                        : "Some services, like iCloud, need an app-specific password.") {
                FormTextField("Server", text: $model.endpoint, prompt: "caldav.example.com", kind: .url, identifier: "calendar.caldav.server")
                FormTextField("User Name", text: $model.username, prompt: "Required", kind: .username, identifier: "calendar.caldav.username")
                FormTextField("Password", text: $model.password, prompt: "Required", kind: .password, identifier: "calendar.caldav.password")
            }
            if !isDirect {
                FormSection("Invitations", footer: "The address people see when you invite them. Their replies arrive in your mail.") {
                    FormTextField("Email", text: $model.attendeeAddress, prompt: "you@example.com", kind: .email, identifier: "calendar.caldav.email")
                    if model.sendingMailboxes.count > 1 {
                        FormPicker(
                            "Send From", selection: $model.sendingMailboxID,
                            options: [FormPickerOption("", "Choose")] + model.sendingMailboxes.map { FormPickerOption($0.id, $0.name) },
                            identifier: "calendar.caldav.mailbox"
                        )
                    } else if model.sendingMailboxes.isEmpty, model.sendingMailboxID.isEmpty {
                        FormActionRow {
                            FormStatus(.attention, "Your mail isn’t on \(NodeWording.current.yourName) yet. Invitations go out from your mail: move a mail account there, then check again.")
                                .accessibilityIdentifier("calendar.caldav.noMail")
                        } secondary: {
                            EmptyView()
                        } primary: {
                            FormButton("Check Again", identifier: "calendar.caldav.checkMail") {
                                Task { await model.retryMailboxDiscovery() }
                            }
                            .disabled(model.isBusy)
                        }
                    }
                }
            }
            FormSection {
                FormActionRow {
                    if model.connectingKind == .caldav {
                        FormStatus(.working, "Checking the server and finding your calendars…")
                    }
                } secondary: {
                    EmptyView()
                } primary: {
                    FormButton(reconnecting == nil ? "Add Account" : "Reconnect", role: .primary,
                               isWorking: model.connectingKind == .caldav, identifier: "calendar.caldav.connect") {
                        Task { await model.connectCalDAV() }
                    }
                    .disabled(!model.canConnectCalDAV)
                }
                if model.connectingKind != .caldav {
                    CalendarSetupMessages(model: model)
                }
            }
        }
        .disabled(model.connectingKind == .caldav)
        // CAL-5: the server keeps the calendars on another server; the setup goes there only once the person allows it.
        .alert(
            CalendarOriginApproval.title,
            isPresented: Binding(get: { model.originApproval != nil }, set: { if !$0 { model.declineOrigin() } }),
            presenting: model.originApproval
        ) { approval in
            Button(CalendarOriginApproval.allowTitle) { Task { await model.approveOrigin(approval) } }
                .accessibilityIdentifier("calendar.caldav.origin.allow")
            Button("Cancel", role: .cancel) { model.declineOrigin() }
                .accessibilityIdentifier("calendar.caldav.origin.cancel")
        } message: { approval in
            Text(approval.message)
        }
        .onAppear {
            confirmedAtOpen = model.confirmedSetups
            if let reconnecting { model.beginReconnect(reconnecting) } else { model.beginCalDAV(target) }
            model.clearMessages()
        }
        .onDisappear { if reconnecting != nil, model.reconnectingConnection != nil { model.cancelReconnect() } }
        .onChange(of: model.confirmedSetups) { _, confirmed in if confirmed > confirmedAtOpen { dismiss() } }
    }
}


private struct CalendarAuthorityEnvironmentKey: EnvironmentKey {
    static let defaultValue: (any AccountCalendar)? = nil
}
public extension EnvironmentValues {
    var plainpostCalendarAuthority: (any AccountCalendar)? {
        get { self[CalendarAuthorityEnvironmentKey.self] }
        set { self[CalendarAuthorityEnvironmentKey.self] = newValue }
    }
}
