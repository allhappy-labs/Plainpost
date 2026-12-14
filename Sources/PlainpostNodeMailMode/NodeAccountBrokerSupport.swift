import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeTransport
import os

private let nodeAccountBrokerLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-account-broker")

extension NodeSessionAdmissionPolicy {
    /// A Node account's admission (§6.3): read-write when this device is in
    /// its verified local head with its own keys and holds a session. No token, no lease, no
    /// read-only mode: the Node judges every request.
    public static func nodeAccountAdmission(
        membership: NodeAccountMembership,
        head: AccountTrustStateV2?,
        publicBundle: AccountPublicKeyBundle
    ) throws -> NodeSessionAdmission {
        guard !membership.removed else { throw NodeSessionBrokerError.notAdmitted }
        guard let head, head.accountID == membership.accountID,
              let node = head.nodeRecord, node.deviceID == membership.nodeID,
              NodeAccountCrypto.sha256(node.signingKey) == membership.nodeSigningKeyDigest
        else { throw NodeSessionBrokerError.noEnrolledNode }
        // Only a device record with a known role and suite authenticates on the Node.
        guard let own = head.member(membership.deviceID), own.kind == AccountTrustV2.kindDevice, own.publicBundle == publicBundle,
              own.authority == .admin || own.authority == .member
        else { throw NodeSessionBrokerError.notAdmitted }
        return .readWrite
    }
}

/// Fires when this device's verified chain says it was removed from its
/// Node account. The process that owns the mail store (the Mac service, the
/// iPhone app) releases the Node's accounts at once instead of waiting for
/// its next pass; `NodeSessionBroker.trustedNode()` already reports `.none`.
public final class NodeAccountRemovalSignal: @unchecked Sendable {
    private let lock = NSLock()
    private var handler: (@Sendable () -> Void)?

    public init() {}

    /// The latest handler replaces any earlier one; nil removes it.
    public func set(_ handler: (@Sendable () -> Void)?) { lock.withLock { self.handler = handler } }

    /// Runs the handler: after a verified removal, or after this device erased its Node.
    public func fire() { lock.withLock { handler }?() }
}

/// A Node account's local custody checks (the core lane's `CoreNodeSessionHost.nodeAccount` resolver, both
/// apps): the membership and the verified trust head in this device's Keychain, never from Central. A device with no Node-account membership has no
/// Node session (Direct).
public final class NodeAccountBrokerRuntime: @unchecked Sendable {
    private let credentials: AccountCredentialStore
    private let nodeAccounts: NodeAccountStore
    private let endpointStore: SyncNodeEndpointStore
    private let platform: AccountPlatform
    /// Fired after a verified removal ended this device's session.
    public let removal: NodeAccountRemovalSignal
    /// Fired once when `formerNodeRelease` first records a missing membership: the host tells its Sync Node page.
    public let membershipMissing = NodeAccountRemovalSignal()

    public init(credentials: AccountCredentialStore, endpointStore: SyncNodeEndpointStore, platform: AccountPlatform, nodeAccounts: NodeAccountStore? = nil, removal: NodeAccountRemovalSignal = NodeAccountRemovalSignal()) {
        self.removal = removal
        self.credentials = credentials
        self.nodeAccounts = nodeAccounts ?? credentials.makeNodeAccountStore()
        self.endpointStore = endpointStore
        self.platform = platform
    }

    /// What this device's Keychain says about a Node-account membership.
    public enum MembershipRead: Equatable, Sendable {
        /// No such membership item: a Direct device (or another account's ID), no Node session.
        case none
        case member(NodeAccountMembership)
        /// The item exists but can't be read now (a locked Keychain, a corrupt
        /// record). The device fails closed.
        case unreadable
    }

    /// The membership of the Node account the core names (the session host's lookup, `NodeClientConfig.nodeAccountID`).
    public func readMembership(nodeAccountID: String) -> MembershipRead {
        read { try nodeAccounts.loadMembership(nodeAccountID: nodeAccountID) }
    }

    /// The membership this device's one Node client serves (`NodeAccountStore.loadActiveMembership`).
    public func readActiveMembership() -> MembershipRead {
        read { try nodeAccounts.loadActiveMembership() }
    }

    private func read(_ load: () throws -> NodeAccountMembership?) -> MembershipRead {
        do {
            return try load().map(MembershipRead.member) ?? .none
        } catch {
            nodeAccountBrokerLogger.error("node_account_membership_unreadable error=\(String(reflecting: error), privacy: .public)")
            return .unreadable
        }
    }

    /// Every live membership, in store order: one Node client each (#76). Empty with none or while they can't be read.
    public func liveMemberships() -> [NodeAccountMembership] {
        do {
            return try nodeAccounts.loadMemberships().filter { !$0.removed }
        } catch {
            nodeAccountBrokerLogger.error("node_account_membership_unreadable error=\(String(reflecting: error), privacy: .public)")
            return []
        }
    }

    /// The membership this device's Node client serves, removed or not; nil with none or while it can't be read.
    public func activeMembership() -> NodeAccountMembership? {
        if case .member(let membership) = readActiveMembership() { return membership }
        return nil
    }

    /// The per-operation local check: admission and the binding to this
    /// account, device, Node and epoch. A Keychain read that fails throws `unavailable` (try again), never what an absent item says
    /// (`noActiveSession`, `noEnrolledNode`): the hosts read those as "no session" and the page as a
    /// Node that forgot this device.
    public func check(_ membership: NodeAccountMembership) throws -> NodeSessionCheck {
        let identity: AccountDeviceIdentity?
        let head: AccountTrustStateV2?
        do {
            identity = try credentials.loadExistingDeviceIdentity()
            head = try credentials.loadCurrentTrustHead(for: membership.accountID)
        } catch {
            nodeAccountBrokerLogger.error("node_account_check_unreadable error=\(String(reflecting: error), privacy: .public)")
            throw NodeSessionBrokerError.unavailable
        }
        guard let identity else { throw NodeSessionBrokerError.noActiveSession }
        let admission = try NodeSessionAdmissionPolicy.nodeAccountAdmission(membership: membership, head: head, publicBundle: identity.publicBundle)
        let binding = ["node-account", membership.accountID.rawValue, membership.deviceID.rawValue, membership.nodeID.rawValue, membership.trustEpoch.wireValue].joined(separator: "/")
        return NodeSessionCheck(admission: admission, binding: binding)
    }

    /// What happens to this device's Node-backed accounts now (both hosts: the iPhone's
    /// `IOSCoreNodeClient`, the Mac service's `ServiceNodeClient`).
    public enum FormerNodeRelease: Equatable, Sendable {
        /// Nothing is Node-backed, or every membership's trusted Node is still theirs (or can't be read now).
        case keep
        /// Release these Nodes' accounts (`ReleaseNodeAccounts{nodeID}`, #76): their memberships ended (the verified
        /// chain removed this device, or it erased that Node) while another membership stays live. Lower-case, sorted.
        case releaseNodes([String])
        /// Release every Node-backed account (`ReleaseNodeAccounts` without a Node): no membership is live any more
        /// (the verified chain removed this device, it erased its Node, or the person chose to stop using it).
        case release
        /// Node-backed accounts are here but the membership is gone and nobody chose to leave
        /// (a lost or unreadable Keychain item, another build's access group): nothing is
        /// released. The accounts stay as they are, the page says what happened, and only the
        /// person's Stop Using (or a join) settles it.
        case membershipMissing
    }

    /// The decision behind every automatic release of a former Node's accounts. Only verified
    /// evidence releases: a removed or erased membership, a chain that names no Node, or a
    /// leave this device recorded (`NodeAccountStore.recordLeave`). A membership that is merely
    /// absent is not evidence: releasing on it once turned an owner's iPhone Direct silently,
    /// with the Node still pushing to it.
    ///
    /// `nodeBackedNodes` are the Nodes the Node-backed accounts name (lower-case; nil: not known), so an ended
    /// membership's release is asked for only while its Node still has accounts here.
    public func formerNodeRelease(nodeBackedAccounts: Int, nodeBackedNodes: Set<String>? = nil) async -> FormerNodeRelease {
        guard nodeBackedAccounts > 0 else {
            // Nothing to release, so nothing is missing either, and a membership left while another stays goes now.
            if (try? nodeAccounts.hasLeft()) == true || ((try? nodeAccounts.loadMissingMembership()) ?? nil) != nil {
                try? nodeAccounts.clearLeaveAndMissing()
            }
            removeLeftMemberships(nodeIDs: nil)
            return .keep
        }
        let memberships: [NodeAccountMembership]
        do { memberships = try nodeAccounts.loadMemberships() } catch {
            nodeAccountBrokerLogger.error("node_account_membership_unreadable error=\(String(reflecting: error), privacy: .public)")
            return .keep
        }
        if !memberships.isEmpty {
            // One release per ended membership's Node (#76); every Node's only once no membership here is live. A
            // trust that can't be read counts as live: its Node's accounts never go on it.
            var live: Set<String> = [], ended: Set<String> = []
            for membership in memberships {
                let node = membership.nodeID.rawValue.lowercased()
                if await trustedNode(membership) == NodeSessionTrustedNode.none { ended.insert(node) } else { live.insert(node) }
            }
            if live.isEmpty { return .release }
            let release = ended.subtracting(live).filter { nodeBackedNodes?.contains($0) ?? true }
            // A membership left with no accounts of its Node here has nothing to release: it goes now.
            removeLeftMemberships(nodeIDs: ended.subtracting(live).subtracting(release))
            return release.isEmpty ? .keep : .releaseNodes(release.sorted())
        }
        let left: Bool
        do { left = try nodeAccounts.hasLeft() } catch {
            nodeAccountBrokerLogger.error("node_account_leave_unreadable error=\(String(reflecting: error), privacy: .public)")
            return .keep
        }
        if left { return .release }
        let known = (try? nodeAccounts.loadMissingMembership()) ?? nil
        if known == nil {
            nodeAccountBrokerLogger.fault("node_account_membership_missing node_backed_accounts=\(nodeBackedAccounts, privacy: .public) released=0")
            do {
                try nodeAccounts.recordMissingMembership(nodeBackedAccounts: nodeBackedAccounts)
                membershipMissing.fire()
            } catch {
                nodeAccountBrokerLogger.error("node_account_missing_not_recorded error=\(String(reflecting: error), privacy: .public)")
            }
        }
        return .membershipMissing
    }

    /// The memberships this device left (Stop Using one of several, #76) whose Node is in `nodeIDs` (nil: any) go:
    /// their Node's accounts are released, or there were none.
    private func removeLeftMemberships(nodeIDs: Set<String>?) {
        do {
            let ids = try nodeIDs ?? Set(nodeAccounts.loadMemberships().map { $0.nodeID.rawValue.lowercased() })
            guard !ids.isEmpty else { return }
            try nodeAccounts.removeLeftMemberships(nodeIDs: ids)
        } catch {
            nodeAccountBrokerLogger.error("node_account_left_not_removed error=\(String(reflecting: error), privacy: .public)")
        }
    }

    /// The Nodes this device erased (each membership that ended `erased`, lower-case): their records are gone, so the
    /// release drops their unsent conversation-object writes (`ReleaseNodeAccounts.erasedNodeIDs`, owner decision
    /// 2026-11-21). Any other ended membership's Node keeps them queued for this device joining it again. Empty when
    /// the memberships don't read: nothing is dropped on a guess.
    public func erasedNodes() -> Set<String> {
        guard let memberships = try? nodeAccounts.loadMemberships() else { return [] }
        return Set(memberships.filter { (try? nodeAccounts.loadEndReason(accountID: $0.accountID)) == .erased }
            .map { $0.nodeID.rawValue.lowercased() })
    }

    /// One ended membership's Node's accounts were all released (`ReleaseNodeAccounts{nodeID}`): a membership this
    /// device left there goes.
    public func formerNodeReleased(nodeID: String) {
        removeLeftMemberships(nodeIDs: [nodeID.lowercased()])
    }

    /// The release `formerNodeRelease` asked for finished with every account released.
    public func formerNodeReleased() {
        do { try nodeAccounts.clearLeaveAndMissing() } catch {
            nodeAccountBrokerLogger.error("node_account_leave_not_cleared error=\(String(reflecting: error), privacy: .public)")
        }
    }

    /// The Node the verified chain names, or `.none` once the chain removed
    /// this device: then the device releases the Node's accounts.
    public func trustedNode(_ membership: NodeAccountMembership) async -> NodeSessionTrustedNode? {
        if membership.removed { return NodeSessionTrustedNode.none }
        guard let identity = try? credentials.loadExistingDeviceIdentity(),
              let trust = try? credentials.makeTrustCoordinator(accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: identity),
              let head = try? await trust.currentState(), head.accountID == membership.accountID
        else { return nil }
        return head.nodeRecord
            .map { .node($0.deviceID.rawValue.lowercased()) } ?? NodeSessionTrustedNode.none
    }
}
