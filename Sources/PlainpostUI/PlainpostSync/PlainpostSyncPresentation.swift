import Combine
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC
import SwiftUI

// MARK: The presentation hook

public extension View {
    /// The one hook a host's root view adds: presents the turn-on flow whenever the model opens it
    /// (any close goes through the model's `dismiss()`), and the start-over banner on a member
    /// device once per scheduled date. It resumes the flow at launch and whenever the scene comes
    /// back to the foreground. Nil (no model) changes nothing.
    @ViewBuilder
    func plainpostSyncTurnOn(_ model: PlainpostSyncModel?, takesOver: Bool = false) -> some View {
        if let model {
            modifier(PlainpostSyncPresenting(model: model, takesOver: takesOver))
        } else {
            self
        }
    }
}

/// One window presents a model's sheets: the first whose hook appeared, until it goes away, then
/// the next. It never follows window focus, so a sheet doesn't jump between windows and lose what
/// was typed in it.
@MainActor
final class PlainpostSyncPresenters: ObservableObject {
    @Published private(set) var ids: [UUID] = []

    /// `first`: a cover over the host, which can't present anything while it is up.
    func register(_ id: UUID, first: Bool = false) {
        guard !ids.contains(id) else { return }
        if first { ids.insert(id, at: 0) } else { ids.append(id) }
    }

    func unregister(_ id: UUID) {
        ids.removeAll { $0 == id }
    }

    func isPresenter(_ id: UUID) -> Bool { ids.first == id }
}

struct PlainpostSyncPresenting: ViewModifier {
    enum Sheet: String, Identifiable {
        case flow, banner
        var id: String { rawValue }
    }

    /// The scheduled date whose banner was last shown, so each date is shown once.
    static let bannerShownKey = "plainpost.hostedSync.startOverBannerShown.v1"

    @ObservedObject var model: PlainpostSyncModel
    @ObservedObject private var presenters: PlainpostSyncPresenters
    @Environment(\.plainpostSettingsHost) private var host
    @Environment(\.scenePhase) private var scenePhase
    @AppStorage(PlainpostSyncPresenting.bannerShownKey) private var bannerShown: Double = 0
    @State private var showsBanner = false
    @State private var id = UUID()

    private let takesOver: Bool

    init(model: PlainpostSyncModel, takesOver: Bool = false) {
        self.model = model
        self.takesOver = takesOver
        presenters = model.presenters
    }

    private var isPresenter: Bool { presenters.isPresenter(id) }

    /// The flow while the model presents it (its public `presentation` binding), else the banner;
    /// nothing in a window that isn't the presenter.
    private var sheet: Binding<Sheet?> {
        let presentation = model.presentation
        let presenting = isPresenter
        return Binding(
            get: {
                guard presenting else { return nil }
                if presentation.wrappedValue != nil { return .flow }
                return showsBanner ? .banner : nil
            },
            set: { value in
                guard value == nil, presenting else { return }
                if presentation.wrappedValue != nil {
                    presentation.wrappedValue = nil
                } else {
                    showsBanner = false
                }
            }
        )
    }

    private var flowHost: PlainpostSettingsHost {
        var flowHost = host
        flowHost.plainpostSync = model
        return flowHost
    }

    func body(content: Content) -> some View {
        content
            // The one shell hook: above the mail, in the window that presents.
            .safeAreaInset(edge: .top, spacing: 0) {
                if isPresenter {
                    VStack(spacing: 0) {
                        PlainpostSyncSecurityBanner(page: model.page) { model.requestSettings() }
                        PlainpostSyncPausedBanner(model: model)
                    }
                    // The strips' wash is faint: an opaque backing keeps the mail scrolling under
                    // them from showing through.
                    .background(PlainpostTokens.Palette.canvas)
                }
            }
            .sheet(item: sheet) { sheet in
                switch sheet {
                case .flow:
                    PlainpostSyncTurnOnFlow(entry: model.presentedEntry ?? .onboarding)
                        .plainpostSettingsHost(flowHost)
                        .environment(\.plainpostSyncPresentedByHook, true)
                case .banner:
                    PlainpostSyncStartOverBannerSheet(model: model) { showsBanner = false }
                }
            }
            .onAppear { presenters.register(id, first: takesOver) }
            .onDisappear { presenters.unregister(id) }
            // At launch, and when this window takes over from one that closed.
            .task(id: isPresenter) {
                guard isPresenter else { return }
                await model.resumeIfNeeded()
                await model.readBillingAtLaunch()
                showBannerIfNew(model.startOverNotice)
                await model.page.refresh()
                if PlainpostSyncServiceNoticeTap.consume() { model.requestSettings() }
            }
            .onReceive(NotificationCenter.default.publisher(for: PlainpostSyncServiceNoticeTap.notification)) { _ in
                guard isPresenter, PlainpostSyncServiceNoticeTap.consume() else { return }
                model.requestSettings()
            }
            .onReceive(NotificationCenter.default.publisher(for: PlainpostSyncPausedRefusal.notification).receive(on: DispatchQueue.main)) { _ in
                guard isPresenter else { return }
                Task { await model.refusedWhilePaused() }
            }
            .onChange(of: scenePhase) { _, phase in
                guard phase == .active, isPresenter else { return }
                Task {
                    await model.resumeIfNeeded()
                    await model.page.refresh()
                }
            }
            // A change another device made shows here without opening Settings.
            .task(id: isPresenter) {
                guard isPresenter else { return }
                while !Task.isCancelled {
                    try? await Task.sleep(for: .seconds(300))
                    await model.page.refresh()
                }
            }
            .onChange(of: model.startOverNotice) { _, erasesAt in
                guard isPresenter else { return }
                showBannerIfNew(erasesAt)
            }
            .onChange(of: model.presentedEntry != nil) { _, flowShown in
                // The flow takes the sheet; the banner doesn't come back after it.
                if flowShown { showsBanner = false }
            }
    }

    private func showBannerIfNew(_ erasesAt: Date?) {
        guard let erasesAt, erasesAt.timeIntervalSince1970 != bannerShown else { return }
        bannerShown = erasesAt.timeIntervalSince1970
        showsBanner = true
    }
}

// MARK: The member-device banner

/// "Someone chose Start over for your Plainpost Sync." with Keep my data, on every member device
/// while a start-over is scheduled (Rulings: Start over). Keep my data goes to this device's own
/// server, never to Plainpost’s sign-in.
public struct PlainpostSyncStartOverBanner: View {
    @ObservedObject private var model: PlainpostSyncModel
    @State private var keeping = false

    public init(model: PlainpostSyncModel) {
        self.model = model
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            if let erasesAt = model.startOverNotice {
                PlainpostNotice(.warning, message: PlainpostSyncCopy.startOverBanner(erasesAt: erasesAt), style: .banner) {
                    Button(PlainpostSyncCopy.keepMyData) {
                        keeping = true
                        Task {
                            await model.keepMyData()
                            keeping = false
                        }
                    }
                    .buttonStyle(.plainpost(.primary, size: .small))
                    .disabled(keeping)
                    .accessibilityIdentifier("plainpost-sync.start-over-banner.keep")
                }
            }
            if let message = model.startOverMessage {
                // After Keep my data the notice is gone and the line is a passing note; while it
                // shows, the line is Keep my data's failure.
                StatusMessage(model.startOverNotice == nil ? .neutral : .error, message)
                    .accessibilityIdentifier("plainpost-sync.start-over-banner.message")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("plainpost-sync.start-over-banner")
    }
}

private struct PlainpostSyncStartOverBannerSheet: View {
    let model: PlainpostSyncModel
    let close: () -> Void

    var body: some View {
        NavigationStack {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
                PlainpostSyncStartOverBanner(model: model)
                HStack {
                    Spacer()
                    Button(PlainpostSyncCopy.done, action: close)
                        .accessibilityIdentifier("plainpost-sync.start-over-banner.done")
                }
            }
            .padding(PlainpostTokens.Spacing.xl)
        }
        #if os(macOS)
        .frame(width: 460)
        #else
        .presentationDetents([.medium, .large])
        #endif
    }
}

// MARK: Host wiring

/// The app process's one hosted Central client (single-flight refresh holds only inside one
/// instance). It is built the first time the flow needs it, from the configured Plainpost Sync
/// origin, so a device that never turns Plainpost Sync on builds none and asks nothing.
@MainActor
public final class PlainpostSyncCentral {
    private let origin: @MainActor () -> URL?
    private let sessions: @MainActor () -> any HostedSessionStoring
    private var made: HostedCentralClient?

    /// `origin` is `CentralServerConfigurationResolver`'s; `sessions` the app's Keychain slot.
    public init(origin: @escaping @MainActor () -> URL?, sessions: @escaping @MainActor () -> any HostedSessionStoring) {
        self.origin = origin
        self.sessions = sessions
    }

    public func client() -> HostedCentralClient? {
        if let made { return made }
        guard let origin = origin() else { return nil }
        let client = HostedCentralClient(origin: origin, sessions: sessions())
        made = client
        return client
    }

    /// The configured origin, for the Central link.
    public func configuredOrigin() -> URL? { origin() }
}

public extension DeviceAccountModel {
    /// The checklist's Google Calendar row, on both apps: the existing Google consent against the
    /// Node's Calendar client. Connected once accepted (or still finishing), cancelled when the
    /// browser was closed, otherwise what went wrong in Plainpost Sync's words.
    func connectPlainpostSyncCalendar() async -> PlainpostSyncCalendarResult {
        await prepareCalendarAuthority()
        guard let authority = calendarAuthority else { return .failed(PlainpostSyncCopy.couldntConnectAccount) }
        let settings = CalendarSettingsModel(service: authority)
        await settings.load()
        await settings.connectGoogle()
        let connected = settings.connections.contains { $0.kind == .google && $0.enabled }
            || settings.statusMessage == CalendarSettingsModel.finishingSetupMessage
        return PlainpostSyncCalendarMessage.hosted(
            errorMessage: settings.errorMessage, connected: connected, cancelled: settings.googleConsentWasCancelled
        )
    }

    /// What both apps hand `PlainpostSyncModel.attach(moves:connectCalendar:)`: this account's consent, held weakly.
    var plainpostSyncCalendarConsent: PlainpostSyncCalendarConsent {
        { [weak self] in await self?.connectPlainpostSyncCalendar() ?? .failed(PlainpostSyncCopy.couldntConnectAccount) }
    }
}

/// How the checklist's Google Calendar consent ended.
public enum PlainpostSyncCalendarResult: Equatable, Sendable {
    /// Accepted (or still finishing on the server).
    case connected
    /// The person closed Google's page: nothing was tried, nothing failed.
    case cancelled
    /// What went wrong, in Plainpost Sync's words (`PlainpostSyncCalendarMessage`).
    case failed(String)
}

/// The host's Google Calendar consent for the checklist (`PlainpostSyncModel.attach(moves:connectCalendar:)`).
public typealias PlainpostSyncCalendarConsent = @MainActor () async -> PlainpostSyncCalendarResult

/// What the Calendar row says. Google's own consent messages ("Google Calendar …") pass through;
/// any other failure (whose words may name the Sync Node) reads Plainpost Sync's (Rulings).
enum PlainpostSyncCalendarMessage {
    static let authorizationMessages: Set<String> = Set(
        [CalendarOAuthSession.Error.invalidConfiguration, .invalidCallback, .denied, .cancelled, .cannotStart, .timedOut]
            .map(CalendarSettingsModel.authorizationMessage)
        // Google's own setup causes, which say what to do without naming the Node.
        + [NodeCalendarConnectionCode.accessNotGranted, .authorizationRejected, .accessDenied, .unreachable, .calendarLimit, .calendarMetadataLimit]
            .map { CalendarSettingsModel.setupFailureMessage(kind: .google, code: $0, wording: .hosted) }
    )

    static func hosted(errorMessage: String?, connected: Bool, cancelled: Bool = false) -> PlainpostSyncCalendarResult {
        if let errorMessage {
            return .failed(authorizationMessages.contains(errorMessage) ? errorMessage : PlainpostSyncCopy.couldntConnectAccount)
        }
        if connected { return .connected }
        return cancelled ? .cancelled : .failed(PlainpostSyncCopy.couldntConnectAccount)
    }
}

// MARK: DEBUG preview

#if DEBUG
/// The whole turn-on flow over a fake Plainpost Sync and a fake server, for UI acceptance and
/// simulator screenshots (`PLAINPOST_SYNC_TURN_ON_PREVIEW=1`). Each step takes `stepDelay`. The
/// invite code is "BETA-1"; the checklist holds an iCloud, a Gmail (which asks for an app
/// password) and an Outlook account.
public struct PlainpostSyncTurnOnPreview: View {
    @StateObject private var model: PlainpostSyncModel

    public init(stepDelay: Duration = .seconds(1)) {
        _model = StateObject(wrappedValue: Self.makeModel(stepDelay: stepDelay))
    }

    public var body: some View {
        NavigationStack {
            VStack(spacing: PlainpostTokens.Spacing.l) {
                Spacer()
                Button(PlainpostSyncCopy.turnOn) { model.present(.onboarding) }
                    .buttonStyle(.plainpost(.primary))
                    .accessibilityIdentifier("plainpost-sync.preview.turn-on")
                Spacer()
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
        .background(.background)
        .plainpostSyncTurnOn(model)
    }

    /// A device account over the fake flow: the seeded Mac app's, so Turn on can be seen and
    /// walked with no network and no real sign-up.
    @MainActor
    public static func seededDeviceAccount() -> DeviceAccountModel {
        let sync = makeModel(stepDelay: .seconds(1))
        return DeviceAccountModel(nodeAccountPage: sync.page, plainpostSync: sync)
    }

    @MainActor
    static func makeModel(
        stepDelay: Duration,
        platform: AccountPlatform = PreviewDevice.platform,
        turnOnOffered: Bool = PlainpostSyncAvailability.isTurnOnOffered()
    ) -> PlainpostSyncModel {
        let device = PreviewDevice()
        let central = PreviewCentral(device: device, delay: stepDelay)
        let performer = PreviewPerformer(device: device, delay: stepDelay)
        let page = NodeAccountPageModel(dependencies: .init(
            performer: performer, authenticator: PreviewAuthenticator(), deviceLabel: platform == .macos ? "Mac" : "iPhone",
            profileStore: PreviewProfileStore(), localMembershipHint: { device.nodeID != nil }
        ))
        let icloud = SyncNodeAccountMoveModel.Account(id: AccountID("preview-icloud"), email: "ada@icloud.example", kind: .password)
        let gmail = SyncNodeAccountMoveModel.Account(id: AccountID("preview-gmail"), email: "oleg@gmail.example", kind: .gmail)
        let outlook = SyncNodeAccountMoveModel.Account(id: AccountID("preview-outlook"), email: "ada@outlook.example", kind: .outlook)
        let moves = SyncNodeAccountMoveModel { id in
            try? await Task.sleep(for: stepDelay)
            return id == gmail.id ? .appPasswordRequired : .moved
        }
        moves.moveWithAppPassword = { _, _ in
            try? await Task.sleep(for: stepDelay)
            return .moved
        }
        moves.refresh(directAccounts: [icloud, gmail, outlook])
        let hosted: @MainActor () async -> NodeSyncHostedState? = {
            device.nodeID == nil ? nil : try? NodeSyncHostedState(state: "active")
        }
        let appleSignIn: @MainActor (Data) async throws -> String = { _ in
            try await Task.sleep(for: stepDelay)
            return "preview.identity"
        }
        let connectCalendar: PlainpostSyncCalendarConsent = {
            try? await Task.sleep(for: stepDelay)
            return .connected
        }
        let dependencies = PlainpostSyncModel.Dependencies(
            central: { central },
            centralOrigin: { nil },
            appleSignIn: appleSignIn,
            linkVerify: { _ in throw HostedCentralError.untrusted },
            localNodeID: { device.nodeID },
            hostedNodeState: hosted,
            journal: PreviewJournal(),
            platform: platform,
            turnOnOffered: turnOnOffered,
            moves: moves,
            connectCalendar: connectCalendar
        )
        return PlainpostSyncModel(page: page, dependencies: dependencies)
    }

    /// This device: its Node, once genesis ran.
    final class PreviewDevice: @unchecked Sendable {
        static let nodeID = "11111111-1111-4111-8111-111111111111"
        #if os(macOS)
        static let platform = AccountPlatform.macos
        #else
        static let platform = AccountPlatform.ios
        #endif
        private let lock = NSLock()
        private var value: String?
        var nodeID: String? {
            get { lock.withLock { value } }
            set { lock.withLock { value = newValue } }
        }
    }

    static let profile = try! SyncNodeBootstrapProfile.decode(Data((#"{"capability":"paWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaU","capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","canonicalOrigin":"https://t-7f3a.eu.plainpost.dev:443","kind":"sync-node.bootstrap-profile.v3","nodeDeviceID":"11111111-1111-4111-8111-111111111111","purpose":"genesis","signingKeyDigest":"ERERERERERERERERERERERERERERERERERERERERERE"}"# + "\n").utf8))

    /// Central: an invite is needed first, then the tenant is set up and ready.
    actor PreviewCentral: HostedCentralServing {
        let device: PreviewDevice
        let delay: Duration
        private var session: HostedSession?
        private var redeemed = false
        private var created = false

        init(device: PreviewDevice, delay: Duration) {
            self.device = device
            self.delay = delay
        }

        private func tenant(_ state: HostedTenant.State, bootstrap: Bool) -> HostedTenant {
            HostedTenant(id: "preview-tenant", state: state, step: nil, failure: nil, origin: nil, nodeID: PreviewDevice.nodeID,
                         bootstrap: bootstrap ? PlainpostSyncTurnOnPreview.profile : nil, erase: nil, eraseScheduledAt: nil, createdAt: Date())
        }

        private func currentStatus() -> HostedStatus {
            let account: HostedAccountState = redeemed ? .trial : .inviteRequired
            return HostedStatus(account: account, entitlements: [], tenant: created ? tenant(device.nodeID == nil ? .provisioning : .ready, bootstrap: device.nodeID == nil) : nil, trialEndsAt: nil, renewsAt: nil)
        }

        func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge {
            HostedSessionChallenge(challengeID: "preview", nonce: Data(repeating: 7, count: 32), expiresAt: Date().addingTimeInterval(300))
        }

        func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession {
            let made = HostedSession(sessionToken: "preview", expiresAt: Date().addingTimeInterval(3600), refreshToken: "preview", refreshExpiresAt: Date().addingTimeInterval(86400), strongAuthAt: Date(), accountID: "preview")
            session = made
            return made
        }

        func hasSession() async -> Bool { session != nil }

        func session() async throws -> HostedSession {
            guard let session else { throw HostedCentralError.signInRequired }
            return session
        }

        func status() async throws -> HostedStatus {
            try await Task.sleep(for: delay)
            return currentStatus()
        }

        func redeemInvite(_ code: String) async throws -> HostedStatus {
            try await Task.sleep(for: delay)
            guard code.uppercased() == "BETA-1" else { throw HostedCentralError.refused(.inviteInvalid) }
            redeemed = true
            return currentStatus()
        }

        func createTenant(clientRequestID: UUID) async throws -> HostedTenant {
            try await Task.sleep(for: delay)
            created = true
            return tenant(.provisioning, bootstrap: true)
        }

        func tenant(id: String) async throws -> HostedTenant {
            tenant(device.nodeID == nil ? .provisioning : .ready, bootstrap: device.nodeID == nil)
        }

        func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant {
            tenant(.erased, bootstrap: false)
        }

        func accessAudit(tenantID: String) async throws -> HostedAccessAudit { throw HostedCentralError.untrusted }
        func startOver(tenantID: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func signOut() async { session = nil }

        // Email sign-in: any address gets a code; "12345678" signs in, and the first sign-in has no account
        // yet (Create account). Sign-in methods: Apple, the email address and a passkey on its recovery hold.
        private var emailAccount = false
        private var methods = HostedSignInMethods(
            identities: [HostedSignInMethods.Identity(id: "1c2d3e4f-5a6b-4c7d-8e9f-a0b1c2d3e4f5", provider: "apple", label: nil, addedAt: Date().addingTimeInterval(-86400 * 30), lastUsedAt: Date())],
            passkeys: [
                HostedSignInMethods.Passkey(id: "6f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0", name: "Passkey from Mac", synced: true, addedAt: Date().addingTimeInterval(-86400 * 7), lastUsedAt: Date().addingTimeInterval(-3600), holdUntil: nil),
                HostedSignInMethods.Passkey(id: "0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b", name: "Passkey from iPhone", synced: true, addedAt: Date(), lastUsedAt: nil, holdUntil: Date().addingTimeInterval(86400)),
            ],
            events: []
        )

        func beginEmailSignIn(platform: AccountPlatform, address: String) async throws -> HostedEmailSignInChallenge {
            try await Task.sleep(for: delay)
            return HostedEmailSignInChallenge(challengeID: "0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b", expiresAt: Date().addingTimeInterval(600), codeLength: 8)
        }

        func finishEmailSignIn(challengeID: String, code: String, createTicket: String?) async throws -> HostedEmailSignInResult {
            try await Task.sleep(for: delay)
            guard code == "12345678" else { throw HostedCentralError.refused(.emailCodeInvalid) }
            guard emailAccount || createTicket != nil else {
                return .noAccount(HostedEmailSignInNoAccount(ticket: "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA", expiresAt: Date().addingTimeInterval(600)))
            }
            let created = !emailAccount
            emailAccount = true
            let made = HostedSession(sessionToken: "preview", expiresAt: Date().addingTimeInterval(3600), refreshToken: "preview", refreshExpiresAt: Date().addingTimeInterval(86400), strongAuthAt: Date(), provider: "email", accountID: "preview", assurance: .strong, accountCreated: created)
            session = made
            return .session(made)
        }

        func signInMethods() async throws -> HostedSignInMethods { methods }

        func removePasskey(id: String) async throws -> HostedSignInMethods {
            methods = HostedSignInMethods(identities: methods.identities, passkeys: methods.passkeys.filter { $0.id != id }, events: methods.events)
            return methods
        }

        func cancelRecoveryHold(passkeyID: String) async throws -> HostedSignInMethods { try await removePasskey(id: passkeyID) }

        func removeIdentity(id: String) async throws -> HostedSignInMethods {
            methods = HostedSignInMethods(identities: methods.identities.filter { $0.id != id }, passkeys: methods.passkeys, events: methods.events)
            return methods
        }
    }

    /// The server: genesis makes this device a member; the link is already on.
    actor PreviewPerformer: PlainpostNodeTrustPerforming {
        let device: PreviewDevice
        let delay: Duration
        private var state = PlainpostNodeAccountState.none

        init(device: PreviewDevice, delay: Duration) {
            self.device = device
            self.delay = delay
        }

        func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
            switch command {
            case .setUp:
                try await Task.sleep(for: delay)
                device.nodeID = PreviewDevice.nodeID
                state = PlainpostNodeAccountState(membership: .member, hasSession: true, devices: [
                    .init(id: "6f000000-0000-4000-8000-000000000002", platform: PreviewDevice.platform.rawValue, label: nil, isThisDevice: true),
                ])
                return PlainpostNodeTrustReply(state: state, outcome: .setUp)
            case .notificationsState:
                return PlainpostNodeTrustReply(state: state, outcome: .notifications(PlainpostNodeNotifications(available: true, state: .on)))
            case .updateSearchSettings:
                try await Task.sleep(for: delay)
                return PlainpostNodeTrustReply(state: state)
            case .cancelEraseSchedule:
                return PlainpostNodeTrustReply(state: state, outcome: .eraseScheduleCancelled(true))
            default:
                return PlainpostNodeTrustReply(state: state)
            }
        }
    }

    struct PreviewAuthenticator: LocalApprovalAuthenticating {
        func authenticate(reason: String) async throws {}
    }

    final class PreviewProfileStore: SyncNodeBootstrapProfileStoring, @unchecked Sendable {
        private let lock = NSLock()
        private var profile: SyncNodeBootstrapProfile?
        func load() throws -> SyncNodeBootstrapProfile? { lock.withLock { profile } }
        func importProfile(_ profile: SyncNodeBootstrapProfile) throws { lock.withLock { self.profile = profile } }
        func retire(expectedCapabilityID: Data) throws { lock.withLock { profile = nil } }
    }

    final class PreviewJournal: PlainpostSyncJournalStoring, @unchecked Sendable {
        private let lock = NSLock()
        private var value = PlainpostSyncJournal()
        func load() -> PlainpostSyncJournal { lock.withLock { value } }
        func save(_ journal: PlainpostSyncJournal) { lock.withLock { value = journal } }
    }
}
#endif
