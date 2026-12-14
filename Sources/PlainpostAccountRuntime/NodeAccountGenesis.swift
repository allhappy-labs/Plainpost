import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport

/// Sets up a new Node account from a v3 Server Setup file: this device becomes the first admin of a new person, the
/// Node becomes the account. No Central is involved: the file pins the Node's key, the Node presents its keys under the
/// file's capability, and the one trust v2 genesis (this device and the Node, a personal audience, the Node's
/// presentation as evidence) goes to `POST /v1/bootstrap/genesis`.
public struct NodeAccountGenesis: Sendable {
    public enum Failure: Error, Equatable, Sendable {
        /// The file isn't a v3 genesis file.
        case notGenesisProfile
        /// This device already holds another Node account.
        case alreadyMember
        /// The Node took another genesis, or refused this one.
        case refused
        /// The Node's answer doesn't match what this device sent.
        case untrustedResponse
        /// This process may not create the device identity (the Mac
        /// service), and the app hasn't created it yet.
        case noDeviceIdentity
    }

    private let credentials: AccountCredentialStore
    private let nodeAccounts: NodeAccountStore
    private let endpointStore: SyncNodeEndpointStore
    private let profileStore: any SyncNodeBootstrapProfileStoring
    private let bootstrap: NodeAccountBootstrapClient
    private let platform: AccountPlatform
    private let random: @Sendable (Int) throws -> Data
    private let createsIdentity: Bool

    /// `createsIdentity` false: only an existing device identity is used.
    /// The Mac service never creates one (§6.4); the app does, first.
    public init(
        credentials: AccountCredentialStore,
        nodeAccounts: NodeAccountStore,
        endpointStore: SyncNodeEndpointStore,
        profileStore: any SyncNodeBootstrapProfileStoring,
        platform: AccountPlatform,
        bootstrap: NodeAccountBootstrapClient = NodeAccountBootstrapClient(),
        random: @escaping @Sendable (Int) throws -> Data = AccountRandom.secure,
        createsIdentity: Bool = true
    ) {
        self.credentials = credentials; self.nodeAccounts = nodeAccounts; self.endpointStore = endpointStore
        self.profileStore = profileStore; self.bootstrap = bootstrap; self.platform = platform; self.random = random
        self.createsIdentity = createsIdentity
    }

    /// Creates the account on the Node named by `profile` and connects this
    /// device as its owner, labelled `label`. Interrupted after the Node took
    /// the genesis, `resume()` finishes it. `noOperatorAdmission` records in the chain that no
    /// server may add a device; it is always on for Plainpost Sync, and a choice on your own server.
    @discardableResult
    public func setUp(profile: SyncNodeBootstrapProfile, label: String, noOperatorAdmission: Bool = true, audience: AccountTrustAudienceV2 = .personal) async throws -> NodeAccountMembership {
        guard profile.purpose == .genesis else { throw Failure.notGenesisProfile }
        if let journal = try nodeAccounts.loadGenesisJournal() {
            guard journal.capabilityID == profile.capabilityID else { throw Failure.alreadyMember }
            return try await finish(journal, profile: profile)
        }
        guard NodeAccountLimits.validLabel(label) else { throw AccountProtocolError.malformedWire }
        // One tenant per install (owner decision Q4): a Node this device is already a member of takes no second
        // genesis from it. Another Node's tenant is another membership (§2.2).
        if try nodeAccounts.loadMemberships().contains(where: { !$0.removed && $0.nodeID == profile.nodeDeviceID }) { throw Failure.alreadyMember }
        let presentation = try await bootstrap.presentation(for: profile)
        let identity: AccountDeviceIdentity
        if createsIdentity {
            identity = try credentials.loadOrCreateDeviceIdentity()
        } else {
            guard let existing = try credentials.loadExistingDeviceIdentity() else { throw Failure.noDeviceIdentity }
            identity = existing
        }
        let accountID = try PlainpostAccountID(NodeAccountCrypto.uuidV4(random(16)))
        let deviceID = try AccountDeviceID(NodeAccountCrypto.uuidV4(random(16)))
        let trust = try credentials.makeTrustCoordinator(accountID: accountID, deviceID: deviceID, platform: platform, identity: identity)
        let entry = try await trust.makeNodeGenesis(presentation: presentation, audience: audience, noOperatorAdmission: noOperatorAdmission)
        let body = try NodeTrustWire.genesisRequest(entry: entry, label: label)
        let membership = try NodeAccountMembership(
            accountID: accountID, deviceID: deviceID, platform: platform, nodeID: presentation.nodeDeviceID,
            nodeSigningKeyDigest: profile.signingKeyDigest, trustEpoch: entry.state.epoch, label: label,
            personID: entry.state.member(deviceID)?.personID, role: entry.state.member(deviceID)?.role
        )
        let journal = NodeAccountGenesisJournal(membership: membership, origin: profile.canonicalOrigin.url.absoluteString, capabilityID: profile.capabilityID, body: body)
        // `resume` needs the file's capability to send the same bytes again.
        try profileStore.importProfile(profile)
        // Journaled before it is sent: the Node may take it and the answer be
        // lost, and only these exact bytes converge on a retry.
        try nodeAccounts.saveGenesisJournal(journal)
        return try await finish(journal, profile: profile)
    }

    /// Finishes a genesis this device sent but didn't install, with the
    /// imported Server Setup file it came from. Returns nil with none.
    public func resume() async throws -> NodeAccountMembership? {
        guard let journal = try nodeAccounts.loadGenesisJournal() else { return nil }
        guard let profile = try profileStore.load(), profile.capabilityID == journal.capabilityID else { throw Failure.untrustedResponse }
        return try await finish(journal, profile: profile)
    }

    private func finish(_ journal: NodeAccountGenesisJournal, profile: SyncNodeBootstrapProfile) async throws -> NodeAccountMembership {
        let membership = journal.membership
        guard let identity = try credentials.loadExistingDeviceIdentity(),
              journal.origin == profile.canonicalOrigin.url.absoluteString
        else { throw Failure.untrustedResponse }
        let (entry, label) = try NodeTrustWire.decodeGenesisRequest(journal.body)
        let state = entry.state
        // The journal's membership must be what its body says: this device, with its keys, the account's first admin,
        // and the file's Node.
        guard state.accountID == membership.accountID, state.signerDeviceID == membership.deviceID,
              let own = state.member(membership.deviceID), own.kind == AccountTrustV2.kindDevice, own.platform == membership.platform.rawValue,
              own.role == AccountTrustV2.roleAdmin, own.publicBundle == identity.publicBundle,
              state.epoch == membership.trustEpoch,
              let node = state.nodeRecord, node.deviceID == membership.nodeID, node.deviceID == profile.nodeDeviceID,
              NodeAccountCrypto.sha256(node.signingKey) == membership.nodeSigningKeyDigest,
              membership.nodeSigningKeyDigest == profile.signingKeyDigest, label == membership.label
        else { throw Failure.untrustedResponse }
        let trust = try credentials.makeTrustCoordinator(accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: identity)
        if try await trust.currentHead()?.commitDigest != entry.commitDigest {
            let result: (accountID: PlainpostAccountID, nodeID: AccountDeviceID, head: NodeTrustCheckpointV1)
            do {
                result = try await bootstrap.genesis(body: journal.body, profile: profile)
            } catch NodeTrustClientError.refused {
                // Another genesis won, or the Node refused this one: nothing
                // was set up for this device.
                try nodeAccounts.clearGenesisJournal()
                throw Failure.refused
            }
            guard result.accountID == membership.accountID, result.nodeID == membership.nodeID, result.head == entry.checkpoint else { throw Failure.untrustedResponse }
            // The same verification every device applies to this history.
            try await trust.acceptHistory([entry])
        }
        try nodeAccounts.saveMembership(membership)
        try? nodeAccounts.mergeLabels([membership.deviceID: membership.label], accountID: membership.accountID)
        try NodeAccountSession.save(membership: membership, endpoint: profile.canonicalOrigin, identity: identity, store: endpointStore)
        try profileStore.retire(expectedCapabilityID: journal.capabilityID)
        try nodeAccounts.clearGenesisJournal()
        return membership
    }
}
