import Foundation
import os
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostUI

private let nodeClientLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-client")

/// The iPhone's Sync Node, run by its writer core (phase 6 plan, decisions 1, 4 and 22; P6-h1). It replaces the
/// iPhone's `NodeSessionBroker` and `DeviceNodeMailBridge`: the core's client (mirror, router, supervisor, switcher)
/// runs with `{policy: device, mirrorWindow: recentMessageLimit, foregroundOnly: true, approvedDelivery: false}`, and
/// every signed request goes through the core's lane, the only sequence owner in the process. Join and recovery build
/// their own session under the custody lease and then `invalidate()` the lanes.
///
/// The core runs one client per live membership (#76): each start hands it every live membership (`Sessions.memberships`,
/// custody's Node account ID is the membership's account ID), read again at each start, so a join, a recovery or a
/// leave needs no new handle: a membership left out stops, a new one starts, and with no live membership every client
/// stops. The app's own Node traffic, the trust page and a move follow the active membership; each membership's trust
/// monitor runs over its own client's lane.
///
/// The host ports go in before the first start (`attach`): the NodeSession custody (`CoreNodeSessionHost`) and the
/// switch's move flag (`CoreNodeSwitchHost`), which the client's parts ask as soon as they run. The account facts and
/// the switch's accounts are the core's own since CR-5.
public final class IOSCoreNodeClient: @unchecked Sendable {
    /// Where the custody comes from: the device's membership in production, a DEBUG fixture's own session.
    public struct Sessions: Sendable {
        public let host: CoreNodeSessionHost
        /// The Node account the core's client and its traffic name; nil without a live membership.
        public let nodeAccountID: @Sendable () -> String?
        /// Why custody refuses now, nil when it admits (logged once per change; the account rows show the Node as
        /// unreachable meanwhile).
        public let refusal: @Sendable () -> String?
        /// The Node the verified chain names (`.none` once this device left or was removed), nil while unreadable.
        public let trustedNode: @Sendable () async -> NodeSessionTrustedNode?
        /// Runs once on the writer core before the client's first start (a DEBUG fixture's route).
        public let prepareCore: (@Sendable (PlainpostCore) async throws -> Void)?
        /// The Node the membership names (its trust signals are this device's), nil without one.
        public let nodeID: @Sendable () -> String?
        /// Every live membership's client (`NodeClientStart{configs}`), the active one's first.
        public let memberships: @Sendable () -> [CoreNodeClientMembership]

        public init(
            host: CoreNodeSessionHost, nodeAccountID: @escaping @Sendable () -> String?,
            refusal: @escaping @Sendable () -> String?, trustedNode: @escaping @Sendable () async -> NodeSessionTrustedNode?,
            prepareCore: (@Sendable (PlainpostCore) async throws -> Void)? = nil,
            nodeID: @escaping @Sendable () -> String? = { nil },
            memberships: (@Sendable () -> [CoreNodeClientMembership])? = nil
        ) {
            self.nodeID = nodeID
            // Without a list, the one membership `nodeAccountID` and `nodeID` name (a DEBUG fixture's).
            self.memberships = memberships ?? {
                guard let account = nodeAccountID(), let node = nodeID() else { return [] }
                return [CoreNodeClientMembership(nodeAccountID: account, nodeID: node, config: .iPhone(membership: account))]
            }
            self.host = host
            self.nodeAccountID = nodeAccountID
            self.refusal = refusal
            self.trustedNode = trustedNode
            self.prepareCore = prepareCore
        }

        /// The device's Node account from the shared Keychain (`NodeAccountBrokerRuntime`).
        public static func nodeAccount(
            runtime: NodeAccountBrokerRuntime, credentials: AccountCredentialStore, endpointStore: SyncNodeEndpointStore
        ) -> Sessions {
            Sessions(
                host: .nodeAccount(runtime: runtime, credentials: credentials, endpointStore: endpointStore),
                nodeAccountID: { CoreNodeSessionHost.nodeAccountID(runtime: runtime) },
                refusal: {
                    switch runtime.readActiveMembership() {
                    case .none: return "noSession"
                    case .unreadable: return "unreadable"
                    case .member(let membership):
                        if membership.removed { return "notAdmitted" }
                        do {
                            _ = try runtime.check(membership)
                            return nil
                        } catch NodeSessionBrokerError.notAdmitted {
                            return "notAdmitted"
                        } catch NodeSessionBrokerError.unavailable {
                            // The identity or trust head didn't read now: not "no session".
                            return "unreadable"
                        } catch {
                            return "noSession"
                        }
                    }
                },
                trustedNode: {
                    switch runtime.readActiveMembership() {
                    case .member(let membership): return await runtime.trustedNode(membership)
                    case .unreadable: return nil
                    case .none: return NodeSessionTrustedNode.none
                    }
                },
                nodeID: {
                    guard let membership = runtime.activeMembership(), !membership.removed else { return nil }
                    return membership.nodeID.rawValue
                },
                memberships: {
                    runtime.liveMemberships().map { membership in
                        CoreNodeClientMembership(
                            nodeAccountID: membership.accountID.rawValue, nodeID: membership.nodeID.rawValue.lowercased(),
                            config: .iPhone(membership: membership.accountID.rawValue,
                                            audience: CoreNodeClientConfig.audience(of: membership, credentials: credentials)))
                    }
                }
            )
        }
    }

    public let sessions: Sessions
    /// The device's Node account (membership, trust chain, the removal signal): production only.
    public let nodeAccount: NodeAccountBrokerRuntime?
    private let credentials: AccountCredentialStore?
    private let endpointStore: SyncNodeEndpointStore?

    private let lock = NSLock()
    private var core: PlainpostCore?
    /// The app DB the host ports answer from: which accounts are Node-backed, for the release of a former Node's.
    private var mailStore: SQLiteMailStore?
    private var current: (nodeAccountID: String, client: CoreNodeClient, facade: CoreNodeClientFacade)?
    private var committed: (@Sendable ([AccountID]) async -> Void)?
    private var vaultOpenSent = false
    private var importedFor: Set<String> = []
    private var lastRefusal: String??
    /// Each live membership's trust monitor, by its account ID.
    private var monitors: [String: (key: String, monitor: NodeAccountTrustMonitor)] = [:]
    private let monitorFailures = NodeAccountTrustMonitorFailures()
    private var observing = false
    private var trustObserver: (@Sendable (CoreNodeTrustSignals.Action) -> Void)?
    private var commits = 0

    public init(sessions: Sessions, nodeAccount: NodeAccountBrokerRuntime? = nil,
                credentials: AccountCredentialStore? = nil, endpointStore: SyncNodeEndpointStore? = nil) {
        self.sessions = sessions
        self.nodeAccount = nodeAccount
        self.credentials = credentials
        self.endpointStore = endpointStore
    }

    /// The production client: the membership in the shared Keychain, iPhone platform.
    public static func production(credentials: AccountCredentialStore, endpointStore: SyncNodeEndpointStore) -> IOSCoreNodeClient {
        let runtime = NodeAccountBrokerRuntime(credentials: credentials, endpointStore: endpointStore, platform: .ios)
        return IOSCoreNodeClient(
            sessions: .nodeAccount(runtime: runtime, credentials: credentials, endpointStore: endpointStore),
            nodeAccount: runtime, credentials: credentials, endpointStore: endpointStore)
    }

    // MARK: Attaching to the writer core

    /// Installs the host ports on the writer core and feeds the client the engine's events. Before the first start;
    /// repeating it (a new runtime, the same core) replaces the store the ports answer from.
    ///
    /// - Parameter moving: whether a move (or Sign In Again) is giving the Node an account now: the core's switch
    ///   passes leave every account alone meanwhile.
    public func attach(
        engine: IOSCoreMailEngine, store: SQLiteMailStore,
        moving: @escaping @Sendable () async -> Bool
    ) {
        attach(core: engine.core, store: store, moving: moving) { observer in
            engine.engine.observeEvents(observer)
        }
    }

    /// `attach` on a writer core; `observeEvents` subscribes to its events (nil: none, as in a test that waits on
    /// passes instead).
    public func attach(
        core newCore: PlainpostCore, store: SQLiteMailStore,
        moving: @escaping @Sendable () async -> Bool,
        observeEvents: ((@escaping @Sendable (CoreAPIV1.CoreEvent) -> Void) -> Void)?
    ) {
        CoreNodeSessionHost.install(sessions.host)
        lock.withLock { mailStore = store }
        CoreNodeSwitchHost.install(CoreNodeSwitchHost(moving: moving))
        let startObserving: Bool = lock.withLock {
            if core !== newCore { core = newCore; current = nil; vaultOpenSent = false }
            defer { observing = true }
            return !observing
        }
        if startObserving, let observeEvents {
            observeEvents { [weak self] event in self?.observe(event) }
        }
        // A device the verified chain removed releases the Node's accounts at once.
        nodeAccount?.removal.set { [weak self] in
            Task { [weak self] in await self?.releaseAccountsOfFormerNode() }
        }
        // A membership newly found missing: the Sync Node page and the banner read it now, not at the next launch.
        nodeAccount?.membershipMissing.set { MailStoreChangeSignal.post(scope: .accounts) }
    }

    /// The writer core this client runs on, once attached.
    public var writerCore: PlainpostCore? { lock.withLock { core } }

    /// What the runtime gets (`IOSLocalMailRuntimeDependencies(nodeClient:)`).
    public var handle: NodeClientHandle {
        NodeClientHandle(facade: Facade(owner: self), appSender: AppSender(owner: self), nodeSearch: { [self] request in
            // Runs directly on the writer core so both Sync Node and windowed Direct accounts search even when
            // no Sync Node membership is enrolled on this iPhone.
            if let core = writerCore {
                return try await InProcessCoreNodeTransport(core: core).submitResponse(.nodeSearch(request))
            }
            return try await client().app.search(request)
        }, userRecordSync: { [self] force in
            // The current membership's Node account (P6-u4); without one there is no Node to sync with.
            try await client().app.syncUserRecords(force: force)
        }, appSenderForNode: { [self] nodeID in
            // The membership whose Node serves the account (#76): its own client's lane, caller `app`.
            guard let core = writerCore, let membership = liveMembership(nodeID: nodeID) else { return nil }
            return CoreNodeClient(transport: InProcessCoreNodeTransport(core: core), nodeAccountID: membership).app.sender
        }, nodeOverview: { [self] nodeID in
            // The Sync Node page's chosen membership (#76): the core reads that Node on its own client's lane.
            try await client().app.overview(nodeID: nodeID)
        })
    }

    /// The host's signed traffic (caller `service`) of the active membership: moves, Sign In Again, the trust actions.
    public var hostSender: CoreNodeHostSender {
        get throws { CoreNodeHostSender(host: try client().host) }
    }

    /// The signed traffic of the membership whose account ID is `nodeAccountID`: its trust monitor's, and the trust
    /// actions' for a membership the page chose (#76).
    public func hostSender(nodeAccountID: String) throws -> CoreNodeHostSender {
        guard let core = writerCore else { throw NodeSessionBrokerError.unavailable }
        return CoreNodeHostSender(host: CoreNodeClient(transport: InProcessCoreNodeTransport(core: core), nodeAccountID: nodeAccountID).host)
    }

    /// The app's view of the Node (caller `app`): the calendar, the Node's status.
    public var appSender: any NodeSessionRequestSending { AppSender(owner: self) }

    /// Join or recovery changed the session (or released the custody lease): every lane is admitted again.
    public func invalidate() async {
        guard let client = try? client() else { return }
        try? await client.host.invalidate()
    }

    // MARK: Client lifecycle

    /// Starts one client per live membership (the iPhone's config; #76). Without a live membership it stops and
    /// forgets the clients still running for former ones and releases the accounts of the Nodes this device no
    /// longer trusts; with some, an ended membership's Node's accounts are released beside the live ones.
    public func start() async throws {
        logRefusalIfChanged()
        guard let nodeAccountID = sessions.nodeAccountID(), let facade = try? facade(for: nodeAccountID) else {
            if let previous = lock.withLock({ current }) { try? await previous.client.host.start([]) }
            await releaseAccountsOfFormerNode()
            return
        }
        let memberships = sessions.memberships()
        try await prepare(memberships: memberships, client: facade.client)
        try await facade.startClient()
        for membership in memberships { trustMonitor(nodeAccountID: membership.nodeAccountID)?.signal() }
        if nodeAccount != nil { await releaseAccountsOfFormerNode() }
    }

    /// Stops every client (each keeps its config, so a BGTask's `RunFor` or a push wake still mirrors once).
    public func stop() async throws {
        guard let current = lock.withLock({ current }) else { return }
        try await current.facade.stopClient()
    }

    /// A push wake in the background: the clients get their configs (started and, unless the app came back
    /// meanwhile, stopped again by the caller), then one mirror pass on every client that must end before `deadline`
    /// (a push doesn't say which Node sent it).
    public func mirrorPass(before deadline: Date) async -> Bool {
        guard let client = try? client() else { return false }
        return (try? await client.host.mirrorPass(before: deadline)) ?? false
    }

    /// A push wake from one Node (`nodeID`, the push's producer, #76): the pass runs on that membership's client only.
    /// A Node no live membership names, or none, passes on every client.
    public func mirrorPass(before deadline: Date, nodeID: String?) async -> Bool {
        guard let nodeID, let runtime = nodeAccount, let core = writerCore,
              let membership = runtime.liveMemberships().first(where: { $0.nodeID.rawValue.lowercased() == nodeID.lowercased() })
        else { return await mirrorPass(before: deadline) }
        let host = CoreNodeClient(transport: InProcessCoreNodeTransport(core: core), nodeAccountID: membership.accountID.rawValue).host
        return (try? await host.mirrorPass(before: deadline, onlyThisMembership: true)) ?? false
    }

    /// The account ID of the live membership whose Node is `nodeID`, nil without one.
    public func liveMembership(nodeID: String) -> String? {
        nodeAccount?.liveMemberships().first { $0.nodeID.rawValue.lowercased() == nodeID.lowercased() }?.accountID.rawValue
    }

    /// Whether `nodeAccountID` is a live membership's account ID.
    public func isLiveMembership(_ nodeAccountID: String) -> Bool {
        nodeAccount?.liveMemberships().contains { $0.accountID.rawValue == nodeAccountID } == true
    }

    /// How many mirror passes on this core committed or removed mail (`NodeMirrorCommitted`): a push wake compares it
    /// before and after its pass to say whether it got new data.
    public var mirrorCommits: Int { lock.withLock { commits } }

    /// A BGTask in a process that never started the client: gives it its config without leaving it running, so the
    /// core's `RunFor` participant mirrors once in the window.
    public func configureForBackground() async {
        guard lock.withLock({ current == nil }) else { return }
        try? await start()
        try? await stop()
    }

    /// Once per core: the vault is open on the iPhone (no lockdown), and the pending switches Swift kept go to the
    /// core under each membership.
    private func prepare(memberships: [CoreNodeClientMembership], client: CoreNodeClient) async throws {
        let ids = memberships.map(\.nodeAccountID)
        let (sendVault, importNeeded) = lock.withLock { () -> (Bool, [String]) in
            defer { vaultOpenSent = true; importedFor.formUnion(ids) }
            return (!vaultOpenSent, ids.filter { !importedFor.contains($0) })
        }
        if sendVault {
            if let prepareCore = sessions.prepareCore, let core = writerCore { try await prepareCore(core) }
            try await client.host.setVaultOpen(true, lockdown: false)
        }
        guard let core = writerCore else { return }
        for nodeAccountID in importNeeded {
            do {
                try await NodePendingSwitchImport.run(
                    store: NodePendingSwitchStore(plainpostAccountID: "device"), plainpostAccountID: nodeAccountID,
                    submit: { request in try await core.submit(request) })
            } catch {
                // Kept in the defaults: the next launch tries again.
                _ = lock.withLock { importedFor.remove(nodeAccountID) }
                nodeClientLogger.error("pending switch import failed: \(String(describing: error), privacy: .public)")
            }
        }
    }

    /// The Nodes this iPhone's memberships left (the verified chain removed it, it erased that Node, or the person
    /// chose Stop Using): their Node-backed accounts are released, back to Direct when signed in here, else removed
    /// with their mail (`CoreNodeFormerRelease`: one ended membership's Node at a time while another stays live, every
    /// former Node's once none does). A membership that is merely missing releases nothing
    /// (`NodeAccountBrokerRuntime.formerNodeRelease`, the Mac service's decision too). The core's switcher releases
    /// the accounts of another Node itself while the clients run.
    public func releaseAccountsOfFormerNode() async {
        guard let core = writerCore else { return }
        let host = CoreNodeClient(transport: InProcessCoreNodeTransport(core: core), nodeAccountID: sessions.nodeAccountID() ?? "").host
        if let runtime = nodeAccount {
            guard let store = lock.withLock({ mailStore }) else { return }
            let sources: [AccountMailSource]
            do {
                sources = try store.mailSources()
            } catch {
                // Never "none": with no Node-backed accounts the decision forgets a recorded Stop Using.
                nodeClientLogger.error("release of a former Node's accounts: mail sources didn't read: \(String(describing: error), privacy: .public)")
                return
            }
            _ = await CoreNodeFormerRelease.run(runtime: runtime, sources: sources) { nodeID, erased in
                try await host.releaseNodeAccounts(nodeID: nodeID, erasedNodeIDs: erased)
            }
            return
        }
        // A DEBUG fixture's own session: its trusted Node decides.
        guard case .some(.none) = await sessions.trustedNode() else { return }
        do {
            let released = try await host.releaseNodeAccounts(nodeID: nil)
            if !released.failed.isEmpty {
                nodeClientLogger.error("release of a former Node's accounts left \(released.failed.count, privacy: .public) for later")
            }
        } catch {
            nodeClientLogger.error("release of a former Node's accounts failed: \(String(describing: error), privacy: .public)")
        }
    }

    /// What Reconnect needs to pick the right chain (`NodeAccountReconnect.Evidence.local`); nil when the app DB's
    /// sources don't read.
    public func reconnectEvidence(defaults: UserDefaults = .standard) -> NodeAccountReconnect.Evidence? {
        guard let store = lock.withLock({ mailStore }) else { return nil }
        return try? NodeAccountReconnect.Evidence.local(store: store, defaults: defaults)
    }

    /// The addresses this iPhone has through each Node, for the Sync Node page's membership list
    /// (`NodeMembershipList`); nil before the app DB opened or while it doesn't read.
    public func addressesByNode() -> [String: [String]]? {
        guard let store = lock.withLock({ mailStore }) else { return nil }
        return NodeMembershipList.local(store: store)
    }

    /// Each Node's client status, for the page's membership list (`NodeMembershipList.statusByNode`); nil before the
    /// app DB opened or while it doesn't read.
    public func statusByNode() -> [String: String]? {
        guard let store = lock.withLock({ mailStore }) else { return nil }
        return NodeMembershipList.statusByNode(store: store)
    }

    // MARK: Join and recovery

    /// Runs a join or a recovery (which build their own session) holding the custody lease of the current session's
    /// record, so the core's lane parks that Node meanwhile instead of sending on a sequence being replaced; it waits
    /// while a lane request holds the lease (it settles within its slot). Afterwards the lanes are invalidated so they
    /// resume on the new session at once. Without a current session there is nothing to lease.
    public func withCustodyLease(_ holder: SyncNodeCustodyLease.Holder, _ body: @Sendable () async throws -> Void) async throws {
        guard let runtime = nodeAccount, let endpointStore, let membership = runtime.activeMembership(), !membership.removed,
              let persisted = try? endpointStore.loadReference(
                accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch)
        else {
            try await body()
            await invalidate()
            return
        }
        defer { Task { await self.invalidate() } }
        for _ in 0..<300 {
            do {
                try await endpointStore.withLease(persisted.reference, holder: holder) { try await body() }
                return
            } catch let held as SyncNodeCustodyLease.Held where held.holder == .lane {
                try await Task.sleep(for: .milliseconds(100))
            }
        }
        throw NodeSessionBrokerError.unavailable
    }

    // MARK: The switch

    /// The switch half of a move (`AttachNodeAccount`, P6-sw) to the active membership's Node (the one a move gave
    /// the account to): admission, the pending record and the switch now when the Node's copy is ready. The clients
    /// are started first, so the switcher has that membership's Node side.
    public func attach(_ accountID: AccountID, email: String?, nodeAccountID named: String? = nil) async -> NodeAccountMove.AttachOutcome {
        try? await start()
        // The membership the move gave the account to (#76): the one the page chose, else the active one.
        let target = named.flatMap { isLiveMembership($0) ? $0 : nil } ?? (named == nil ? sessions.nodeAccountID() : nil)
        guard let core = writerCore, let nodeAccountID = target else {
            return .failed(message: "\(PlainpostNodeWording.process.yourNameCapitalized) isn’t available right now.", code: nil)
        }
        return await NodeAccountMove.attach(accountID, email: email, nodeAccountID: nodeAccountID, core: CoreNodeAccountAttach.core(core))
    }

    /// The pending switches and the accounts the Node no longer lists (`NodeSwitchDiagnosis`), for the account
    /// rows; nil when the core can't say now.
    public func switchDiagnosis() async -> CoreAPIV1.NodeSwitchDiagnosisResult? {
        guard let core = writerCore,
              case .nodeSwitchDiagnosisResult(let result) = try? await core.submit(.nodeSwitchDiagnosis(.init()))
        else { return nil }
        return result
    }

    /// The pending switches as the account rows show them (`SyncNodeAccountMoveModel`'s states), worded as the
    /// Swift switch worded them; nil when the core can't say now.
    public func pendingSwitchStates(
        emails: [AccountID: String]
    ) async -> [AccountID: SyncNodeAccountMoveModel.PendingSwitch]? {
        guard let diagnosis = await switchDiagnosis() else { return nil }
        var states: [AccountID: SyncNodeAccountMoveModel.PendingSwitch] = [:]
        for entry in diagnosis.pending {
            let accountID = AccountID(entry.accountID)
            switch entry.state {
            case .waiting: states[accountID] = .waiting
            case .switching: states[accountID] = .switching
            case .problem:
                if let problem = entry.problem {
                    states[accountID] = .problem(NodeAccountMoveMessages.message(for: problem, email: emails[accountID]),
                                                 code: problem.reportCode ? problem.code : nil)
                } else {
                    states[accountID] = .problem(NodeAccountMove.genericFailureMessage(email: emails[accountID]), code: nil)
                }
            }
        }
        return states
    }

    // MARK: Events

    /// Told each trust action the lane's answers asked for (diagnostics and tests).
    public var trustActionObserver: (@Sendable (CoreNodeTrustSignals.Action) -> Void)? {
        get { lock.withLock { trustObserver } }
        set { lock.withLock { trustObserver = newValue } }
    }

    /// A Node answer the core's lane saw that may mean this iPhone's trust moved (`NodeTrustSignal`, P6-h2's per-answer
    /// check): a 401, a `403 device-removed`, a delta page's `trustHeadChanged` sync the chain now; a status head is
    /// compared with this device's. As the Swift session's response observer did, so a removal or a moved head is
    /// noticed on the next answer, not at the next start.
    ///
    /// The signal goes to the membership of the Node that answered (#76: a client per membership).
    func trustSignal(_ signal: CoreAPIV1.NodeTrustSignal) {
        let membership = sessions.memberships().first { $0.nodeID.lowercased() == signal.nodeID.lowercased() }
        let action = CoreNodeTrustSignals.action(for: signal, membershipNodeID: membership?.nodeID ?? sessions.nodeID())
        lock.withLock { trustObserver }?(action)
        guard action != .ignore,
              let monitor = membership.map({ trustMonitor(nodeAccountID: $0.nodeAccountID) }) ?? trustMonitor() else { return }
        CoreNodeTrustSignals.apply(action, to: monitor)
    }

    func observe(_ event: CoreAPIV1.CoreEvent) {
        if case .nodeMirrorCommitted = event { lock.withLock { commits += 1 } }
        if case .nodeTrustSignal(let signal) = event {
            trustSignal(signal)
            return
        }
        if case .nodeClientState(let state) = event {
            logRefusalIfChanged()
            // A changed status may be a changed trust chain (401, a removal): that membership's monitor checks it.
            if state.status == .reconnectRequired || state.status == .noNode { trustMonitor(nodeAccountID: state.nodeAccountID)?.signal() }
        }
        lock.withLock { current?.facade }?.observe(event)
    }

    /// The custody refusal (P6-h0 review): `NodeClientState` names none, so the host logs it once per change, and
    /// the account rows show the Node as unreachable while it lasts.
    private func logRefusalIfChanged() {
        let refusal = sessions.refusal()
        let changed: Bool = lock.withLock {
            if case .some(let last) = lastRefusal, last == refusal { return false }
            lastRefusal = .some(refusal)
            return true
        }
        guard changed else { return }
        if let refusal {
            nodeClientLogger.notice("node_client_custody_refused refusal=\(refusal, privacy: .public)")
        } else {
            nodeClientLogger.notice("node_client_custody_admitted")
        }
    }

    var custodyRefuses: Bool { sessions.refusal() != nil }

    // MARK: The trust monitor

    /// The active membership's trust monitor (the trust page's).
    public func trustMonitor() -> NodeAccountTrustMonitor? {
        sessions.nodeAccountID().flatMap { trustMonitor(nodeAccountID: $0) }
    }

    /// A live membership's trust monitor (one per membership, over its own client's lane): it syncs the verified chain
    /// when the clients start, when its client reports its Node needs reconnecting, and when the trust page asks; a
    /// verified removal fires the release. One that can't be made now (the device identity or the trust store didn't
    /// read) is logged and tried again on the next ask, as the Mac's is.
    public func trustMonitor(nodeAccountID: String) -> NodeAccountTrustMonitor? {
        guard let runtime = nodeAccount, let credentials, let endpointStore,
              let membership = runtime.liveMemberships().first(where: { $0.accountID.rawValue == nodeAccountID }),
              let sender = try? hostSender(nodeAccountID: nodeAccountID) else { return nil }
        let key = [membership.accountID.rawValue, membership.deviceID.rawValue, membership.nodeID.rawValue].joined(separator: "/")
        if let existing = lock.withLock({ monitors[nodeAccountID]?.key == key ? monitors[nodeAccountID]?.monitor : nil }) { return existing }
        let trust: AccountTrustCoordinator
        do {
            guard let identity = try credentials.loadExistingDeviceIdentity() else { throw AccountRuntimeError.secretUnavailable }
            trust = try credentials.makeTrustCoordinator(
                accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: identity)
        } catch {
            if monitorFailures.failed() {
                nodeClientLogger.error("node_trust_monitor_unavailable error=\(String(reflecting: error), privacy: .public)")
            }
            return nil
        }
        monitorFailures.succeeded()
        let removal = runtime.removal
        let created = NodeAccountTrustMonitor(
            membership: membership, trust: trust, nodeAccounts: credentials.makeNodeAccountStore(), endpointStore: endpointStore
        ) { outcome in
            if case .removed = outcome { removal.fire() }
        }
        created.attach(sender)
        return lock.withLock {
            if let existing = monitors[nodeAccountID], existing.key == key { return existing.monitor }
            monitors[nodeAccountID] = (key, created)
            return created
        }
    }

    // MARK: The current client

    /// The client of the current membership (or of the last one when there is none now).
    func client() throws -> CoreNodeClient {
        if let nodeAccountID = sessions.nodeAccountID() { return try facade(for: nodeAccountID).client }
        if let current = lock.withLock({ current }) { return current.client }
        throw NodeSessionBrokerError.noActiveSession
    }

    /// The facade of the current membership, made when it changed. The intents need none: they run on the core's
    /// router whatever the membership (`anyFacade`).
    private func facade(for nodeAccountID: String) throws -> CoreNodeClientFacade {
        try lock.withLock {
            if let current, current.nodeAccountID == nodeAccountID { return current.facade }
            guard let core else { throw NodeSessionBrokerError.unavailable }
            let client = CoreNodeClient(transport: InProcessCoreNodeTransport(core: core), nodeAccountID: nodeAccountID)
            let facade = CoreNodeClientFacade(client: client, config: .iPhone(membership: nodeAccountID), memberships: sessions.memberships)
            if let committed { Task { await facade.setMirrorCommitted(committed) } }
            current = (nodeAccountID, client, facade)
            return facade
        }
    }

    private func anyFacade() throws -> CoreNodeClientFacade {
        if let nodeAccountID = sessions.nodeAccountID() { return try facade(for: nodeAccountID) }
        if let current = lock.withLock({ current }) { return current.facade }
        return try facade(for: "")
    }

    fileprivate func setCommitted(_ handler: (@Sendable ([AccountID]) async -> Void)?) async {
        let facade = lock.withLock { () -> CoreNodeClientFacade? in
            committed = handler
            return current?.facade
        }
        await facade?.setMirrorCommitted(handler)
    }

    /// `NodeClientFacade` over the current membership's client.
    struct Facade: NodeClientFacade {
        let owner: IOSCoreNodeClient

        func startClient() async throws { try await owner.start() }
        func stopClient() async throws { try await owner.stop() }

        @discardableResult
        func wakeMirror(urgent: Bool) async throws -> Bool {
            guard let current = owner.lock.withLock({ owner.current }) else { return false }
            return try await current.facade.wakeMirror(urgent: urgent)
        }

        func mirrorPasses() async throws -> DeviceNodeMirrorPasses? {
            guard let current = owner.lock.withLock({ owner.current }) else { return nil }
            return try await current.facade.mirrorPasses()
        }

        func mirrorReportsUnreachable() async -> Bool? {
            if owner.custodyRefuses { return true }
            guard let current = owner.lock.withLock({ owner.current }) else { return nil }
            return await current.facade.mirrorReportsUnreachable()
        }

        func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> NodeClientDispatch {
            try await owner.anyFacade().perform(kind, messageID: messageID, folder: folder)
        }

        func saveDraft(_ draftID: DraftID, sendLater: NodeClientSendLaterSave?) async throws -> NodeClientDispatch {
            try await owner.anyFacade().saveDraft(draftID, sendLater: sendLater)
        }

        func send(_ draftID: DraftID) async throws -> NodeClientDispatch {
            try await owner.anyFacade().send(draftID)
        }

        func setMirrorCommitted(_ handler: (@Sendable ([AccountID]) async -> Void)?) async {
            await owner.setCommitted(handler)
        }

        /// The switcher's diagnosis: an account the Node dropped shows "no longer on the Node", not just its mail.
        func unlistedAccounts() async -> Set<AccountID> {
            Set((await owner.switchDiagnosis()?.unlisted ?? []).map { AccountID($0) })
        }

        /// An account the Node holds but can't serve shows a problem, not a silent stop.
        func unavailableAccounts() async -> Set<AccountID> {
            Set((await owner.switchDiagnosis()?.unavailable ?? []).map { AccountID($0) })
        }
    }

    /// The app's Node sender over the current membership's client (`NodeProxyRequest`, caller `app`).
    struct AppSender: NodeSessionRequestSending {
        let owner: IOSCoreNodeClient

        func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
            let client: CoreNodeClient
            do { client = try owner.client() } catch { throw NodeSessionError.nodeUnreachable }
            return try await client.app.sender.send(method: method, path: path, body: body, maximumResponseBytes: maximumResponseBytes)
        }
    }
}

#if DEBUG
extension IOSCoreNodeClient {
    /// The iPhone's UI fixtures' Sync Node (DEBUG): the core's real lane, custody and client, with the wire served
    /// by an in-app fixture Node (`serve`, e.g. `DebugTwoAccountNodeSender`) through `DebugRouteNodeToHost`. The
    /// custody is a fresh software identity and session record in memory, admitted read-write, for the Node
    /// `nodeID` at `endpoint` (https://host:port). The writer core must run with debugHooks. `member` says whether
    /// the device holds its membership now (a test's lost, then reconnected, one): without it the client names no
    /// Node account, as `start()` finds after a loss.
    public static func debugFixture(
        nodeID: String, endpoint: String, member: @escaping @Sendable () -> Bool = { true },
        serve: @escaping @Sendable (_ method: String, _ path: String, _ body: Data) async throws -> NodeHTTPResponse
    ) throws -> IOSCoreNodeClient {
        let accountID = "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f"
        let clientID = try AccountDeviceID("1e1e1e1e-1e1e-4e1e-8e1e-1e1e1e1e1e1e")
        let reference = try SyncNodeEndpointReference(
            accountID: try PlainpostAccountID(accountID), nodeID: try AccountDeviceID(nodeID),
            trustEpoch: try AccountTrustEpoch(wire: "1"), endpointCiphertext: Data(repeating: 1, count: 48))
        let store = try SyncNodeEndpointStore(secretStore: InMemoryAccountSecretStore(), service: "debug-fixture-node")
        try store.save(reference: reference, session: try SyncNodeStoredSession.joined(), clientID: clientID)
        let custody = try NodeSessionCustody(
            reference: reference, clientID: clientID, endpoint: try NodeEndpointURL(endpoint), store: store,
            identity: try AccountDeviceIdentity.generate())
        let host = URL(string: endpoint)?.host ?? endpoint
        // The answerer is in place before any core asks: a core opening on a store that already has the Node's
        // accounts (its calendar, its client's config) reaches for the Node before this client is first started.
        CoreHostRequests.install(debugNodeHTTPFamily, debugNodeHTTPAnswer(serve))
        let sessions = Sessions(
            host: CoreNodeSessionHost { nodeAccountID in
                guard member(), nodeAccountID == accountID else { return .none }
                return .init(admission: .readWrite(binding: "debug-fixture/\(accountID)"), custody: custody)
            },
            nodeAccountID: { member() ? accountID : nil },
            refusal: { member() ? nil : "noSession" },
            trustedNode: { member() ? .node(nodeID.lowercased()) : NodeSessionTrustedNode.none },
            prepareCore: { core in
                CoreHostRequests.install(debugNodeHTTPFamily, debugNodeHTTPAnswer(serve))
                _ = try await core.submit(.debugRouteNodeToHost(.init(host: host)))
            },
            // The fixture's one membership (#76): without its Node the default list is empty and start() runs no client.
            nodeID: { member() ? nodeID.lowercased() : nil })
        return IOSCoreNodeClient(sessions: sessions)
    }

    /// Routes `endpoint`'s host to the fixture Node on `core` at once (a bounded call, not a submit): done as the
    /// writer core opens, before its calendar or a client started from a kept store's config can dial the real
    /// network for the fixture's made-up host and back the Node's lane off.
    public static func debugRouteFixtureNode(on core: PlainpostCore, endpoint: String) throws {
        let host = URL(string: endpoint)?.host ?? endpoint
        _ = try core.call(.debugRouteNodeToHost(.init(host: host)))
    }

    private static func debugNodeHTTPAnswer(
        _ serve: @escaping @Sendable (_ method: String, _ path: String, _ body: Data) async throws -> NodeHTTPResponse
    ) -> CoreHostRequests.Answer {
        { request in
            guard case .debugNodeHTTP(let http) = request, let body = Data(base64Encoded: http.body) else {
                throw CoreHostRequests.Unavailable(description: "not a DebugNodeHTTP request")
            }
            let response = try await serve(http.method, http.path, body)
            return .debugNodeHTTPResult(.init(
                status: response.statusCode,
                headers: response.headers.sorted { $0.key < $1.key }.prefix(64).map { .init(name: $0.key, value: $0.value) },
                body: response.body.base64EncodedString()))
        }
    }

    /// The fixture Node's wire, answered by the app (`DebugRouteNodeToHost`).
    static let debugNodeHTTPFamily = CoreHostRequests.Family(
        name: "debugNodeHTTP", unavailable: "no fixture Node is installed in this process",
        // Its requests stand for the network: a slow fixture Node holds up no other host request.
        answersConcurrently: true
    ) { request in
        if case .debugNodeHTTP = request { return true }
        return false
    }
}
#endif
