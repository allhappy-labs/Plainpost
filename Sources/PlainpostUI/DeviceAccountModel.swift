#if os(macOS)
import AppKit
#endif
import Combine
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostDB
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostServiceIPC
import SwiftUI

/// This device's account: none (Direct), or the Node account its Keychain's membership names.
/// It holds the Sync Node page and the calendar: the core's merged calendar over every mail account with one (the
/// Node's, and each Direct account's own, P7-u2). Nothing here runs at launch beyond the page's own Keychain read: a
/// Direct Mac asks no server.
@MainActor
public final class DeviceAccountModel: ObservableObject {
    /// The device's calendar (the core's merged calendar over every account with a calendar: P7-u1 the Node-backed
    /// ones, P7-u2 the Direct ones too).
    public typealias CalendarAuthorityFactory = @MainActor @Sendable () async throws -> any AccountCalendar
    /// Re-reads the sending-mailbox choices (the Node's "drafts" role assignments) without
    /// touching the live calendar authority, so a stale, empty list can be refreshed while the
    /// week view and thread invitations keep using the authority they have.
    public typealias CalendarSendingMailboxesFactory = @MainActor @Sendable () async -> [CalendarSendingMailbox]

    /// The Sync Node page and its entry points. On the Mac its actions go to PlainpostService
    /// over XPC. Nil in tests and previews.
    public private(set) var nodeAccountPage: NodeAccountPageModel?
    /// This device is in a Node account (§6.2): only a membership makes it true.
    @Published public private(set) var isNodeAccount: Bool
    /// Whether `isNodeAccount` is an answer: false until the page has read its state, and while
    /// the Keychain can't be read.
    public var isMembershipKnown: Bool {
        guard let nodeAccountPage else { return true }
        guard let state = nodeAccountPage.state else { return false }
        return state.membership != .unreadable
    }
    @Published public private(set) var calendarAuthority: (any AccountCalendar)?
    /// The device's calendar over the core, one per process (nil in tests and previews). The host forwards the core's
    /// events to it (`coreEvent`).
    public let calendarService: CoreCalendarService?
    /// The membership the calendar was built for: another one builds it again.
    private var calendarMembership: String?
    private let calendarAuthorityFactory: CalendarAuthorityFactory?
    private let calendarSendingMailboxesFactory: CalendarSendingMailboxesFactory?
    private let calendarAccountIDReader: (@Sendable () -> String?)?
    /// The accounts the merged calendar should cover now (default: the core's accounts with a calendar, Node-backed
    /// then Direct); a different list rebuilds it.
    private let calendarAccountIDs: (@Sendable () async throws -> [String])?
    private var calendarGeneration: UInt64 = 0
    private var preparing: Task<Void, Never>?
    /// The accounts or their routes changed while a build was under way (it may have read them before): build again
    /// once it ends.
    private var preparesAgain = false
    private var nodeAccountObservation: AnyCancellable?
    private var calendarAccountsObservation: AnyCancellable?
    private var pageAccountsObservation: AnyCancellable?
    /// The core's `calendarChanged`, from the writer core's engine (iPhone, in process) or the service (Mac).
    nonisolated(unsafe) private var calendarEvents: NSObjectProtocol?
    /// Turning on Plainpost Sync and its start-over banner; nil in tests and previews.
    public private(set) var plainpostSync: PlainpostSyncModel?
    /// Where the calendar keeps its cached weeks; the runtime sets it. Leaving the Node account
    /// wipes them, on both apps.
    var calendarCacheRoot: URL?

    public init(
        nodeAccountPage: NodeAccountPageModel? = nil,
        plainpostSync: PlainpostSyncModel? = nil,
        isNodeAccount: Bool = false,
        calendarAuthorityFactory: CalendarAuthorityFactory? = nil,
        calendarSendingMailboxesFactory: CalendarSendingMailboxesFactory? = nil,
        calendarAccountIDReader: (@Sendable () -> String?)? = nil,
        calendarService: CoreCalendarService? = nil,
        calendarAccountIDs: (@Sendable () async throws -> [String])? = nil
    ) {
        self.calendarService = calendarService
        self.calendarAccountIDs = calendarAccountIDs
        self.isNodeAccount = isNodeAccount
        if let calendarService { calendarEvents = Self.forwardCalendarChanges(to: calendarService) }
        self.calendarAuthorityFactory = calendarAuthorityFactory
        self.calendarSendingMailboxesFactory = calendarSendingMailboxesFactory
        self.calendarAccountIDReader = calendarAccountIDReader
        self.plainpostSync = plainpostSync
        if let nodeAccountPage { attach(nodeAccountPage) }
        if calendarService != nil {
            // The signal is posted from whichever thread changed the store (the core engine's event task too): hop to
            // the main queue before this main-actor model looks at it (it trapped the isolation check, P7-seed).
            calendarAccountsObservation = NotificationCenter.default.publisher(for: MailStoreChangeSignal.notificationName)
                .receive(on: DispatchQueue.main)
                .sink { [weak self] notification in
                    let scope = MailStoreChangeSignal.scope(from: notification)
                    guard scope == .accounts || scope == .all else { return }
                    Task { @MainActor [weak self] in await self?.prepareCalendarAuthority(afterChange: true) }
                }
        }
    }

    deinit {
        if let calendarEvents { CoreChangeSignal.defaultCenter.removeObserver(calendarEvents) }
    }

    /// The account follows the page's membership; the calendar comes and goes with it.
    private func attach(_ page: NodeAccountPageModel) {
        nodeAccountPage = page
        nodeAccountObservation = page.$state.dropFirst().sink { [weak self] state in
            // A definite answer only: an unreadable membership (or a missing one whose accounts were kept) isn't
            // leaving, and leaving clears the calendar's cache, its view settings and create ledgers included.
            guard let self, let isMember = NodeAccountPageModel.definiteMembership(state) else { return }
            self.membershipChanged(to: isMember)
        }
        // The accounts changed (a release, or a Node-account host that just found the membership missing: both
        // apps post `.accounts`): the page reads its state again, so the banner and the page say so at once.
        // On the Mac the service posts it across processes.
        var publisher = NotificationCenter.default.publisher(for: MailStoreChangeSignal.notificationName).eraseToAnyPublisher()
        #if os(macOS)
        publisher = publisher.merge(with: DistributedNotificationCenter.default().publisher(for: MailStoreChangeSignal.notificationName)).eraseToAnyPublisher()
        #endif
        // The signal comes from whichever thread changed the store: hop to the main queue before any closure made
        // in this main-actor model runs (a filter before the hop trapped the isolation check on launch).
        pageAccountsObservation = publisher
            .receive(on: DispatchQueue.main)
            .filter { MailStoreChangeSignal.scope(from: $0) == .accounts }
            .sink { [weak page] _ in
                Task { @MainActor [weak page] in await page?.refresh() }
            }
    }

    func membershipChanged(to isNodeAccount: Bool) {
        guard self.isNodeAccount != isNodeAccount else { return }
        // Off the account, what its calendar showed doesn't stay on this device.
        if self.isNodeAccount, let calendarCacheRoot { try? CalendarSnapshotCache.clearAll(appDataRoot: calendarCacheRoot) }
        self.isNodeAccount = isNodeAccount
        // Joining or leaving moves accounts between the Node and Direct (decision 6): the calendar is built again over
        // what the core says now (a Direct account's own, or none), never kept from the other side.
        Task {
            await self.invalidateCalendarAuthority()
            await self.prepareCalendarAuthority(afterChange: true)
        }
    }

    // MARK: Calendar

    /// Both apps hear the writer core's `CalendarChanged` as a `CoreChangeSignal` (the iPhone's engine posts it in
    /// process, the Mac service across processes) and hand it to the calendar service, in order.
    nonisolated static func forwardCalendarChanges(
        to service: CoreCalendarService, center: NotificationCenter = CoreChangeSignal.defaultCenter
    ) -> NSObjectProtocol {
        center.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { notification in
            guard let event = CoreChangeSignal.event(from: notification), let core = CoreChangeSignal.coreEvent(event) else { return }
            service.coreEvent(core)
        }
    }

    /// Whose calendar this device would read, without asking any server.
    var calendarAccountID: String? { calendarAccountIDReader?() }

    /// Builds the calendar authority while any mail account has a calendar (a Node-backed one, or a Direct one with its
    /// own, P7-u2); with none it drops it. A failure leaves none: the calendar never holds up the mail.
    public func prepareCalendarAuthority() async {
        await prepareCalendarAuthority(afterChange: false)
    }

    /// `afterChange`: the accounts, their routes or the membership changed. A build already under way read what was
    /// there before (and an invalidation meanwhile drops what it builds), so it runs once more when it ends.
    private func prepareCalendarAuthority(afterChange: Bool) async {
        // Calendar, New Event, Ask Mail and Settings can all ask at once: one builds it.
        if let preparing {
            if afterChange { preparesAgain = true }
            return await preparing.value
        }
        let task = Task {
            repeat {
                preparesAgain = false
                await prepare()
            } while preparesAgain
        }
        preparing = task
        await task.value
        preparing = nil
    }

    private func prepare() async {
        if calendarAuthority != nil, let calendarAccountIDReader, calendarMembership != calendarAccountIDReader() {
            await invalidateCalendarAuthority()
        }
        // Mail accounts can change without the device's Node membership changing (an account added, removed, or
        // switched between Direct and the Node). Rebuild the merged calendar when its accounts or their routes change,
        // including its routing maps: Node → Direct then shows "Connect", Direct → Node the Node's calendar (decision 6).
        if let merged = calendarAuthority as? CoreMergedCalendar, let calendarService,
           let current = try? await currentCalendarAccounts(calendarService),
           current.map(\.accountID) != merged.accountIDs || Set(current.filter { $0.route == .direct }.map(\.accountID)) != merged.directAccountIDs {
            await invalidateCalendarAuthority()
        }
        guard calendarAuthority == nil, let calendarAuthorityFactory else { return }
        calendarGeneration &+= 1
        let started = calendarGeneration
        let membership = calendarAccountIDReader?()
        do {
            let candidate = try await calendarAuthorityFactory()
            guard calendarGeneration == started else { await candidate.invalidate(); return }
            calendarAuthority = candidate
            calendarMembership = membership
        } catch {
            // No account with a calendar: none is shown (an earlier one was dropped above when the accounts changed).
        }
    }

    private func currentCalendarAccounts(_ service: CoreCalendarService) async throws -> [CoreCalendarAccountRoute] {
        if let calendarAccountIDs {
            // A host's own list (the seeded calendars): its routes are what the merged calendar was built with.
            let direct = (calendarAuthority as? CoreMergedCalendar)?.directAccountIDs ?? []
            return try await calendarAccountIDs().map { .init(accountID: $0, route: direct.contains($0) ? .direct : .node) }
        }
        return try await service.calendarAccounts()
    }

    public func invalidateCalendarAuthority() async {
        calendarGeneration &+= 1
        let old = calendarAuthority
        calendarAuthority = nil
        await old?.invalidate()
    }

    /// Non-destructive: re-reads the mailbox list without invalidating or recreating
    /// `calendarAuthority`. Falls back to the current authority's list where no factory is
    /// wired (design previews and tests).
    public func refreshCalendarSendingMailboxes() async -> [CalendarSendingMailbox] {
        guard let calendarSendingMailboxesFactory else { return await calendarAuthority?.currentSendingMailboxes() ?? [] }
        return await calendarSendingMailboxesFactory()
    }

    /// The device's calendar (P7-u1, P7-u2): the core's merged calendar over every mail account with a calendar, the
    /// Node-backed ones first (the first represents the Node's one calendar), then each Direct account's own. None while
    /// the core knows no such account.
    nonisolated static func coreCalendar(_ service: CoreCalendarService) async throws -> any AccountCalendar {
        guard let merged = try await service.mergedOverAllAccounts() else { throw AccountRuntimeError.secretUnavailable }
        return merged
    }

    /// The Node's "drafts"-role mailbox assignments, as calendar sending-mailbox choices.
    /// Shared by the calendar's sending-mailbox source and the refresh so both list the same mailboxes.
    nonisolated static func sendingMailboxChoices(_ assignments: NodeSyncMailboxAssignmentsResult?) -> [CalendarSendingMailbox] {
        assignments?.assignments.compactMap { mailbox -> CalendarSendingMailbox? in
            guard mailbox.role == "drafts", let id = mailbox.logicalMailboxID else { return nil }
            return CalendarSendingMailbox(id: id.rawValue.base64EncodedString().replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: ""), name: mailbox.displayName)
        } ?? []
    }

    #if os(iOS)
    /// The iPhone's account. Its calendar is the in-process core's (`calendarTransport`: calls and submits to the writer
    /// core; P7-u1), built the first time something asks, so a launch and the mail never wait on it.
    public static func iPhone(
        page: NodeAccountPageModel, plainpostSync: PlainpostSyncModel?, credentials: AccountCredentialStore,
        nodeClient: @escaping @Sendable () async throws -> NodeSyncClient,
        calendarTransport: CoreCalendarTransport
    ) -> DeviceAccountModel {
        let nodeAccounts = credentials.makeNodeAccountStore()
        let nodeMailboxes: @Sendable () async -> [CalendarSendingMailbox] = {
            guard let client = try? await nodeClient() else { return [] }
            return sendingMailboxChoices(try? await client.mailboxAssignments())
        }
        let service = CoreCalendarService(
            transport: calendarTransport, sendingMailboxes: .init(node: { _ in await nodeMailboxes() }, direct: { _ in [] }))
        return DeviceAccountModel(
            nodeAccountPage: page,
            plainpostSync: plainpostSync,
            isNodeAccount: memberAccountID(nodeAccounts) != nil,
            calendarAuthorityFactory: { try await coreCalendar(service) },
            calendarSendingMailboxesFactory: { await nodeMailboxes() },
            calendarAccountIDReader: { memberAccountID(nodeAccounts) },
            calendarService: service
        )
    }
    #endif

    #if os(macOS)
    /// The Mac's account. PlainpostService owns the Node session: the page's actions and the
    /// calendar's requests go to it over XPC, and the app holds no Node transport.
    /// `calendarTransport`: the app's reader core for calls and the service's writer core over the core-submit XPC
    /// for submits (P7-u1); nil leaves the Mac without a calendar (tests and previews).
    public static func production(
        serviceClient: (any PlainpostServiceClientProtocol)?,
        credentials: AccountCredentialStore,
        calendarTransport: CoreCalendarTransport? = nil
    ) -> DeviceAccountModel {
        let serviceClient: any PlainpostServiceClientProtocol = serviceClient ?? PlainpostServiceClient()
        let nodeAccounts = credentials.makeNodeAccountStore()
        let page = macNodeAccountPage(serviceClient: serviceClient, credentials: credentials)
        let nodeMailboxes: @Sendable () async -> [CalendarSendingMailbox] = {
            let sender = ServiceBrokeredNodeSender(serviceClient: serviceClient)
            let assignments: NodeSyncMailboxAssignmentsResult?
            do {
                let response = try await sender.send(method: "GET", path: "/v1/mailboxes/assignments", body: Data(), maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
                assignments = (200...299).contains(response.statusCode) ? try? NodeSyncCodec.decodeMailboxAssignmentsResult(response.body) : nil
            } catch {
                assignments = nil
            }
            return Self.sendingMailboxChoices(assignments)
        }
        let service = calendarTransport.map {
            CoreCalendarService(transport: $0, sendingMailboxes: .init(node: { _ in await nodeMailboxes() }, direct: { _ in [] }))
        }
        return DeviceAccountModel(
            nodeAccountPage: page,
            plainpostSync: macPlainpostSync(page: page, serviceClient: serviceClient, nodeAccounts: nodeAccounts),
            isNodeAccount: hasNodeAccount(credentials: credentials),
            calendarAuthorityFactory: {
                guard let service else { throw AccountRuntimeError.secretUnavailable }
                return try await coreCalendar(service)
            },
            calendarSendingMailboxesFactory: { await nodeMailboxes() },
            calendarAccountIDReader: { Self.memberAccountID(nodeAccounts) },
            calendarService: service
        )
    }

    /// The Mac's Node-account page. Every action goes to PlainpostService over XPC: the
    /// service owns the Node session, and the app has no Node transport of its own. The app
    /// creates the device identity first, since the service never creates one (§6.4).
    public static func macNodeAccountPage(
        serviceClient: any PlainpostServiceClientProtocol,
        credentials: AccountCredentialStore,
        authenticator: any LocalApprovalAuthenticating = LocalApprovalAuthenticatorFactory.defaultAuthenticator(),
        profileStore: any SyncNodeBootstrapProfileStoring = SyncNodeBootstrapProfileStore()
    ) -> NodeAccountPageModel {
        let page = NodeAccountPageModel(dependencies: .init(
            performer: ServiceNodeTrustPerformer(client: serviceClient),
            authenticator: authenticator,
            prepareIdentity: { _ = try credentials.loadOrCreateDeviceIdentity() },
            deviceLabel: Host.current().localizedName ?? "Mac",
            profileStore: profileStore,
            // Read in the app: a Mac with no Node account sends no trust XPC.
            localMembershipHint: NodeAccountPageModel.keychainHint(credentials.makeNodeAccountStore()),
            // The setup page's Reconnect: a chain this Mac still holds that lists it, unless the person chose Stop
            // Using; read in the app too.
            reconnectHint: { [nodeAccounts = credentials.makeNodeAccountStore()] in
                NodeAccountReconnect.offeredOnSetUpPage(credentials: credentials, nodeAccounts: nodeAccounts, platform: .macos)
            },
            recoverDevice: { key, origin, label, dropping, expected in
                let recovery = try NodeAccountRecovery(credentials: credentials, nodeAccounts: credentials.makeNodeAccountStore(), endpointStore: SyncNodeEndpointStore(accessGroup: PlainpostAccountSharedKeychain.accessGroup), platform: .macos)
                _ = try await recovery.recover(key: key, origin: origin, label: label, dropping: dropping, expectedNodeID: expected)
            },
            pendingRecovery: { try credentials.makeNodeAccountStore().loadPendingRecovery() != nil },
            resumeRecovery: {
                let recovery = try NodeAccountRecovery(credentials: credentials, nodeAccounts: credentials.makeNodeAccountStore(), endpointStore: SyncNodeEndpointStore(accessGroup: PlainpostAccountSharedKeychain.accessGroup), platform: .macos)
                return try await recovery.resume(confirmed: true) != nil
            },
            cancelRecovery: { try credentials.makeNodeAccountStore().clearPendingRecovery() }
        ))
        // Notifications (Batch 7): the app signs in with Apple and asks Plainpost's server;
        // the service talks to the Node. The Mac registers no push token of its own: it
        // shows its own alerts. Only Turn On reads the server's address.
        // Central is the bundle's; the selection older builds stored is dead data.
        CentralServerConfigurationResolver.removeStoredSelection(accessGroup: PlainpostAccountSharedKeychain.accessGroup)
        page.notificationsDriver = .production(configuredOrigin: {
            guard case .configured(let server) = CentralServerConfigurationResolver.resolve() else { return nil }
            return server.origin
        })
        return page
    }

    /// The Mac's Plainpost Sync flow. The app holds the one hosted Central client and its session
    /// (the service never builds one); it is made only when the flow first needs it, so a Mac that
    /// never turns Plainpost Sync on asks nothing. Genesis and the link go through the page's
    /// performer, the Node's `hosted` status through the service's Node session.
    /// The Mac's hosted session slot, in the app's own Keychain group (Rulings: the service never
    /// needs it, so it can't read it). Built once, when the flow first needs Central.
    static func macHostedSessionStore() -> KeychainHostedSessionStore {
        // Beta reset: a session an earlier build kept in the group the service shares is deleted
        // (signing in again makes a new one); a no-op once it is gone.
        try? KeychainHostedSessionStore(accessGroup: PlainpostAccountSharedKeychain.accessGroup).clear()
        return KeychainHostedSessionStore(accessGroup: PlainpostMacAppKeychain.accessGroup)
    }

    static func macPlainpostSync(page: NodeAccountPageModel, serviceClient: any PlainpostServiceClientProtocol, nodeAccounts: NodeAccountStore) -> PlainpostSyncModel {
        let central = PlainpostSyncCentral(
            origin: {
                guard case .configured(let server) = CentralServerConfigurationResolver.resolve() else { return nil }
                return server.origin
            },
            sessions: { macHostedSessionStore() }
        )
        let model = PlainpostSyncModel(page: page, dependencies: .init(
            central: { central.client() },
            centralOrigin: { central.configuredOrigin() },
            appleSignIn: { nonce in try await AppleStepUpSignIn.authorize(nonce: nonce).identityToken },
            // Passkeys for the build's relying party (PLAINPOST_PASSKEY_RP_ID); the window is the key one.
            passkeys: HostedPasskeyAuthorizer.bundled(),
            linkVerify: { try BootstrapKeyManifestStore.fromCore().verifyCentralDocument($0) },
            localNodeID: { memberNodeID(nodeAccounts) },
            hostedNodeState: {
                guard memberNodeID(nodeAccounts) != nil else { return nil }
                return try await NodeSyncClient(sender: ServiceBrokeredNodeSender(serviceClient: serviceClient)).status().hosted
            },
            platform: .macos,
            turnOnOffered: PlainpostSyncAvailability.isTurnOnOffered(),
            openURL: { url in
                #if os(macOS)
                NSWorkspace.shared.open(url)
                #endif
            }
        ))
        // The app's words follow whether this Mac's Node is Plainpost Sync's, remembered for the
        // next launch. A UI-acceptance launch (any PLAINPOST_ fixture variable) neither reads nor
        // writes it, so one fixture's hosted Node can't change the next one's words (as on iPhone).
        #if DEBUG
        let isFixtureLaunch = ProcessInfo.processInfo.environment.keys.contains { $0.hasPrefix("PLAINPOST_") }
        NodeWording.follow(model, persistingIn: isFixtureLaunch ? nil : .standard)
        #else
        NodeWording.follow(model, persistingIn: .standard)
        #endif
        return model
    }

    /// The Node of this device's membership, unless it was removed.
    nonisolated static func memberNodeID(_ store: NodeAccountStore) -> String? {
        guard let membership = try? store.loadActiveMembership(), !membership.removed else { return nil }
        return membership.nodeID.rawValue
    }

    /// Whether this Mac holds a Node account that isn't over.
    public nonisolated static func hasNodeAccount(credentials: AccountCredentialStore) -> Bool {
        memberAccountID(credentials.makeNodeAccountStore()) != nil
    }

    #endif

    /// The account ID of this device's membership, unless it was removed.
    nonisolated static func memberAccountID(_ store: NodeAccountStore) -> String? {
        guard let membership = try? store.loadActiveMembership(), !membership.removed else { return nil }
        return membership.accountID.rawValue
    }
}

extension View {
    /// What the main window does for this device's account: it reads the Sync Node page's
    /// state, prepares the calendar, and opens a shared `plainpost-join:` link in Join with
    /// a Code.
    public func deviceAccount(_ model: DeviceAccountModel) -> some View {
        task { await model.nodeAccountPage?.refresh() }
            .task { await model.prepareCalendarAuthority() }
            .nodeAccountJoinLinks(model.nodeAccountPage)
    }
}
