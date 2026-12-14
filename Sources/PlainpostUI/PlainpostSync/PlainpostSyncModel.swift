import Combine
import Foundation
import os
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostServiceIPC
import SwiftUI

private let plainpostSyncLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "hosted-sync")

/// A feature that needs Plainpost Sync.
// STABLE API (Global Constraints): the redesign's Phase 3 presents PlainpostSyncTurnOnFlow(entry: .needsSyncSheet(feature)).
// PlainpostSyncFeature's cases and PlainpostSyncTurnOnEntry's cases keep their names and meaning in P1.
public enum PlainpostSyncFeature: String, Sendable { case remindMe, sendLater, followUps }

/// Where the turn-on flow was opened from.
public enum PlainpostSyncTurnOnEntry: Equatable, Sendable { case onboarding, needsSyncSheet(PlainpostSyncFeature), settings }

/// The progress card's four stages ("Signing in", "Setting up Plainpost Sync", "Connecting your
/// accounts", "Ready").
public enum PlainpostSyncStage: Int, Sendable { case signingIn, settingUp, connecting, ready }

/// What the flow shows.
public enum PlainpostSyncStep: Equatable, Sendable {
    /// The explainer with Turn on; `notice` is "Sign-in was cancelled." after a cancelled sign-in.
    case intro(notice: String?)
    /// The sign-in sheet (`PlainpostSyncModel.signInSheet`): Apple, an email code or a passkey.
    case signIn
    case working(PlainpostSyncStage)
    case invite(message: String?)
    case secondDevice
    case search
    /// Asked once, and "Not now" goes on.
    case warningEmail
    /// Asked once: save a recovery key, or Not now.
    case recoveryKey
    /// Task 8's checklist.
    case accounts
    case ready
    case failed(message: String, retry: PlainpostSyncRetry)
    /// Task 10 shows its two-phase copy.
    case erasing
    /// The start-over device, until the erase.
    case startOverScheduled(Date)
    /// A lapsed account: nothing can be turned on until it renews.
    case paused(erasesAt: Date?)
    /// A relaunch stopped before the link (it may need Sign in with Apple): Continue links.
    case finishSetUp
    /// Choose a plan. Only billing's offer brings anyone here.
    case subscribe
}

/// A member device's account lapsed or was suspended: what Settings and the banner say. Local
/// features never lapse, so nothing else in the app changes.
extension PlainpostSyncStep {
    var isWorking: Bool {
        if case .working = self { return true }
        return false
    }
}

public enum PlainpostSyncLapseNotice: Equatable, Sendable {
    /// Payment failed; everything still works until the date.
    case grace(pausesAt: Date)
    case paused(erasesAt: Date?)
    /// Not a lapse: renewing wouldn't help, and only support lifts it.
    case suspended

    /// `hosted.state` is `active` during grace, with the pause dated.
    init?(hosted: NodeSyncHostedState) {
        switch hosted.state {
        case "paused": self = .paused(erasesAt: hosted.erasesAt)
        case "suspended": self = .suspended
        case "active":
            guard let pausesAt = hosted.pausesAt else { return nil }
            self = .grace(pausesAt: pausesAt)
        default: return nil
        }
    }
}

/// What Try Again does after a failure.
public enum PlainpostSyncRetry: Equatable, Sendable { case signIn, provision, genesis, link, search, status }

/// Turning on Plainpost Sync, from Sign in with Apple to a linked Node (spec §6.1, §6.5). It reads
/// Central's status, asks the pure router for the next step and acts on it, until a step needs the
/// person. Every step can be resumed after a relaunch from status and the journal; the journal holds
/// the `clientRequestID`, so provisioning is never asked twice.
///
/// A device that never started turn-on asks Central nothing at launch, and a device that already
/// belongs to a Node that isn't hosted (its own server) is never offered Turn on (Rulings).
///
/// Logs carry stage names and problem codes only, never IDs or tokens.
@MainActor
public final class PlainpostSyncModel: ObservableObject {
    public struct Dependencies {
        public var central: @MainActor () -> (any HostedCentralServing)?
        public var centralOrigin: @MainActor () -> URL?
        /// Sign in with Apple with this nonce; the identity token.
        public var appleSignIn: @MainActor (Data) async throws -> String
        /// Passkey sign-in and registration; nil in a build that names no relying party.
        public var passkeys: (any HostedPasskeyAuthorizing)?
        public var linkVerify: @Sendable (CentralDocumentV1) throws -> CentralLinkVerifiedKey
        public var makeLinkClient: @Sendable (URL) throws -> CentralLinkClient
        /// The Node this device is a member of, nil when none.
        public var localNodeID: @MainActor () -> String?
        /// This member device's Node status `hosted`; nil when not a member or the Node isn't
        /// hosted. Throws when the Node's status can't be read.
        public var hostedNodeState: @MainActor () async throws -> NodeSyncHostedState?
        public var journal: any PlainpostSyncJournalStoring
        public var platform: AccountPlatform
        /// `PlainpostSyncAvailability.isTurnOnOffered()`.
        public var turnOnOffered: Bool
        public var sleep: @Sendable (Duration) async throws -> Void
        public var newRequestID: @Sendable () -> UUID
        /// The host's account moves, for the checklist; nil when the host has none.
        public var moves: SyncNodeAccountMoveModel?
        /// The host's Google Calendar consent, on both apps (`PlainpostSyncCalendarResult`).
        public var connectCalendar: PlainpostSyncCalendarConsent?
        /// StoreKit, on iPhone. The Mac has none: it opens the web merchant's address.
        public var purchases: (any HostedPurchasing)?
        /// Opens a merchant's address in the browser (the Mac only).
        public var openURL: @MainActor (URL) -> Void

        public init(
            central: @escaping @MainActor () -> (any HostedCentralServing)?,
            centralOrigin: @escaping @MainActor () -> URL?,
            appleSignIn: @escaping @MainActor (Data) async throws -> String,
            passkeys: (any HostedPasskeyAuthorizing)? = nil,
            linkVerify: @escaping @Sendable (CentralDocumentV1) throws -> CentralLinkVerifiedKey,
            makeLinkClient: @escaping @Sendable (URL) throws -> CentralLinkClient = { try CentralLinkClient(origin: $0) },
            localNodeID: @escaping @MainActor () -> String?,
            hostedNodeState: @escaping @MainActor () async throws -> NodeSyncHostedState?,
            journal: any PlainpostSyncJournalStoring = UserDefaultsPlainpostSyncJournalStore(),
            platform: AccountPlatform,
            turnOnOffered: Bool = PlainpostSyncAvailability.isTurnOnOffered(),
            sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) },
            newRequestID: @escaping @Sendable () -> UUID = UUID.init,
            moves: SyncNodeAccountMoveModel? = nil,
            connectCalendar: PlainpostSyncCalendarConsent? = nil,
            purchases: (any HostedPurchasing)? = nil,
            openURL: @escaping @MainActor (URL) -> Void = { _ in }
        ) {
            self.central = central
            self.centralOrigin = centralOrigin
            self.appleSignIn = appleSignIn
            self.passkeys = passkeys
            self.linkVerify = linkVerify
            self.makeLinkClient = makeLinkClient
            self.localNodeID = localNodeID
            self.hostedNodeState = hostedNodeState
            self.journal = journal
            self.platform = platform
            self.turnOnOffered = turnOnOffered
            self.sleep = sleep
            self.newRequestID = newRequestID
            self.moves = moves
            self.connectCalendar = connectCalendar
            self.purchases = purchases
            self.openURL = openURL
        }
    }

    /// Automatic network retry: 3 more attempts after 1 s, 2 s and 4 s (Rulings).
    static let backoff: [Duration] = [.seconds(1), .seconds(2), .seconds(4)]
    /// A new tenant is polled every second for up to a minute.
    static let tenantPollInterval: Duration = .seconds(1)
    static let tenantPollAttempts = 60
    /// A link needs Sign in with Apple within the last 10 minutes.
    static let recentSignIn: TimeInterval = 600
    /// The longest `Retry-After` the flow waits before trying again by itself.
    static let maximumRetryAfter: TimeInterval = 60

    /// Whatever closes the flow (Done, Not now, a swipe down) goes through `flowClosed()`.
    @Published public private(set) var presentedEntry: PlainpostSyncTurnOnEntry? {
        didSet {
            guard presentedEntry == nil, externalEntry == nil else { return }
            flowClosed()
        }
    }
    @Published public private(set) var step: PlainpostSyncStep = .intro(notice: nil)
    @Published public private(set) var stage: PlainpostSyncStage = .signingIn
    /// The sign-in sheet while the flow waits for the person to sign in (`step == .signIn`).
    @Published public private(set) var signInSheet: HostedSignInModel?
    /// A sign-in Settings presents (`requestSignIn(_:)` outside the flow).
    @Published public private(set) var settingsSignIn: HostedSignInModel?
    /// The address the last email sign-in proved, this launch.
    private var signedInAddress: String?
    /// The flow shown by a host's own sheet (`PlainpostSyncTurnOnFlow(entry:)` presented outside the
    /// hook); while set, a resume never opens the hook's sheet on top of it.
    @Published public private(set) var externalEntry: PlainpostSyncTurnOnEntry?
    /// Member devices: the Node's `eraseScheduledAt` (Rulings: Start over).
    @Published public private(set) var startOverNotice: Date?
    @Published public private(set) var startOverMessage: String?
    /// Member devices: a lapsed account's state, from the Node, dated by Central when it can say.
    @Published public private(set) var lapseNotice: PlainpostSyncLapseNotice?
    /// Billing's part of the status; nil with billing off, and nothing about buying shows.
    @Published public private(set) var billing: HostedBilling?
    /// When a free beta ends, once announced.
    @Published public private(set) var betaEndsAt: Date?
    /// What StoreKit prices (iPhone).
    @Published public private(set) var offers: [HostedOffer] = []
    @Published public private(set) var purchaseMessage: String?
    @Published public private(set) var purchasing = false
    /// iPhone's Manage Subscriptions sheet.
    @Published public var showingManageSubscriptions = false
    private var purchasesStarted = false
    private var purchaseCoordinator: HostedPurchaseCoordinator?
    /// A status read this launch has brought billing, so Settings and a foreground needn't ask again.
    private var billingReadThisLaunch = false
    /// Closed for this launch; a later pause shows it again.
    @Published private var pausedBannerDismissed = false
    /// Opens Settings › Plainpost Sync. Set by the mail session, once the shell can navigate; a
    /// request made before then waits for it.
    var openSettings: (@MainActor () -> Void)? {
        didSet { flushSettingsRequest() }
    }
    private var settingsRequested = false

    public let page: NodeAccountPageModel
    /// The windows whose hook could present this model's sheets; one does (`plainpostSyncTurnOn`).
    let presenters = PlainpostSyncPresenters()
    public let dependencies: Dependencies
    /// The warning address, for this flow's step and Settings' row.
    public private(set) lazy var warningEmail = PlainpostSyncWarningEmailModel(
        central: { [dependencies] in dependencies.central() },
        candidates: { [weak self] in (self?.signedInAddress.map { [$0] } ?? []) + (self?.deviceEmails ?? []) },
        signIn: { [weak self] purpose, account in await self?.requestSignIn(purpose, for: account) ?? .cancelled },
        account: { [weak self] in await self?.signInAccount() }
    )
    /// Settings › Plainpost Sync › Sign-in methods.
    public private(set) lazy var signInMethods = HostedSignInMethodsModel(dependencies: .init(
        central: { [dependencies] in dependencies.central() }, platform: dependencies.platform,
        appleSignIn: dependencies.appleSignIn, passkeys: dependencies.passkeys,
        signIn: { [weak self] purpose, account in await self?.requestSignIn(purpose, for: account) ?? .cancelled },
        account: { [weak self] in await self?.signInAccount() }
    ))
    /// "Connecting your accounts"; nil until the host has a move model (`Dependencies.moves` or `attach`).
    @Published public private(set) var checklist: PlainpostSyncChecklistModel?
    /// The tenant the last status (or poll) named.
    private var tenant: HostedTenant?
    /// This device's Node is hosted (read from its own Node status): Settings › Plainpost Sync shows.
    @Published public private(set) var memberOfHostedNode = false
    /// Sent when this device's hosted membership ends with a finished erase (the app's wording follows it).
    public let hostedMembershipEnded = PassthroughSubject<Void, Never>()
    private var working = false
    private var keeping = false
    /// The search answer that didn't reach the Node, for Try again.
    private var pendingSearchAnswer: Bool?
    /// Settings › Plainpost Sync's model. It belongs to this (app-long) model rather than to the
    /// page, so an erase is followed to its end after the page that started it went away.
    private(set) var settings: PlainpostSyncSettingsModel?
    /// The Node's mail accounts as the Settings page last showed them, for `settings`.
    let settingsAccounts = NodeAccountsBox()
    /// The running erase poll (`followErase()`), and the erase generation it follows.
    private(set) var eraseFollowing: Task<Void, Never>?
    private var eraseFollowingGeneration: Int?

    public init(page: NodeAccountPageModel, dependencies: Dependencies) {
        self.page = page
        self.dependencies = dependencies
        attach(moves: dependencies.moves, connectCalendar: dependencies.connectCalendar)
    }

    /// The host's account moves and its Google Calendar consent, once it has them. The same move model
    /// keeps the checklist (and its rows); another one rebuilds it. Both apps get the Calendar row: the
    /// iPhone does Google's consent in its in-app browser (`IOSCalendarConsentBrowser`).
    public func attach(moves: SyncNodeAccountMoveModel?, connectCalendar: PlainpostSyncCalendarConsent?) {
        let calendar = connectCalendar
        // A move goes to the membership the page shows (#76), on both apps.
        moves?.targetMembershipID = page.selectedMembershipID
        page.onSelectedMembershipChanged = { [weak moves] id in moves?.targetMembershipID = id }
        if let moves, let checklist, checklist.moves === moves {
            checklist.replaceConnectCalendar(calendar)
            return
        }
        checklist = moves.map { PlainpostSyncChecklistModel(moves: $0, connectCalendar: calendar, journal: dependencies.journal) }
        checklist?.onSettled = { [weak self] in self?.accountsSettled() }
    }

    /// Whether the checklist already uses this move model (the host need not attach it again).
    public func hasAttached(_ moves: SyncNodeAccountMoveModel) -> Bool {
        checklist?.moves === moves
    }

    /// For a sheet: closing it by any means goes through `dismiss()`.
    public var presentation: Binding<PlainpostSyncTurnOnEntry?> {
        Binding(get: { [weak self] in self?.presentedEntry }, set: { [weak self] value in
            if value == nil { self?.dismiss() }
        })
    }

    // MARK: Presentation

    /// Rulings (Start over): a tenant still `provisioning` or `ready`, and this device has no membership
    /// and no genesis of its own waiting to finish.
    public var startOverAvailable: Bool {
        guard let tenant, tenant.eraseScheduledAt == nil, tenant.state == .provisioning || tenant.state == .ready else { return false }
        return !hasMembership && page.state?.setUpPending != true
    }

    /// Opens the flow in the hook's sheet (`plainpostSyncTurnOn(_:)`): the preferred way for any
    /// entry point, the redesign's "Needs Plainpost Sync" sheet included (`present(.needsSyncSheet(f))`),
    /// so there is only ever one flow sheet. Turn on is offered only in beta builds and never to a
    /// device in a Node that isn't hosted; Settings opens it on a hosted Node in any build.
    public func present(_ entry: PlainpostSyncTurnOnEntry) {
        guard allows(entry) else { return }
        presentedEntry = entry
        startStep()
    }

    /// Settings › Plainpost Sync › Finish connecting accounts: the flow opens at the checklist,
    /// read again, with its stage.
    public func presentChecklist() {
        guard checklist != nil else { return }
        present(.settings)
        if presentedEntry == .settings { show(accountsStep()) }
    }

    /// The flow shown by a host's own sheet instead of the hook's: the same gate and first step as
    /// `present(_:)`, without opening the hook's sheet. False when the entry isn't offered here; the
    /// host's sheet then closes.
    func beginExternal(_ entry: PlainpostSyncTurnOnEntry) -> Bool {
        guard allows(entry) else { return false }
        externalEntry = entry
        startStep()
        return true
    }

    /// The host's own sheet went away: closed as the hook's sheet is.
    func endExternal() {
        externalEntry = nil
        if presentedEntry == nil { flowClosed() }
    }

    /// Closing Ready ends the turn-on, so the next launch asks Central nothing. Closing it before
    /// Ready (Not now, a swipe down) keeps where it stands, for the next time the person opens it,
    /// but a launch or a foreground never opens it again by itself.
    private func flowClosed() {
        // A sign-in the person walked away from ends; the flow stops at the explainer.
        signInSheet?.cancel()
        var journal = dependencies.journal.load()
        if step == .ready {
            journal.started = false
            journal.dismissed = false
        } else if journal.started, !journal.dismissed {
            journal.dismissed = true
        } else {
            return
        }
        dependencies.journal.save(journal)
    }

    func allows(_ entry: PlainpostSyncTurnOnEntry) -> Bool {
        if entry == .settings, memberOfHostedNode { return true }
        return dependencies.turnOnOffered && !inAnotherNode
    }

    /// Every entry starts at the explainer, unless a turn-on is already underway: then it shows the
    /// step it stopped at. The person opened it, so it is no longer dismissed.
    private func startStep() {
        var journal = dependencies.journal.load()
        if journal.dismissed {
            journal.dismissed = false
            dependencies.journal.save(journal)
        }
        if !journal.started, !working { step = .intro(notice: nil) }
    }

    /// Closes the flow. Closing Ready ends the turn-on (`presentedEntry`'s `didSet`).
    public func dismiss() {
        presentedEntry = nil
    }

    /// Second device: Join with a Code.
    public func joinWithCode() {
        page.presentJoin()
    }

    /// Second device that has none of the others: its printed key. The origin comes from status.
    public func useRecoveryKey() {
        page.useRecoveryKey.hostedOrigin = { [weak self] in
            guard let self, let central = self.dependencies.central() else { return nil }
            let status = try await central.status()
            guard let tenant = status.tenant, let origin = tenant.origin else { return nil }
            return (origin, tenant.nodeID)
        }
        page.isUseRecoveryKeyPresented = true
    }

    /// A key brought this device back. Its account's answers stand, so only the fresh key's offer
    /// and the accounts come again.
    public func recoveredDevice() async {
        var journal = dependencies.journal.load()
        journal.searchAnswered = true
        journal.warningEmailAsked = true
        journal.recoveryKeyAsked = false
        journal.accountsOffered = false
        journal.started = true
        dependencies.journal.save(journal)
        await page.refresh()
        await advance()
    }

    // MARK: Actions

    /// The intro's Turn on.
    public func turnOn() async {
        guard !working else { return }
        working = true
        defer { working = false }
        // The gate (Rulings): a device in a Node that isn't hosted starts nothing.
        if dependencies.localNodeID() != nil || page.state?.joinPending == true {
            do {
                memberOfHostedNode = try await dependencies.hostedNodeState() != nil
            } catch {
                // The Node can't say whether it is hosted: say so, and Turn on asks again.
                if NodeAccountPageModel.isCancellation(error) { return }
                plainpostSyncLogger.error("hosted_turn_on_node_status_unreadable")
                show(.intro(notice: PlainpostSyncCopy.unreachable))
                return
            }
            guard memberOfHostedNode, page.state?.joinPending != true else {
                plainpostSyncLogger.info("hosted_turn_on_refused reason=other_node")
                return
            }
        }
        var journal = dependencies.journal.load()
        journal.started = true
        journal.dismissed = false
        dependencies.journal.save(journal)
        await perform(retry: .status) { [self] central in
            if await !central.hasSession() { try await signIn(central) }
            try await route(central, interactive: true)
        }
    }

    public func submitInvite(_ code: String) async {
        guard !working else { return }
        working = true
        defer { working = false }
        await perform(retry: .status) { [self] central in
            show(.working(.signingIn))
            let status: HostedStatus
            do {
                status = try await call(central, retry: .status) { try await central.redeemInvite(code) }
            } catch HostedCentralError.refused(let code) where code == .inviteInvalid || code == .inviteRequired {
                plainpostSyncLogger.info("hosted_invite_refused code=\(code.rawValue, privacy: .public)")
                throw Stop.show(.invite(message: PlainpostSyncCopy.inviteInvalid))
            }
            try await route(central, interactive: true, status: status)
        }
    }

    /// Continue on "Finish setting up": the link, from the person's tap.
    public func continueSetUp() async {
        guard !working, step == .finishSetUp else { return }
        working = true
        defer { working = false }
        await perform(retry: .link) { [self] central in try await route(central, interactive: true) }
    }

    /// Try Again on a failure.
    public func retry() async {
        guard !working, case .failed(_, let kind) = step else { return }
        working = true
        defer { working = false }
        await perform(retry: kind) { [self] central in
            switch kind {
            case .signIn:
                try await signIn(central)
            case .provision:
                // The same request again: Sync Control answers it with the same tenant.
                let tenant = try await provision(central, newRequest: false)
                return try await route(central, interactive: true, tenant: tenant)
            case .search:
                if let answer = pendingSearchAnswer { return try await sendSearchAnswer(answer) }
            case .genesis, .link, .status:
                break
            }
            try await route(central, interactive: true)
        }
    }

    /// Reads status and acts on it until a step needs the person.
    func advance() async {
        guard !working else { return }
        working = true
        defer { working = false }
        await perform(retry: .status) { [self] central in try await route(central, interactive: true) }
    }

    /// At launch and on foreground. A member device reads its own Node's schedule (no Central
    /// request); nothing else happens unless this device started turning on (and the person didn't
    /// close it) or an erase. An erase is followed to its end in the background (`followErase()`):
    /// it never opens the flow, and "Finishing up" belongs to Settings. A resume never asks for
    /// Sign in with Apple, links nothing and never creates a tenant: those wait for a tap.
    public func resumeIfNeeded() async {
        if dependencies.localNodeID() != nil {
            // A Node whose status can't be read now keeps what was last read.
            do {
                let hosted = try await dependencies.hostedNodeState()
                memberOfHostedNode = hosted != nil
                // The Node's own read failed: as for a status that can't be read.
                if hosted?.isUnknown != true {
                    startOverNotice = hosted?.eraseScheduledAt
                    await applyLapse(hosted)
                }
            } catch {
                plainpostSyncLogger.info("hosted_node_status_unreadable")
            }
        } else {
            memberOfHostedNode = false
            startOverNotice = nil
            lapseNotice = nil
        }
        let journal = dependencies.journal.load()
        if journal.erasingTenantID != nil {
            followErase()
            return
        }
        guard journal.started, !journal.dismissed, !working else { return }
        working = true
        defer { working = false }
        await perform(retry: .status) { [self] central in
            // At launch no Apple prompt appears by itself: without a session the intro asks.
            guard await central.hasSession() else { throw Stop.show(.intro(notice: nil)) }
            try await route(central, interactive: false)
        }
        // An erase Central reported is followed from Settings, never in the flow.
        if step == .erasing { return }
        // The flow comes back where it stopped; never in a build that doesn't offer Turn on, nor on
        // a device in another Node.
        if presentedEntry == nil, externalEntry == nil, step != .ready, dependencies.turnOnOffered, !inAnotherNode { presentedEntry = .onboarding }
    }

    // MARK: Erase

    /// Settings › Plainpost Sync's model: the one this model keeps (one per sync model).
    func settingsModel() -> PlainpostSyncSettingsModel {
        if let settings { return settings }
        let accounts = settingsAccounts
        return PlainpostSyncSettingsModel(sync: self, accountsNeedingSignIn: { accounts.value.map(\.providerIdentity) }, nodeMailAccounts: { accounts.value })
    }

    /// Called by every settings model as it is made: the newest one is the one kept.
    func adopt(_ settings: PlainpostSyncSettingsModel) {
        self.settings = settings
    }

    /// While the journal holds an erase: reads it every 5 s until it is done (the confirmation
    /// shows in Settings, and stays there until it is closed), ends or can't be read; at launch, on
    /// foreground and after Erase, whether Settings shows or not. One poll at a time.
    /// A poll of an earlier erase generation (its read may still be in flight) never holds back
    /// one of a newer erase: that one starts at once, and the stale one acts on nothing.
    func followErase() {
        guard dependencies.journal.load().erasingTenantID != nil else { return }
        let settings = settingsModel()
        let generation = settings.eraseGeneration
        if eraseFollowing != nil, eraseFollowingGeneration == generation { return }
        eraseFollowingGeneration = generation
        eraseFollowing = Task { [weak self] in
            await settings.refreshErase()
            guard let self, self.eraseFollowingGeneration == generation else { return }
            self.eraseFollowing = nil
            self.eraseFollowingGeneration = nil
        }
    }

    // MARK: Search and accounts

    /// The search question (spec §7.3). It sets the tenant default only (`accounts: []`); per-account
    /// overrides live in Settings (Rulings).
    public func answerSearch(insideMessages: Bool) async {
        guard !working, step == .search else { return }
        working = true
        defer { working = false }
        await perform(retry: .search) { [self] _ in try await sendSearchAnswer(insideMessages) }
    }

    /// Skips the question: it counts as answered and the default stays off.
    public func skipSearch() {
        guard !working else { return }
        switch step {
        case .search, .failed(_, .search): break
        default: return
        }
        pendingSearchAnswer = nil
        var journal = dependencies.journal.load()
        journal.searchAnswered = true
        dependencies.journal.save(journal)
        show(stepAfterSearch())
    }

    /// The warning email's "Not now". Turn-on goes on: it never depends on a mail vendor.
    public func skipWarningEmail() {
        guard !working, step == .warningEmail else { return }
        warningEmailDone()
    }

    /// The warning email's code; a right one moves on.
    public func verifyWarningEmail() async {
        guard step == .warningEmail else { return }
        if await warningEmail.verify() { warningEmailDone() }
    }

    private func warningEmailDone() {
        var journal = dependencies.journal.load()
        journal.warningEmailAsked = true
        dependencies.journal.save(journal)
        show(stepAfterWarningEmail())
    }

    /// A recovery key's offer, once, unless this account already has one.
    private func stepAfterWarningEmail() -> PlainpostSyncStep {
        guard !dependencies.journal.load().recoveryKeyAsked, page.state?.hasRecoveryKey != true else { return accountsStep() }
        return .recoveryKey
    }

    /// The recovery key's "Not now", or its page closed. Turn-on goes on.
    public func recoveryKeyStepDone() {
        guard step == .recoveryKey else { return }
        var journal = dependencies.journal.load()
        journal.recoveryKeyAsked = true
        dependencies.journal.save(journal)
        show(accountsStep())
    }

    /// The accounts on this device and on its Node, for the warning email's prefill.
    private var deviceEmails: [String] {
        (checklist?.rows.map(\.email) ?? []) + settingsAccounts.value.map(\.providerIdentity)
    }

    /// The warning email when Central can send it and it hasn't been asked; else the accounts.
    private func stepAfterSearch() -> PlainpostSyncStep {
        guard !dependencies.journal.load().warningEmailAsked, warningEmail.needsAsking else { return stepAfterWarningEmail() }
        checklist?.reload()
        return .warningEmail
    }

    /// The checklist's Continue. The flow also moves on by itself when an action settles the last
    /// ticked row. Ready needs every ticked row settled (connected, switching over or left on this
    /// device); rows left unfinished stay listed for Settings' "Finish connecting accounts".
    public func finishAccounts() {
        accountsSettled()
    }

    private func sendSearchAnswer(_ insideMessages: Bool) async throws {
        pendingSearchAnswer = insideMessages
        let reply: PlainpostNodeTrustReply?
        do {
            reply = try await page.dependencies.performer.performNodeTrustCommand(.updateSearchSettings(PlainpostNodeSearchSettingsUpdate(bodyIndex: insideMessages, overrides: [])))
        } catch {
            if NodeAccountPageModel.isCancellation(error) { throw error }
            reply = nil
        }
        guard let reply, reply.failure == nil else {
            plainpostSyncLogger.error("hosted_search_answer_failed code=\(reply?.failure?.rawValue ?? "none", privacy: .public)")
            throw Stop.show(.failed(message: PlainpostSyncCopy.unreachable, retry: .search))
        }
        pendingSearchAnswer = nil
        var journal = dependencies.journal.load()
        journal.searchAnswered = true
        dependencies.journal.save(journal)
        show(stepAfterSearch())
    }

    /// The checklist, or Ready when there is nothing to offer (no account to move and no Calendar row).
    private func accountsStep() -> PlainpostSyncStep {
        stage = .connecting
        checklist?.reload()
        guard let checklist, !checklist.rows.isEmpty || checklist.calendar != nil else {
            markAccountsOffered()
            return .ready
        }
        return .accounts
    }

    private func accountsSettled() {
        guard step == .accounts, checklist?.isSettled ?? true else { return }
        markAccountsOffered()
        show(.ready)
    }

    /// `journal.started` stays until Ready is dismissed.
    private func markAccountsOffered() {
        var journal = dependencies.journal.load()
        journal.accountsOffered = true
        dependencies.journal.save(journal)
    }

    // MARK: Start over

    /// After the confirmation. A `provisioning` tenant is erased now and turned on again; a `ready`
    /// one is scheduled for erase in 7 days after a fresh Sign in with Apple.
    public func startOver() async {
        guard !working, startOverAvailable, let tenant else { return }
        working = true
        defer { working = false }
        startOverMessage = nil
        let previous = step
        guard let central = dependencies.central() else {
            startOverMessage = PlainpostSyncCopy.startOverFailed
            return
        }
        do {
            switch tenant.state {
            case .provisioning:
                plainpostSyncLogger.info("hosted_start_over kind=erase_now")
                var erased = try await call(central, retry: .status) { try await central.eraseTenant(id: tenant.id, eraseAuthorization: nil, deletionOrder: nil) }
                var polls = 0
                while erased.state == .erasing, polls < Self.tenantPollAttempts {
                    try await dependencies.sleep(Self.tenantPollInterval)
                    erased = try await call(central, retry: .status) { try await central.tenant(id: tenant.id) }
                    polls += 1
                }
                guard erased.state == .erased else { throw HostedCentralError.untrusted }
                self.tenant = erased
                // Turned on again from the start, with a new request.
                var journal = dependencies.journal.load()
                journal.clientRequestID = nil
                journal.started = true
                dependencies.journal.save(journal)
            default:
                plainpostSyncLogger.info("hosted_start_over kind=scheduled")
                // Always a fresh strong sign-in (Apple or a passkey), as for an erase.
                try await signIn(central, purpose: .stepUp)
                let scheduled = try await call(central, retry: .status) { try await central.startOver(tenantID: tenant.id) }
                guard let erasesAt = scheduled.eraseScheduledAt else { throw HostedCentralError.untrusted }
                self.tenant = scheduled
                show(.startOverScheduled(erasesAt))
                return
            }
        } catch Stop.show(.intro) {
            // Sign-in cancelled: nothing changed.
            show(previous)
            return
        } catch {
            plainpostSyncLogger.error("hosted_start_over_failed code=\(Self.code(error), privacy: .public)")
            show(previous)
            startOverMessage = PlainpostSyncCopy.startOverFailed
            return
        }
        await perform(retry: .status) { [self] central in try await route(central, interactive: true) }
    }

    /// The banner's words; nil when it doesn't show.
    var pausedBanner: PlainpostSyncPausedBannerContent? {
        pausedBannerDismissed ? nil : PlainpostSyncPausedBannerContent(notice: lapseNotice, renew: renewAction)
    }

    func dismissPausedBanner() {
        pausedBannerDismissed = true
    }

    /// A refusal said "paused": the banner returns, read afresh, so its actions are there.
    func refusedWhilePaused() async {
        pausedBannerDismissed = false
        await resumeIfNeeded()
    }

    /// The banner's Erase: Settings › Plainpost Sync, where it is confirmed and carried out.
    func eraseFromBanner() {
        settingsModel().confirmErase()
        requestSettings()
    }

    func requestSettings() {
        settingsRequested = true
        flushSettingsRequest()
    }

    private func flushSettingsRequest() {
        guard settingsRequested, let openSettings else { return }
        settingsRequested = false
        openSettings()
    }

    /// Reads what the Node says of a lapse. With a session, Central adds the date a Node hasn't
    /// got and the renewal address; it is never asked otherwise, and no sign-in is asked for.
    func applyLapse(_ hosted: NodeSyncHostedState?) async {
        var notice = hosted.flatMap(PlainpostSyncLapseNotice.init(hosted:))
        // A pause closed for this launch says nothing about a suspension.
        if notice == .suspended, lapseNotice != .suspended { pausedBannerDismissed = false }
        lapseNotice = notice
        guard notice != nil else {
            pausedBannerDismissed = false
            return
        }
        // Central has no date or renewal to add to a suspension.
        guard notice != .suspended else {
            billing = nil
            return
        }
        guard let central = dependencies.central(), await central.hasSession(), let status = try? await central.status() else { return }
        applyBilling(status)
        if case .paused(nil) = notice { notice = .paused(erasesAt: status.erasesAt) }
        lapseNotice = notice
    }

    /// A member device keeps its data: the Node cancels the schedule (no Apple sign-in, no Central).
    public func keepMyData() async {
        guard !keeping else { return }
        keeping = true
        defer { keeping = false }
        startOverMessage = nil
        let reply = try? await page.dependencies.performer.performNodeTrustCommand(.cancelEraseSchedule)
        guard let reply, reply.failure == nil, case .eraseScheduleCancelled = reply.outcome else {
            plainpostSyncLogger.error("hosted_keep_data_failed code=\(reply?.failure?.rawValue ?? "none", privacy: .public)")
            startOverMessage = PlainpostSyncCopy.keepFailed
            return
        }
        startOverNotice = nil
        startOverMessage = PlainpostSyncCopy.startOverCancelled
    }

    // MARK: The loop

    /// Ends the loop on a step.
    private enum Stop: Error { case show(PlainpostSyncStep) }

    private var hasMembership: Bool {
        dependencies.localNodeID() != nil || page.state?.membership == .member
    }

    /// In a Node that isn't (known to be) hosted. The founding device (it started this turn-on and
    /// holds its request) is on the hosted Node even before a status read confirms it.
    private var inAnotherNode: Bool {
        let journal = dependencies.journal.load()
        let founder = journal.started && journal.clientRequestID != nil
        return (dependencies.localNodeID() != nil && !memberOfHostedNode && !founder) || page.state?.joinPending == true
    }

    private func show(_ next: PlainpostSyncStep) {
        step = next
        if case .working(let value) = next { stage = value }
        if next == .ready { stage = .ready }
    }

    /// Runs `body` and turns how it ended into a step.
    private func perform(retry: PlainpostSyncRetry, _ body: (any HostedCentralServing) async throws -> Void) async {
        guard let central = dependencies.central() else {
            show(.failed(message: PlainpostSyncCopy.unreachable, retry: retry))
            return
        }
        do {
            try await body(central)
        } catch Stop.show(let next) {
            show(next)
        } catch where NodeAccountPageModel.isCancellation(error) {
            // The task was cancelled (the flow closed): no error, but never a spinner left behind;
            // reopened, the flow offers Try again, which reads status.
            plainpostSyncLogger.info("hosted_turn_on_cancelled")
            show(.failed(message: PlainpostSyncCopy.unreachable, retry: .status))
        } catch {
            plainpostSyncLogger.error("hosted_turn_on_failed code=\(Self.code(error), privacy: .public)")
            show(.failed(message: Self.message(for: error), retry: retry))
        }
    }

    // MARK: Buying (P3-6)

    /// What this person's Renew or Update payment does.
    /// Settings' Manage rows beside what was bought.
    var manageActions: [PlainpostSyncBillingAction] {
        PlainpostSyncBillingAction.manageActions(platform: dependencies.platform, billing: billing)
    }

    var renewAction: PlainpostSyncBillingAction {
        PlainpostSyncBillingAction.action(platform: dependencies.platform, billing: billing, pausesAt: { if case .grace(let date) = lapseNotice { return date } else { return nil } }())
    }

    /// A beta's end, once announced; nil with nothing to say.
    var betaEndingBanner: PlainpostSyncBetaBannerContent? {
        pausedBannerDismissed || lapseNotice != nil ? nil : PlainpostSyncBetaBannerContent(endsAt: betaEndsAt, billing: billing)
    }

    /// From what Central says. Asks Apple nothing unless billing offers something. Any status read
    /// this launch counts as the launch's, and whether it carried billing is kept for the next
    /// launch's (review N5).
    func applyBilling(_ status: HostedStatus) {
        billing = status.billing
        billingReadThisLaunch = true
        var journal = dependencies.journal.load()
        if journal.billingKnown != (status.billing != nil) {
            journal.billingKnown = status.billing != nil
            dependencies.journal.save(journal)
        }
        betaEndsAt = status.betaEndsAt
        let addOn = PlainpostSyncBillingAction.addOnProduct(platform: dependencies.platform, billing: status.billing)
        if let addOn {
            page.buyPushAddOn = { [weak self] in
                guard let self else { return }
                await self.buy(product: addOn)
                // Its words go beside its Turn On, as the subscribe step isn't on screen.
                if let message = self.purchaseMessage { self.page.notificationsMessage = message }
            }
        } else {
            page.buyPushAddOn = nil
        }
        if status.billing?.offered == true { startPurchases() }
    }

    /// Once a launch, on a member device with a session, so a beta's end reaches its banner. It
    /// asks for nothing the person hasn't already signed in for, and with billing off the answer
    /// has nothing to show.
    func refreshBillingIfSignedIn() async {
        guard memberOfHostedNode, let central = dependencies.central(), await central.hasSession(), let status = try? await central.status() else { return }
        applyBilling(status)
    }

    /// The launch's read, from the presenter's launch task, so a beta's end reaches its banner with
    /// no banner yet showing to ask for it (apps review M3). Once, if it got an answer, and only
    /// once Central's last status carried billing: with billing off a launch asks nothing more
    /// than before (review N5). Settings' first read learns of billing turned on.
    public func readBillingAtLaunch() async {
        guard !billingReadThisLaunch, dependencies.journal.load().billingKnown else { return }
        await refreshBillingIfSignedIn()
    }

    /// Settings' read: again only with billing on, so with billing off a Settings open asks Central
    /// nothing more than before (apps review M10).
    func refreshBillingInSettings() async {
        guard billing != nil || !billingReadThisLaunch else { return }
        await refreshBillingIfSignedIn()
    }

    /// The model's one purchase coordinator, made on first use. One, so its in-flight guard holds across every path
    /// that posts a transaction: the launch's look at unfinished ones and the store's updates hand over the same one,
    /// and with a coordinator each it went to Central twice and the screen moved on twice (issue #13).
    private func coordinator() -> HostedPurchaseCoordinator? {
        if let purchaseCoordinator { return purchaseCoordinator }
        guard let store = dependencies.purchases, let central = dependencies.central() else { return nil }
        let made = HostedPurchaseCoordinator(store: store, central: central)
        purchaseCoordinator = made
        return made
    }

    /// What a launch owes: anything paid while Central was down, and what the store sends from
    /// now on. Only once billing is on offer, so a beta build never touches StoreKit.
    private func startPurchases() {
        guard !purchasesStarted, let coordinator = coordinator() else { return }
        purchasesStarted = true
        resumeUnfinishedPurchases()
        Task { [weak self] in
            await coordinator.listen { [weak self] status in
                await MainActor.run { self?.purchaseArrived(status) }
            }
            _ = self
        }
    }

    /// What was paid and never taken, from a launch. Internal, so a test can stand in for one.
    func resumeUnfinishedPurchases() {
        guard let coordinator = coordinator() else { return }
        Task { [weak self] in
            for outcome in await coordinator.resumeUnfinished() {
                if case .done(let status) = outcome { await MainActor.run { self?.purchaseArrived(status) } }
            }
        }
    }

    /// A purchase that finished outside a tap: Ask to Buy approved, or one interrupted and
    /// completed later. A subscribe step waiting on it moves on from its earlier tap (apps review I5).
    private func purchaseArrived(_ status: HostedStatus) {
        applyBilling(status)
        guard step == .subscribe else { return }
        Task { [weak self] in await self?.continueAfterPurchase(status) }
    }

    /// iPhone buys only at a price StoreKit has given; the Mac's checkout shows its own (apps M7).
    func canBuy(_ product: String) -> Bool {
        dependencies.purchases == nil || offers.contains { $0.product == product }
    }

    var platform: AccountPlatform { dependencies.platform }

    func loadOffers() async {
        guard let coordinator = coordinator(), let offered = try? await coordinator.offers(billing: billing) else { return }
        offers = offered
    }

    /// A plan's button. iPhone buys through the App Store, and only there; the Mac opens the web
    /// merchant's address, asked for now, as it lasts minutes.
    public func buy(product: String) async {
        guard !purchasing, let billing else { return }
        guard canBuy(product) else {
            purchaseMessage = PlainpostSyncCopy.pricesUnavailable
            return
        }
        purchasing = true
        defer { purchasing = false }
        purchaseMessage = nil
        if let coordinator = coordinator() {
            handle(await coordinator.buy(product: product, billing: billing))
            return
        }
        #if os(macOS)
        await openWeb { try await $0.webCheckout(product: product) }
        #endif
    }

    public func restorePurchases() async {
        guard !purchasing, let coordinator = coordinator() else { return }
        purchasing = true
        defer { purchasing = false }
        purchaseMessage = nil
        handle(await coordinator.restore())
    }

    private func handle(_ outcome: HostedPurchaseOutcome) {
        switch outcome {
        case .done(let status):
            applyBilling(status)
            // Nobody taps twice: from the earlier Turn on, the status moves on by itself.
            Task { [weak self] in await self?.continueAfterPurchase(status) }
        case .waitingForApproval: purchaseMessage = PlainpostSyncCopy.purchaseWaiting
        case .elsewhere: purchaseMessage = PlainpostSyncCopy.purchaseElsewhere
        case .nothingToRestore: purchaseMessage = PlainpostSyncCopy.nothingToRestore
        case .notRecorded: purchaseMessage = PlainpostSyncCopy.paymentNotRecorded
        case .failed: purchaseMessage = PlainpostSyncCopy.purchaseFailed
        case .cancelled: break
        }
    }

    func continueAfterPurchase(_ status: HostedStatus) async {
        guard presentedEntry != nil || externalEntry != nil else { return }
        await perform(retry: .status) { [self] central in
            try await route(central, interactive: true, status: status)
        }
    }

    /// What Renew, Update payment or Manage does here.
    public func perform(_ action: PlainpostSyncBillingAction) async {
        purchaseMessage = nil
        switch action {
        case .manageSubscriptions:
            showingManageSubscriptions = true
        case .purchase, .checkout:
            await loadOffers()
            if presentedEntry == nil, externalEntry == nil { present(.settings) }
            show(.subscribe)
        case .portal:
            #if os(macOS)
            await openWeb { try await $0.webPortal() }
            #endif
        case .text, .none:
            break
        }
    }

    #if os(macOS)
    /// The billing portal needs a strong session (§5): a standard one steps up once and asks again, and an ended
    /// one signs in again once (review S4), both on the account it started on (review B1).
    private func openWeb(_ address: @Sendable (any HostedCentralServing) async throws -> URL) async {
        guard let central = dependencies.central() else { return }
        let account = await signInAccount()
        do {
            dependencies.openURL(try await HostedSignInGate.run(account: account, signIn: { [weak self] purpose, account in
                await self?.requestSignIn(purpose, for: account) ?? .cancelled
            }) { try await address(central) })
        } catch {
            purchaseMessage = Self.portalMessage(error)
        }
    }

    /// What the portal's failure says: the account question, signing in again, or the generic words.
    static func portalMessage(_ error: Error) -> String {
        if let notice = HostedSignInGate.notice(for: error) { return notice }
        switch error {
        case HostedCentralError.signInRequired, HostedCentralError.refused(.unauthenticated): return HostedSignInCopy.signInAgain
        case HostedCentralError.refused(.recentSignInRequired): return HostedSignInCopy.stepUp
        default: return PlainpostSyncCopy.purchaseFailed
        }
    }
    #endif

    /// Reads status (unless given) and follows the router until a step needs the person.
    private func route(_ central: any HostedCentralServing, interactive: Bool, status given: HostedStatus? = nil, tenant polled: HostedTenant? = nil) async throws {
        var status: HostedStatus
        if let given {
            status = given
        } else {
            status = try await call(central, retry: .status, interactive: interactive) { try await central.status() }
        }
        if let polled { status = Self.status(status, tenant: polled) }
        // The subscribe step was the person's tap: a foreground, a payment sheet or the browser's
        // return reads status again without undoing it, and a purchase since moves on from it
        // (apps review I5).
        let tapped = interactive || step == .subscribe
        var linkedNow: Bool?
        for _ in 0 ..< 16 {
            tenant = status.tenant
            warningEmail.apply(status.email)
            await page.refresh()
            let localNodeID = dependencies.localNodeID()
            // This device's Node is the tenant's: a hosted Node (genesis may have just finished).
            if let localNodeID, localNodeID == status.tenant?.nodeID { memberOfHostedNode = true }
            let linked = try await linkedState(localNodeID: localNodeID, tenant: status.tenant, known: linkedNow)
            let journal = dependencies.journal.load()
            let next = PlainpostSyncRouter.next(status: status, localNodeID: localNodeID, genesisPending: page.state?.setUpPending == true, linked: linked, journal: journal, turnOnTapped: tapped)
            plainpostSyncLogger.info("hosted_route \(Self.name(next), privacy: .public)")
            switch next {
            case .signIn:
                try await signIn(central)
            case .invite:
                throw Stop.show(.invite(message: nil))
            case .turnOn:
                applyBilling(status)
                throw Stop.show(.intro(notice: PlainpostSyncCopy.recoveredAfterErase(status)))
            case .subscribe:
                applyBilling(status)
                if offers.isEmpty || interactive { await loadOffers() }
                throw Stop.show(.subscribe)
            case .provision(let newRequest):
                show(.working(.settingUp))
                let created = try await provision(central, newRequest: newRequest)
                status = Self.status(status, tenant: created)
                continue
            case .waitForTenant(let id):
                show(.working(.settingUp))
                status = Self.status(status, tenant: try await waitForTenant(central, id: id, localNodeID: localNodeID, interactive: interactive))
                continue
            case .genesis(let profile):
                show(.working(.settingUp))
                try await genesis(profile)
            case .resumeGenesis:
                show(.working(.settingUp))
                // Always sends `resumeSetUp`, even after a failed attempt in this process.
                await page.resumeSetUp()
                if page.state?.setUpPending == true || Self.isFailed(page.setUp) {
                    throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .genesis))
                }
            case .link:
                // The link may need Sign in with Apple: at a launch the step waits for Continue.
                guard interactive else { throw Stop.show(.finishSetUp) }
                show(.working(.settingUp))
                try await link(central)
                linkedNow = true
                continue
            case .search:
                throw Stop.show(.search)
            case .warningEmail:
                checklist?.reload()
                throw Stop.show(.warningEmail)
            case .recoveryKey:
                if page.state?.hasRecoveryKey == true {
                    var asked = journal
                    asked.recoveryKeyAsked = true
                    dependencies.journal.save(asked)
                    continue
                }
                throw Stop.show(.recoveryKey)
            case .accounts:
                throw Stop.show(accountsStep())
            case .ready:
                // Shown to the person, Ready ends the turn-on when it is dismissed; at launch, now.
                if !interactive {
                    var done = journal
                    done.started = false
                    dependencies.journal.save(done)
                }
                throw Stop.show(.ready)
            case .secondDevice:
                throw Stop.show(.secondDevice)
            case .startOverScheduled(let erasesAt):
                throw Stop.show(.startOverScheduled(erasesAt))
            case .failed(let retryable):
                throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: retryable ? .provision : .status))
            case .suspended:
                throw Stop.show(.failed(message: PlainpostSyncCopy.accountSuspended, retry: .status))
            case .paused(let erasesAt):
                applyBilling(status)
                await loadOffers()
                throw Stop.show(.paused(erasesAt: erasesAt))
            case .erasing(let id):
                var erasing = journal
                if id != nil, erasing.erasingTenantID != id {
                    // Only this device's Node, when it is the erased tenant's, is ever left for it.
                    erasing.erasingNodeID = localNodeID != nil && localNodeID == status.tenant?.nodeID ? localNodeID : nil
                }
                erasing.erasingTenantID = id ?? journal.erasingTenantID
                erasing.endTurnOnForErase()
                dependencies.journal.save(erasing)
                followErase()
                throw Stop.show(.erasing)
            }
            // Something changed on this device or at Central: read status again.
            status = try await call(central, retry: .status, interactive: interactive) { try await central.status() }
        }
        throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .status))
    }

    /// Whether the Node holds a Central link: asked of this device's Node only once it is a member
    /// of the tenant's ready Node (nil before). A member whose Node can't say stops here with Try
    /// again, so the flow never passes the link step, nor ends, on a guess.
    private func linkedState(localNodeID: String?, tenant: HostedTenant?, known: Bool?) async throws -> Bool? {
        if let known { return known }
        guard let localNodeID, localNodeID == tenant?.nodeID, tenant?.state == .ready else { return nil }
        let reply: PlainpostNodeTrustReply?
        do {
            reply = try await page.dependencies.performer.performNodeTrustCommand(.notificationsState)
        } catch {
            if NodeAccountPageModel.isCancellation(error) { throw error }
            reply = nil
        }
        guard let reply, reply.failure == nil, case .notifications(let value) = reply.outcome, value.available
        else {
            plainpostSyncLogger.error("hosted_link_state_unknown")
            throw Stop.show(.failed(message: PlainpostSyncCopy.unreachable, retry: .link))
        }
        return value.state == .on
    }

    // MARK: Steps

    /// `POST /v1/hosted/tenants` with the journal's request ID, saved before the call. An erase
    /// still in the journal is settled first, so its poll never acts on the new tenant. A new
    /// request is a new tenant: its search and accounts steps come again.
    private func provision(_ central: any HostedCentralServing, newRequest: Bool) async throws -> HostedTenant {
        if dependencies.journal.load().erasingTenantID != nil {
            switch await settingsModel().settleBeforeTurnOn() {
            case .settled: break
            case .underway: throw Stop.show(.erasing)
            case .unknown: throw Stop.show(.failed(message: PlainpostSyncCopy.unreachable, retry: .status))
            }
        }
        var journal = dependencies.journal.load()
        if newRequest || journal.clientRequestID == nil {
            journal.resetForNewRequest(id: dependencies.newRequestID())
        }
        journal.started = true
        dependencies.journal.save(journal)
        guard let requestID = journal.clientRequestID else { throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .provision)) }
        do {
            return try await call(central, retry: .provision) { try await central.createTenant(clientRequestID: requestID) }
        } catch HostedCentralError.refused(let code) where code == .inviteRequired {
            throw Stop.show(.invite(message: nil))
        } catch HostedCentralError.refused(let code) where code == .subscriptionRequired {
            guard billing?.offered == true else { throw Stop.show(.intro(notice: nil)) }
            await loadOffers()
            throw Stop.show(.subscribe)
        } catch HostedCentralError.refused(let code) where code != .accountSuspended {
            plainpostSyncLogger.error("hosted_provision_refused code=\(code.rawValue, privacy: .public)")
            throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .provision))
        }
    }

    /// Polls the tenant every second (up to a minute) until it has moved on.
    private func waitForTenant(_ central: any HostedCentralServing, id: String, localNodeID: String?, interactive: Bool) async throws -> HostedTenant {
        for _ in 0 ..< Self.tenantPollAttempts {
            try await dependencies.sleep(Self.tenantPollInterval)
            let polled = try await call(central, retry: .status, interactive: interactive) { try await central.tenant(id: id) }
            let founder = localNodeID != nil && localNodeID == polled.nodeID
            if polled.state != .provisioning || (polled.bootstrap != nil && !founder) { return polled }
        }
        plainpostSyncLogger.error("hosted_tenant_wait_timed_out")
        throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .status))
    }

    /// Genesis through the Node-account page: the Server Setup slot, then Set Up.
    private func genesis(_ profile: SyncNodeBootstrapProfile) async throws {
        do {
            try page.dependencies.profileStore.importProfile(profile)
        } catch {
            plainpostSyncLogger.error("hosted_genesis_import_failed")
            throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .genesis))
        }
        // Plainpost Sync: always. No server, ours included, may add a device to this account.
        await page.setUp(profile: profile, noOperatorAdmission: true)
        if Self.isFailed(page.setUp) {
            plainpostSyncLogger.error("hosted_genesis_failed")
            throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .genesis))
        }
    }

    /// The Node's challenge, Central's link with the hosted session, the Node installs it. A session
    /// whose sign-in (`strongAuthAt`) is older than 10 minutes, or `recent_sign_in_required`, signs in once first.
    private func link(_ central: any HostedCentralServing) async throws {
        var session = try await call(central, retry: .link) { try await central.session() }
        var signedIn = false
        // A standard session (an email code on an account with a passkey or Apple) never links: step up first.
        if !session.isStrong || Date().timeIntervalSince(session.strongAuthAt) > Self.recentSignIn {
            session = try await signIn(central, purpose: .stepUp, from: session)
            signedIn = true
        }
        var attempt = 0
        while true {
            let performer = page.dependencies.performer
            let challengeReply = try? await performer.performNodeTrustCommand(.linkChallenge)
            guard let challengeReply, challengeReply.failure == nil, case .linkChallenge(let wire) = challengeReply.outcome,
                  let challenge = try? CentralLinkChallengeResultV1.decode(wire)
            else {
                plainpostSyncLogger.error("hosted_link_challenge_failed code=\(challengeReply?.failure?.rawValue ?? "none", privacy: .public)")
                throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .link))
            }
            let linked: CentralLinkEnrollment.Linked
            do {
                linked = try await CentralLinkEnrollment.link(
                    challenge: challenge, configuredOrigin: dependencies.centralOrigin(), hostedSessionToken: session.sessionToken,
                    makeClient: dependencies.makeLinkClient, verify: dependencies.linkVerify
                )
            } catch CentralLinkFailure.refused(let code) where !signedIn && (code == HostedProblemCode.recentSignInRequired.rawValue || code == HostedProblemCode.unauthenticated.rawValue) {
                plainpostSyncLogger.info("hosted_link_needs_sign_in code=\(code ?? "none", privacy: .public)")
                session = try await signIn(central, purpose: code == HostedProblemCode.recentSignInRequired.rawValue ? .stepUp : .signIn, from: session)
                signedIn = true
                continue
            } catch CentralLinkFailure.refused(let code) where code == HostedProblemCode.accountSuspended.rawValue {
                throw Stop.show(.failed(message: PlainpostSyncCopy.accountSuspended, retry: .status))
            } catch CentralLinkFailure.unreachable(let retryAfter) where attempt < Self.backoff.count {
                try await dependencies.sleep(Self.delay(retryAfter: retryAfter, attempt: attempt))
                attempt += 1
                continue
            } catch CentralLinkFailure.unreachable {
                throw Stop.show(.failed(message: PlainpostSyncCopy.unreachable, retry: .link))
            } catch {
                if NodeAccountPageModel.isCancellation(error) { throw error }
                plainpostSyncLogger.error("hosted_link_failed code=\(Self.code(error), privacy: .public)")
                throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .link))
            }
            let reply = try? await performer.performNodeTrustCommand(.installLink(result: linked.result.encoded, origin: linked.origin, centralKeyID: linked.key.serverKeyID, centralKey: linked.key.publicKey))
            guard let reply, reply.failure == nil else {
                plainpostSyncLogger.error("hosted_link_install_failed code=\(reply?.failure?.rawValue ?? "none", privacy: .public)")
                throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .link))
            }
            return
        }
    }

    /// The sign-in sheet (`HostedSignInModel`): Sign in with Apple, an email code or a passkey, and the offer to
    /// add a passkey after a sign-in that made the account. Closing it goes back to the intro; so does another
    /// account than the one the flow was on (`current`, `account`, else the stored session's), with its notice.
    @discardableResult
    private func signIn(_ central: any HostedCentralServing, purpose: HostedSignInModel.Purpose = .signIn, from current: HostedSession? = nil, account: HostedSignInAccount? = nil) async throws -> HostedSession {
        let previous = step
        let sheet = await signInSheet(central, purpose: purpose, from: current, account: account)
        signInSheet = sheet
        show(.signIn)
        let outcome = await sheet.result()
        if signInSheet === sheet { signInSheet = nil }
        noteSignIn(sheet)
        switch outcome {
        case .signedIn(let session):
            show(previous.isWorking ? previous : .working(.signingIn))
            return session
        case .cancelled:
            plainpostSyncLogger.info("hosted_sign_in_cancelled")
            throw Stop.show(.intro(notice: PlainpostSyncCopy.signInCancelled))
        case .otherAccount(let notice):
            throw Stop.show(.intro(notice: notice))
        }
    }

    /// A sign-in sheet for `purpose`, bound to `account` (else the account of `current`, else of the stored
    /// session; none without one: a first sign-in). A step-up offers an email code only where one is a strong
    /// sign-in: the session to step up from was an email code, and strong (an account with neither a passkey nor
    /// Apple).
    private func signInSheet(_ central: any HostedCentralServing, purpose: HostedSignInModel.Purpose, from current: HostedSession? = nil, account given: HostedSignInAccount? = nil) async -> HostedSignInModel {
        let session: HostedSession?
        if let current { session = current } else { session = await central.signedInSession() }
        var offersEmail = true
        if purpose == .stepUp, let session {
            offersEmail = session.provider == HostedSyncWire.providerEmail && session.isStrong
        }
        let account = given ?? session.map(signInAccount(for:))
        return HostedSignInModel(purpose: purpose, offersEmail: offersEmail, account: account, dependencies: .init(central: central, platform: dependencies.platform, appleSignIn: dependencies.appleSignIn, passkeys: dependencies.passkeys))
    }

    /// The account signed in now, which a change binds its sign-ins to (review B1); nil without a session.
    public func signInAccount() async -> HostedSignInAccount? {
        guard let central = dependencies.central(), let session = await central.signedInSession() else { return nil }
        return signInAccount(for: session)
    }

    /// Named by its email address where the app knows it (Sign-in methods' list; the address an email sign-in
    /// proved), else by how it signed in.
    private func signInAccount(for session: HostedSession) -> HostedSignInAccount {
        var label = signInMethods.email?.label
        if label == nil, session.provider == HostedSyncWire.providerEmail, let signedInAddress { label = HostedSignInText.maskedAddress(signedInAddress) }
        return HostedSignInAccount(session: session, emailLabel: label)
    }

    /// The address an email sign-in proved, offered first for the warning address (§8).
    private func noteSignIn(_ sheet: HostedSignInModel) {
        if let address = sheet.provenAddress { signedInAddress = address }
    }

    /// A sign-in outside the turn-on's own steps: a step-up for a gated change (erase, start over, the warning
    /// address, the billing portal, sign-in methods) or signing in again. While the flow shows it is the flow's
    /// sign-in step, and the flow goes back to where it was; elsewhere Settings presents it
    /// (`settingsSignIn`). `account` is the account the change started on (else the stored session's): another
    /// account's sign-in is kept nowhere and answers `.otherAccount` (review B1).
    public func requestSignIn(_ purpose: HostedSignInModel.Purpose, for account: HostedSignInAccount? = nil) async -> HostedSignInModel.Outcome {
        guard let central = dependencies.central() else { return .cancelled }
        let sheet = await signInSheet(central, purpose: purpose, account: account)
        let outcome: HostedSignInModel.Outcome
        if presentedEntry != nil || externalEntry != nil {
            let previous = step
            signInSheet = sheet
            show(.signIn)
            outcome = await sheet.result()
            if signInSheet === sheet { signInSheet = nil }
            if step == .signIn { show(previous) }
        } else {
            settingsSignIn = sheet
            outcome = await sheet.result()
            if settingsSignIn === sheet { settingsSignIn = nil }
        }
        noteSignIn(sheet)
        return outcome
    }

    /// Settings closed its sign-in sheet (a swipe down, Escape): the sign-in ends without a session.
    func settingsSignInClosed() {
        settingsSignIn?.cancel()
        settingsSignIn = nil
    }

    /// One Central request with the automatic network retry (1 s, 2 s, 4 s, or `Retry-After`). A
    /// request that needs Sign in with Apple (`signInRequired`, `recent_sign_in_required`) signs in
    /// once and is asked again, so the flow lands back on the same step; at launch it goes back to
    /// the intro instead of showing Apple's sheet by itself. `account_suspended` stops the flow.
    private func call<T>(
        _ central: any HostedCentralServing, retry: PlainpostSyncRetry, interactive: Bool = true, signInOnRequired: Bool = true,
        _ request: () async throws -> T
    ) async throws -> T {
        var attempt = 0
        var signedIn = false
        // A sign-in in the middle is bound to the account signed in as the request started (review B1): a refused
        // refresh forgets the session before the sign-in is asked for.
        let account = signInOnRequired && interactive ? await signInAccount() : nil
        while true {
            do {
                return try await request()
            } catch let error as HostedCentralError {
                switch error {
                case .unreachable(let retryAfter):
                    guard attempt < Self.backoff.count else {
                        plainpostSyncLogger.error("hosted_unreachable retry=\(Self.name(retry), privacy: .public)")
                        throw Stop.show(.failed(message: PlainpostSyncCopy.unreachable, retry: retry))
                    }
                    try await dependencies.sleep(Self.delay(retryAfter: retryAfter, attempt: attempt))
                    attempt += 1
                case .signInRequired, .refused(.recentSignInRequired), .refused(.unauthenticated):
                    guard signInOnRequired, !signedIn else {
                        throw Stop.show(.failed(message: PlainpostSyncCopy.setupDidntFinish, retry: .signIn))
                    }
                    guard interactive else { throw Stop.show(.intro(notice: nil)) }
                    plainpostSyncLogger.info("hosted_sign_in_required")
                    try await signIn(central, purpose: error == .refused(.recentSignInRequired) ? .stepUp : .signIn, account: account)
                    signedIn = true
                case .refused(.accountSuspended):
                    throw Stop.show(.failed(message: PlainpostSyncCopy.accountSuspended, retry: .status))
                case .refused(.accessLapsed):
                    throw Stop.show(.failed(message: PlainpostSyncCopy.accessLapsed, retry: .status))
                case .notConfigured:
                    throw Stop.show(.failed(message: PlainpostSyncCopy.unreachable, retry: retry))
                case .refused, .untrusted:
                    throw error
                }
            }
        }
    }

    // MARK: Helpers

    /// The wait before automatic retry `attempt`: the server's `Retry-After` (at most a minute), or
    /// 1 s, 2 s, 4 s.
    static func delay(retryAfter: TimeInterval?, attempt: Int) -> Duration {
        guard let retryAfter, retryAfter >= 0 else { return backoff[attempt] }
        return .milliseconds(Int64((min(retryAfter, maximumRetryAfter) * 1000).rounded()))
    }

    private static func status(_ status: HostedStatus, tenant: HostedTenant) -> HostedStatus {
        HostedStatus(account: status.account, entitlements: status.entitlements, tenant: tenant, trialEndsAt: status.trialEndsAt, renewsAt: status.renewsAt, email: status.email, pausesAt: status.pausesAt, erasesAt: status.erasesAt, billing: status.billing, betaEndsAt: status.betaEndsAt)
    }

    private static func isFailed(_ activity: NodeAccountPageModel.Activity) -> Bool {
        if case .failed = activity { return true }
        return false
    }

    private static func message(for error: Error) -> String {
        if let error = error as? HostedCentralError, case .unreachable = error { return PlainpostSyncCopy.unreachable }
        if let error = error as? CentralLinkFailure, case .unreachable = error { return PlainpostSyncCopy.unreachable }
        return PlainpostSyncCopy.setupDidntFinish
    }

    /// A problem code for the log: never an ID or a token.
    private static func code(_ error: Error) -> String {
        switch error {
        case let error as HostedCentralError:
            switch error {
            case .notConfigured: return "not_configured"
            case .unreachable: return "unreachable"
            case .refused(let code): return code.rawValue
            case .signInRequired: return "sign_in_required"
            case .untrusted: return "untrusted"
            }
        case is CentralLinkFailure: return "link"
        case is CancellationError: return "cancelled"
        default: return "other"
        }
    }

    private static func name(_ retry: PlainpostSyncRetry) -> String {
        switch retry {
        case .signIn: "sign_in"
        case .provision: "provision"
        case .genesis: "genesis"
        case .link: "link"
        case .search: "search"
        case .status: "status"
        }
    }

    /// The route's name for the log, without its IDs or the bootstrap.
    private static func name(_ route: PlainpostSyncRoute) -> String {
        switch route {
        case .signIn: "sign_in"
        case .invite: "invite"
        case .provision(let newRequest): newRequest ? "provision_new" : "provision"
        case .waitForTenant: "wait_for_tenant"
        case .genesis: "genesis"
        case .resumeGenesis: "resume_genesis"
        case .link: "link"
        case .search: "search"
        case .warningEmail: "warning_email"
        case .recoveryKey: "recovery_key"
        case .accounts: "accounts"
        case .ready: "ready"
        case .secondDevice: "second_device"
        case .startOverScheduled: "start_over_scheduled"
        case .failed(let retryable): retryable ? "failed_retryable" : "failed"
        case .suspended: "suspended"
        case .paused: "paused"
        case .erasing: "erasing"
        case .turnOn: "turn_on"
        case .subscribe: "subscribe"
        }
    }
}
