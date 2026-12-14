import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostProtocolTypes
import os

private let serviceNodeClientLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "service-node-client")

/// The Mac service's host of the core's Node clients (phase 6 plan, decisions 4 and 18; P6-h2; #76). The mirrors, the
/// intent router, the reachability supervisors and the switcher run in the writer core (`NodeClientStart` with one
/// `CoreNodeClientConfig.mac` per live membership: production policy, whole histories, approved delivery); this actor
/// only does what the core asks of a host:
///
/// - starts one client per live membership (`NodeAccountBrokerRuntime.liveMemberships`), again whenever that set
///   changes (a join, a recovery, a removal: a membership left out stops), and stops them at shutdown;
/// - tells them whether intents may dispatch (`NodeClientSetVaultOpen`: the vault open and no lockdown running);
/// - runs each membership's trust monitor over its own client's lane (`CoreNodeHostSender`): at start, on every lane
///   answer from that membership's Node that says the trust may have moved (`NodeTrustSignal`), every 15 minutes, and
///   when that client reports `reconnectRequired`; a verified removal ends the session and releases that Node's
///   accounts;
/// - releases the accounts of a former Node (`CoreNodeFormerRelease`: one ended membership's Node at a time, every
///   former Node's once none is live), which the core's switcher can't tell from a session not restored yet;
/// - imports the pending switches Swift recorded before the switch (`NodePendingSwitchImport`), once per membership;
/// - logs a custody refusal (`reconnectRequired`, `updateRequired`) once per change and membership, as the status
///   line shows it.
///
/// The app's own Node traffic, the wording and the trust actions follow the active membership (`facade`); the page
/// lists every membership with its Node's status.
actor ServiceNodeClient {
    typealias Submit = @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result

    private let core: PlainpostCore
    private let runtime: NodeAccountBrokerRuntime
    private let credentials: AccountCredentialStore
    private let endpointStore: SyncNodeEndpointStore
    private let store: SQLiteMailStore
    private let defaults: UserDefaults
    private let interval: Duration
    private let trustInterval: Duration
    /// After a mirror pass committed mail (`NodeMirrorCommitted`): the new-mail rule step and the app's post-sync
    /// work (`PlainpostNodeMirrorSignal`), as the Swift loop's `afterMirroring` did. The core already dispatched the
    /// changes waiting for the mirror to link their messages.
    private let mirrorCommitted: @Sendable ([String]) async -> Void

    /// The active membership's facade (its Node account names the app's traffic), nil while no membership is live.
    private(set) var facade: CoreNodeClientFacade?
    /// The live memberships the core's clients were last started with, in store order.
    private var started: [CoreNodeClientMembership]?
    private var vault: (open: Bool, lockdown: Bool) = (false, false)
    /// `NodeClientSetVaultOpen` to the core (tests record it).
    private let sendVault: @Sendable (CoreNodeClient.Host, Bool, Bool) async throws -> Void
    private var timer: Task<Void, Never>?
    private var trustTimer: Task<Void, Never>?
    /// Each live membership's trust monitor, by its account ID.
    private var monitors: [String: (key: String, value: NodeAccountTrustMonitor)] = [:]
    private let monitorFailures = NodeAccountTrustMonitorFailures()
    /// Each client's last reported status, by Node account.
    private var lastStatus: [String: CoreAPIV1.NodeClientStateStatus] = [:]
    private var imported: Set<String> = []
    /// The facades of earlier memberships observe nothing once replaced.
    private var observing = false

    init(
        core: PlainpostCore, runtime: NodeAccountBrokerRuntime, credentials: AccountCredentialStore,
        endpointStore: SyncNodeEndpointStore, store: SQLiteMailStore, defaults: UserDefaults = .standard,
        interval: Duration = .seconds(60), trustInterval: Duration = .seconds(900),
        mirrorCommitted: @escaping @Sendable ([String]) async -> Void = { _ in },
        sendVault: (@Sendable (CoreNodeClient.Host, Bool, Bool) async throws -> Void)? = nil
    ) {
        self.mirrorCommitted = mirrorCommitted
        self.sendVault = sendVault ?? { host, open, lockdown in try await host.setVaultOpen(open, lockdown: lockdown) }
        self.core = core
        self.runtime = runtime
        self.credentials = credentials
        self.endpointStore = endpointStore
        self.store = store
        self.defaults = defaults
        self.interval = interval
        self.trustInterval = trustInterval
    }

    /// The active membership's client's host entry point (caller `service`), nil without a live membership.
    var host: CoreNodeClient.Host? { facade?.client.host }

    /// The host entry point of the membership whose account ID is `nodeAccountID` (its own client's lane).
    nonisolated func membershipHost(_ nodeAccountID: String) -> CoreNodeClient.Host {
        CoreNodeClient(transport: InProcessCoreNodeTransport(core: core), nodeAccountID: nodeAccountID).host
    }

    /// The current Node account ID the service stamps on the app's Node traffic.
    nonisolated func currentNodeAccountID() -> String? {
        CoreNodeSessionHost.nodeAccountID(runtime: runtime)
    }

    /// Submits to the writer core.
    nonisolated func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        try await InProcessCoreNodeTransport(core: core).submit(request)
    }

    // MARK: Lifecycle

    /// Starts the client for the current membership and the minute's check (membership, former Node).
    func start() async {
        await refresh()
        guard timer == nil else { return }
        let interval = interval
        timer = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(for: interval)
                guard !Task.isCancelled else { return }
                await self?.refresh()
            }
        }
        let trustInterval = trustInterval
        trustTimer = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(for: trustInterval)
                guard !Task.isCancelled else { return }
                await self?.signalTrust()
            }
        }
    }

    /// Stops every client (shutdown).
    func stop() async {
        timer?.cancel()
        timer = nil
        trustTimer?.cancel()
        trustTimer = nil
        if let facade { try? await facade.stopClient() }
        facade = nil
        started = nil
    }

    /// Decision 4's mayDispatch: the vault is open and no lockdown runs (every client's). The core's intent router
    /// gates a Direct account's changes on it too, so it goes to the core with no membership as well: a Mac with only
    /// Direct accounts told the core "closed" at launch and never "open", and every read, archive and delete waited
    /// for the next launch.
    func setVault(open: Bool, lockdown: Bool) async {
        vault = (open, lockdown)
        let host = facade?.client.host ?? membershipHost("")
        do {
            try await sendVault(host, open, lockdown)
        } catch {
            serviceNodeClientLogger.error("node_client_vault_failed error=\(String(reflecting: error), privacy: .public)")
        }
    }

    /// The session changed under the lane (a join, a recovery, trust actions): every lane is admitted again, the
    /// membership is read again, and the switcher's catalog pass runs.
    func sessionChanged() async {
        if let facade { try? await facade.client.host.invalidate() }
        await refresh()
    }

    /// The memberships as they are now: the core runs one client per live one (a changed set restarts the changed
    /// clients and stops the ones left out; none stops them all). Then a former Node's accounts are released.
    func refresh() async {
        let live = runtime.liveMemberships()
        let audience = Self.audience(credentials: credentials)
        let memberships = Self.clientMemberships(live, audience: audience)
        let nodeAccountID = currentNodeAccountID()
        if facade?.client.nodeAccountID != nodeAccountID {
            facade = nodeAccountID.map { nodeAccountID in
                CoreNodeClientFacade(
                    client: CoreNodeClient(transport: InProcessCoreNodeTransport(core: core), nodeAccountID: nodeAccountID),
                    config: .mac(membership: nodeAccountID),
                    memberships: { [runtime] in Self.clientMemberships(runtime.liveMemberships(), audience: audience) })
            }
        }
        if memberships != started { await startClients(memberships, live: live) }
        await releaseFormerNodeAccounts()
    }

    /// One `NodeClientStart` per live membership, with the Mac's config and the membership's trust audience (#76).
    static func clientMemberships(
        _ live: [NodeAccountMembership],
        audience: @Sendable (NodeAccountMembership) -> CoreAPIV1.NodeClientConfigAudience? = { _ in nil }
    ) -> [CoreNodeClientMembership] {
        live.map { membership in
            CoreNodeClientMembership(nodeAccountID: membership.accountID.rawValue, nodeID: membership.nodeID.rawValue.lowercased(),
                                     config: .mac(membership: membership.accountID.rawValue, audience: audience(membership)))
        }
    }

    /// Each membership's audience from its verified trust head (`CoreNodeClientConfig.audience(of:credentials:)`).
    static func audience(credentials: AccountCredentialStore) -> @Sendable (NodeAccountMembership) -> CoreAPIV1.NodeClientConfigAudience? {
        { membership in CoreNodeClientConfig.audience(of: membership, credentials: credentials) }
    }

    private func startClients(_ memberships: [CoreNodeClientMembership], live: [NodeAccountMembership]) async {
        // The Swift pending switches go over to the core before its first pass, under each membership.
        for membership in live { await importPendingSwitches(plainpostAccountID: membership.accountID.rawValue) }
        let lifecycle = facade?.client.host ?? membershipHost(memberships.first?.nodeAccountID ?? "")
        do {
            try await sendVault(lifecycle, vault.open, vault.lockdown)
            let result = try await lifecycle.start(memberships)
            started = memberships
            for stopped in result.stopped { lastStatus[stopped] = nil }
            if result.changed {
                serviceNodeClientLogger.notice("node_clients_started started=\(result.started.count, privacy: .public) stopped=\(result.stopped.count, privacy: .public)")
            }
        } catch {
            serviceNodeClientLogger.error("node_client_start_failed error=\(String(reflecting: error), privacy: .public)")
        }
        // The service's own words (account moves, the Node's refusals) follow the active membership's Node: the
        // app's wording lives in the app process only.
        if let activeHost = facade?.client.host {
            Task.detached(priority: .utility) {
                if let status = try? await NodeSyncClient(sender: CoreNodeHostSender(host: activeHost)).status() {
                    PlainpostServiceComposition.followNodeWording(status)
                }
            }
        }
        let liveIDs = Set(live.map(\.accountID.rawValue))
        monitors = monitors.filter { liveIDs.contains($0.key) }
        for membership in live { attachTrustMonitor(membership: membership) }
    }

    private func importPendingSwitches(plainpostAccountID: String) async {
        guard !imported.contains(plainpostAccountID) else { return }
        let pending = NodePendingSwitchStore(defaults: defaults, plainpostAccountID: plainpostAccountID)
        do {
            try await NodePendingSwitchImport.run(store: pending, plainpostAccountID: plainpostAccountID) { request in
                try await self.submit(request)
            }
            imported.insert(plainpostAccountID)
        } catch {
            serviceNodeClientLogger.error("node_pending_switch_import_failed error=\(String(reflecting: error), privacy: .public)")
        }
    }

    // MARK: Events

    /// One writer-core event (`CoreMailEngine.observeEvents`).
    nonisolated func observe(_ event: CoreAPIV1.CoreEvent) {
        switch event {
        case .nodeClientState(let state):
            Task { await self.clientState(state, event: event) }
        case .nodeMirrorCommitted(let commit):
            let mirrorCommitted = mirrorCommitted
            Task.detached(priority: .utility) { await mirrorCommitted(commit.accountIDs) }
        case .nodeTrustSignal(let signal):
            Task { await self.trustSignal(signal) }
        default:
            break
        }
    }

    private func clientState(_ state: CoreAPIV1.NodeClientState, event: CoreAPIV1.CoreEvent) async {
        facade?.observe(event)
        guard state.running, state.status != lastStatus[state.nodeAccountID] else { return }
        let previous = lastStatus[state.nodeAccountID]
        lastStatus[state.nodeAccountID] = state.status
        switch state.status {
        case .reconnectRequired:
            // Custody refused the session (not admitted, no session) or the Node answered unauthorized: the status
            // line says "Reconnect"; that membership's trust monitor learns whether this Mac was removed.
            serviceNodeClientLogger.error("node_client_custody_refused status=reconnectRequired")
            monitor(for: state.nodeAccountID)?.signal()
        case .updateRequired:
            serviceNodeClientLogger.error("node_client_update_required")
        case .clockWrong:
            // The Node's Date says this Mac's clock is off by more than its window (ENG-4): no reconnect, no trust
            // check; the status line asks for the date and time to be fixed.
            serviceNodeClientLogger.error("node_client_clock_wrong")
        case .appUpdateRequired:
            // The Node serves no client at this app's protocol level (the version handshake): no reconnect, no
            // trust check; the status line asks for Plainpost to be updated.
            serviceNodeClientLogger.error("node_client_app_update_required")
        default:
            if previous == .reconnectRequired || previous == .updateRequired || previous == .clockWrong || previous == .appUpdateRequired {
                serviceNodeClientLogger.notice("node_client_recovered status=\(state.status.rawValue, privacy: .public)")
            }
        }
    }

    /// Whether a running client's mirror reports its Node unreachable (three failed passes).
    func mirrorReportsUnreachable() async -> Bool? {
        await facade?.mirrorReportsUnreachable()
    }

    // MARK: Trust

    /// A membership's trust monitor (today's `NodeAccountBrokerRuntime.resolve` monitor) over its own client's lane.
    /// One that can't be made now (the device identity or the trust store didn't read) is logged and made on the next
    /// ask (`monitor(for:)`), as the iPhone's is: nil until the membership changed would leave this Mac
    /// blind to its trust moving.
    @discardableResult
    private func attachTrustMonitor(membership: NodeAccountMembership) -> NodeAccountTrustMonitor? {
        let id = membership.accountID.rawValue
        guard !membership.removed else { monitors[id] = nil; return nil }
        let key = [id, membership.deviceID.rawValue, membership.nodeID.rawValue].joined(separator: "/")
        let current: NodeAccountTrustMonitor
        if let monitor = monitors[id], monitor.key == key {
            current = monitor.value
        } else {
            let trust: AccountTrustCoordinator
            do {
                guard let identity = try credentials.loadExistingDeviceIdentity() else { throw AccountRuntimeError.secretUnavailable }
                trust = try credentials.makeTrustCoordinator(
                    accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: identity)
            } catch {
                monitors[id] = nil
                if monitorFailures.failed() {
                    serviceNodeClientLogger.error("node_trust_monitor_unavailable error=\(String(reflecting: error), privacy: .public)")
                }
                return nil
            }
            monitorFailures.succeeded()
            current = NodeAccountTrustMonitor(
                membership: membership, trust: trust, nodeAccounts: credentials.makeNodeAccountStore(),
                endpointStore: endpointStore
            ) { [weak self] outcome in
                // A verified removal ended the session: the Node's accounts go now, not a minute later.
                if case .removed = outcome { Task { await self?.sessionChanged() } }
            }
            monitors[id] = (key, current)
        }
        current.attach(CoreNodeHostSender(host: membershipHost(id)))
        current.signal()
        return current
    }

    /// The trust monitor of the live membership whose account ID is `nodeAccountID`, made now when an earlier try
    /// couldn't; nil without that membership, or while it still can't be made.
    private func monitor(for nodeAccountID: String) -> NodeAccountTrustMonitor? {
        if let monitor = monitors[nodeAccountID] { return monitor.value }
        guard let membership = runtime.liveMemberships().first(where: { $0.accountID.rawValue == nodeAccountID }) else { return nil }
        return attachTrustMonitor(membership: membership)
    }

    /// The active membership's trust monitor (the trust actions' `synchronize`), nil without a live membership.
    var trustMonitor: NodeAccountTrustMonitor? { currentNodeAccountID().flatMap { monitor(for: $0) } }

    /// The trust monitor of the live membership whose account ID is `nodeAccountID` (the trust actions'
    /// `membershipSynchronize`, #76), nil without it.
    func trustMonitor(nodeAccountID: String) -> NodeAccountTrustMonitor? { monitor(for: nodeAccountID) }

    /// The live membership whose Node is `nodeID` (lower-case or not): its account ID, nil without one.
    nonisolated func liveMembership(nodeID: String) -> String? {
        runtime.liveMemberships().first { $0.nodeID.rawValue.lowercased() == nodeID.lowercased() }?.accountID.rawValue
    }

    /// The live membership whose Node serves the account of the logical mailbox a request body names (its top-level
    /// `logicalMailboxID`: the app's scheduled-job operations and reads, a held draft's read; #76); nil when it names
    /// none, or no live membership's Node serves it.
    nonisolated func nodeAccountID(servingLogicalMailboxIn body: Data) -> String? {
        guard !body.isEmpty, body.count <= 1 << 20,
              let object = try? JSONSerialization.jsonObject(with: body) as? [String: Any],
              let logical = object["logicalMailboxID"] as? String,
              let source = ((try? store.mailSources()) ?? []).first(where: { $0.logicalMailboxID == logical }),
              let nodeID = source.nodeID else { return nil }
        return liveMembership(nodeID: nodeID)
    }

    /// Every live membership's account ID (the app's traffic may name any of them, #76).
    nonisolated func liveNodeAccountIDs() -> Set<String> {
        Set(runtime.liveMemberships().map(\.accountID.rawValue))
    }

    /// Whether `nodeAccountID` is a live membership's account ID.
    nonisolated func isLiveMembership(_ nodeAccountID: String) -> Bool {
        runtime.liveMemberships().contains { $0.accountID.rawValue == nodeAccountID }
    }

    /// Every live membership's monitor checks its chain (the 15-minute check).
    private func signalTrust() async {
        for membership in runtime.liveMemberships() { monitor(for: membership.accountID.rawValue)?.signal() }
    }

    /// A Node answer through the core's lane that says this Mac's trust may have moved (`NodeTrustSignal`, the
    /// Node-account design's 4.3 and 6.3): a 401, a `403 device-removed`, a delta page's `trustHeadChanged`, or a
    /// status head the monitor compares with its own. Each answer goes to the membership of the Node that sent it, as
    /// the Swift session's response observer did: a removal or a moved head is synced at once, never up to the
    /// 15-minute check later.
    func trustSignal(_ signal: CoreAPIV1.NodeTrustSignal) async {
        guard let membership = runtime.liveMemberships().first(where: { $0.nodeID.rawValue.lowercased() == signal.nodeID.lowercased() }),
              let found = monitor(for: membership.accountID.rawValue) else { return }
        // The decision both shells share (`CoreNodeTrustSignals`, P6-h1).
        CoreNodeTrustSignals.apply(
            CoreNodeTrustSignals.action(for: signal, membershipNodeID: membership.nodeID.rawValue), to: found)
    }

    /// What Reconnect needs to pick the right chain (`NodeAccountReconnect.Evidence.local`); nil when the sources
    /// don't read.
    func reconnectEvidence() -> NodeAccountReconnect.Evidence? {
        try? NodeAccountReconnect.Evidence.local(store: store, defaults: defaults)
    }

    /// The addresses this Mac has through each Node, for the Sync Node page's membership list (`NodeMembershipList`).
    nonisolated func addressesByNode() -> [String: [String]]? {
        NodeMembershipList.local(store: store)
    }

    /// Each Node's client status, for the page's membership list (`NodeMembershipList.statusByNode`).
    nonisolated func statusByNode() -> [String: String]? {
        NodeMembershipList.statusByNode(store: store)
    }

    // MARK: Former Node

    /// The Nodes this Mac's memberships left (the verified chain removed it or names no Node, it erased that Node, or
    /// the person chose Stop Using): their Node-backed accounts go back to Direct or, without a sign-in here, away
    /// (`CoreNodeFormerRelease`: one ended membership's Node at a time while another stays live, every former Node's
    /// once none does). An unreadable trust state, or a membership that is merely missing, releases nothing
    /// (`NodeAccountBrokerRuntime.formerNodeRelease`, the iPhone's decision too).
    private func releaseFormerNodeAccounts() async {
        let sources: [AccountMailSource]
        do {
            sources = try store.mailSources()
        } catch {
            // Never "none": with no Node-backed accounts the decision forgets a recorded Stop Using.
            serviceNodeClientLogger.error("node_release_sources_unreadable error=\(String(reflecting: error), privacy: .public)")
            return
        }
        // A membership newly found missing: the app's Sync Node page and banner read it now, not at the next launch.
        runtime.membershipMissing.set { MailStoreChangeSignal.post(scope: .accounts) }
        let releaser = membershipHost(currentNodeAccountID() ?? "")
        let outcome = await CoreNodeFormerRelease.run(runtime: runtime, sources: sources) { nodeID, erased in
            try await releaser.releaseNodeAccounts(nodeID: nodeID, erasedNodeIDs: erased)
        }
        if outcome == .released || outcome == .incomplete { MailStoreChangeSignal.post(scope: .accounts) }
    }
}

extension CoreNodeClientTransport {
    /// The request's result, or its error as `CoreNodeClient` throws it.
    func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        let response = try await submitResponse(request)
        if response.ok, let result = response.result { return result }
        if let error = response.error {
            if let failure = error.nodeFailure { throw CoreNodeClientError.node(failure, message: error.message) }
            throw PlainpostCore.CoreError.failed(code: error.code, message: error.message)
        }
        throw PlainpostCore.CoreError.undecodable("a response with neither a result nor an error")
    }
}
