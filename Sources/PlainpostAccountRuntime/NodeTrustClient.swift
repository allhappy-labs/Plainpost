import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport

/// A response to a signed Node request, with the digest of the exact
/// `Plainpost-Signed-Request` header that carried it. Node-signed chain pages
/// bind that digest.
public struct NodeSignedResponse: Sendable {
    public let response: NodeHTTPResponse
    public let signedRequestDigest: Data

    public init(response: NodeHTTPResponse, signedRequestDigest: Data) {
        self.response = response
        self.signedRequestDigest = signedRequestDigest
    }
}

/// A signed session sender that reports the signed request it sent: the
/// device's `NodeSessionTransport`, or the broker's lane on the Mac.
public protocol NodeSignedRequestCapturing: Sendable {
    func sendCapturingSignedRequest(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeSignedResponse
    /// The same, with a cancellation the caller can fire while the Node holds the request
    /// (a join-code long-poll the broker cuts short for mail).
    func sendCapturingSignedRequest(method: String, path: String, body: Data, maximumResponseBytes: Int, cancellation: NodeHTTPTransportRequestCancellation) async throws -> NodeSignedResponse
}

extension NodeSignedRequestCapturing {
    /// A sender that can't cut its request short sends it whole.
    public func sendCapturingSignedRequest(method: String, path: String, body: Data, maximumResponseBytes: Int, cancellation _: NodeHTTPTransportRequestCancellation) async throws -> NodeSignedResponse {
        try await sendCapturingSignedRequest(method: method, path: path, body: body, maximumResponseBytes: maximumResponseBytes)
    }
}

/// The unauthenticated Node routes: join requests and their status, and the
/// Server Setup file's bootstrap routes.
public protocol NodeUnauthenticatedSending: Sendable {
    func send(_ request: NodeHTTPRequest, maximumResponseBytes: Int) async throws -> NodeHTTPResponse
}

extension NodeTLSClient: NodeUnauthenticatedSending {
    public func send(_ request: NodeHTTPRequest, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        try await send(request, maximumResponseBytes: maximumResponseBytes, onDispatch: {}, cancellation: nil)
    }
}

/// Why a Node trust request failed. Every Node answer is a typed problem
/// (`node.trust-problem.v1`); anything else is untrusted.
public enum NodeTrustClientError: Error, Equatable, Sendable {
    /// The change was built on another head; sync and rebuild.
    case staleParent(NodeTrustCheckpointV1)
    /// The Node refused the change, offer or request.
    case refused(NodeTrustProblemV1.Code)
    /// This device was removed. The Node sent a signed page; the caller must
    /// verify it before believing it.
    case deviceRemoved
    /// No such offer, join request or chain position.
    case notFound
    /// The Node is unavailable or answered with an error; retry later.
    case unavailable
    /// The answer failed a signature, binding or format check.
    case untrustedResponse
    /// The change is signed under a key suite the Node does not know: the Node needs updating (422 update-required).
    case updateRequired
    /// The Node serves no client at this app's protocol level (the version handshake's `client_update_required`,
    /// which every route answers): the person has to update Plainpost. It says nothing of whose Node this is.
    case appUpdateRequired
}

/// One verified page of the Node's chain.
public struct NodeTrustVerifiedPage: Sendable {
    public let entries: [NodeTrustHistoryEntryV2]
    public let head: NodeTrustCheckpointV1
    public let labels: [AccountDeviceID: String]
    public let more: Bool
    /// The page came with `403 device-removed`.
    public let removed: Bool
    /// This Node was restored, and waits for a member device to confirm its head.
    public let recoveryHold: Bool
}

/// The Node's signing key, or, before this device holds the chain, the
/// digest it pinned from a join code or Server Setup file.
public enum NodeSigningKeyPin: Equatable, Sendable {
    case key(Data)
    case digest(Data)

    func accepts(_ key: Data) -> Bool {
        switch self {
        case .key(let pinned): pinned == key
        case .digest(let digest): NodeAccountCrypto.sha256(key) == digest
        }
    }
}

/// The signed trust routes of a Node that is the account (§4): chain pages,
/// commits, join offers and the descriptor. Every Node document is checked
/// against the pinned Node key, account and Node ID before it is used.
public struct NodeTrustClient: Sendable {
    public let accountID: PlainpostAccountID
    public let nodeID: AccountDeviceID
    private let sender: any NodeSignedRequestCapturing

    public init(sender: any NodeSignedRequestCapturing, accountID: PlainpostAccountID, nodeID: AccountDeviceID) {
        self.sender = sender
        self.accountID = accountID
        self.nodeID = nodeID
    }

    /// One page after `after` (nil: from genesis). With a digest pin the
    /// Node's key is taken from the page's entries, which must carry the
    /// Node's record (the first page from genesis does), and checked
    /// against the digest; the caller still verifies the entries.
    public func chainPage(after: NodeTrustCheckpointV1?, pin: NodeSigningKeyPin, limit: Int = NodeAccountLimits.chainPageEntries) async throws -> (page: NodeTrustVerifiedPage, nodeSigningKey: Data) {
        guard (1 ... NodeAccountLimits.chainPageEntries).contains(limit) else { throw NodeTrustClientError.untrustedResponse }
        var query = after.map { "afterEpoch=\($0.epoch.wireValue)&afterRevision=\($0.revision.wireValue)&afterCommitDigest=\(AccountWireCodec.encodeBase64URL($0.commitDigest))" } ?? "after=genesis"
        query += "&limit=\(limit)"
        let path = "/v1/trust/chain?" + query
        let signed = try await sender.sendCapturingSignedRequest(method: "GET", path: path, body: Data(), maximumResponseBytes: NodeTLSClient.maximumBufferedResponseBytes(method: "GET", path: path))
        let document: NodeSignedDocumentV1
        let removed: Bool
        switch signed.response.statusCode {
        case 200:
            guard let decoded = try? NodeSignedDocumentV1.decode(signed.response.body) else { throw NodeTrustClientError.untrustedResponse }
            document = decoded
            removed = false
        case 403:
            let problem = try Self.problem(signed.response)
            guard problem.code == .deviceRemoved, let page = problem.page else { throw Self.error(for: problem, status: 403) }
            document = page
            removed = true
        default:
            throw Self.error(for: try Self.problem(signed.response), status: signed.response.statusCode)
        }
        guard document.kind == NodeTrustChainPageV2.kind, let page = try? NodeTrustChainPageV2.decode(document.payload) else { throw NodeTrustClientError.untrustedResponse }
        let key: Data
        switch pin {
        case .key(let pinned): key = pinned
        case .digest:
            guard let record = page.entries.lazy.compactMap(\.state.nodeRecord).first(where: { $0.deviceID == nodeID && $0.suite == AccountTrustV2.suiteP256 }) else { throw NodeTrustClientError.untrustedResponse }
            key = record.signingKey
        }
        guard pin.accepts(key),
              NodeAccountCrypto.verify(document, nodeSigningKey: key, kind: NodeTrustChainPageV2.kind),
              page.accountID == accountID, page.nodeID == nodeID,
              page.requestDigest == signed.signedRequestDigest,
              page.entries.allSatisfy({ $0.state.accountID == accountID }),
              zip(page.entries, page.entries.dropFirst()).allSatisfy({ $1.state.previousCommitDigest == $0.commitDigest })
        else { throw NodeTrustClientError.untrustedResponse }
        if let last = page.entries.last {
            // The page ends at the head unless more follows.
            guard page.more || last.checkpoint == page.head else { throw NodeTrustClientError.untrustedResponse }
        } else if let after {
            guard !page.more, after == page.head else { throw NodeTrustClientError.untrustedResponse }
        }
        return (NodeTrustVerifiedPage(entries: page.entries, head: page.head, labels: page.labels, more: page.more, removed: removed, recoveryHold: page.recoveryHold), key)
    }

    /// The Node's `/v1/capabilities` features, from a definite 200 answer.
    public func capabilityFeatures() async throws -> [String] {
        let signed = try await sender.sendCapturingSignedRequest(method: "GET", path: "/v1/capabilities", body: Data(), maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
        guard signed.response.statusCode == 200 else {
            if Self.saysUpdatePlainpost(signed.response) { throw NodeTrustClientError.appUpdateRequired }
            if (500 ... 599).contains(signed.response.statusCode) { throw NodeTrustClientError.unavailable }
            throw NodeTrustClientError.untrustedResponse
        }
        guard let capabilities = try? NodeSyncPlatformCodec.decodeCapabilities(signed.response.body) else { throw NodeTrustClientError.untrustedResponse }
        return capabilities.features
    }

    /// `POST /v1/trust/commits`: one change this device signed on `parent`.
    /// Returns the head after it. A change already in the chain returns the
    /// head as well.
    public func submit(_ entry: NodeTrustHistoryEntryV2, parent: NodeTrustCheckpointV1) async throws -> NodeTrustCheckpointV1 {
        let body = NodeTrustWire.commitRequest(parent: parent, entry: entry)
        let signed = try await sender.sendCapturingSignedRequest(method: "POST", path: "/v1/trust/commits", body: body, maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
        guard signed.response.statusCode == 200 else {
            throw Self.error(for: try Self.problem(signed.response), status: signed.response.statusCode)
        }
        guard let head = try? NodeTrustWire.decodeCommitResult(signed.response.body) else { throw NodeTrustClientError.untrustedResponse }
        return head
    }

    /// `POST /v1/trust/recovery-confirm`: this restored Node's head is the one this device holds.
    public func confirmRecoveryRoutes(head: NodeTrustCheckpointV1) async throws {
        let signed = try await sender.sendCapturingSignedRequest(method: "POST", path: "/v1/trust/recovery-confirm", body: NodeTrustWire.recoveryConfirmRequest(head: head), maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
        guard signed.response.statusCode == 200 else {
            throw Self.error(for: try Self.problem(signed.response), status: signed.response.statusCode)
        }
    }

    /// `POST /v1/trust/join-offers`: registers a join code this device shows.
    public func registerOffer(_ candidate: NodeJoinOfferCandidate) async throws {
        let body = NodeTrustWire.offerRegistration(offer: candidate.offer, macKey: candidate.macKey)
        let signed = try await sender.sendCapturingSignedRequest(method: "POST", path: "/v1/trust/join-offers", body: body, maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
        guard signed.response.statusCode == 200 else {
            throw Self.error(for: try Self.problem(signed.response), status: signed.response.statusCode)
        }
        guard let registered = try? NodeTrustWire.decodeOfferRegistered(signed.response.body),
              registered.offerID == candidate.offer.offerID, registered.expiresAt == candidate.offer.expiresAt
        else { throw NodeTrustClientError.untrustedResponse }
    }

    /// `GET /v1/trust/join-offers/{offerID}`: the approver's long-poll of its
    /// own offer. The Node holds it up to `waitMilliseconds` (at most 25 s).
    public func offerState(_ offerID: NodeJoinOfferID, waitMilliseconds: Int) async throws -> NodeJoinOfferStateV2 {
        guard (0 ... NodeAccountLimits.maximumOfferWaitMilliseconds).contains(waitMilliseconds) else { throw NodeTrustClientError.untrustedResponse }
        let path = "/v1/trust/join-offers/\(offerID.rawValue)" + (waitMilliseconds > 0 ? "?waitMilliseconds=\(waitMilliseconds)" : "")
        let signed = try await sender.sendCapturingSignedRequest(method: "GET", path: path, body: Data(), maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
        guard signed.response.statusCode == 200 else {
            throw Self.error(for: try Self.problem(signed.response), status: signed.response.statusCode)
        }
        guard let state = try? NodeJoinOfferStateV2.decode(signed.response.body), state.offerID == offerID else { throw NodeTrustClientError.untrustedResponse }
        return state
    }

    /// `GET /v1/node/descriptor`: the Node's signed endpoint list.
    public func descriptor(nodeSigningKey: Data) async throws -> NodeDescriptorV1 {
        let signed = try await sender.sendCapturingSignedRequest(method: "GET", path: "/v1/node/descriptor", body: Data(), maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
        guard signed.response.statusCode == 200 else {
            throw Self.error(for: try Self.problem(signed.response), status: signed.response.statusCode)
        }
        guard let document = try? NodeSignedDocumentV1.decode(signed.response.body),
              NodeAccountCrypto.verify(document, nodeSigningKey: nodeSigningKey, kind: NodeDescriptorV1.kind),
              let descriptor = try? NodeDescriptorV1.decode(document.payload),
              descriptor.accountID == accountID, descriptor.nodeID == nodeID, descriptor.signingKey == nodeSigningKey
        else { throw NodeTrustClientError.untrustedResponse }
        return descriptor
    }

    /// Whether a non-200 answer is the version handshake's refusal (HTTP 426, `client_update_required`): the Node
    /// reads who asks before it serves any route.
    static func saysUpdatePlainpost(_ response: NodeHTTPResponse) -> Bool {
        response.statusCode == 426 && (try? NodeSyncCodec.decodeProblem(response.body))?.reason == .clientUpdateRequired
    }

    /// The trust problem in a non-200 answer; any other answer is untrusted.
    static func problem(_ response: NodeHTTPResponse) throws -> NodeTrustProblemV1 {
        if saysUpdatePlainpost(response) { throw NodeTrustClientError.appUpdateRequired }
        if let problem = try? NodeTrustProblemV1.decode(response.body) { return problem }
        if (500 ... 599).contains(response.statusCode) { throw NodeTrustClientError.unavailable }
        throw NodeTrustClientError.untrustedResponse
    }

    static func error(for problem: NodeTrustProblemV1, status: Int) -> NodeTrustClientError {
        switch problem.code {
        case .staleParent: return problem.head.map(NodeTrustClientError.staleParent) ?? .untrustedResponse
        case .deviceRemoved: return .deviceRemoved
        case .notFound: return .notFound
        case .unavailable: return .unavailable
        case .updateRequired: return .updateRequired
        case .invalid, .notSigner, .refused, .nodeTarget, .recoveryRefused: return .refused(problem.code)
        }
    }
}

/// The joining device's unauthenticated routes (§2.2): it submits its signed,
/// MACed request and polls the status with a signed proof. The Node's key
/// isn't known yet, only its digest from the code, so the Node-signed
/// receipt and status are kept and checked once the chain gives the key.
public struct NodeJoinClient: Sendable {
    public static let proofHeader = "Plainpost-Join-Proof"
    private let endpoint: NodeEndpointURL
    private let client: any NodeUnauthenticatedSending

    public init(endpoint: NodeEndpointURL, client: any NodeUnauthenticatedSending = NodeTLSClient()) {
        self.endpoint = endpoint
        self.client = client
    }

    /// `POST /v1/join/requests`. Returns the Node's signed receipt.
    public func submit(_ request: NodeJoinRequestV2, mac: Data) async throws -> (document: NodeSignedDocumentV1, receipt: NodeJoinReceiptV2) {
        let response = try await client.send(NodeHTTPRequest(endpoint: endpoint, method: "POST", path: "/v1/join/requests", body: NodeTrustWire.joinSubmission(request: request, mac: mac), additionalHeaders: ["Content-Type": "application/json"]), maximumResponseBytes: 64 * 1024)
        guard response.statusCode == 200 else {
            throw NodeTrustClient.error(for: try NodeTrustClient.problem(response), status: response.statusCode)
        }
        guard let document = try? NodeSignedDocumentV1.decode(response.body), document.kind == NodeJoinReceiptV2.kind,
              let receipt = try? NodeJoinReceiptV2.decode(document.payload),
              receipt.accountID == request.accountID, receipt.nodeID == request.nodeID, receipt.offerID == request.offerID,
              receipt.deviceID == request.deviceID
        else { throw NodeTrustClientError.untrustedResponse }
        return (document, receipt)
    }

    /// `GET /v1/join/requests/{offerID}` with the device-signed proof.
    public func status(offerID: NodeJoinOfferID, deviceID: AccountDeviceID, identity: AccountDeviceIdentity, now: Date) async throws -> (document: NodeSignedDocumentV1, status: NodeJoinStatusV1) {
        let issued = NodeAccountTime.truncated(now)
        let proof = try identity.signature(for: NodeAccountTranscript.joinStatus(offerID: offerID, deviceID: deviceID, issuedAt: issued))
        let header = "\(deviceID.rawValue) \(NodeAccountTime.string(issued)) \(AccountWireCodec.encodeBase64URL(proof))"
        let response = try await client.send(NodeHTTPRequest(endpoint: endpoint, method: "GET", path: "/v1/join/requests/\(offerID.rawValue)", body: Data(), additionalHeaders: [Self.proofHeader: header]), maximumResponseBytes: 64 * 1024)
        guard response.statusCode == 200 else {
            throw NodeTrustClient.error(for: try NodeTrustClient.problem(response), status: response.statusCode)
        }
        guard let document = try? NodeSignedDocumentV1.decode(response.body), document.kind == NodeJoinStatusV1.kind,
              let status = try? NodeJoinStatusV1.decode(document.payload),
              status.offerID == offerID, status.deviceID == deviceID
        else { throw NodeTrustClientError.untrustedResponse }
        return (document, status)
    }
}

/// The Server Setup file's routes on a Node that becomes the account (§1.3):
/// the Node's presentation and the owner's genesis, both authorized by the
/// file's single-use capability.
public struct NodeAccountBootstrapClient: Sendable {
    private let client: any NodeUnauthenticatedSending

    public init(client: any NodeUnauthenticatedSending = NodeTLSClient()) {
        self.client = client
    }

    /// `POST /v1/bootstrap/enrollment-presentation` for a v3 file. The Node
    /// ID, the signing key's digest, the capability and the origin must
    /// match the file, and the Node's signature must verify.
    public func presentation(for profile: SyncNodeBootstrapProfile) async throws -> NodeAccountPresentationV1 {
        let response = try await client.send(NodeHTTPRequest(endpoint: profile.canonicalOrigin, method: "POST", path: "/v1/bootstrap/enrollment-presentation", body: Data(), additionalHeaders: ["Authorization": profile.bootstrapAuthorization]), maximumResponseBytes: 1024)
        switch response.statusCode {
        case 200: break
        case 404: throw NodeTrustClientError.refused(.notFound)
        case 500 ... 599: throw NodeTrustClientError.unavailable
        default: throw NodeTrustClient.saysUpdatePlainpost(response) ? NodeTrustClientError.appUpdateRequired : .untrustedResponse
        }
        guard let presentation = try? NodeAccountPresentationV1.decode(response.body),
              presentation.nodeDeviceID == profile.nodeDeviceID,
              presentation.capabilityID == profile.capabilityID,
              presentation.canonicalOrigin == profile.canonicalOrigin.url.absoluteString,
              presentation.purpose == profile.purpose.rawValue,
              NodeAccountCrypto.sha256(presentation.signingPublicKey) == profile.signingKeyDigest,
              NodeAccountCrypto.verify(publicKey: presentation.signingPublicKey, transcript: presentation.transcript, signature: presentation.presentationSignature)
        else { throw NodeTrustClientError.untrustedResponse }
        return presentation
    }

    /// `POST /v1/bootstrap/genesis`. The same body again converges; a Node
    /// that took another genesis answers 409.
    public func genesis(body: Data, profile: SyncNodeBootstrapProfile) async throws -> (accountID: PlainpostAccountID, nodeID: AccountDeviceID, head: NodeTrustCheckpointV1) {
        let response = try await client.send(NodeHTTPRequest(endpoint: profile.canonicalOrigin, method: "POST", path: "/v1/bootstrap/genesis", body: body, additionalHeaders: ["Authorization": profile.bootstrapAuthorization, "Content-Type": "application/json"]), maximumResponseBytes: 4096)
        switch response.statusCode {
        case 200: break
        case 404: throw NodeTrustClientError.refused(.notFound)
        case 409: throw NodeTrustClientError.refused(.refused)
        case 500 ... 599: throw NodeTrustClientError.unavailable
        default: throw NodeTrustClient.saysUpdatePlainpost(response) ? NodeTrustClientError.appUpdateRequired : .untrustedResponse
        }
        guard let result = try? NodeTrustWire.decodeGenesisResult(response.body), result.nodeID == profile.nodeDeviceID else { throw NodeTrustClientError.untrustedResponse }
        return result
    }
}
