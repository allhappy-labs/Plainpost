import CryptoKit
import Foundation
import os
import PlainpostAccountProtocol
import PlainpostNodeTransport

private let nodeAccountRecoveryLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-account-recovery")

/// A use this device sent, kept until it is installed. A lost answer has no words left to rebuild
/// the entry with, so the same bytes go again. It holds only what the chain will hold anyway.
public struct NodeAccountPendingRecovery: Codable, Equatable, Sendable {
    public let membership: NodeAccountMembership
    public let origin: String
    public let nodeSigningKey: Data
    public let parent: Data
    public let entry: Data
    public let label: String
    /// When it was journalled, by this device's clock.
    public let savedAt: Date
}

/// The chain and use routes of `recovery_key.v1`. The Node's key isn't known up front, so documents
/// are kept and checked once the chain gives the key.
struct NodeRecoveryClient: Sendable {
    let endpoint: NodeEndpointURL
    let client: any NodeUnauthenticatedSending
    let now: @Sendable () -> Date

    /// One page from `POST /v1/recovery/chain`, with the digest its document must bind.
    func chainPage(key: RecoveryKey, after: NodeTrustCheckpointV1?) async throws -> (document: NodeSignedDocumentV1, page: NodeTrustChainPageV2) {
        guard let host = endpoint.url.host(percentEncoded: false), let port = endpoint.url.port else { throw NodeTrustClientError.untrustedResponse }
        let audience = "\(host):\(port)"
        let issued = NodeAccountTime.truncated(now())
        let proof = try key.identity.signature(for: NodeRecoveryTranscript.chain(deviceID: key.deviceID, audience: audience, issuedAt: issued))
        var members: [(String, String)] = []
        if let after { members.append(("after", after.encoded)) }
        members += [
            ("deviceID", NodeAccountJSON.string(key.deviceID.rawValue)),
            ("issuedAt", NodeAccountJSON.string(NodeAccountTime.string(issued))),
            ("kind", NodeAccountJSON.string("node.recovery-chain-request.v1")),
            ("proof", NodeAccountJSON.base64URL(proof)),
        ]
        let body = NodeAccountJSON.data(members)
        let response = try await client.send(NodeHTTPRequest(endpoint: endpoint, method: "POST", path: "/v1/recovery/chain", body: body, additionalHeaders: ["Content-Type": "application/json"]), maximumResponseBytes: NodeTLSClient.maximumBufferedResponseBytes(method: "POST", path: "/v1/recovery/chain"))
        guard response.statusCode == 200 else {
            throw NodeTrustClient.error(for: try NodeTrustClient.problem(response), status: response.statusCode)
        }
        guard let document = try? NodeSignedDocumentV1.decode(response.body), document.kind == NodeTrustChainPageV2.kind,
              let page = try? NodeTrustChainPageV2.decode(document.payload),
              page.requestDigest == NodeAccountCrypto.sha256(body)
        else { throw NodeTrustClientError.untrustedResponse }
        return (document, page)
    }

    /// `POST /v1/recovery/use`: `node.recovery-use-request.v2`.
    func use(parent: NodeTrustCheckpointV1, entry: NodeTrustHistoryEntryV2, label: String) async throws -> NodeSignedDocumentV1 {
        let body = try NodeTrustWire.recoveryUseRequest(parent: parent, entry: entry, label: label)
        let response = try await client.send(NodeHTTPRequest(endpoint: endpoint, method: "POST", path: "/v1/recovery/use", body: body, additionalHeaders: ["Content-Type": "application/json"]), maximumResponseBytes: 64 * 1024)
        guard response.statusCode == 200 else {
            throw NodeTrustClient.error(for: try NodeTrustClient.problem(response), status: response.statusCode)
        }
        guard let document = try? NodeSignedDocumentV1.decode(response.body), document.kind == "node.recovery-receipt.v1" else { throw NodeTrustClientError.untrustedResponse }
        return document
    }
}

public enum NodeRecoveryTranscript {
    /// What the key signs to read the chain.
    /// `audience` is the Node's host:port, so a proof made for one server is no proof at another.
    public static func chain(deviceID: AccountDeviceID, audience: String, issuedAt: Date) -> Data {
        AccountTranscript.parts([Data("Plainpost.RecoveryChain.v1".utf8), AccountTranscript.u16(1), AccountTranscript.uuid(deviceID.rawValue), Data(audience.utf8), Data(NodeAccountTime.string(issuedAt).utf8)])
    }
}

/// Recovering a fresh device with a recovery key. It trusts the chain it reads because it verifies
/// from genesis and because the chain's add carries a signature only the seed in hand could make,
/// binding this account to the Node that added it; every later commit is then verified from there.
/// Nothing but this device's own new keys is stored, and the seed is never stored.
public struct NodeAccountRecovery: Sendable {
    public struct Member: Equatable, Sendable {
        public let id: AccountDeviceID
        /// The device's v2 platform.
        public let platform: String
        public let label: String?
        public init(id: AccountDeviceID, platform: String, label: String?) { self.id = id; self.platform = platform; self.label = label }
    }

    public enum Failure: Error, Equatable, Sendable {
        /// This Node holds no such key: wrong words, removed, used, or another server.
        case keyNotAccepted
        /// The Node isn't the one this account's service named.
        case wrongNode
        /// This device already belongs to a Node account.
        case alreadyMember
        /// The Node's chain still lists this device's own keys while its membership here is gone:
        /// nothing needs the key, and the device reconnects to that account instead (`NodeAccountReconnect`).
        case stillInChain(PlainpostAccountID)
        /// The key's person is at their device limit: the user names one of their devices to drop.
        case atDeviceLimit([Member])
        /// A chain or an answer that doesn't verify.
        case untrusted
        /// A use is waiting: the person says whether to finish it.
        case needsConfirmation
    }

    /// Past this a journal is dropped. The Node refuses a first apply much sooner; this only stops
    /// one sitting on a device for ever.
    public static let maximumPendingAge: TimeInterval = 7 * 24 * 3600

    private let credentials: AccountCredentialStore
    private let nodeAccounts: NodeAccountStore
    private let endpointStore: SyncNodeEndpointStore
    private let platform: AccountPlatform
    private let transportClient: NodeTLSClient
    private let unauthenticated: (any NodeUnauthenticatedSending)?
    private let random: @Sendable (Int) throws -> Data
    private let now: @Sendable () -> Date

    public init(
        credentials: AccountCredentialStore,
        nodeAccounts: NodeAccountStore,
        endpointStore: SyncNodeEndpointStore,
        platform: AccountPlatform,
        transportClient: NodeTLSClient = NodeTLSClient(),
        unauthenticated: (any NodeUnauthenticatedSending)? = nil,
        random: @escaping @Sendable (Int) throws -> Data = AccountRandom.secure,
        now: @escaping @Sendable () -> Date = Date.init
    ) {
        self.credentials = credentials; self.nodeAccounts = nodeAccounts; self.endpointStore = endpointStore; self.platform = platform
        self.transportClient = transportClient; self.unauthenticated = unauthenticated; self.random = random; self.now = now
    }

    private func client(_ origin: NodeEndpointURL) -> NodeRecoveryClient {
        NodeRecoveryClient(endpoint: origin, client: unauthenticated ?? transportClient, now: now)
    }

    /// What the chain says, after verifying all of it.
    struct VerifiedChain {
        let chain: AccountTrustChainV2
        let tail: [NodeTrustHistoryEntryV2]
        let labels: [AccountDeviceID: String]
        let head: AccountTrustStateV2
        let nodeSigningKey: Data
    }

    /// Pages `recovery/chain` from genesis and verifies it as it comes: every state from genesis, the key's own signed
    /// add, the head still holding this key, and every page signed by the chain's Node (fixed at genesis).
    func readChain(key: RecoveryKey, origin: NodeEndpointURL) async throws -> VerifiedChain {
        var chain = AccountTrustChainV2()
        var tail: [NodeTrustHistoryEntryV2] = []
        var labels: [AccountDeviceID: String] = [:]
        var cursor: NodeTrustCheckpointV1?
        var nodeKey: Data?
        var anchored = false
        var lastPage: NodeTrustChainPageV2?
        let client = client(origin)
        while true {
            let (document, page): (NodeSignedDocumentV1, NodeTrustChainPageV2)
            do { (document, page) = try await client.chainPage(key: key, after: cursor) }
            catch NodeTrustClientError.notFound { throw Failure.keyNotAccepted }
            catch NodeTrustClientError.untrustedResponse { throw Failure.untrusted }
            do {
                for entry in page.entries {
                    _ = try AccountTrustCoordinator.append(entry, to: &chain)
                    if case .recoveryMember(let evidence)? = entry.evidence, evidence.deviceID == key.deviceID, evidence.publicBundle == key.identity.publicBundle {
                        anchored = true
                    }
                }
            } catch {
                nodeAccountRecoveryLogger.error("recovery_chain_refused")
                throw Failure.untrusted
            }
            guard let node = chain.head?.nodeRecord, node.suite == AccountTrustV2.suiteP256, nodeKey == nil || nodeKey == node.signingKey else { throw Failure.untrusted }
            nodeKey = node.signingKey
            guard NodeAccountCrypto.verify(document, nodeSigningKey: node.signingKey, kind: NodeTrustChainPageV2.kind),
                  page.accountID == chain.head?.accountID, page.nodeID == node.deviceID
            else { throw Failure.untrusted }
            tail = AccountTrustStore.window(tail + page.entries)
            labels.merge(page.labels) { _, new in new }
            lastPage = page
            guard page.more, let last = page.entries.last else { break }
            cursor = last.checkpoint
        }
        guard anchored, let head = chain.head, let nodeKey,
              let member = head.member(key.deviceID), member.kind == AccountTrustV2.kindRecovery, member.publicBundle == key.identity.publicBundle,
              lastPage?.head == NodeTrustCheckpointV1(head)
        else { throw Failure.untrusted }
        return VerifiedChain(chain: chain, tail: tail, labels: labels, head: head, nodeSigningKey: nodeKey)
    }

    /// Uses `key` on this device: it becomes a member with `label`, the key leaves in the same
    /// commit, along with the `dropping` devices the user named at the device limit. `expectedNodeID`
    /// is the Node a hosted account's service named.
    public func recover(key: RecoveryKey, origin: NodeEndpointURL, label: String, dropping: [AccountDeviceID] = [], expectedNodeID: AccountDeviceID? = nil) async throws -> NodeAccountMembership {
        guard NodeAccountLimits.validLabel(label) else { throw AccountProtocolError.malformedWire }
        // The person just gave the words, so a use still waiting goes first: its key is spent if it
        // landed, and nothing else can finish it.
        if try hasPending {
            do {
                if let finished = try await resume(confirmed: true) { return finished }
            } catch Failure.keyNotAccepted {
                // It never landed and can't now. Go on with these words.
            }
        }
        for attempt in 0 ..< 2 {
            let chain = try await readChain(key: key, origin: origin)
            let accountID = chain.head.accountID
            // The key's account is live here: nothing to recover. Another account's is another membership (§2.2).
            if let membership = try nodeAccounts.loadMembership(accountID: accountID), !membership.removed { throw Failure.alreadyMember }
            guard let node = chain.head.nodeRecord, let keyRecord = chain.head.member(key.deviceID) else { throw Failure.untrusted }
            if let expectedNodeID, expectedNodeID != node.deviceID { throw Failure.wrongNode }
            let identity = try credentials.loadOrCreateDeviceIdentity()
            if chain.head.members.contains(where: { $0.signingKey == identity.publicBundle.signingKey }) {
                // No membership here (checked above), yet the Node still lists this device's keys: reconnect, don't recover.
                throw Failure.stillInChain(accountID)
            }
            // The new device must fit its person's cap once the named one goes.
            let devices = chain.head.records(of: keyRecord.personID).filter { $0.kind != AccountTrustV2.kindRecovery }
            if devices.filter({ !dropping.contains($0.deviceID) }).count >= AccountTrustV2.maximumDevicesPerPerson {
                throw Failure.atDeviceLimit(devices.map { Member(id: $0.deviceID, platform: $0.platform, label: chain.labels[$0.deviceID]) })
            }
            let deviceID = try AccountDeviceID(NodeAccountCrypto.uuidV4(random(16)))
            let trust = try credentials.makeTrustCoordinator(accountID: accountID, deviceID: deviceID, platform: platform, identity: identity)
            let entry = try await trust.makeRecoveryUse(head: chain.head, recoveryDeviceID: key.deviceID, recovery: key.identity, dropping: dropping)
            let membership = try NodeAccountMembership(accountID: accountID, deviceID: deviceID, platform: platform, nodeID: node.deviceID, nodeSigningKeyDigest: NodeAccountCrypto.sha256(chain.nodeSigningKey), trustEpoch: chain.head.epoch, label: label, personID: keyRecord.personID, role: chain.head.records(of: keyRecord.personID).first { $0.kind == AccountTrustV2.kindDevice }?.role)
            let pending = NodeAccountPendingRecovery(membership: membership, origin: origin.url.absoluteString, nodeSigningKey: chain.nodeSigningKey, parent: Data(NodeTrustCheckpointV1(chain.head).encoded.utf8), entry: entry.wire, label: label, savedAt: now())
            // Journalled before it is sent: from here the entry, not the words, finishes this.
            try nodeAccounts.savePendingRecovery(pending)
            do {
                return try await finish(pending, identity: identity)
            } catch NodeTrustClientError.staleParent where attempt == 0 {
                // A member changed the head: nothing was applied, so build on the new one.
                try nodeAccounts.clearPendingRecovery()
                continue
            }
        }
        throw Failure.untrusted
    }

    /// A use this device journalled and hasn't finished.
    public var hasPending: Bool {
        get throws { try nodeAccounts.loadPendingRecovery() != nil }
    }

    /// The person chose not to finish it: the entry goes.
    public func cancelPending() throws {
        try nodeAccounts.clearPendingRecovery()
    }

    /// Finishes a use this device already journalled, after a lost answer, once the person agreed.
    /// Nothing joins a device unasked.
    public func resume(confirmed: Bool) async throws -> NodeAccountMembership? {
        guard let pending = try nodeAccounts.loadPendingRecovery() else { return nil }
        guard confirmed else { throw Failure.needsConfirmation }
        guard now().timeIntervalSince(pending.savedAt) < Self.maximumPendingAge else {
            try nodeAccounts.clearPendingRecovery()
            throw Failure.keyNotAccepted
        }
        guard let identity = try credentials.loadExistingDeviceIdentity() else { throw Failure.untrusted }
        return try await finish(pending, identity: identity)
    }

    private func finish(_ pending: NodeAccountPendingRecovery, identity: AccountDeviceIdentity) async throws -> NodeAccountMembership {
        let origin = try NodeEndpointURL(pending.origin)
        let membership = pending.membership
        let entry = try NodeTrustHistoryEntryV2.decode(pending.entry)
        let parent = try NodeTrustCheckpointV1.decode(pending.parent)
        let receipt: NodeSignedDocumentV1
        do {
            receipt = try await client(origin).use(parent: parent, entry: entry, label: pending.label)
        } catch NodeTrustClientError.notFound {
            // The key is gone, by another hand: this entry will never be taken.
            try nodeAccounts.clearPendingRecovery()
            throw Failure.keyNotAccepted
        } catch NodeTrustClientError.refused(let code) {
            nodeAccountRecoveryLogger.error("recovery_use_refused code=\(code.rawValue, privacy: .public)")
            try nodeAccounts.clearPendingRecovery()
            throw Failure.untrusted
        }
        guard NodeAccountCrypto.verify(receipt, nodeSigningKey: pending.nodeSigningKey, kind: "node.recovery-receipt.v1"),
              let fields = try? NodeAccountRawJSON.exact(receipt.payload, ["accountID", "deviceID", "epoch", "nodeID", "trustHead"]),
              try NodeAccountRawJSON.string(fields["accountID"]!) == membership.accountID.rawValue,
              try NodeAccountRawJSON.string(fields["deviceID"]!) == membership.deviceID.rawValue,
              try NodeAccountRawJSON.string(fields["nodeID"]!) == membership.nodeID.rawValue
        else { throw Failure.untrusted }
        // A session from sequence 1 on the device's new membership, then the whole chain over it,
        // checked before any of it is stored.
        try NodeAccountSession.save(membership: membership, endpoint: origin, identity: identity, store: endpointStore)
        let transport = try NodeAccountSession.restore(membership: membership, identity: identity, store: endpointStore, client: transportClient)
        let trustClient = NodeTrustClient(sender: transport, accountID: membership.accountID, nodeID: membership.nodeID)
        let trust = try credentials.makeTrustCoordinator(accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: identity)
        var cursor = try await trust.currentState().map(NodeTrustCheckpointV1.init)
        let (startChain, start) = try await trust.chainFromHead()
        var chain = startChain
        var tail: [NodeTrustHistoryEntryV2] = []
        var labels: [AccountDeviceID: String] = [:]
        while true {
            let page = try await trustClient.chainPage(after: cursor, pin: .key(pending.nodeSigningKey)).page
            for item in page.entries { _ = try AccountTrustCoordinator.append(item, to: &chain) }
            tail = AccountTrustStore.window(tail + page.entries)
            labels.merge(page.labels) { _, new in new }
            if let last = page.entries.last { cursor = last.checkpoint }
            guard page.more else { break }
        }
        if !tail.isEmpty { try await trust.installVerified(chain, from: start, tail: tail) }
        // What's installed says it, whether this run read it all or an earlier one died part way: this device, with
        // its keys, at or after the use (only the use adds it).
        guard let installed = try await trust.currentState(), installed.revision >= entry.state.revision,
              installed.member(membership.deviceID)?.publicBundle == identity.publicBundle
        else { throw Failure.untrusted }
        try nodeAccounts.saveMembership(membership)
        labels[membership.deviceID] = pending.label
        try? nodeAccounts.mergeLabels(labels, accountID: membership.accountID)
        try nodeAccounts.clearPendingRecovery()
        return membership
    }
}
