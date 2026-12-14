import Foundation
import os
import PlainpostAccountProtocol
import PlainpostNodeTransport

private let syncNodeJoinLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "sync-node-join")

/// The join code a connected device shows (§2.1), as a QR code or a shared
/// link: `plainpost-join:v1?o=<origin>&n=<nodeID>&k=<signing key digest>
/// &a=<accountID>&i=<offerID>&s=<secret>&e=<expiry, Unix seconds>`. The
/// setup tool's `operations admit-device` prints the same code.
public struct NodeJoinCode: Equatable, Sendable {
    public static let scheme = "plainpost-join:v1"
    public let origin: NodeEndpointURL
    public let nodeID: AccountDeviceID
    public let nodeSigningKeyDigest: Data
    public let accountID: PlainpostAccountID
    public let offerID: NodeJoinOfferID
    let secret: Data
    public let expiresAt: Date

    public init(origin: NodeEndpointURL, nodeID: AccountDeviceID, nodeSigningKeyDigest: Data, accountID: PlainpostAccountID, offerID: NodeJoinOfferID, secret: Data, expiresAt: Date) throws {
        guard nodeSigningKeyDigest.count == 32, secret.count == 32, !secret.allSatisfy({ $0 == 0 }) else { throw AccountProtocolError.malformedWire }
        self.origin = origin; self.nodeID = nodeID; self.nodeSigningKeyDigest = nodeSigningKeyDigest; self.accountID = accountID
        self.offerID = offerID; self.secret = secret; self.expiresAt = NodeAccountTime.truncated(expiresAt)
    }

    /// The code's text, exactly as the Go setup tool writes it.
    public var url: String {
        let values: [(String, String)] = [
            ("o", origin.url.absoluteString), ("n", nodeID.rawValue), ("k", AccountWireCodec.encodeBase64URL(nodeSigningKeyDigest)),
            ("a", accountID.rawValue), ("i", offerID.rawValue), ("s", AccountWireCodec.encodeBase64URL(secret)),
            ("e", String(Int64(expiresAt.timeIntervalSince1970))),
        ]
        return Self.scheme + "?" + values.map { "\($0.0)=\(Self.queryEscape($0.1))" }.joined(separator: "&")
    }

    /// Reads a scanned or pasted code. Surrounding whitespace is ignored;
    /// anything else that isn't exactly a code is refused.
    public static func parse(_ text: String) throws -> NodeJoinCode {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.hasPrefix(scheme + "?"), trimmed.utf8.count <= 2048 else { throw AccountProtocolError.malformedWire }
        var values: [String: String] = [:]
        for pair in trimmed.dropFirst(scheme.count + 1).split(separator: "&", omittingEmptySubsequences: false) {
            let parts = pair.split(separator: "=", maxSplits: 1, omittingEmptySubsequences: false)
            guard parts.count == 2, let value = String(parts[1]).removingPercentEncoding, values[String(parts[0])] == nil else { throw AccountProtocolError.malformedWire }
            values[String(parts[0])] = value
        }
        guard Set(values.keys) == ["o", "n", "k", "a", "i", "s", "e"],
              let expiry = Int64(values["e"]!), expiry > 0, String(expiry) == values["e"]
        else { throw AccountProtocolError.malformedWire }
        let code: NodeJoinCode
        do {
            code = try NodeJoinCode(
                origin: NodeEndpointURL(values["o"]!), nodeID: AccountDeviceID(values["n"]!),
                nodeSigningKeyDigest: AccountWireCodec.decodeBase64URL(values["k"]!, exactBytes: 32),
                accountID: PlainpostAccountID(values["a"]!), offerID: NodeJoinOfferID(values["i"]!),
                secret: AccountWireCodec.decodeBase64URL(values["s"]!, exactBytes: 32),
                expiresAt: Date(timeIntervalSince1970: TimeInterval(expiry))
            )
        } catch { throw AccountProtocolError.malformedWire }
        guard code.url == trimmed else { throw AccountProtocolError.nonCanonicalValue }
        return code
    }

    /// Go's `url.QueryEscape`.
    static func queryEscape(_ value: String) -> String {
        var result = ""
        for byte in value.utf8 {
            switch byte {
            case 0x41 ... 0x5a, 0x61 ... 0x7a, 0x30 ... 0x39, 0x2d, 0x2e, 0x5f, 0x7e: result.unicodeScalars.append(UnicodeScalar(byte))
            case 0x20: result += "+"
            default: result += String(format: "%%%02X", byte)
            }
        }
        return result
    }
}

/// Why a join didn't happen. Transport, Keychain and trust errors pass
/// through unchanged.
public enum SyncNodeJoinFailure: Error, Equatable, Sendable {
    /// The code expired, was used, or its request window closed.
    case expired
    /// The Node refused the request (a wrong code, another account's code,
    /// or this device's keys under another member's ID).
    case refused
    /// The chain the Node served doesn't admit this device with its keys, or
    /// doesn't match the code.
    case notAdmitted
    /// This device already holds another Node account.
    case alreadyMember
    /// This process may not create the device identity (the Mac service),
    /// and the app hasn't created it yet.
    case noDeviceIdentity
}

/// The join request an approver sees.
public struct SyncNodeJoinRequestSummary: Equatable, Sendable {
    public let deviceID: AccountDeviceID
    /// The device's v2 platform (`macos`, `ios`, or one this build shows as another device).
    public let platform: String
    public let label: String
    /// Already in the chain with the same keys: approving makes no commit.
    public let existingMember: Bool
}

/// The connected device's side of a join (§2.2 steps 4–7): it registers an
/// offer and shows its code, long-polls the Node until a device asks, and,
/// after the user confirmed with local authentication, sends the admission.
public actor SyncNodeJoinApprover {
    public enum State: Equatable, Sendable {
        case idle
        case showingCode(NodeJoinCode)
        case requested(SyncNodeJoinRequestSummary)
        case approved(deviceID: AccountDeviceID, existingMember: Bool)
        case expired
        case failed(SyncNodeJoinFailure)
    }

    public private(set) var state: State = .idle
    private let trust: AccountTrustCoordinator
    private let sync: NodeAccountTrustSync
    private let client: NodeTrustClient
    private let origin: NodeEndpointURL
    private let nodeSigningKeyDigest: Data
    private let now: @Sendable () -> Date
    private var offer: NodeJoinOfferCandidate?
    private var request: NodeJoinOfferStateV2?

    public init(trust: AccountTrustCoordinator, sync: NodeAccountTrustSync, client: NodeTrustClient, origin: NodeEndpointURL, nodeSigningKeyDigest: Data, now: @escaping @Sendable () -> Date = Date.init) {
        self.trust = trust; self.sync = sync; self.client = client; self.origin = origin
        self.nodeSigningKeyDigest = nodeSigningKeyDigest; self.now = now
    }

    /// Makes and registers a new offer and returns its code. Any earlier
    /// offer is abandoned; the Node lets it expire.
    public func createCode() async throws -> NodeJoinCode {
        offer = nil
        request = nil
        let candidate = try await trust.makeNodeJoinOffer()
        try await client.registerOffer(candidate)
        let code = try NodeJoinCode(origin: origin, nodeID: candidate.offer.nodeID, nodeSigningKeyDigest: nodeSigningKeyDigest, accountID: candidate.offer.accountID, offerID: candidate.offer.offerID, secret: candidate.secret, expiresAt: candidate.offer.expiresAt)
        offer = candidate
        state = .showingCode(code)
        return code
    }

    /// Long-polls the Node until a device asks to join with the code, the
    /// code expires, or the task is cancelled. The request's signature and
    /// MAC are checked here, with this device's own secret.
    public func waitForRequest() async throws -> SyncNodeJoinRequestSummary? {
        guard let offer else { throw SyncNodeJoinFailure.expired }
        while now() < offer.offer.expiresAt {
            try Task.checkCancellation()
            let remaining = Int(offer.offer.expiresAt.timeIntervalSince(now()) * 1_000)
            let answer = try await client.offerState(offer.offer.offerID, waitMilliseconds: max(0, min(NodeAccountLimits.maximumOfferWaitMilliseconds, remaining)))
            switch answer.state {
            case .waiting:
                continue
            case .requested:
                guard let requestWire = answer.requestWire, let pendingWire = answer.pendingWire, let mac = answer.requestMAC else { throw NodeTrustClientError.untrustedResponse }
                // Checks the request without authentication; approve() builds the commit.
                let checked = try await trust.checkNodeJoinRequest(for: offer, requestWire: requestWire, pendingWire: pendingWire, requestMAC: mac)
                request = answer
                let summary = SyncNodeJoinRequestSummary(deviceID: checked.request.deviceID, platform: checked.request.platform, label: checked.request.label, existingMember: checked.existingMember)
                state = .requested(summary)
                return summary
            case .used, .expired:
                break
            }
            break
        }
        self.offer = nil
        state = .expired
        return nil
    }

    /// One bounded long-poll of the Node for the code: the request when a
    /// device asked, nil while nobody did. Short waits keep the session's
    /// lane free for mail between polls (the Mac service and the iPhone share
    /// one lane). Throws `expired` once the code expired or was used.
    public func checkForRequest(waitMilliseconds: Int) async throws -> SyncNodeJoinRequestSummary? {
        guard let offer else { throw SyncNodeJoinFailure.expired }
        if case .requested(let summary) = state, request != nil { return summary }
        let remaining = Int(offer.offer.expiresAt.timeIntervalSince(now()) * 1_000)
        guard remaining > 0 else {
            self.offer = nil
            state = .expired
            throw SyncNodeJoinFailure.expired
        }
        let answer = try await client.offerState(offer.offer.offerID, waitMilliseconds: max(0, min(waitMilliseconds, NodeAccountLimits.maximumOfferWaitMilliseconds, remaining)))
        switch answer.state {
        case .waiting:
            return nil
        case .requested:
            guard let requestWire = answer.requestWire, let pendingWire = answer.pendingWire, let mac = answer.requestMAC else { throw NodeTrustClientError.untrustedResponse }
            let checked = try await trust.checkNodeJoinRequest(for: offer, requestWire: requestWire, pendingWire: pendingWire, requestMAC: mac)
            request = answer
            let summary = SyncNodeJoinRequestSummary(deviceID: checked.request.deviceID, platform: checked.request.platform, label: checked.request.label, existingMember: checked.existingMember)
            state = .requested(summary)
            return summary
        case .used, .expired:
            self.offer = nil
            state = .expired
            throw SyncNodeJoinFailure.expired
        }
    }

    /// Admits the requesting device after the user confirmed with local authentication (`LocalApprovalAuthenticator`):
    /// for this device's own person and role, or, by an admin, as a new person (`admission`). A stale head is synced
    /// and the admission rebuilt once.
    public func approve(admission: NodeJoinAdmission = .ownPerson, authenticationConfirmed: Bool) async throws -> SyncNodeJoinRequestSummary {
        guard let offer, let request, let requestWire = request.requestWire, let pendingWire = request.pendingWire, let mac = request.requestMAC else { throw SyncNodeJoinFailure.expired }
        defer { self.offer = nil; self.request = nil }
        for attempt in 0 ..< 2 {
            let candidate = try await trust.makeNodeJoinApproval(for: offer, requestWire: requestWire, pendingWire: pendingWire, requestMAC: mac, admission: admission, authenticationConfirmed: authenticationConfirmed)
            let summary = SyncNodeJoinRequestSummary(deviceID: candidate.request.deviceID, platform: candidate.request.platform, label: candidate.request.label, existingMember: candidate.entry == nil)
            guard let entry = candidate.entry else {
                state = .approved(deviceID: summary.deviceID, existingMember: true)
                return summary
            }
            do {
                _ = try await sync.submit(entry)
                state = .approved(deviceID: summary.deviceID, existingMember: false)
                return summary
            } catch NodeTrustClientError.staleParent where attempt == 0 {
                syncNodeJoinLogger.notice("sync_node_join_rebuild reason=stale_parent")
                continue
            } catch NodeTrustClientError.refused {
                state = .failed(.refused)
                throw SyncNodeJoinFailure.refused
            }
        }
        state = .failed(.refused)
        throw SyncNodeJoinFailure.refused
    }

    /// Forgets the offer; the Node lets it expire.
    public func cancel() {
        offer = nil
        request = nil
        state = .idle
    }
}

/// The new device's side of a join (§2.2 steps 1–3 and 8): it signs and
/// MACs its request, polls its status with a signed proof, and, once
/// admitted, pages the chain from its own head (or genesis), verifies it,
/// opens its package and saves its session with `nextSequence` 1. An
/// existing member does the same without any commit being made.
public struct SyncNodeJoiner: Sendable {
    public enum Progress: Equatable, Sendable {
        /// The Node holds the request; the approver hasn't answered.
        case waiting
        /// This device is a member and holds a session.
        case joined(NodeAccountMembership)
    }

    private let credentials: AccountCredentialStore
    private let nodeAccounts: NodeAccountStore
    private let endpointStore: SyncNodeEndpointStore
    private let platform: AccountPlatform
    private let transportClient: NodeTLSClient
    private let unauthenticated: (any NodeUnauthenticatedSending)?
    private let random: @Sendable (Int) throws -> Data
    private let now: @Sendable () -> Date
    private let createsIdentity: Bool

    /// `createsIdentity` false: only an existing device identity is used.
    /// The Mac service never creates one (§6.4); the app does, first.
    public init(
        credentials: AccountCredentialStore,
        nodeAccounts: NodeAccountStore,
        endpointStore: SyncNodeEndpointStore,
        platform: AccountPlatform,
        transportClient: NodeTLSClient = NodeTLSClient(),
        unauthenticated: (any NodeUnauthenticatedSending)? = nil,
        random: @escaping @Sendable (Int) throws -> Data = AccountRandom.secure,
        now: @escaping @Sendable () -> Date = Date.init,
        createsIdentity: Bool = true
    ) {
        self.credentials = credentials; self.nodeAccounts = nodeAccounts; self.endpointStore = endpointStore; self.platform = platform
        self.transportClient = transportClient; self.unauthenticated = unauthenticated; self.random = random; self.now = now
        self.createsIdentity = createsIdentity
    }

    private func joinClient(_ code: NodeJoinCode) -> NodeJoinClient {
        NodeJoinClient(endpoint: code.origin, client: unauthenticated ?? transportClient)
    }

    /// Sends this device's join request for `code`. `deviceID` is the
    /// device's ID when it is already a member of the account (a Mac in the
    /// chain that never connected, or a device moving after a replacement);
    /// a new device gets a random one.
    public func request(code: NodeJoinCode, label: String, deviceID knownDeviceID: AccountDeviceID? = nil) async throws {
        guard now() < code.expiresAt else { throw SyncNodeJoinFailure.expired }
        // Another account's code joins another tenant: a membership beside this device's others (§2.2).
        let identity: AccountDeviceIdentity
        if createsIdentity {
            identity = try credentials.loadOrCreateDeviceIdentity()
        } else {
            guard let existing = try credentials.loadExistingDeviceIdentity() else { throw SyncNodeJoinFailure.noDeviceIdentity }
            identity = existing
        }
        let pendingJoin = try nodeAccounts.loadPendingJoin()
        let previous = try pendingJoin.map { try NodeJoinCode.parse($0.code) }
        let deviceID: AccountDeviceID
        if let knownDeviceID {
            deviceID = knownDeviceID
        } else if let pendingJoin, previous?.accountID == code.accountID {
            deviceID = pendingJoin.deviceID
        } else if let membership = try nodeAccounts.loadMembership(accountID: code.accountID) {
            deviceID = membership.deviceID
        } else if let head = try? credentials.loadCurrentTrustHead(for: code.accountID), head.accountID == code.accountID,
                  let member = head.members.first(where: { $0.kind == AccountTrustV2.kindDevice && $0.publicBundle == identity.publicBundle && $0.platform == platform.rawValue }) {
            // This device's verified chain still lists its own keys (its membership here was lost): the same ID, so
            // the Node takes it as the existing member it is, with no new commit. Its keys under a new ID are refused.
            deviceID = member.deviceID
        } else {
            deviceID = try AccountDeviceID(NodeAccountCrypto.uuidV4(random(16)))
        }
        let unsigned = try NodeJoinRequestV2(offerID: code.offerID, accountID: code.accountID, nodeID: code.nodeID, deviceID: deviceID, platform: platform.rawValue, publicBundle: identity.publicBundle, label: label, issuedAt: now(), signature: Data(repeating: 1, count: 64))
        let request = try unsigned.signed(identity.signature(for: NodeAccountTranscript.joinRequest(unsigned)))
        let mac = NodeAccountCrypto.requestMAC(macKey: NodeAccountCrypto.macKey(secret: code.secret), request: request)
        let receipt: NodeSignedDocumentV1
        do {
            receipt = try await joinClient(code).submit(request, mac: mac).document
        } catch NodeTrustClientError.refused {
            throw SyncNodeJoinFailure.refused
        }
        try nodeAccounts.savePendingJoin(NodeAccountPendingJoin(code: code.url, deviceID: deviceID, platform: platform, label: label, receipt: receipt.encoded))
    }

    /// Polls the pending join once. Admitted, it verifies the chain and saves
    /// the session; expired or refused, the pending join is dropped.
    public func poll() async throws -> Progress {
        guard let pendingJoin = try nodeAccounts.loadPendingJoin() else { throw SyncNodeJoinFailure.expired }
        let code = try NodeJoinCode.parse(pendingJoin.code)
        guard let identity = try credentials.loadExistingDeviceIdentity() else { throw SyncNodeJoinFailure.notAdmitted }
        let answer: (document: NodeSignedDocumentV1, status: NodeJoinStatusV1)
        do {
            answer = try await joinClient(code).status(offerID: code.offerID, deviceID: pendingJoin.deviceID, identity: identity, now: now())
        } catch NodeTrustClientError.notFound {
            try nodeAccounts.clearPendingJoin()
            throw SyncNodeJoinFailure.expired
        }
        guard answer.status.accountID == code.accountID, answer.status.nodeID == code.nodeID else { throw NodeTrustClientError.untrustedResponse }
        switch answer.status.state {
        case .pending:
            return .waiting
        case .expired:
            try nodeAccounts.clearPendingJoin()
            throw SyncNodeJoinFailure.expired
        case .admitted:
            let membership = try await finish(code: code, pendingJoin: pendingJoin, status: answer, identity: identity)
            try nodeAccounts.clearPendingJoin()
            return .joined(membership)
        }
    }

    /// Admitted: start a session, page the chain and verify it from this device's own checkpoint (or genesis), then
    /// keep it. The joiner takes its person and role from the chain.
    private func finish(code: NodeJoinCode, pendingJoin: NodeAccountPendingJoin, status: (document: NodeSignedDocumentV1, status: NodeJoinStatusV1), identity: AccountDeviceIdentity) async throws -> NodeAccountMembership {
        let trustEpoch = status.status.head.epoch
        let trust = try credentials.makeTrustCoordinator(accountID: code.accountID, deviceID: pendingJoin.deviceID, platform: pendingJoin.platform, identity: identity)
        let local = try await trust.currentState()
        let membership = try NodeAccountMembership(accountID: code.accountID, deviceID: pendingJoin.deviceID, platform: pendingJoin.platform, nodeID: code.nodeID, nodeSigningKeyDigest: code.nodeSigningKeyDigest, trustEpoch: trustEpoch, label: pendingJoin.label)
        // A session this device already held is never dropped here.
        let hadSession = (try? endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch)) != nil
        let reference = try NodeAccountSession.save(membership: membership, endpoint: code.origin, identity: identity, store: endpointStore)
        do {
            let transport = try NodeAccountSession.restore(membership: membership, identity: identity, store: endpointStore, client: transportClient)
            let client = NodeTrustClient(sender: transport, accountID: code.accountID, nodeID: code.nodeID)
            var cursor = local.map(NodeTrustCheckpointV1.init)
            var key: NodeSigningKeyPin = .digest(code.nodeSigningKeyDigest)
            // An existing member already holds the chain: its verified Node record gives the key, when it matches the code.
            if let record = local?.nodeRecord, record.deviceID == code.nodeID, NodeAccountCrypto.sha256(record.signingKey) == code.nodeSigningKeyDigest {
                key = .key(record.signingKey)
            }
            // The whole chain is verified, page by page, and checked against the code before any of it is stored: the
            // Node's record in the final head must carry the code's key digest and this device with its own keys.
            let (startChain, start) = try await trust.chainFromHead()
            var chain = startChain
            var tail: [NodeTrustHistoryEntryV2] = []
            var labels: [AccountDeviceID: String] = [:]
            while true {
                let (page, nodeKey) = try await client.chainPage(after: cursor, pin: key)
                key = .key(nodeKey)
                labels.merge(page.labels) { _, new in new }
                for entry in page.entries { _ = try AccountTrustCoordinator.append(entry, to: &chain) }
                tail = AccountTrustStore.window(tail + page.entries)
                if let last = page.entries.last { cursor = last.checkpoint }
                guard page.more else { break }
            }
            guard case .key(let nodeSigningKey) = key,
                  NodeAccountCrypto.sha256(nodeSigningKey) == code.nodeSigningKeyDigest,
                  let head = chain.head, head.accountID == code.accountID, head.epoch == trustEpoch,
                  let own = head.member(pendingJoin.deviceID), own.kind == AccountTrustV2.kindDevice, own.publicBundle == identity.publicBundle,
                  own.platform == pendingJoin.platform.rawValue,
                  let node = head.nodeRecord, node.deviceID == code.nodeID, node.signingKey == nodeSigningKey,
                  let receipt = try? NodeSignedDocumentV1.decode(pendingJoin.receipt),
                  NodeAccountCrypto.verify(receipt, nodeSigningKey: nodeSigningKey, kind: NodeJoinReceiptV2.kind),
                  NodeAccountCrypto.verify(status.document, nodeSigningKey: nodeSigningKey, kind: NodeJoinStatusV1.kind)
            else { throw SyncNodeJoinFailure.notAdmitted }
            if !tail.isEmpty { try await trust.installVerified(chain, from: start, tail: tail) }
            guard try await trust.currentState() == head else { throw SyncNodeJoinFailure.notAdmitted }
            // The joiner takes its person and role from the verified chain.
            let joined = try NodeAccountMembership(
                accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, nodeID: membership.nodeID,
                nodeSigningKeyDigest: membership.nodeSigningKeyDigest, trustEpoch: membership.trustEpoch, label: membership.label,
                personID: own.personID, role: own.role)
            try nodeAccounts.saveMembership(joined)
            labels[pendingJoin.deviceID] = pendingJoin.label
            try? nodeAccounts.mergeLabels(labels, accountID: joined.accountID)
            return joined
        } catch {
            syncNodeJoinLogger.error("sync_node_join_finish_failed error=\(String(reflecting: error), privacy: .public)")
            if !hadSession { try? endpointStore.remove(for: reference) }
            throw error
        }
    }
}
