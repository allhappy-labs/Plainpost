import Foundation
import os
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostServiceIPC

private let nodeAccountActionsLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-account-actions")

/// Runs the Sync Node page's trust actions for a Node account (§1.3, §2, §4.2, §4.5): set
/// up from a Server Setup file, join with a code, show a code and approve the device that
/// asks, remove a device, erase the Node, and read the page's state. It runs where the Node
/// session lives: in PlainpostService on the Mac (the app sends `PlainpostNodeTrustCommand`
/// over XPC) and in the app on the iPhone. Signed requests go through `trustSender`, the
/// broker's lane on the session's own transport.
///
/// Approving, removing and erasing need the app's local authentication; a command without
/// it is refused here as well, before anything is signed.
public actor NodeAccountTrustActions: PlainpostNodeTrustPerforming {
    public struct Environment: Sendable {
        public var credentials: AccountCredentialStore
        public var nodeAccounts: NodeAccountStore
        public var endpointStore: SyncNodeEndpointStore
        public var profileStore: any SyncNodeBootstrapProfileStoring
        public var platform: AccountPlatform
        /// False in the Mac service: it never creates the device identity (§6.4); the app
        /// creates it before it asks for a setup or a join.
        public var createsIdentity: Bool
        /// Unauthenticated Node routes (join requests, the Server Setup file's routes) and
        /// the joiner's first session.
        public var transportClient: NodeTLSClient
        public var unauthenticated: (any NodeUnauthenticatedSending)?
        /// The session's signed trust sender (`NodeSessionBroker.nodeAccountTrustSender`).
        public var trustSender: @Sendable () async throws -> any NodeSignedRequestCapturing
        /// The session's own chain sync (its trust monitor), when it has one. Without it a
        /// sync runs here over `trustSender`.
        public var synchronize: (@Sendable () async throws -> NodeAccountTrustSync.Outcome)?
        /// A membership or session appeared (setup, join): drop the cached session so the
        /// next request resolves the new one, and add the Node's accounts.
        public var sessionChanged: @Sendable () async -> Void
        /// This device's session ended (erase, or a removal a sync here found): release the
        /// Node's accounts.
        public var sessionEnded: @Sendable () async -> Void
        public var now: @Sendable () -> Date
        /// How long one wait for a join request holds the session's lane.
        public var requestWaitMilliseconds: Int
        /// How many such waits one `waitForJoinRequest` makes.
        public var requestWaitRounds: Int
        /// Runs a join step (it builds its own session) under the custody lease, where the core's lane owns the
        /// sequence (the iPhone since P6-h1: `IOSCoreNodeClient.withCustodyLease`); by default it just runs it.
        public var custodyLease: @Sendable (_ body: @Sendable () async throws -> Void) async throws -> Void
        /// What the host knows about the Node this device used (the kept Node-backed accounts' Node, the last
        /// one used), so Reconnect picks the right chain (`NodeAccountReconnect.Evidence`).
        public var reconnectEvidence: @Sendable () async -> NodeAccountReconnect.Evidence? = { NodeAccountReconnect.Evidence() }
        /// The mail addresses this device has through each Node (`NodeMembershipList.local`), for the membership list
        /// and its warning about one address in two memberships; nil when the host's store doesn't read.
        public var addressesByNode: @Sendable () -> [String: [String]]? = { nil }
        /// Each Node's client status (`NodeMembershipList.statusByNode`), for the membership list; nil when the host's
        /// store doesn't read.
        public var statusByNode: @Sendable () -> [String: String]? = { nil }
        /// The signed trust sender of the membership whose account ID it is (#76: the core runs a client per
        /// membership), for a command that names one (`forMembership`). Nil: only the active membership's
        /// (`trustSender`) is reachable, and a command for another membership is refused.
        public var membershipSender: (@Sendable (PlainpostAccountID) async throws -> any NodeSignedRequestCapturing)? = nil
        /// That membership's own chain sync (its trust monitor); nil runs one here over its sender.
        public var membershipSynchronize: (@Sendable (PlainpostAccountID) async throws -> NodeAccountTrustSync.Outcome)? = nil

        public init(
            credentials: AccountCredentialStore,
            nodeAccounts: NodeAccountStore? = nil,
            endpointStore: SyncNodeEndpointStore,
            profileStore: any SyncNodeBootstrapProfileStoring,
            platform: AccountPlatform,
            createsIdentity: Bool,
            transportClient: NodeTLSClient = NodeTLSClient(),
            unauthenticated: (any NodeUnauthenticatedSending)? = nil,
            trustSender: @escaping @Sendable () async throws -> any NodeSignedRequestCapturing,
            synchronize: (@Sendable () async throws -> NodeAccountTrustSync.Outcome)? = nil,
            sessionChanged: @escaping @Sendable () async -> Void = {},
            sessionEnded: @escaping @Sendable () async -> Void = {},
            now: @escaping @Sendable () -> Date = Date.init,
            requestWaitMilliseconds: Int = 4_000,
            requestWaitRounds: Int = 5,
            custodyLease: @escaping @Sendable (_ body: @Sendable () async throws -> Void) async throws -> Void = { try await $0() }
        ) {
            self.custodyLease = custodyLease
            self.credentials = credentials
            self.nodeAccounts = nodeAccounts ?? credentials.makeNodeAccountStore()
            self.endpointStore = endpointStore
            self.profileStore = profileStore
            self.platform = platform
            self.createsIdentity = createsIdentity
            self.transportClient = transportClient
            self.unauthenticated = unauthenticated
            self.trustSender = trustSender
            self.synchronize = synchronize
            self.sessionChanged = sessionChanged
            self.sessionEnded = sessionEnded
            self.now = now
            self.requestWaitMilliseconds = requestWaitMilliseconds
            self.requestWaitRounds = requestWaitRounds
        }
    }

    /// The text the user types to erase, as the Node checks it.
    public static let eraseConfirmation = "ERASE SYNC NODE"

    let environment: Environment
    private var approver: SyncNodeJoinApprover?
    /// The account the approver's code is for: its approved device's label goes with that membership.
    private var approverAccountID: PlainpostAccountID?
    /// Each membership's last check of its Node's chain, by account ID.
    private var syncs: [PlainpostAccountID: PlainpostNodeAccountState.Sync] = [:]
    /// When each membership's Node last heard from each member device (device ID → UTC day), as the last Check Now
    /// read it; absent when that read failed or the Node doesn't list `device_activity.v1`.
    private var activities: [PlainpostAccountID: [String: String]] = [:]
    private var busy = false

    /// The membership a command acts on (#76): the one it names (`forMembership`), else the active one
    /// (`NodeAccountStore.loadActiveMembership`). Nil without it.
    func targetMembership() throws -> NodeAccountMembership? {
        if let accountID = NodeAccountTrustTarget.accountID { return try nodeAccounts.loadMembership(accountID: accountID) }
        return try nodeAccounts.loadActiveMembership()
    }

    /// The target membership's last chain check.
    private var lastSync: PlainpostNodeAccountState.Sync? {
        get { ((try? targetMembership()) ?? nil).flatMap { syncs[$0.accountID] } }
        set { if let membership = (try? targetMembership()) ?? nil { syncs[membership.accountID] = newValue } }
    }

    /// The target membership's device activity.
    private var deviceActivity: [String: String]? {
        get { ((try? targetMembership()) ?? nil).flatMap { activities[$0.accountID] } }
        set { if let membership = (try? targetMembership()) ?? nil { activities[membership.accountID] = newValue } }
    }

    /// The account IDs of the memberships held now, so a setup or join can mark the one it added as current.
    private func membershipIDs() -> Set<PlainpostAccountID> {
        Set(((try? nodeAccounts.loadMemberships()) ?? []).map(\.accountID))
    }

    /// A setup, join or Reconnect added a membership: its chain is current.
    private func markAddedCurrent(since before: Set<PlainpostAccountID>, sync: PlainpostNodeAccountState.Sync = .current) {
        let added = membershipIDs().subtracting(before)
        if added.isEmpty { lastSync = sync } else { for accountID in added { syncs[accountID] = sync } }
    }

    /// The signed sender of `membership`'s Node: its own client's (`membershipSender`), or the active membership's.
    func sender(for membership: NodeAccountMembership) async throws -> any NodeSignedRequestCapturing {
        if let membershipSender = environment.membershipSender { return try await membershipSender(membership.accountID) }
        // Only the active membership is reachable without a sender per membership.
        guard (try nodeAccounts.loadActiveMembership())?.accountID == membership.accountID else { throw NodeSessionBrokerError.noEnrolledNode }
        return try await environment.trustSender()
    }

    public init(environment: Environment) {
        self.environment = environment
    }

    private var nodeAccounts: NodeAccountStore { environment.nodeAccounts }
    private var credentials: AccountCredentialStore { environment.credentials }

    public func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        switch command {
        case .forMembership(let rawID, let inner):
            // One membership per command: a nested one, or one already scoped, is refused.
            if case .forMembership = inner { return reply(failure: .refused) }
            switch inner {
            case .setUp, .resumeSetUp, .join, .pollJoin, .reconnect, .recoveredDevice:
                // These make a membership: the device's, never one the page shows.
                return try await performNodeTrustCommand(inner)
            default: break
            }
            guard NodeAccountTrustTarget.accountID == nil, let accountID = try? PlainpostAccountID(rawID) else { return reply(failure: .notMember) }
            return try await NodeAccountTrustTarget.$accountID.withValue(accountID) {
                try await self.performNodeTrustCommand(inner)
            }
        case .state:
            return reply()
        case .checkNow:
            await checkNow()
            await refreshDeviceActivity()
            return reply()
        case .acknowledgeNotices:
            if let membership = try? targetMembership() {
                try? nodeAccounts.acknowledgeNotices(nodeAccounts.loadNotices(accountID: membership.accountID), accountID: membership.accountID)
            }
            return reply()
        case .waitForJoinRequest:
            return await waitForJoinRequest()
        case .cancelCode:
            await approver?.cancel()
            approver = nil
            return reply()
        case .pollJoin:
            return await exclusive { await self.pollJoin() }
        case .setUp(let capabilityID, let label, let noOperatorAdmission):
            return await exclusive { await self.setUp(capabilityID: capabilityID, label: label, noOperatorAdmission: noOperatorAdmission) }
        case .resumeSetUp:
            return await exclusive { await self.resumeSetUp() }
        case .join(let code, let label):
            return await exclusive { await self.join(code: code, label: label) }
        case .createCode:
            return await exclusive { await self.createCode() }
        case .approveJoin(let authenticated):
            guard authenticated else { return reply(failure: .notAuthenticated) }
            return await exclusive { await self.approveJoin() }
        case .removeDevice(let deviceID, let authenticated):
            guard authenticated else { return reply(failure: .notAuthenticated) }
            return await exclusive { await self.remove(deviceID) }
        case .changeRole(let deviceID, let role, let authenticated):
            guard authenticated else { return reply(failure: .notAuthenticated) }
            return await exclusive { await self.changeRole(deviceID, to: role) }
        case .recoveryKeyBinding:
            return recoveryKeyBinding()
        case .addRecoveryKey(let evidence, let authenticated):
            guard authenticated else { return reply(failure: .notAuthenticated) }
            return await exclusive { await self.addRecoveryKey(evidence) }
        case .removeRecoveryKey(let authenticated):
            guard authenticated else { return reply(failure: .notAuthenticated) }
            return await exclusive { await self.removeRecoveryKey() }
        case .recoveredDevice:
            await environment.sessionChanged()
            return reply()
        case .erase(let confirmation, let authenticated):
            guard authenticated else { return reply(failure: .notAuthenticated) }
            guard confirmation == Self.eraseConfirmation else { return reply(failure: .confirmationMismatch) }
            return await exclusive { await self.erase() }
        case .notificationsState:
            return await notificationsState()
        case .linkChallenge:
            return await linkChallenge()
        case .installLink(let result, let origin, let centralKeyID, let centralKey):
            return await exclusive { await self.installLink(result: result, origin: origin, centralKeyID: centralKeyID, centralKey: centralKey) }
        case .turnOffNotifications:
            return await exclusive { await self.turnOffNotifications() }
        case .linkDeletionOrder:
            return await linkDeletionOrder()
        case .searchSettings:
            return await exclusive { await self.searchSettings(update: nil) }
        case .updateSearchSettings(let update):
            return await exclusive { await self.searchSettings(update: update) }
        case .dataExport:
            return await exclusive { await self.dataExport() }
        case .eraseAuthorization:
            return await exclusive { await self.eraseAuthorization() }
        case .cancelEraseSchedule:
            return await exclusive { await self.cancelEraseSchedule() }
        case .leaveErasedHostedNode:
            return await exclusive { await self.leaveErasedHostedNode() }
        case .stopUsing:
            return await exclusive { await self.stopUsing() }
        case .reconnect(let serverAddress, let label, let accountID):
            return await exclusive { await self.reconnect(serverAddress: serverAddress, label: label, accountID: accountID) }
        }
    }

    // MARK: Reconnect

    /// Rebuilds a lost membership from this device's own verified chain (`NodeAccountReconnect`).
    private func reconnect(serverAddress: String?, label: String, accountID: String?) async -> PlainpostNodeTrustReply {
        guard NodeAccountLimits.validLabel(label) else { return reply(failure: .invalidName) }
        var origin: NodeEndpointURL?
        if let serverAddress {
            // The same reading as Use a Recovery Key's (`NodeEndpointURL.typed`).
            guard let endpoint = NodeEndpointURL.typed(serverAddress) else { return reply(failure: .reconnectWrongAddress) }
            origin = endpoint
        }
        // Nil: the kept accounts did not read, so no chain is picked past them.
        guard var evidence = await environment.reconnectEvidence() else { return reply(failure: .unavailable) }
        if let accountID {
            guard let picked = try? PlainpostAccountID(accountID) else { return reply(failure: .reconnectNoChain) }
            evidence.accountID = picked
        }
        let reconnect = NodeAccountReconnect(
            credentials: credentials, nodeAccounts: nodeAccounts, endpointStore: environment.endpointStore,
            platform: environment.platform, transportClient: environment.transportClient, now: environment.now)
        let found = ReconnectResult()
        let before = membershipIDs()
        do {
            try await environment.custodyLease { [origin, evidence] in
                found.set(try await reconnect.reconnect(label: label, origin: origin, evidence: evidence))
            }
        } catch NodeAccountReconnect.Failure.choose(let choices) {
            return reply(.reconnectChoices(choices.map { PlainpostNodeReconnectChoice(accountID: $0.accountID.rawValue, nodeID: $0.nodeID.rawValue, host: $0.host) }), failure: .reconnectChoose)
        } catch NodeAccountReconnect.Failure.removed(let recorded) {
            // A removal the verified chain shows is recorded as a check records it: the hosts release now.
            if recorded { await environment.sessionEnded() }
            return reply(failure: .reconnectRemoved)
        } catch {
            return reply(failureFrom: error)
        }
        // What the chain sync found, as Check Now says it.
        switch found.value?.sync {
        case .rollbackDetected(_, let resent, let waiting)?: markAddedCurrent(since: before, sync: .rollback(resent: resent, waitingForOtherDevices: waiting))
        case .updateRequired?: markAddedCurrent(since: before, sync: .updateRequired)
        default: markAddedCurrent(since: before)
        }
        await environment.sessionChanged()
        return reply(.reconnected)
    }

    private final class ReconnectResult: @unchecked Sendable {
        private let lock = NSLock()
        private var result: NodeAccountReconnect.Result?
        func set(_ value: NodeAccountReconnect.Result) { lock.withLock { result = value } }
        var value: NodeAccountReconnect.Result? { lock.withLock { result } }
    }

    // MARK: State

    private func reply(_ outcome: PlainpostNodeTrustReply.Outcome = .none, failure: PlainpostNodeTrustFailure? = nil) -> PlainpostNodeTrustReply {
        PlainpostNodeTrustReply(state: localState(), outcome: outcome, failure: failure)
    }

    private func reply(failureFrom error: Error) -> PlainpostNodeTrustReply {
        nodeAccountActionsLogger.error("node_account_action_failed error=\(String(reflecting: error), privacy: .public)")
        noteForgotten(error)
        return reply(failure: Self.failure(for: error))
    }

    /// An error that says the Node no longer knows this device's live membership: the page
    /// then offers Stop Using and Set Up Again instead of actions that can't work.
    private func noteForgotten(_ error: Error) {
        guard Self.nodeForgotThisDevice(error), (try? targetMembership())?.map({ !$0.removed }) == true else { return }
        lastSync = .notKnown
    }

    /// The Node refused this device's session (it was erased and set up again, or replaced),
    /// or the verified chain doesn't admit this device's keys. Never a session this device
    /// merely can't open now (`noEnrolledNode`: the client isn't running yet, the membership or
    /// the trust head didn't read): that is no proof the Node forgot anything, and the remedies
    /// this state offers (Set Up Again, Stop Using) end the membership and release every account.
    static func nodeForgotThisDevice(_ error: Error) -> Bool {
        switch error {
        case NodeSessionBrokerError.notAdmitted, NodeSessionError.authenticationRejected: true
        default: false
        }
    }

    /// One mutating action at a time: a second one while another runs is refused.
    private func exclusive(_ action: @Sendable () async -> PlainpostNodeTrustReply) async -> PlainpostNodeTrustReply {
        guard !busy else { return reply(failure: .busy) }
        busy = true
        defer { busy = false }
        return await action()
    }

    /// What this device knows, from its Keychain and verified chain alone.
    func localState() -> PlainpostNodeAccountState {
        var state = PlainpostNodeAccountState()
        state.setUpPending = ((try? nodeAccounts.loadGenesisJournal()) ?? nil) != nil
        state.joinPending = ((try? nodeAccounts.loadPendingJoin()) ?? nil) != nil
        let all: [NodeAccountMembership]
        do { all = try nodeAccounts.loadMemberships() } catch {
            state.membership = .unreadable
            return state
        }
        // The page shows one membership (the one the command named, else the active one) and lists them all.
        let named = NodeAccountTrustTarget.accountID.flatMap { id in all.first { $0.accountID == id } }
        let membership = named ?? NodeAccountStore.active(in: all)
        state.memberships = summaries(all, active: membership)
        state.sharedAddresses = NodeMembershipList.sharedAddresses(state.memberships)
        guard let membership else {
            // Node-backed accounts kept without a membership (`NodeAccountBrokerRuntime.formerNodeRelease`).
            let missing = (try? nodeAccounts.loadMissingMembership()) ?? nil
            state.membershipMissing = missing != nil
            state.membershipMissingSince = missing?.since
            return state
        }
        if membership.removed {
            state.membership = ((try? nodeAccounts.loadEndReason(accountID: membership.accountID)) ?? nil) == .erased ? .erased : .removed
            return state
        }
        state.membership = .member
        state.sync = lastSync
        guard let identity = try? credentials.loadExistingDeviceIdentity() else { return state }
        if let persisted = try? environment.endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch),
           membership.accepts(persisted.session) {
            state.hasSession = true
            state.host = (try? environment.endpointStore.loadEndpoint(for: persisted.reference, identity: identity))?.host
        }
        let labels = (try? nodeAccounts.loadLabels(accountID: membership.accountID)) ?? [:]
        if let head = try? credentials.loadCurrentTrustHead(for: membership.accountID), head.accountID == membership.accountID {
            let own = head.member(membership.deviceID)
            state.role = own?.role
            state.devices = head.members
                // Devices of every platform; the Node, recovery keys and records of a kind this build doesn't know
                // are no device.
                .filter { $0.kind == AccountTrustV2.kindDevice }
                .map { member in
                    PlainpostNodeAccountState.Device(
                        id: member.deviceID.rawValue,
                        platform: member.platform,
                        label: member.deviceID == membership.deviceID ? membership.label : labels[member.deviceID],
                        isThisDevice: member.deviceID == membership.deviceID,
                        // This device is never "not seen": it is the one asking.
                        lastSeenDay: member.deviceID == membership.deviceID ? nil : deviceActivity?[member.deviceID.rawValue],
                        role: member.role,
                        isSamePerson: own.map { $0.personID == member.personID }
                    )
                }
                .sorted { ($0.isThisDevice ? 0 : 1, $0.label ?? "~", $0.id) < ($1.isThisDevice ? 0 : 1, $1.label ?? "~", $1.id) }
        }
        if let status = try? credentials.loadRecoveryKeyStatus(for: membership.accountID, deviceID: membership.deviceID) {
            state.hasRecoveryKey = true
            state.recoveryKeyID = status.deviceID.rawValue
            state.recoveryKeyMadeByRemovedDevice = status.madeByRemovedDevice
            state.recoveryKeySavedAt = (try? nodeAccounts.recoveryKeySeen(status.deviceID, accountID: membership.accountID)) ?? nil
        }
        state.notices = ((try? nodeAccounts.loadNotices(accountID: membership.accountID)) ?? []).map { notice in
            switch notice {
            case .addedBySetupTool(let deviceID, let platform, let label, _):
                return .init(kind: .addedBySetupTool, deviceLabel: label ?? labels[deviceID], platform: platform, deviceID: deviceID.rawValue)
            case .removedBySetupTool(let deviceID, _):
                return .init(kind: .removedBySetupTool, deviceLabel: labels[deviceID], platform: nil)
            case .addedByRecoveryKey(let deviceID, let platform, let label, _, let date):
                return .init(kind: .addedByRecoveryKey, deviceLabel: label ?? labels[deviceID], platform: platform, date: date, deviceID: deviceID.rawValue)
            case .recoveryKeyAdded(_, let signer, let label, _, let date):
                return .init(kind: .recoveryKeyAdded, deviceLabel: label ?? labels[signer], platform: nil, date: date)
            case .recoveryKeyRemoved(_, let signer, let label, _, let date):
                return .init(kind: .recoveryKeyRemoved, deviceLabel: label ?? labels[signer], platform: nil, date: date)
            case .addedByMember(let deviceID, let platform, let label, let signer, let signerLabel, _):
                return .init(kind: .addedByMember, deviceLabel: label ?? labels[deviceID], platform: platform, byLabel: signerLabel ?? labels[signer], deviceID: deviceID.rawValue)
            case .roleChanged(_, let role, let signer, let signerLabel, _):
                return .init(kind: .roleChanged, deviceLabel: nil, platform: nil, byLabel: signerLabel ?? labels[signer], role: role)
            }
        }
        return state
    }

    /// Every membership as the page lists it: its Node, this device's label, the tenant's audience and this device's
    /// role from the verified head, and the addresses this device has through that Node.
    private func summaries(_ memberships: [NodeAccountMembership], active: NodeAccountMembership?) -> [PlainpostNodeAccountState.MembershipSummary] {
        guard !memberships.isEmpty else { return [] }
        let identity = try? credentials.loadExistingDeviceIdentity()
        let addresses = environment.addressesByNode() ?? [:]
        let statuses = environment.statusByNode() ?? [:]
        return memberships.map { membership in
            let head = (try? credentials.loadCurrentTrustHead(for: membership.accountID)) ?? nil
            let own = head?.accountID == membership.accountID ? head?.member(membership.deviceID) : nil
            var host: String?
            if let identity, let persisted = try? environment.endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch) {
                host = (try? environment.endpointStore.loadEndpoint(for: persisted.reference, identity: identity))?.host
            }
            return PlainpostNodeAccountState.MembershipSummary(
                id: membership.accountID.rawValue, nodeID: membership.nodeID.rawValue.lowercased(), host: host, label: membership.label,
                audience: own == nil ? nil : head?.policy.audience.rawValue, role: own?.role ?? membership.role,
                ended: membership.removed, isActive: membership.accountID == active?.accountID,
                addresses: addresses[membership.nodeID.rawValue.lowercased()] ?? [],
                status: membership.removed ? nil : statuses[membership.nodeID.rawValue.lowercased()])
        }
    }

    // MARK: Sync

    private func checkNow() async {
        guard let found = try? targetMembership(), let membership = Optional(found), !membership.removed else { return }
        do {
            let outcome: NodeAccountTrustSync.Outcome
            if let synchronize = environment.membershipSynchronize {
                outcome = try await synchronize(membership.accountID)
            } else if let synchronize = environment.synchronize, (try? nodeAccounts.loadActiveMembership())??.accountID == membership.accountID {
                outcome = try await synchronize()
            } else {
                outcome = try await makeSync(membership).synchronize()
                if case .removed = outcome { try await endSession(membership, .removed) }
            }
            switch outcome {
            case .current, .advanced: lastSync = .current
            case .removed: lastSync = nil
            case .rollbackDetected(_, let resent, let waiting): lastSync = .rollback(resent: resent, waitingForOtherDevices: waiting)
            case .forkDetected: lastSync = .fork
            case .updateRequired: lastSync = .updateRequired
            }
        } catch {
            nodeAccountActionsLogger.error("node_account_check_failed error=\(String(reflecting: error), privacy: .public)")
            if Self.nodeForgotThisDevice(error) {
                lastSync = .notKnown
                return
            }
            switch Self.failure(for: error) {
            case .unreachable: lastSync = .unreachable
            case .untrusted: lastSync = .failed
            default: lastSync = .notReady
            }
        }
    }

    private func trust(for membership: NodeAccountMembership) throws -> AccountTrustCoordinator {
        guard let identity = try credentials.loadExistingDeviceIdentity() else { throw NodeSessionBrokerError.noActiveSession }
        return try credentials.makeTrustCoordinator(accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: identity)
    }

    private func makeSync(_ membership: NodeAccountMembership) async throws -> NodeAccountTrustSync {
        let client = NodeTrustClient(sender: try await sender(for: membership), accountID: membership.accountID, nodeID: membership.nodeID)
        return NodeAccountTrustSync(trust: try trust(for: membership), client: client, membership: membership, nodeAccounts: nodeAccounts)
    }

    /// This device is an admin in its verified head.
    private func isAdmin(_ membership: NodeAccountMembership) -> Bool {
        (try? credentials.loadCurrentTrustHead(for: membership.accountID))??.member(membership.deviceID)?.authority == .admin
    }

    private func currentMember() throws -> NodeAccountMembership {
        guard let membership = try targetMembership(), !membership.removed else { throw NodeSessionBrokerError.noEnrolledNode }
        return membership
    }

    /// How this device's session ended.
    private enum Ending {
        /// The verified chain removed this device.
        case removed
        /// This device erased its Node, or Plainpost Sync erased it.
        case erased
        /// This device stopped using its Node: nothing of it is kept here, as before any setup.
        case forgotten
        /// This device stopped using this membership's Node while another membership stays live: it ends (its
        /// Node's accounts are released), then goes once they are (`NodeAccountBrokerRuntime.formerNodeReleased`).
        case left
    }

    /// The session is over on this device: the stored session goes, the membership ends (or
    /// is forgotten), and the Node's accounts are released.
    private func endSession(_ membership: NodeAccountMembership, _ ending: Ending) async throws {
        // An iPhone that stops using a Node which still holds it takes its push route off
        // first, while it has the session: else the Node goes on pushing alerts this iPhone
        // can no longer open. Best-effort and bounded; the exit never waits on it. A removed
        // or erased member needs none: the Node pushes only to its head's members. (A Mac gets
        // no Node pushes.)
        if ending == .forgotten || ending == .left, membership.platform == .ios, !membership.removed {
            await removePushTokenBestEffort(for: membership.accountID, reason: "stop-using")
        }
        if approverAccountID == nil || approverAccountID == membership.accountID { approver = nil }
        syncs[membership.accountID] = nil
        activities[membership.accountID] = nil
        try NodeAccountSession.remove(membership: membership, store: environment.endpointStore)
        switch ending {
        case .removed: try nodeAccounts.markRemoved(accountID: membership.accountID, deviceID: membership.deviceID)
        case .erased: try nodeAccounts.markErased(accountID: membership.accountID, deviceID: membership.deviceID)
        case .left: try nodeAccounts.markLeft(accountID: membership.accountID, deviceID: membership.deviceID)
        case .forgotten:
            // The person's choice, recorded first: the release that follows (and one after a crash) is theirs.
            try nodeAccounts.recordLeave(now: environment.now())
            try nodeAccounts.removeMembership(accountID: membership.accountID)
        }
        await environment.sessionEnded()
    }

    // MARK: Stop Using

    /// This device stops using its Node, on this device alone: the Node isn't asked, so it
    /// works whether or not the Node still knows this device. A setup or join this device
    /// left waiting is forgotten too.
    private func stopUsing() async -> PlainpostNodeTrustReply {
        do {
            if let membership = try targetMembership() {
                // Another membership stays live: only this one's Node goes, and the device stays a member elsewhere.
                let othersLive = try nodeAccounts.loadMemberships().contains { !$0.removed && $0.accountID != membership.accountID }
                if othersLive {
                    if membership.removed {
                        try nodeAccounts.markLeft(accountID: membership.accountID, deviceID: membership.deviceID)
                        await environment.sessionEnded()
                    } else {
                        try await endSession(membership, .left)
                    }
                    return reply()
                }
                try await endSession(membership, .forgotten)
            } else if try nodeAccounts.loadMissingMembership() != nil {
                // The membership went missing with Node-backed accounts kept: the person now lets them go.
                try nodeAccounts.recordLeave(now: environment.now())
                try nodeAccounts.removeAllMemberships()
                await environment.sessionEnded()
            } else {
                try nodeAccounts.removeAllMemberships()
            }
            return reply()
        } catch {
            return reply(failureFrom: error)
        }
    }

    // MARK: Setup (§1.3)

    private func genesis() -> NodeAccountGenesis {
        NodeAccountGenesis(
            credentials: credentials, nodeAccounts: nodeAccounts, endpointStore: environment.endpointStore,
            profileStore: environment.profileStore, platform: environment.platform,
            bootstrap: NodeAccountBootstrapClient(client: environment.unauthenticated ?? environment.transportClient),
            createsIdentity: environment.createsIdentity
        )
    }

    private func setUp(capabilityID: Data, label: String, noOperatorAdmission: Bool) async -> PlainpostNodeTrustReply {
        guard NodeAccountLimits.validLabel(label) else { return reply(failure: .invalidName) }
        do {
            // The file the app imported, never one named over the wire: its capability is a
            // bearer secret and stays in the Keychain.
            guard let profile = try environment.profileStore.load(), profile.capabilityID == capabilityID, profile.purpose == .genesis else {
                return reply(failure: .wrongServerSetup)
            }
            if let current = try nodeAccounts.loadActiveMembership(), !current.removed {
                // A server that still knows this device keeps it: one device, one server. One
                // that no longer does (erased and set up again, or replaced) is let go first.
                await checkNow()
                if let still = try nodeAccounts.loadActiveMembership(), !still.removed {
                    guard lastSync == .notKnown else { return reply(failure: .alreadyMember) }
                    try await endSession(still, .forgotten)
                }
            }
            let before = membershipIDs()
            _ = try await genesis().setUp(profile: profile, label: label, noOperatorAdmission: noOperatorAdmission)
            markAddedCurrent(since: before)
            await environment.sessionChanged()
            return reply(.setUp)
        } catch {
            return reply(failureFrom: error)
        }
    }

    private func resumeSetUp() async -> PlainpostNodeTrustReply {
        do {
            let before = membershipIDs()
            guard try await genesis().resume() != nil else { return reply() }
            markAddedCurrent(since: before)
            await environment.sessionChanged()
            return reply(.setUp)
        } catch {
            return reply(failureFrom: error)
        }
    }

    // MARK: Join, the new device (§2.2 steps 1–3, 8)

    private func joiner() -> SyncNodeJoiner {
        SyncNodeJoiner(
            credentials: credentials, nodeAccounts: nodeAccounts, endpointStore: environment.endpointStore,
            platform: environment.platform, transportClient: environment.transportClient,
            unauthenticated: environment.unauthenticated, now: environment.now,
            createsIdentity: environment.createsIdentity
        )
    }

    private func join(code text: String, label: String) async -> PlainpostNodeTrustReply {
        let code: NodeJoinCode
        do { code = try NodeJoinCode.parse(text) } catch { return reply(failure: .invalidCode) }
        guard NodeAccountLimits.validLabel(label) else { return reply(failure: .invalidName) }
        do {
            let joiner = joiner()
            try await environment.custodyLease { try await joiner.request(code: code, label: label) }
            return reply(.joinRequested)
        } catch {
            return reply(failureFrom: error)
        }
    }

    private func pollJoin() async -> PlainpostNodeTrustReply {
        do {
            let joiner = joiner()
            let before = membershipIDs()
            let outcome = JoinPollBox()
            try await environment.custodyLease { outcome.set(try await joiner.poll()) }
            guard let polled = outcome.value else { return reply(.joinWaiting) }
            switch polled {
            case .waiting:
                return reply(.joinWaiting)
            case .joined:
                markAddedCurrent(since: before)
                await environment.sessionChanged()
                return reply(.joined)
            }
        } catch {
            return reply(failureFrom: error)
        }
    }

    // MARK: Join, the approver (§2.1, §2.2 steps 4–7)

    private func createCode() async -> PlainpostNodeTrustReply {
        do {
            let membership = try currentMember()
            guard let identity = try credentials.loadExistingDeviceIdentity() else { throw NodeSessionBrokerError.noActiveSession }
            let persisted = try environment.endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch)
            let origin = try NodeEndpointURL(environment.endpointStore.loadEndpoint(for: persisted.reference, identity: identity).absoluteString)
            let client = NodeTrustClient(sender: try await sender(for: membership), accountID: membership.accountID, nodeID: membership.nodeID)
            let trust = try trust(for: membership)
            let sync = NodeAccountTrustSync(trust: trust, client: client, membership: membership, nodeAccounts: nodeAccounts)
            await self.approver?.cancel()
            let approver = SyncNodeJoinApprover(trust: trust, sync: sync, client: client, origin: origin, nodeSigningKeyDigest: membership.nodeSigningKeyDigest, now: environment.now)
            self.approver = approver
            approverAccountID = membership.accountID
            do {
                let code = try await approver.createCode()
                return reply(.code(.init(url: code.url, expiresAt: code.expiresAt)))
            } catch {
                if self.approver === approver { self.approver = nil }
                return reply(failureFrom: error)
            }
        } catch {
            return reply(failureFrom: error)
        }
    }

    private func waitForJoinRequest() async -> PlainpostNodeTrustReply {
        // The approver this wait started with: a code cancelled and made again meanwhile
        // has its own, which this wait must never clear.
        guard let approver else { return reply(failure: .expired) }
        do {
            for _ in 0 ..< max(1, environment.requestWaitRounds) {
                try Task.checkCancellation()
                do {
                    if let summary = try await approver.checkForRequest(waitMilliseconds: environment.requestWaitMilliseconds) {
                        return reply(.joinRequest(Self.request(summary)))
                    }
                } catch NodeSessionError.transportCancellationAfterDispatch {
                    // The broker cut the wait short for mail (it yields its lane): still waiting.
                    return reply(.waitingForRequest)
                }
            }
            return reply(.waitingForRequest)
        } catch {
            if case SyncNodeJoinFailure.expired = error, self.approver === approver { self.approver = nil }
            return reply(failureFrom: error)
        }
    }

    private func approveJoin() async -> PlainpostNodeTrustReply {
        guard let approver else { return reply(failure: .expired) }
        do {
            // The app asked for Face ID, Touch ID or the passcode before it sent this with
            // `authenticated`. On the Mac that check runs in the app (only it can show the
            // prompt); the service trusts the flag from its one validated client, the app.
            let summary = try await approver.approve(authenticationConfirmed: true)
            if self.approver === approver { self.approver = nil }
            if let accountID = approverAccountID {
                try? nodeAccounts.mergeLabels([summary.deviceID: summary.label], accountID: accountID)
                syncs[accountID] = .current
            }
            return reply(.approved(Self.request(summary)))
        } catch {
            if self.approver === approver { self.approver = nil }
            return reply(failureFrom: error)
        }
    }

    private static func request(_ summary: SyncNodeJoinRequestSummary) -> PlainpostNodeTrustReply.JoinRequest {
        .init(deviceID: summary.deviceID.rawValue, platform: summary.platform, label: summary.label, existingMember: summary.existingMember)
    }

    // MARK: Removal (§4.2)

    private func remove(_ deviceID: String) async -> PlainpostNodeTrustReply {
        do {
            let membership = try currentMember()
            guard let target = try? AccountDeviceID(deviceID) else { return reply(failure: .notMember) }
            let sync = try await makeSync(membership)
            let removal = NodeAccountDeviceRemoval(trust: try trust(for: membership), authority: NodeTrustAuthorityRemote(sync: sync), deviceID: membership.deviceID)
            // The app asked for local authentication before sending this (`authenticated`,
            // checked above); the service can't show the prompt itself.
            try await removal.remove(target, authenticate: { true })
            lastSync = .current
            return reply(.removed(deviceID: deviceID))
        } catch {
            return reply(failureFrom: error)
        }
    }

    // MARK: Roles

    private func changeRole(_ deviceID: String, to role: String) async -> PlainpostNodeTrustReply {
        do {
            let membership = try currentMember()
            guard let target = try? AccountDeviceID(deviceID), role == AccountTrustV2.roleAdmin || role == AccountTrustV2.roleMember else { return reply(failure: .notMember) }
            let sync = try await makeSync(membership)
            let change = NodeAccountRoleChange(trust: try trust(for: membership), authority: NodeTrustAuthorityRemote(sync: sync), deviceID: membership.deviceID)
            // The app asked for local authentication before sending this (`authenticated`, checked above).
            try await change.change(target, to: role, authenticate: { true })
            lastSync = .current
            return reply(.roleChanged(deviceID: deviceID, role: role))
        } catch {
            return reply(failureFrom: error)
        }
    }

    // MARK: Recovery key

    private func recoveryKeyBinding() -> PlainpostNodeTrustReply {
        do {
            let membership = try currentMember()
            guard let head = try credentials.loadCurrentTrustHead(for: membership.accountID), let node = head.nodeRecord, let own = head.member(membership.deviceID) else { return reply(failure: .notMember) }
            var origin: String?
            if let identity = try? credentials.loadExistingDeviceIdentity(),
               let persisted = try? environment.endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch),
               let endpoint = try? environment.endpointStore.loadEndpoint(for: persisted.reference, identity: identity) {
                origin = endpoint.absoluteString
            }
            return reply(.recoveryKeyBinding(accountID: membership.accountID.rawValue, personID: own.personID.rawValue, role: own.role, nodeID: node.deviceID.rawValue, nodeSigningKeyDigest: NodeAccountCrypto.sha256(node.signingKey), origin: origin))
        } catch {
            return reply(failureFrom: error)
        }
    }

    /// The Node orders the key's admission. `evidence` holds only its public half and its
    /// signature. A stale head is synced and the commit rebuilt once.
    private func addRecoveryKey(_ evidence: Data) async -> PlainpostNodeTrustReply {
        do {
            let membership = try currentMember()
            guard case .recoveryMember(let member) = try NodeTrustEvidenceV2.decode(evidence), member.accountID == membership.accountID else { return reply(failure: .refused) }
            let trust = try trust(for: membership)
            let authority = NodeTrustAuthorityRemote(sync: try await makeSync(membership))
            for attempt in 0 ..< 2 {
                _ = try await authority.synchronize(trust)
                let entry = try await trust.makeRecoveryMemberAdmission(evidence: member, authenticationConfirmed: true)
                do {
                    _ = try await authority.submit(entry, into: trust)
                    _ = try? await makeSync(membership).publishNotices()
                    lastSync = .current
                    return reply(.recoveryKeyAdded)
                } catch NodeTrustClientError.staleParent where attempt == 0 {
                    continue
                }
            }
            return reply(failure: .refused)
        } catch {
            return reply(failureFrom: error)
        }
    }

    private func removeRecoveryKey() async -> PlainpostNodeTrustReply {
        do {
            let membership = try currentMember()
            let sync = try await makeSync(membership)
            let trust = try trust(for: membership)
            let authority = NodeTrustAuthorityRemote(sync: sync)
            guard let head = try await authority.synchronize(trust), let person = head.member(membership.deviceID)?.personID, let key = head.recoveryKey(of: person) else { return reply(.recoveryKeyRemoved) }
            try await NodeAccountDeviceRemoval(trust: trust, authority: authority, deviceID: membership.deviceID).remove(key.deviceID, authenticate: { true })
            lastSync = .current
            return reply(.recoveryKeyRemoved)
        } catch {
            return reply(failureFrom: error)
        }
    }

    // MARK: Erase (§4.5)

    private func erase() async -> PlainpostNodeTrustReply {
        do {
            let membership = try currentMember()
            // Erase authorization is admin only (team-foundations §2.4); a member is told why.
            guard isAdmin(membership) else { return reply(failure: .notAdmin) }
            let sender = try await sender(for: membership)
            let signed = try await sender.sendCapturingSignedRequest(method: "POST", path: "/v1/operations/erase", body: try NodeSyncCodec.encodeEraseRequest(confirmation: Self.eraseConfirmation), maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
            guard signed.response.statusCode == 200 else {
                return reply(failure: (500 ... 599).contains(signed.response.statusCode) ? .unavailable : .refused)
            }
            let result = try NodeSyncCodec.decodeOperationResult(signed.response.body, expectedKind: "node-sync.erase-result.v1")
            // Waiting for the operator (an external backup copy): the Node isn't erased yet.
            guard result.state == .erased else { return reply(failure: .eraseNeedsOperator) }
            try await endSession(membership, .erased)
            return reply(.erased)
        } catch {
            return reply(failureFrom: error)
        }
    }

    // MARK: Hosted Plainpost Sync (P1-6)

    /// The data export's read cap: the Node's document is at most 7 MiB.
    static let dataExportResponseBytes = 8 * 1_048_576

    /// Whether the target membership's Node lists `feature`. Throws without a live one.
    private func nodeLists(_ feature: String) async throws -> Bool {
        let membership = try currentMember()
        let client = NodeTrustClient(sender: try await sender(for: membership), accountID: membership.accountID, nodeID: membership.nodeID)
        return try await client.capabilityFeatures().contains(feature)
    }

    /// `GET /v1/devices/activity`, after a Check Now that found the Node current: when the Node
    /// last heard from each member device. Anything but a readable answer from a Node that lists
    /// `device_activity.v1` leaves it unknown, so the page shows no "not seen" hint rather
    /// than a wrong one. A check that didn't reach the Node asks nothing more of it, and nor does
    /// one that found it restored from an older backup (`.rollback`): its request records came
    /// back with the backup, so every device it hasn't heard from since would read as gone for
    /// weeks.
    private func refreshDeviceActivity() async {
        guard lastSync == .current, let found = try? targetMembership(), let membership = Optional(found), !membership.removed else {
            deviceActivity = nil
            return
        }
        do {
            guard try await nodeLists(NodeSyncCapabilities.deviceActivity),
                  let answer = try await hostedRequest("GET", NodeSyncPlatformCodec.deviceActivityPath, body: Data(), maximumResponseBytes: 64 * 1024)
            else {
                deviceActivity = nil
                return
            }
            let activity = try NodeSyncPlatformCodec.decodeDeviceActivity(answer)
            deviceActivity = Dictionary(activity.devices.map { ($0.deviceID, $0.lastSeenDay) }, uniquingKeysWith: { first, _ in first })
        } catch {
            nodeAccountActionsLogger.error("node_account_device_activity_failed error=\(String(reflecting: error), privacy: .public)")
            deviceActivity = nil
        }
    }

    /// A signed request on this device's session; the answer only when it is 200. `adminOnly` routes (export, erase
    /// authorization) read a 403 as this device's role being refused; elsewhere a 403 is an ordinary refusal.
    private func hostedRequest(_ method: String, _ path: String, body: Data, maximumResponseBytes: Int, adminOnly: Bool = false) async throws -> Data? {
        let sender = try await sender(for: try currentMember())
        let signed = try await sender.sendCapturingSignedRequest(method: method, path: path, body: body, maximumResponseBytes: maximumResponseBytes)
        guard signed.response.statusCode == 200 else {
            let reason = (try? NodeSyncCodec.decodeProblem(signed.response.body))?.reason?.rawValue
            nodeAccountActionsLogger.error("node_account_hosted_refused path=\(path, privacy: .public) status=\(signed.response.statusCode, privacy: .public) reason=\(reason ?? "none", privacy: .public)")
            // 403 on an admin-only route: the Node refused this device's role.
            if adminOnly, signed.response.statusCode == 403 { throw NodeAccountHostedRefusal.notAdmin }
            return nil
        }
        return signed.response.body
    }

    /// `GET /v1/search/settings`, or `PUT` with `update`: the settings after it.
    private func searchSettings(update: PlainpostNodeSearchSettingsUpdate?) async -> PlainpostNodeTrustReply {
        do {
            // Checked before anything is sent: an override this app can't write.
            let body = try update.map { update in
                try NodeSyncPlatformCodec.encodeSearchSettingsUpdate(NodeSyncSearchSettingsUpdate(bodyIndex: update.bodyIndex, accounts: try update.overrides.map { account in
                    guard let override = NodeSyncSearchOverride(rawValue: account.override) else { throw NodeSyncError.invalidValue }
                    return NodeSyncSearchAccountOverride(logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(account.logicalMailboxID), override: override)
                }))
            }
            guard try await nodeLists(NodeSyncCapabilities.searchSettings) else { return reply(failure: .unavailable) }
            guard let answer = try await hostedRequest(body == nil ? "GET" : "PUT", NodeSyncPlatformCodec.searchSettingsPath, body: body ?? Data(), maximumResponseBytes: NodeTLSClient.maximumResponseBytes) else {
                return reply(failure: .unavailable)
            }
            let settings = try NodeSyncPlatformCodec.decodeSearchSettings(answer)
            return reply(.searchSettings(PlainpostNodeSearchSettings(bodyIndex: settings.bodyIndex, accounts: try settings.accounts.map { account in
                PlainpostNodeSearchSettings.Account(logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(account.logicalMailboxID), override: account.override.rawValue, bodyIndex: account.bodyIndex, rebuilding: account.rebuilding)
            })))
        } catch {
            return reply(failureFrom: error)
        }
    }

    /// `GET /v1/account/data-export`: the document as the Node sent it. Only its `kind` is
    /// checked; its payloads may hold what a full parse refuses (`data-export.md`).
    ///
    /// `NodeAccountRawJSON.members` scans the whole document to find `kind`, and its scanner
    /// refuses JSON nested 64 levels deep or more (`value(depth:)`). The export's envelope is 4
    /// levels deep, so a user record whose `payload` nests about 60 levels or more makes the
    /// whole export read as unavailable ("Couldn’t download your data."), never a partial file.
    private func dataExport() async -> PlainpostNodeTrustReply {
        do {
            // Admin only (owner decision 2026-11-20): the Node answers a member 403 too.
            guard isAdmin(try currentMember()) else { return reply(failure: .notAdmin) }
            guard try await nodeLists(NodeSyncCapabilities.dataExport),
                  let answer = try await hostedRequest("GET", "/v1/account/data-export", body: Data(), maximumResponseBytes: Self.dataExportResponseBytes, adminOnly: true),
                  let kind = try? NodeAccountRawJSON.members(answer, maximumBytes: Self.dataExportResponseBytes)["kind"],
                  (try? NodeAccountRawJSON.string(kind)) == "node-account.data-export.v1"
            else { return reply(failure: .unavailable) }
            return reply(.dataExport(answer))
        } catch {
            return reply(failureFrom: error)
        }
    }

    /// `POST /v1/account/erase-authorization`: a fresh Node document as the Node sent it.
    private func eraseAuthorization() async -> PlainpostNodeTrustReply {
        do {
            guard isAdmin(try currentMember()) else { return reply(failure: .notAdmin) }
            guard try await nodeLists(NodeSyncCapabilities.eraseAuthorization),
                  let answer = try await hostedRequest("POST", "/v1/account/erase-authorization", body: Data(#"{"kind":"node-account.erase-authorization-request.v1"}"#.utf8), maximumResponseBytes: 64 * 1024, adminOnly: true),
                  let document = try? NodeSignedDocumentV1.decode(answer, maximumBytes: 64 * 1024),
                  document.kind == "node-account.erase-authorization.v1"
            else { return reply(failure: .unavailable) }
            return reply(.eraseAuthorization(answer))
        } catch {
            return reply(failureFrom: error)
        }
    }

    /// `POST /v1/account/erase-schedule/cancel`: `cancelled`, or `none` when nothing was
    /// scheduled. An erase already underway (409 `erase_underway`) can't be stopped.
    private func cancelEraseSchedule() async -> PlainpostNodeTrustReply {
        do {
            guard try await nodeLists(NodeSyncCapabilities.eraseSchedule),
                  let answer = try await hostedRequest("POST", "/v1/account/erase-schedule/cancel", body: Data(#"{"kind":"node-account.erase-schedule-cancel-request.v1"}"#.utf8), maximumResponseBytes: 64 * 1024),
                  let fields = try? NodeAccountRawJSON.members(answer, maximumBytes: 64 * 1024),
                  let kind = fields["kind"], (try? NodeAccountRawJSON.string(kind)) == "node-account.erase-schedule-cancel-result.v1",
                  let state = fields["state"].flatMap({ try? NodeAccountRawJSON.string($0) })
            else { return reply(failure: .unavailable) }
            switch state {
            case "cancelled": return reply(.eraseScheduleCancelled(true))
            case "none": return reply(.eraseScheduleCancelled(false))
            default: return reply(failure: .unavailable)
            }
        } catch {
            return reply(failureFrom: error)
        }
    }

    /// Plainpost Sync erased this device's Node: the session goes and the accounts are
    /// released. The Node isn't asked; it is gone.
    private func leaveErasedHostedNode() async -> PlainpostNodeTrustReply {
        do {
            try await endSession(try currentMember(), .erased)
            return reply(.erased)
        } catch {
            return reply(failureFrom: error)
        }
    }

    // MARK: Failures

    /// The plain cause the page shows for a runtime error.
    static func failure(for error: Error) -> PlainpostNodeTrustFailure {
        switch error {
        case let error as SyncNodeJoinFailure:
            switch error {
            case .expired: return .expired
            case .refused: return .refused
            case .notAdmitted: return .notAdmitted
            case .alreadyMember: return .alreadyMember
            case .noDeviceIdentity: return .noDeviceIdentity
            }
        case let error as NodeAccountGenesis.Failure:
            switch error {
            case .notGenesisProfile: return .wrongServerSetup
            case .alreadyMember: return .alreadyMember
            case .refused: return .setUpRefused
            case .untrustedResponse: return .untrusted
            case .noDeviceIdentity: return .noDeviceIdentity
            }
        case let error as NodeAccountDeviceRemoval.Failure:
            switch error {
            case .notAuthenticated: return .notAuthenticated
            case .cannotRemoveThisDevice: return .cannotRemoveThisDevice
            case .cannotRemoveNode: return .cannotRemoveNode
            case .notAMember: return .notMember
            case .notPermitted: return .notAdmin
            }
        case let error as NodeAccountRoleChange.Failure:
            switch error {
            case .notAuthenticated: return .notAuthenticated
            case .notAdmin: return .notAdmin
            case .notAMember: return .notMember
            case .lastAdmin: return .lastAdmin
            }
        case is AccountTrustUpdateRequired:
            return .updateRequired
        case is NodeAccountHostedRefusal:
            return .notAdmin
        case let error as NodeTrustClientError:
            switch error {
            case .unavailable: return .unavailable
            case .staleParent, .refused: return .refused
            case .deviceRemoved: return .notAdmitted
            case .notFound: return .expired
            case .untrustedResponse: return .untrusted
            case .updateRequired: return .updateRequired
            case .appUpdateRequired: return .appUpdateRequired
            }
        case let error as NodeAccountReconnect.Failure:
            switch error {
            case .noUsableChain: return .reconnectNoChain
            case .needsAddress: return .reconnectNeedsAddress
            case .removed: return .reconnectRemoved
            case .notRecognized(let atTypedAddress): return atTypedAddress ? .reconnectNotRecognizedAtAddress : .reconnectNotRecognized
            case .otherServer: return .reconnectOtherServer
            case .choose: return .reconnectChoose
            case .alreadyMember: return .alreadyMember
            }
        case is NodeAccountTrustSync.Failure:
            return .untrusted
        case let error as NodeSessionError:
            switch error {
            case .nodeUnreachable, .transportFailure, .transportFailureAfterDispatch, .transportCancellationAfterDispatch: return .unreachable
            case .authenticationRejected: return .notAdmitted
            // A wrong device clock (ENG-4) says nothing about membership: the Node can't be used until the clock is
            // fixed, which the status line asks for.
            case .invalidValue, .applicationResultUncertain, .clockSkew: return .unavailable
            }
        case let error as NodeSessionBrokerError:
            switch error {
            case .noActiveSession, .noEnrolledNode: return .notMember
            case .notAdmitted: return .notAdmitted
            case .pathNotAllowed, .unavailable: return .unavailable
            }
        case is URLError:
            return .unreachable
        case let error as AccountProtocolError where error == .malformedWire || error == .nonCanonicalValue:
            return .invalidCode
        default:
            return .unavailable
        }
    }
}

/// A join poll's answer out of the custody lease's body.
private final class JoinPollBox: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: SyncNodeJoiner.Progress?
    var value: SyncNodeJoiner.Progress? { lock.withLock { stored } }
    func set(_ value: SyncNodeJoiner.Progress) { lock.withLock { stored = value } }
}

/// A hosted route's refusal of this device's role: the Node's 403.
enum NodeAccountHostedRefusal: Error, Equatable {
    case notAdmin
}

/// The membership a `forMembership` command names, for the commands it wraps (#76). A task local: concurrent
/// commands on the actor each keep their own.
enum NodeAccountTrustTarget {
    @TaskLocal static var accountID: PlainpostAccountID?
}
