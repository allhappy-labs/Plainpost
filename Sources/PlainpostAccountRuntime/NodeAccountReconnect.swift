import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport
import os

private let nodeAccountReconnectLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-account-reconnect")

/// Reconnects a device whose Node-account membership is gone but whose own verified chain still
/// admits it (both apps; the owner's iPhone, 2026-11-12). Nothing new is trusted and nothing is
/// written on the Node: the membership is rebuilt from a chain this device already verified, which
/// must list this device's exact keys and a Sync Node, after its head matches the device-local checkpoint it was
/// verified into (trust v2 checkpoints). The stored session is reused when it is whole; otherwise one starts at the address the
/// person gives (the Node answers a request number it already used with its last one, and the
/// transport continues after it). The membership is saved only after a chain sync with that Node,
/// checked against the Node key the chain names, says this device is still a member.
///
/// A Keychain can hold several such chains (chains are never deleted: an older Node account this
/// device was in). The one reconnected is never a guess: the account asked for (a recovery flow, the
/// person's pick), else only chains whose Node the kept Node-backed accounts belong to (reconnecting
/// another would have its client release them), then the last membership this device saved, then the
/// Node it last used, then the one with a whole stored session, then the one that answers at the typed
/// address. Still more than one: the person picks.
public struct NodeAccountReconnect: Sendable {
    public enum Failure: Error, Equatable, Sendable {
        /// No verified chain here lists this device's own keys and a Sync Node.
        case noUsableChain
        /// The stored session is gone: the server's address is needed.
        case needsAddress
        /// The verified chain says this device was removed. `recorded`: the membership now reads removed
        /// here (the same as a check that finds it), so its accounts are released.
        case removed(recorded: Bool)
        /// The server refused this device's signature (401). `atTypedAddress`: at the address just typed,
        /// which may simply be the wrong one.
        case notRecognized(atTypedAddress: Bool)
        /// The chains here belong to Nodes other than the one the kept accounts came from.
        case otherServer
        /// More than one chain fits: the person picks one.
        case choose([Choice])
        /// A live membership is already here.
        case alreadyMember
    }

    /// A chain the person can pick.
    public struct Choice: Equatable, Sendable {
        public let accountID: PlainpostAccountID
        public let nodeID: AccountDeviceID
        /// The server's address, from its stored session; nil when that's gone.
        public let host: String?
    }

    /// What this device knows about the Node it used, from outside the Keychain.
    public struct Evidence: Equatable, Sendable {
        /// The Nodes the kept Node-backed accounts belong to (lower case): a hard filter.
        public var keptNodeIDs: Set<String>
        /// Nodes this device used recently, most recent first (lower case): a preference.
        public var recentNodeIDs: [String]
        /// The account to reconnect (a recovery flow, the person's pick).
        public var accountID: PlainpostAccountID?

        public init(keptNodeIDs: Set<String> = [], recentNodeIDs: [String] = [], accountID: PlainpostAccountID? = nil) {
            self.keptNodeIDs = Set(keptNodeIDs.map { $0.lowercased() })
            self.recentNodeIDs = recentNodeIDs.map { $0.lowercased() }
            self.accountID = accountID
        }
    }

    /// What a reconnect found at the Node.
    public struct Result: Sendable {
        public let membership: NodeAccountMembership
        public let sync: NodeAccountTrustSync.Outcome
    }

    let credentials: AccountCredentialStore
    let nodeAccounts: NodeAccountStore
    let endpointStore: SyncNodeEndpointStore
    let platform: AccountPlatform
    let transportClient: NodeTLSClient
    let now: @Sendable () -> Date

    public init(
        credentials: AccountCredentialStore, nodeAccounts: NodeAccountStore, endpointStore: SyncNodeEndpointStore,
        platform: AccountPlatform, transportClient: NodeTLSClient = NodeTLSClient(), now: @escaping @Sendable () -> Date = Date.init
    ) {
        self.credentials = credentials
        self.nodeAccounts = nodeAccounts
        self.endpointStore = endpointStore
        self.platform = platform
        self.transportClient = transportClient
        self.now = now
    }

    /// Whether a verified chain here still lists this device's exact keys on `platform` and a Sync Node: what the
    /// setup page asks before it offers Reconnect, on a device with no membership and no kept accounts (both apps).
    /// Local and cheap: the stored heads only, nothing sent (Reconnect checks the head against its checkpoint before
    /// it trusts it). False when anything doesn't read.
    public static func hasSavedChain(credentials: AccountCredentialStore, platform: AccountPlatform) -> Bool {
        guard let identity = try? credentials.loadExistingDeviceIdentity(), let accounts = try? credentials.trustAccountIDs() else { return false }
        return accounts.contains { accountID in
            guard let head = try? credentials.loadCurrentTrustHead(for: accountID), head.accountID == accountID else { return false }
            return listing(head, identity: identity, platform: platform) != nil
        }
    }

    /// The setup page's offer (both apps): a saved chain lists this device, and the person didn't choose Stop Using
    /// here since its last membership (`NodeAccountStore.stoppedByChoice`; a record that doesn't read is no such
    /// choice). Reconnect itself still works after Stop Using: only the offer goes.
    public static func offeredOnSetUpPage(credentials: AccountCredentialStore, nodeAccounts: NodeAccountStore, platform: AccountPlatform) -> Bool {
        guard (try? nodeAccounts.stoppedByChoice()) != true else { return false }
        return hasSavedChain(credentials: credentials, platform: platform)
    }

    /// This device's member and the Sync Node in `head`: the device by its exact keys on `platform`, a v2 `device`
    /// record (with any role).
    private static func listing(
        _ head: AccountTrustStateV2, identity: AccountDeviceIdentity, platform: AccountPlatform
    ) -> (member: AccountTrustRecordV2, node: AccountTrustRecordV2)? {
        guard let member = head.members.first(where: { $0.kind == AccountTrustV2.kindDevice && $0.publicBundle == identity.publicBundle && $0.platform == platform.rawValue }),
              let node = head.nodeRecord, node.suite == AccountTrustV2.suiteP256
        else { return nil }
        return (member, node)
    }

    /// Every membership a verified chain here would give back.
    public func candidates(label: String) async throws -> [NodeAccountMembership] {
        guard let identity = try credentials.loadExistingDeviceIdentity() else { return [] }
        var found: [NodeAccountMembership] = []
        for accountID in try credentials.trustAccountIDs() {
            if let membership = try? await membership(accountID: accountID, identity: identity, label: label) { found.append(membership) }
        }
        return found
    }

    /// Reconnects; `origin` is needed only when no whole stored session is here.
    @discardableResult
    public func reconnect(label: String, origin: NodeEndpointURL?, evidence: Evidence = Evidence()) async throws -> Result {
        // A chain whose membership is live here needs no Reconnect; with only such chains, this device is a member.
        let live = Set(try nodeAccounts.loadMemberships().filter { !$0.removed }.map(\.accountID))
        guard NodeAccountLimits.validLabel(label) else { throw AccountProtocolError.malformedWire }
        guard let identity = try credentials.loadExistingDeviceIdentity() else { throw Failure.noUsableChain }
        var pool = try await candidates(label: label)
        if !live.isEmpty {
            guard pool.contains(where: { !live.contains($0.accountID) }) else { throw Failure.alreadyMember }
            pool.removeAll { live.contains($0.accountID) }
        }
        guard !pool.isEmpty else { throw Failure.noUsableChain }
        if let accountID = evidence.accountID {
            pool = pool.filter { $0.accountID == accountID }
            guard !pool.isEmpty else { throw Failure.noUsableChain }
        }
        if !evidence.keptNodeIDs.isEmpty {
            // Another Node's chain would have its client release the kept accounts (to Direct, or away with their
            // mail): never without the person choosing so (Stop Using first).
            pool = pool.filter { evidence.keptNodeIDs.contains($0.nodeID.rawValue.lowercased()) }
            guard !pool.isEmpty else { throw Failure.otherServer }
        }
        if pool.count > 1, let last = try? nodeAccounts.loadLastMembership(),
           let match = pool.first(where: { $0.accountID == last.accountID && $0.nodeID == last.nodeID }) {
            pool = [match]
        }
        if pool.count > 1, let recent = evidence.recentNodeIDs.lazy.compactMap({ node in pool.filter { $0.nodeID.rawValue.lowercased() == node } }).first(where: { !$0.isEmpty }) {
            pool = recent
        }
        if pool.count > 1 {
            let whole = pool.filter { storedSession(for: $0, identity: identity) != nil }
            if whole.count == 1 { pool = whole }
        }
        if pool.count == 1 { return try await attempt(pool[0], identity: identity, origin: origin) }
        // Several fit. With a typed address, the Node there picks: each is tried until one's Node answers as itself
        // (another Node's answers fail the key check, or it doesn't know the device: the next one is tried).
        if let origin {
            for membership in pool {
                do { return try await attempt(membership, identity: identity, origin: origin) } catch let error where Self.belongsToAnotherNode(error) { continue }
            }
            throw Failure.notRecognized(atTypedAddress: true)
        }
        let choices = pool.map { membership in
            Choice(accountID: membership.accountID, nodeID: membership.nodeID,
                   host: storedSession(for: membership, identity: identity)?.host)
        }
        if choices.allSatisfy({ $0.host == nil }) { throw Failure.needsAddress }
        throw Failure.choose(choices)
    }

    /// An error that says the Node at the address isn't this chain's (its key didn't verify) or doesn't know this
    /// device under this chain: another candidate may fit.
    private static func belongsToAnotherNode(_ error: Error) -> Bool {
        switch error {
        case Failure.notRecognized, is NodeAccountTrustSync.Failure, NodeTrustClientError.untrustedResponse: true
        default: false
        }
    }

    /// The stored session of `membership` when it is whole (its record and its endpoint read); a half-written one
    /// (its record without a readable endpoint) is removed, so it never wedges a reconnect.
    private func storedSession(for membership: NodeAccountMembership, identity: AccountDeviceIdentity) -> URL? {
        guard let stored = try? endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch) else { return nil }
        if membership.accepts(stored.session), let endpoint = try? endpointStore.loadEndpoint(for: stored.reference, identity: identity) {
            return endpoint
        }
        try? NodeAccountSession.remove(membership: membership, store: endpointStore)
        return nil
    }

    private func attempt(_ membership: NodeAccountMembership, identity: AccountDeviceIdentity, origin: NodeEndpointURL?) async throws -> Result {
        var created = false
        let outcome: NodeAccountTrustSync.Outcome
        do {
            if storedSession(for: membership, identity: identity) == nil {
                guard let origin else { throw Failure.needsAddress }
                created = true
                try NodeAccountSession.save(membership: membership, endpoint: origin, identity: identity, store: endpointStore)
            }
            let transport = try NodeAccountSession.restore(membership: membership, identity: identity, store: endpointStore, client: transportClient)
            let trust = try credentials.makeTrustCoordinator(accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: identity)
            let sync = NodeAccountTrustSync(now: now, trust: trust, client: NodeTrustClient(sender: transport, accountID: membership.accountID, nodeID: membership.nodeID), membership: membership, nodeAccounts: nodeAccounts)
            outcome = try await sync.synchronize()
        } catch Failure.needsAddress {
            throw Failure.needsAddress
        } catch {
            // Nothing of a failed reconnect stays: a session it started goes (half-written too), and no membership.
            if created { try? NodeAccountSession.remove(membership: membership, store: endpointStore) }
            nodeAccountReconnectLogger.error("node_account_reconnect_failed error=\(String(reflecting: error), privacy: .public)")
            switch error {
            case NodeSessionError.authenticationRejected:
                // Unsigned: the server didn't take this device's signature. At a just-typed address that may be
                // the wrong server; never read as a removal.
                throw Failure.notRecognized(atTypedAddress: created)
            case NodeTrustClientError.deviceRemoved:
                throw Failure.removed(recorded: false)
            default:
                throw error
            }
        }
        switch outcome {
        case .removed:
            // A removal the verified chain shows: recorded as a check records it (the session goes, the
            // membership reads removed), so the hosts release the Node's accounts.
            try? NodeAccountSession.remove(membership: membership, store: endpointStore)
            try nodeAccounts.saveMembership(membership.markingRemoved())
            throw Failure.removed(recorded: true)
        case .forkDetected:
            if created { try? NodeAccountSession.remove(membership: membership, store: endpointStore) }
            throw NodeAccountTrustSync.Failure.untrustedChain
        case .current, .advanced, .rollbackDetected, .updateRequired:
            break
        }
        try nodeAccounts.saveMembership(membership)
        try? nodeAccounts.mergeLabels([membership.deviceID: membership.label], accountID: membership.accountID)
        nodeAccountReconnectLogger.notice("node_account_reconnected")
        return Result(membership: membership, sync: outcome)
    }

    /// The membership `accountID`'s chain gives this device: the head lists this device's exact keys on this platform
    /// and a Sync Node, and it is the head the device-local checkpoint names (never trusted from the head alone).
    private func membership(accountID: PlainpostAccountID, identity: AccountDeviceIdentity, label: String) async throws -> NodeAccountMembership? {
        guard let head = try credentials.loadCurrentTrustHead(for: accountID), head.accountID == accountID,
              let listed = Self.listing(head, identity: identity, platform: platform)
        else { return nil }
        let member = listed.member, node = listed.node
        let stored = try credentials.makeTrustCoordinator(accountID: accountID, deviceID: member.deviceID, platform: platform, identity: identity)
        guard let checkpoint = try await stored.checkpoint(), let held = try await stored.currentState(), held == head,
              (try? AccountTrustChainV2(checkpoint: checkpoint, head: held)) != nil
        else { return nil }
        return try NodeAccountMembership(
            accountID: accountID, deviceID: member.deviceID, platform: platform, nodeID: node.deviceID,
            nodeSigningKeyDigest: NodeAccountCrypto.sha256(node.signingKey), trustEpoch: head.epoch, label: label,
            personID: member.personID, role: member.role)
    }
}
