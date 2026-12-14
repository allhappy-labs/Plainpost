import CryptoKit
import Foundation
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport
import PlainpostNodeMailMode

/// A Sync Node that is the account, in memory, answering at the HTTP level
/// so the real transport, signing and codecs run against it. It follows the
/// Go Node's routes and documents (`internal/node/accounttrust`); it checks
/// changes with the device's own verification, which is enough for a fake.
final class FakeAccountNode: NodeHTTPTransport, @unchecked Sendable {
    static let origin = "https://node.example.ts.net:8443"

    let nodeID: AccountDeviceID
    let signingKey = P256.Signing.PrivateKey()
    let agreementKey = P256.KeyAgreement.PrivateKey()
    let noiseKey = Data(repeating: 0x5a, count: 32)
    private(set) var capabilityID = Data((1 ... 16).map { UInt8($0) })
    private(set) var capability = Data((1 ... 32).map { UInt8($0 + 100) })
    var now: Date
    /// Answers device-removed with a page signed by this key instead (a forged page).
    var removalPageKey: P256.Signing.PrivateKey?
    /// Serves this page payload's entries instead of the real ones on removal.
    var removalPageEntriesOverride: [Data]?
    /// Claims this head on removal pages (with no entries: "nothing changed").
    var removalPageHeadOverride: NodeTrustCheckpointV1?
    /// Signs chain pages for this request digest instead of the real one.
    var chainPageRequestDigestOverride: Data?
    /// A restore happened and no member has confirmed the head.
    var recoveryHold = false
    /// After this many chain pages, chain requests fail.
    var failChainPagesAfter: Int?
    /// How many recovery route requests arrived.
    var recoveryRequests = 0
    /// Signs recovery chain pages with this key instead.
    var recoveryPageKey: P256.Signing.PrivateKey?
    /// Serves these entries on the recovery chain instead (a forged chain).
    var recoveryChainOverride: [Data]?
    /// The next use never arrives.
    var failNextRecoveryUse = false
    /// Applies the next use but loses the answer.
    var loseNextRecoveryAnswer = false
    /// Every request fails as if the host couldn't be reached.
    var unreachable = false
    /// The erase result state (`erased`, or `operator_action_required` for an external copy).
    var eraseState = "erased"
    private(set) var erased = false
    /// Batch 7: the Central link routes, `central_link.v1`.
    var centralLinkSupported = false
    /// The Central origin the challenge result names (a Node configured with a Central).
    var challengeCentralOrigin: String?
    var linkState: CentralLinkStateV1?
    private(set) var issuedChallengeNonces: [Data] = []
    private(set) var installs: [Data] = []
    private(set) var pushTokens: [AccountDeviceID: Data] = [:]
    /// How many push-token DELETEs the Node answered.
    private(set) var pushTokenRemovals = 0
    /// The push-token DELETE is refused (422).
    var failsPushTokenRemoval = false
    /// Answers the push-token PUT with this state.
    var pushTokenState = "registered"
    /// `GET /v1/mail/accounts`: the Node's mail catalog, when a test serves one.
    var mailAccountsBody: Data?
    /// Hosted Sync (P1-6 Task 5): the features `GET /v1/capabilities` lists instead of the
    /// defaults, and answers for the hosted trust routes by "METHOD path", with the bodies
    /// they were sent.
    var features: [String]?
    var answers: [String: (status: Int, body: Data)] = [:]
    private(set) var answered: [(route: String, body: Data)] = []

    private let lock = NSRecursiveLock()
    private(set) var accountID: PlainpostAccountID?
    private(set) var entryWires: [Data] = []
    private var entries: [NodeTrustHistoryEntryV2] = []
    private var genesisBody: Data?
    private(set) var labels: [AccountDeviceID: String] = [:]
    private var offers: [NodeJoinOfferID: (offer: NodeJoinOfferV1, macKey: Data, used: Bool)] = [:]
    private var pending: [NodeJoinOfferID: (request: NodeJoinRequestV2, requestWire: Data, mac: Data, pending: NodeJoinPendingV2)] = [:]
    private(set) var requests: [(method: String, path: String, client: String?)] = []

    init(now: Date = Date(), nodeID: AccountDeviceID = try! AccountDeviceID("0f0f0f0f-0000-4000-8000-00000000000a")) {
        self.now = now
        self.nodeID = nodeID
    }

    var signingPublicKey: Data { signingKey.publicKey.x963Representation }
    var signingKeyDigest: Data { Data(SHA256.hash(data: signingPublicKey)) }
    var head: AccountTrustStateV2? { lock.withLock { entries.last?.state } }
    var chain: [NodeTrustHistoryEntryV2] { lock.withLock { entries } }

    func profile(purpose: SyncNodeBootstrapProfile.Purpose = .genesis) throws -> SyncNodeBootstrapProfile {
        try SyncNodeBootstrapProfile(canonicalOrigin: NodeEndpointURL(Self.origin), nodeDeviceID: nodeID, signingKeyDigest: signingKeyDigest, capabilityID: capabilityID, capability: capability, purpose: purpose)
    }

    /// A code the setup tool prints (`operations admit-device`): created and signed by the Node.
    func operatorCode(secret: Data = Data(repeating: 0x42, count: 32)) throws -> NodeJoinCode {
        try lock.withLock {
            let macKey = NodeAccountCrypto.macKey(secret: secret)
            let created = NodeAccountTime.truncated(now)
            let unsigned = try NodeJoinOfferV1(offerID: NodeJoinOfferID("0f0f0f0f-0000-4000-8000-0000000000a1"), accountID: XCTUnwrapThrowing(accountID), nodeID: nodeID, creatorDeviceID: nodeID, macKeyDigest: NodeAccountTranscript.macKeyDigest(macKey), createdAt: created, expiresAt: created.addingTimeInterval(600), signature: Data(repeating: 1, count: 64))
            let offer = try unsigned.signed(sign(NodeAccountTranscript.joinOffer(unsigned)))
            offers[offer.offerID] = (offer, macKey, false)
            return try NodeJoinCode(origin: NodeEndpointURL(Self.origin), nodeID: nodeID, nodeSigningKeyDigest: signingKeyDigest, accountID: XCTUnwrapThrowing(accountID), offerID: offer.offerID, secret: secret, expiresAt: offer.expiresAt)
        }
    }

    /// Ends every code registered so far (their state reads `used`).
    /// The chain's entries as stored.
    func currentEntryWires() -> [Data] { lock.withLock { entryWires } }

    func endOffers() { lock.withLock { for id in offers.keys { offers[id]?.used = true } } }

    /// Erases the Node and sets it up fresh at the same address: it knows no account and no
    /// device, so every signed request is refused, and its Server Setup file works again.
    func reset() {
        newSetupFile()
        lock.withLock {
            genesisBody = nil
            accountID = nil
            entries = []
            entryWires = []
            labels = [:]
            offers = [:]
            pending = [:]
        }
    }

    /// The setup tool makes a new Server Setup file (a file works once).
    func newSetupFile() {
        lock.withLock {
            capabilityID = Data((0 ..< 16).map { _ in UInt8.random(in: 1 ... 255) })
            capability = Data((0 ..< 32).map { _ in UInt8.random(in: 0 ... 255) })
        }
    }

    /// An impostor: `other`'s account, chain and labels, served under this Node's own signing key.
    func impersonate(_ other: FakeAccountNode) {
        let copied = other.lock.withLock { (other.accountID, other.entries, other.entryWires, other.labels) }
        lock.withLock { (accountID, entries, entryWires, labels) = copied }
    }

    /// Drops the newest `count` commits, as a restore from an older backup would.
    func rollBack(_ count: Int) { lock.withLock { entries.removeLast(count); entryWires.removeLast(count) } }

    /// Replaces the chain from `index` on with `replacement` (a fork).
    func replaceChain(from index: Int, with replacement: [NodeTrustHistoryEntryV2]) throws {
        lock.withLock {
            entries = Array(entries.prefix(index)) + replacement
            entryWires = entries.map(\.wire)
        }
    }

    /// Appends commits the Node orders itself (the setup tool's operator changes).
    func appendOrdered(_ entry: NodeTrustHistoryEntryV2) throws {
        lock.withLock {
            entries.append(entry)
            entryWires.append(entry.wire)
        }
    }

    /// The setup tool removes `target` (signed by the Node, with its evidence), on a chain that allows it.
    func operatorRemove(_ target: AccountDeviceID) throws {
        try lock.withLock {
            let head = try XCTUnwrapThrowing(entries.last?.state)
            let evidence = NodeTrustEvidenceV2.operatorRemoval(try NodeOperatorRemovalEvidenceV2(accountID: head.accountID, nodeID: nodeID, targetDeviceID: target, issuedAt: now))
            let state = try AccountTrustBuilderV2.successor(of: head, kind: AccountTrustV2.revocation, members: head.members.filter { $0.deviceID != target }, targets: [target], priorOf: [target], evidenceDigest: evidence.digest, signerDeviceID: nodeID, sign: { self.sign($0) })
            let entry = try NodeTrustHistoryEntryV2(state: state, evidence: evidence)
            var verifier = try chainAtHead()
            _ = try AccountTrustCoordinator.append(entry, to: &verifier)
            entries.append(entry)
            entryWires.append(entry.wire)
        }
    }

    /// A verifier resumed at the Node's head.
    private func chainAtHead() throws -> AccountTrustChainV2 {
        guard let head = entries.last?.state else { return AccountTrustChainV2() }
        return try AccountTrustChainV2(checkpoint: AccountTrustCheckpointV2(accountID: head.accountID, epoch: head.epoch, revision: head.revision, commitDigest: head.commitDigest, policy: head.policy), head: head)
    }

    // MARK: HTTP

    func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        if lock.withLock({ unreachable }) { throw URLError(.cannotConnectToHost) }
        return try lock.withLock { try respond(request) }
    }

    private func respond(_ request: URLRequest) throws -> NodeHTTPResponse {
        let url = request.url!
        let method = request.httpMethod ?? "GET"
        let path = url.path + (url.query.map { "?" + $0 } ?? "")
        let body = request.httpBody ?? Data()
        let signedHeader = request.value(forHTTPHeaderField: "Plainpost-Signed-Request")
        let client = signedHeader.flatMap { (try? JSONSerialization.jsonObject(with: Data($0.utf8))) as? [String: String] }?["clientID"]
        requests.append((method, path, client))
        let (status, responseBody) = try route(method: method, url: url, path: path, body: body, request: request, signedHeader: signedHeader, client: client)
        return NodeHTTPResponse(statusCode: status, url: url, headers: ["Content-Type": status == 200 ? "application/json" : "application/problem+json", "Cache-Control": "no-store"], body: responseBody)
    }

    private func route(method: String, url: URL, path: String, body: Data, request: URLRequest, signedHeader: String?, client: String?) throws -> (Int, Data) {
        switch (method, url.path) {
        case ("POST", "/v1/bootstrap/enrollment-presentation"):
            guard authorized(request) else { return (404, aboutBlank(404)) }
            return (200, presentation())
        case ("POST", "/v1/bootstrap/genesis"):
            guard authorized(request) else { return (404, aboutBlank(404)) }
            return try genesis(body)
        case ("POST", "/v1/join/requests"):
            return try joinRequest(body)
        case ("POST", "/v1/recovery/chain"):
            return try recoveryChain(body)
        case ("POST", "/v1/recovery/use"):
            return try recoveryUse(body)
        case ("GET", _) where url.path.hasPrefix("/v1/join/requests/"):
            return try joinStatus(offerID: String(url.path.dropFirst("/v1/join/requests/".count)), proof: request.value(forHTTPHeaderField: "Plainpost-Join-Proof"))
        default:
            break
        }
        // Signed routes.
        guard let signedHeader, let client, let deviceID = try? AccountDeviceID(client), let head = entries.last?.state else { return (401, fixedProblem(401, "urn:plainpost:node-auth-rejected")) }
        let digest = Data(SHA256.hash(data: Data(signedHeader.utf8)))
        // As the Go Node: a device record with a known role and suite authenticates; nothing else does.
        guard let member = head.member(deviceID), member.kind == AccountTrustV2.kindDevice, member.authority == .admin || member.authority == .member else {
            if let removedAt = removalIndex(of: deviceID) {
                let after: NodeTrustCheckpointV1?
                if method == "GET", url.path == "/v1/trust/chain", let asked = try? chainQuery(url) { after = asked.after } else { after = entries[removedAt - 1].checkpoint }
                let page = try signedChainPage(after: after, limit: 32, requestDigest: digest, key: removalPageKey ?? signingKey, entriesOverride: removalPageEntriesOverride)
                return problem(403, "device-removed", page: page)
            }
            return (401, fixedProblem(401, "urn:plainpost:node-auth-rejected"))
        }
        if let answer = answers["\(method) \(url.path)"] {
            answered.append(("\(method) \(url.path)", body))
            return answer
        }
        switch (method, url.path) {
        case ("GET", "/v1/capabilities") where features != nil:
            return (200, try NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: features!)))
        case ("GET", "/v1/capabilities") where centralLinkSupported:
            let features = ["account_trust.v1", "central_link.v1", "mail_deltas_wait.v1"]
            return (200, try NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: features)))
        case ("GET", "/v1/status"):
            var members: [(String, String)] = []
            if let linkState { members.append(("centralLink", NodeAccountJSON.raw(linkState.encoded(kind: nil)))) }
            members += [("kind", NodeAccountJSON.string("node-sync.status-result.v1")), ("revision", NodeAccountJSON.string("1")), ("state", NodeAccountJSON.string("ready"))]
            return (200, NodeAccountJSON.data(members))
        case ("POST", "/v1/central/link-challenge") where centralLinkSupported:
            return try linkChallenge()
        case ("PUT", "/v1/central/link") where centralLinkSupported:
            return try installLink(body)
        case ("DELETE", "/v1/central/link") where centralLinkSupported:
            linkState = CentralLinkStateV1(state: .off, features: [], expiresAt: nil)
            return (200, linkState!.encoded())
        case ("POST", "/v1/central/link/deletion-order") where centralLinkSupported:
            guard linkState?.state == .on else { return (404, Data("{\"code\":\"no-link\",\"kind\":\"node.central-link-problem.v1\"}".utf8)) }
            let payload = NodeAccountJSON.data([("issuedAt", NodeAccountJSON.string(NodeAccountTime.string(now))), ("linkID", NodeAccountJSON.string("4c1e0000-0000-4000-8000-00000000000a")), ("nodeID", NodeAccountJSON.string(nodeID.rawValue))])
            let order = try document(CentralLinkKind.deletionOrder, payload, key: signingKey)
            return (200, NodeAccountJSON.data([("kind", NodeAccountJSON.string(CentralLinkKind.deletionOrderResult)), ("order", NodeAccountJSON.raw(order.encoded)), ("origin", NodeAccountJSON.string("https://plainpost-api.example.com"))]))
        case ("PUT", "/v1/devices/self/push-token") where centralLinkSupported:
            guard member.platform == AccountPlatform.ios.rawValue else { return (422, Data("{\"code\":\"platform\",\"kind\":\"node.central-link-problem.v1\"}".utf8)) }
            pushTokens[deviceID] = body
            return (200, NodeAccountJSON.data([("kind", NodeAccountJSON.string(CentralLinkKind.pushTokenResult)), ("state", NodeAccountJSON.string(pushTokenState))]))
        case ("DELETE", "/v1/devices/self/push-token") where centralLinkSupported && failsPushTokenRemoval:
            return (422, Data("{\"code\":\"invalid\",\"kind\":\"node.central-link-problem.v1\"}".utf8))
        case ("DELETE", "/v1/devices/self/push-token") where centralLinkSupported:
            pushTokens[deviceID] = nil
            pushTokenRemovals += 1
            return (200, Data("{}".utf8))
        case ("GET", "/v1/capabilities"):
            return (200, try NodeSyncPlatformCodec.encodeCapabilities(NodeSyncCapabilities(features: ["account_trust.v1", "mail_deltas_wait.v1"])))
        case ("GET", "/v1/trust/chain"):
            if let left = failChainPagesAfter {
                if left == 0 { return (503, aboutBlank(503)) }
                failChainPagesAfter = left - 1
            }
            let query = try chainQuery(url)
            if let after = query.after, !entries.contains(where: { $0.checkpoint == after }) { return problem(404, "not-found") }
            return (200, try signedChainPage(after: query.after, limit: query.limit, requestDigest: chainPageRequestDigestOverride ?? digest, key: signingKey, entriesOverride: nil).encoded)
        case ("POST", "/v1/trust/recovery-confirm"):
            guard let fields = try? NodeAccountRawJSON.exact(body, ["head", "kind"]), let head = try? NodeTrustCheckpointV1.decode(fields["head"]!), head == entries.last!.checkpoint else { return problem(409, "stale-parent") }
            recoveryHold = false
            return (200, Data(#"{"kind":"node.recovery-confirm-result.v1"}"#.utf8))
        case ("POST", "/v1/trust/commits"):
            return try commit(body, from: deviceID)
        case ("POST", "/v1/trust/join-offers"):
            return try registerOffer(body, from: member)
        case ("GET", _) where url.path.hasPrefix("/v1/trust/join-offers/"):
            return try offerState(String(url.path.dropFirst("/v1/trust/join-offers/".count)), from: deviceID)
        case ("GET", "/v1/mail/accounts") where mailAccountsBody != nil:
            return (200, mailAccountsBody!)
        case ("POST", "/v1/operations/erase"):
            guard body == (try NodeSyncCodec.encodeEraseRequest(confirmation: "ERASE SYNC NODE")) else { return problem(422, "invalid") }
            erased = eraseState == "erased"
            return (200, Data("{\"backup\":\"unchanged\",\"kind\":\"node-sync.erase-result.v1\",\"state\":\"\(eraseState)\",\"upgradeStatus\":\"blocked\"}".utf8))
        default:
            return (404, aboutBlank(404))
        }
    }

    /// The Node's link challenge: this account, this Node's keys, 10 minutes.
    private func linkChallenge() throws -> (Int, Data) {
        let nonce = Data((0 ..< 32).map { _ in UInt8.random(in: 0 ... 255) })
        issuedChallengeNonces.append(nonce)
        let challenge = CentralLinkChallengeV1(accountID: accountID!, expiresAt: now.addingTimeInterval(600), nodeAgreementPublicKey: agreementKey.publicKey.x963Representation, nodeID: nodeID, nodeSigningPublicKey: signingPublicKey, nonce: nonce)
        var members: [(String, String)] = []
        if let challengeCentralOrigin { members.append(("centralOrigin", NodeAccountJSON.string(challengeCentralOrigin))) }
        members.append(("challenge", NodeAccountJSON.raw(try document(CentralLinkKind.challenge, challenge.encoded, key: signingKey).encoded)))
        members.append(("kind", NodeAccountJSON.string(CentralLinkKind.challengeResult)))
        return (200, NodeAccountJSON.data(members))
    }

    private func installLink(_ body: Data) throws -> (Int, Data) {
        guard let fields = try? NodeAccountRawJSON.exact(body, ["centralKey", "kind", "link", "origin", "sealedCredential"]),
              let link = try? CentralDocumentV1.decode(fields["link"]!, kind: CentralLinkKind.linkDocument),
              let document = try? CentralLinkDocumentV1.decode(link.payload),
              let nonce = document.challengeNonce, issuedChallengeNonces.contains(nonce)
        else { return (422, Data("{\"code\":\"invalid\",\"kind\":\"node.central-link-problem.v1\"}".utf8)) }
        issuedChallengeNonces.removeAll { $0 == nonce }
        installs.append(body)
        linkState = CentralLinkStateV1(state: .on, features: [CentralLinkCapability.push], expiresAt: now.addingTimeInterval(365 * 24 * 3600))
        return (200, linkState!.encoded())
    }

    private func authorized(_ request: URLRequest) -> Bool {
        request.value(forHTTPHeaderField: "Authorization") == "Plainpost-Bootstrap-v1 \(AccountWireCodec.encodeBase64URL(capabilityID)).\(AccountWireCodec.encodeBase64URL(capability))"
    }

    private func presentation() -> Data {
        let unsigned = try! NodeAccountPresentationV1(agreementPublicKey: agreementKey.publicKey.x963Representation, canonicalOrigin: Self.origin, capabilityID: capabilityID, nodeDeviceID: nodeID, noiseStaticPublicKey: noiseKey, presentationSignature: Data(repeating: 1, count: 64), purpose: "genesis", signingPublicKey: signingPublicKey)
        let signature = sign(unsigned.transcript)
        return try! NodeAccountPresentationV1(agreementPublicKey: unsigned.agreementPublicKey, canonicalOrigin: Self.origin, capabilityID: capabilityID, nodeDeviceID: nodeID, noiseStaticPublicKey: noiseKey, presentationSignature: signature, purpose: "genesis", signingPublicKey: signingPublicKey).encoded
    }

    private func genesis(_ body: Data) throws -> (Int, Data) {
        if let genesisBody {
            guard genesisBody == body else { return (409, aboutBlank(409)) }
            return (200, genesisResult())
        }
        var verifier = AccountTrustChainV2()
        guard let (entry, label) = try? NodeTrustWire.decodeGenesisRequest(body),
              case .genesis(let evidence)? = entry.evidence,
              (try? AccountTrustCoordinator.append(entry, to: &verifier)) != nil,
              evidence.nodeID == nodeID, evidence.signingKey == signingPublicKey, evidence.capabilityID == capabilityID, evidence.canonicalOrigin == Self.origin,
              evidence.noiseStaticPublicKey == noiseKey
        else { return (409, aboutBlank(409)) }
        genesisBody = body
        accountID = entry.state.accountID
        entries = [entry]
        entryWires = [entry.wire]
        labels[entry.state.signerDeviceID] = label
        return (200, genesisResult())
    }

    private func genesisResult() -> Data {
        let head = entries[0].checkpoint
        return NodeAccountJSON.data([("accountID", NodeAccountJSON.string(accountID!.rawValue)), ("head", head.encoded), ("kind", NodeAccountJSON.string("node.genesis-result.v1")), ("nodeID", NodeAccountJSON.string(nodeID.rawValue))])
    }

    private func chainQuery(_ url: URL) throws -> (after: NodeTrustCheckpointV1?, limit: Int) {
        let items = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems ?? []
        let values = Dictionary(uniqueKeysWithValues: items.map { ($0.name, $0.value ?? "") })
        let limit = Int(values["limit"] ?? "32") ?? 32
        if values["after"] == "genesis" { return (nil, limit) }
        return (try NodeTrustCheckpointV1(epoch: AccountTrustEpoch(wire: values["afterEpoch"]!), revision: PositiveUInt64(wire: values["afterRevision"]!), commitDigest: AccountWireCodec.decodeBase64URL(values["afterCommitDigest"]!, exactBytes: 32)), limit)
    }

    func signedChainPage(after: NodeTrustCheckpointV1?, limit: Int, requestDigest: Data, key: P256.Signing.PrivateKey, entriesOverride: [Data]?) throws -> NodeSignedDocumentV1 {
        var start = 0
        if let after { start = (entries.firstIndex(where: { $0.checkpoint == after }) ?? -1) + 1 }
        let slice = Array(entryWires.dropFirst(start).prefix(limit))
        let more = entriesOverride == nil && start + slice.count < entryWires.count
        let pageEntries = entriesOverride ?? slice
        let head = (entriesOverride != nil ? removalPageHeadOverride : nil) ?? entries.last!.checkpoint
        let members = Set(entries.last!.state.members.map(\.deviceID))
        let labelMembers = labels.filter { members.contains($0.key) }.sorted { $0.key.rawValue < $1.key.rawValue }
        var pageMembers: [(String, String)] = [
            ("accountID", NodeAccountJSON.string(accountID!.rawValue)),
            ("entries", "[" + pageEntries.map(NodeAccountJSON.raw).joined(separator: ",") + "]"),
        ]
        let payload = NodeAccountJSON.data(pageMembers + [
            ("head", head.encoded),
            ("labels", NodeAccountJSON.object(labelMembers.map { ($0.key.rawValue, NodeAccountJSON.string($0.value)) })),
            ("more", NodeAccountJSON.bool(more)),
            ("nodeID", NodeAccountJSON.string(nodeID.rawValue)),
            ("recoveryHold", NodeAccountJSON.bool(recoveryHold)),
            ("requestDigest", NodeAccountJSON.base64URL(requestDigest)),
        ])
        return try document(NodeTrustChainPageV2.kind, payload, key: key)
    }

    private func commit(_ body: Data, from deviceID: AccountDeviceID) throws -> (Int, Data) {
        guard let fields = try? NodeAccountRawJSON.exact(body, ["entry", "kind", "parent"]),
              (try? NodeAccountRawJSON.string(fields["kind"]!)) == "node.trust-commit-request.v2",
              let parent = try? NodeTrustCheckpointV1.decode(fields["parent"]!),
              let entry = try? NodeTrustHistoryEntryV2.decode(fields["entry"]!)
        else { return problem(400, "invalid") }
        let head = entries.last!.checkpoint
        if entryWires.contains(entry.wire) { return (200, commitResult(head)) }
        guard parent == head else { return problem(409, "stale-parent", head: head) }
        guard entry.state.signerDeviceID == deviceID else { return problem(403, "not-signer") }
        let previous = entries.last!.state
        if let node = previous.nodeRecord, entry.state.transition.targetDeviceIDs.contains(node.deviceID) { return problem(422, "node-target") }
        if entry.state.transition.kind == AccountTrustV2.recovery { return problem(422, "recovery-refused") }
        if let signer = previous.member(entry.state.signerDeviceID), signer.suite != AccountTrustV2.suiteP256 { return problem(422, "update-required") }
        var consumed: NodeJoinOfferID?
        switch (entry.state.transition.kind, entry.evidence) {
        case (AccountTrustV2.admission, .join(let join)?):
            // The offer and pending record must be this Node's own, unused and in time.
            guard let offer = offers[join.offer.offerID], !offer.used, offer.offer == join.offer,
                  let pending = pending[join.offer.offerID], pending.pending == join.pending, now < pending.pending.expiresAt
            else { return problem(422, "refused") }
            consumed = join.offer.offerID
        case (AccountTrustV2.admission, .recoveryMember?), (AccountTrustV2.revocation, nil), (AccountTrustV2.suspension, nil), (AccountTrustV2.roleChange, nil):
            break
        default:
            return problem(422, "refused")
        }
        var verifier = try chainAtHead()
        do {
            _ = try AccountTrustCoordinator.append(entry, to: &verifier)
        } catch is AccountTrustUpdateRequired {
            return problem(422, "update-required")
        } catch { return problem(422, "refused") }
        entries.append(entry)
        entryWires.append(entry.wire)
        if let consumed {
            offers[consumed]!.used = true
            labels[pending[consumed]!.request.deviceID] = pending[consumed]!.request.label
        }
        return (200, commitResult(entry.checkpoint))
    }

    /// `POST /v1/recovery/chain`, as the Go Node: anything but the head's key's proof is one 404.
    private func recoveryChain(_ body: Data) throws -> (Int, Data) {
        recoveryRequests += 1
        guard let fields = try? NodeAccountRawJSON.members(body),
              let deviceText = fields["deviceID"], let device = try? AccountDeviceID(NodeAccountRawJSON.string(deviceText)),
              let issuedText = fields["issuedAt"], let issued = try? NodeAccountTime.parse(NodeAccountRawJSON.string(issuedText)),
              let proofText = fields["proof"], let proof = try? AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(proofText), exactBytes: 64)
        else { return problem(400, "invalid") }
        guard !recoveryHold, let head = entries.last?.state, let member = head.member(device), member.kind == AccountTrustV2.kindRecovery,
              NodeAccountCrypto.verify(publicKey: member.signingKey, transcript: NodeRecoveryTranscript.chain(deviceID: device, audience: "node.example.ts.net:8443", issuedAt: issued), signature: proof)
        else { return problem(404, "not-found") }
        let after = try fields["after"].map { try NodeTrustCheckpointV1.decode($0) }
        let document = try signedChainPage(after: after, limit: 32, requestDigest: NodeAccountCrypto.sha256(body), key: recoveryPageKey ?? signingKey, entriesOverride: recoveryChainOverride)
        return (200, document.encoded)
    }

    /// `POST /v1/recovery/use`, as the Go Node.
    private func recoveryUse(_ body: Data) throws -> (Int, Data) {
        recoveryRequests += 1
        guard let fields = try? NodeAccountRawJSON.exact(body, ["entry", "kind", "label", "parent"]),
              (try? NodeAccountRawJSON.string(fields["kind"]!)) == "node.recovery-use-request.v2",
              let parent = try? NodeTrustCheckpointV1.decode(fields["parent"]!),
              let entry = try? NodeTrustHistoryEntryV2.decode(fields["entry"]!),
              case .recoveryUse(let use)? = entry.evidence,
              let label = try? NodeAccountRawJSON.string(fields["label"]!)
        else { return problem(400, "invalid") }
        if entryWires.contains(entry.wire) { return try recoveryReceipt(use) }
        if failNextRecoveryUse {
            failNextRecoveryUse = false
            throw URLError(.networkConnectionLost)
        }
        if loseNextRecoveryAnswer {
            loseNextRecoveryAnswer = false
            entries.append(entry)
            entryWires.append(entry.wire)
            labels[use.newDeviceID] = label
            throw URLError(.networkConnectionLost)
        }
        guard let head = entries.last?.state, let member = head.member(use.recoveryDeviceID), member.kind == AccountTrustV2.kindRecovery,
              NodeAccountCrypto.verify(publicKey: member.signingKey, transcript: AccountTrustTranscriptV2.state(entry.state), signature: entry.state.signature)
        else { return problem(404, "not-found") }
        guard parent == entries.last!.checkpoint else { return problem(409, "stale-parent", head: entries.last!.checkpoint) }
        var verifier = try chainAtHead()
        do { _ = try AccountTrustCoordinator.append(entry, to: &verifier) } catch { return problem(422, "refused") }
        entries.append(entry)
        entryWires.append(entry.wire)
        labels[use.newDeviceID] = label
        return try recoveryReceipt(use)
    }

    private func recoveryReceipt(_ use: RecoveryUseEvidenceV2) throws -> (Int, Data) {
        let head = entries.last!.checkpoint
        let payload = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID!.rawValue)), ("deviceID", NodeAccountJSON.string(use.newDeviceID.rawValue)),
            ("epoch", NodeAccountJSON.string(head.epoch.wireValue)), ("nodeID", NodeAccountJSON.string(nodeID.rawValue)), ("trustHead", head.encoded),
        ])
        return (200, try document("node.recovery-receipt.v1", payload, key: signingKey).encoded)
    }

    private func commitResult(_ head: NodeTrustCheckpointV1) -> Data {
        NodeAccountJSON.data([("head", head.encoded), ("kind", NodeAccountJSON.string("node.trust-commit-result.v1"))])
    }

    private func registerOffer(_ body: Data, from member: AccountTrustRecordV2) throws -> (Int, Data) {
        guard let fields = try? NodeAccountRawJSON.exact(body, ["kind", "macKey", "offer"]),
              let offer = try? NodeJoinOfferV1.decode(fields["offer"]!),
              let macKey = try? AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["macKey"]!), exactBytes: 32),
              offer.creatorDeviceID == member.deviceID, offer.nodeID == nodeID, offer.accountID == accountID,
              NodeAccountTranscript.macKeyDigest(macKey) == offer.macKeyDigest,
              NodeAccountCrypto.verify(publicKey: member.signingKey, transcript: NodeAccountTranscript.joinOffer(offer), signature: offer.signature)
        else { return problem(422, "refused") }
        offers[offer.offerID] = (offer, macKey, false)
        return (200, NodeAccountJSON.data([("expiresAt", NodeAccountJSON.string(NodeAccountTime.string(offer.expiresAt))), ("kind", NodeAccountJSON.string("node.join-offer-registered.v1")), ("offerID", NodeAccountJSON.string(offer.offerID.rawValue))]))
    }

    private func offerState(_ segment: String, from deviceID: AccountDeviceID) throws -> (Int, Data) {
        guard let id = try? NodeJoinOfferID(String(segment.split(separator: "?")[0])), let offer = offers[id], offer.offer.creatorDeviceID == deviceID else { return problem(404, "not-found") }
        var members: [(String, String)] = [("kind", NodeAccountJSON.string(NodeJoinOfferStateV2.kind)), ("offerID", NodeAccountJSON.string(id.rawValue))]
        let state: String
        if offer.used { state = "used" } else if let pending = pending[id], now < pending.pending.expiresAt { state = "requested" } else if now >= offer.offer.expiresAt || pending[id] != nil { state = "expired" } else { state = "waiting" }
        if let pending = pending[id] {
            members += [("pending", NodeAccountJSON.raw(pending.pending.wire)), ("request", NodeAccountJSON.raw(pending.requestWire)), ("requestMAC", NodeAccountJSON.base64URL(pending.mac))]
        }
        members.append(("state", NodeAccountJSON.string(state)))
        return (200, NodeAccountJSON.data(members))
    }

    private func joinRequest(_ body: Data) throws -> (Int, Data) {
        guard let fields = try? NodeAccountRawJSON.exact(body, ["kind", "mac", "request"]),
              let request = try? NodeJoinRequestV2.decode(fields["request"]!),
              let mac = try? AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(fields["mac"]!), exactBytes: 32),
              request.accountID == accountID, request.nodeID == nodeID,
              let offer = offers[request.offerID], !offer.used, now < offer.offer.expiresAt,
              NodeAccountCrypto.constantTimeEqual(NodeAccountCrypto.requestMAC(macKey: offer.macKey, request: request), mac)
        else { return problem(422, "refused") }
        for member in entries.last!.state.members where member.suite == AccountTrustV2.suiteP256 {
            let sameDevice = member.deviceID == request.deviceID
            let sameKey = [member.signingKey, member.agreementKey].contains(request.publicBundle.signingKey) || [member.signingKey, member.agreementKey].contains(request.publicBundle.agreementKey)
            if sameDevice != sameKey { return problem(422, "refused") }
        }
        let received = NodeAccountTime.truncated(now)
        let record = try NodeJoinPendingV2(offerID: request.offerID, accountID: request.accountID, deviceID: request.deviceID, requestDigest: NodeAccountTranscript.joinRequestDigest(request), receivedAt: received, expiresAt: received.addingTimeInterval(300))
        pending[request.offerID] = (request, fields["request"]!, mac, record)
        let existing = entries.last!.state.member(request.deviceID) != nil
        let payload = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID!.rawValue)), ("deviceID", NodeAccountJSON.string(request.deviceID.rawValue)),
            ("existingMember", NodeAccountJSON.bool(existing)), ("expiresAt", NodeAccountJSON.string(NodeAccountTime.string(record.expiresAt))),
            ("nodeID", NodeAccountJSON.string(nodeID.rawValue)), ("offerID", NodeAccountJSON.string(request.offerID.rawValue)),
            ("pendingDigest", NodeAccountJSON.base64URL(record.digest)),
        ])
        return (200, try document(NodeJoinReceiptV2.kind, payload, key: signingKey).encoded)
    }

    private func joinStatus(offerID segment: String, proof: String?) throws -> (Int, Data) {
        guard let offerID = try? NodeJoinOfferID(segment), let pending = pending[offerID], let proof else { return problem(404, "not-found") }
        let parts = proof.split(separator: " ").map(String.init)
        guard parts.count == 3, parts[0] == pending.request.deviceID.rawValue, let issued = AccountWireCodec.parseTimestamp(parts[1]),
              let signature = try? AccountWireCodec.decodeBase64URL(parts[2], exactBytes: 64),
              NodeAccountCrypto.verify(publicKey: pending.request.publicBundle.signingKey, transcript: NodeAccountTranscript.joinStatus(offerID: offerID, deviceID: pending.request.deviceID, issuedAt: issued), signature: signature)
        else { return problem(404, "not-found") }
        let head = entries.last!.state
        let state: String
        if head.member(pending.request.deviceID)?.publicBundle == pending.request.publicBundle { state = "admitted" } else if now >= pending.pending.expiresAt { state = "expired" } else { state = "pending" }
        let payload = NodeAccountJSON.data([
            ("accountID", NodeAccountJSON.string(accountID!.rawValue)), ("deviceID", NodeAccountJSON.string(pending.request.deviceID.rawValue)),
            ("head", NodeTrustCheckpointV1(head).encoded), ("nodeID", NodeAccountJSON.string(nodeID.rawValue)),
            ("offerID", NodeAccountJSON.string(offerID.rawValue)), ("state", NodeAccountJSON.string(state)),
        ])
        return (200, try document("node.join-status.v1", payload, key: signingKey).encoded)
    }

    private func removalIndex(of deviceID: AccountDeviceID) -> Int? {
        entries.indices.dropFirst().last { index in
            let state = entries[index].state
            return [AccountTrustV2.revocation, AccountTrustV2.suspension, AccountTrustV2.recovery].contains(state.transition.kind) && state.transition.targetDeviceIDs.contains(deviceID)
        }
    }

    // MARK: Helpers

    func sign(_ transcript: Data) -> Data { AccountDeviceIdentity.normalizedLowS(try! signingKey.signature(for: transcript).rawRepresentation) }

    func document(_ kind: String, _ payload: Data, key: P256.Signing.PrivateKey) throws -> NodeSignedDocumentV1 {
        let signature = AccountDeviceIdentity.normalizedLowS(try key.signature(for: NodeAccountTranscript.document(kind: kind, payload: payload)).rawRepresentation)
        return try NodeSignedDocumentV1(kind: kind, payload: payload, signature: signature)
    }

    private func problem(_ status: Int, _ code: String, head: NodeTrustCheckpointV1? = nil, page: NodeSignedDocumentV1? = nil) -> (Int, Data) {
        var members: [(String, String)] = [("code", NodeAccountJSON.string(code))]
        if let head { members.append(("head", head.encoded)) }
        members.append(("kind", NodeAccountJSON.string("node.trust-problem.v1")))
        if let page { members.append(("page", NodeAccountJSON.raw(page.encoded))) }
        return (status, NodeAccountJSON.data(members))
    }

    private func fixedProblem(_ status: Int, _ type: String) -> Data { Data("{\"status\":\(status),\"type\":\"\(type)\"}".utf8) }
    private func aboutBlank(_ status: Int) -> Data { fixedProblem(status, "about:blank") }
}

final class NodeAccountTestFence: AccountOperationFencing, @unchecked Sendable {
    private let lock = NSRecursiveLock()
    func withLock<T>(accountID _: PlainpostAccountID, _ operation: () throws -> T) throws -> T {
        lock.lock(); defer { lock.unlock() }
        return try operation()
    }
}

/// One device of a test: its own Keychain, credential store, Node-account
/// store and endpoint store, talking to `node`.
struct NodeAccountTestDevice {
    let secrets: InMemoryAccountSecretStore
    let credentials: AccountCredentialStore
    let nodeAccounts: NodeAccountStore
    let endpointStore: SyncNodeEndpointStore
    let profileStore: SyncNodeBootstrapProfileStore
    let platform: AccountPlatform
    let node: FakeAccountNode

    /// `secrets`: another device value's Keychain, so one device holds a membership on each of two Nodes (#76).
    init(node: FakeAccountNode, platform: AccountPlatform, secrets: InMemoryAccountSecretStore = InMemoryAccountSecretStore()) throws {
        self.secrets = secrets
        self.node = node
        self.platform = platform
        let trustStore = AccountTrustStore(secretStore: secrets, service: "test.node-account.trust", operationFence: NodeAccountTestFence())
        credentials = AccountCredentialStore(secretStore: secrets, service: "test.node-account", secureEnclaveIdentityProvider: nil, secureEnclaveIdentityResolver: nil, secureEnclaveAgreementProvider: nil, secureEnclaveAgreementResolver: nil, trustStore: trustStore)
        nodeAccounts = credentials.makeNodeAccountStore()
        endpointStore = try SyncNodeEndpointStore(secretStore: secrets, service: "test.node-account.session")
        profileStore = SyncNodeBootstrapProfileStore(secretStore: secrets, accessGroup: nil)
    }

    /// A copy of `device` as it is now: same keys, trust and session.
    init(cloning device: NodeAccountTestDevice) throws {
        try self.init(node: device.node, platform: device.platform)
        for (key, record) in device.secrets.records { try secrets.replace(record.value, key: key, attributes: record.attributes) }
    }

    var tls: NodeTLSClient { NodeTLSClient(transport: node) }

    func genesis(label: String = "Olha's iPhone", noOperatorAdmission: Bool = false, audience: AccountTrustAudienceV2 = .personal) async throws -> NodeAccountMembership {
        try await NodeAccountGenesis(credentials: credentials, nodeAccounts: nodeAccounts, endpointStore: endpointStore, profileStore: profileStore, platform: platform, bootstrap: NodeAccountBootstrapClient(client: tls)).setUp(profile: node.profile(), label: label, noOperatorAdmission: noOperatorAdmission, audience: audience)
    }

    func membership() throws -> NodeAccountMembership { try XCTUnwrapThrowing(nodeAccounts.loadActiveMembership()) }

    func trust() throws -> AccountTrustCoordinator {
        let membership = try membership()
        return try credentials.makeTrustCoordinator(accountID: membership.accountID, deviceID: membership.deviceID, platform: membership.platform, identity: XCTUnwrapThrowing(credentials.loadExistingDeviceIdentity()))
    }

    /// The session of the membership whose account ID is `accountID`, over this value's Node.
    func transport(accountID: PlainpostAccountID) throws -> NodeSessionTransport {
        try NodeAccountSession.restore(membership: XCTUnwrapThrowing(nodeAccounts.loadMembership(accountID: accountID)), identity: XCTUnwrapThrowing(credentials.loadExistingDeviceIdentity()), store: endpointStore, client: tls, responseObserver: nil)
    }

    func transport(observer: NodeSessionTransport.ResponseObserver? = nil) throws -> NodeSessionTransport {
        try NodeAccountSession.restore(membership: membership(), identity: XCTUnwrapThrowing(credentials.loadExistingDeviceIdentity()), store: endpointStore, client: tls, responseObserver: observer)
    }

    func sync(now: @escaping @Sendable () -> Date = Date.init) throws -> NodeAccountTrustSync {
        let membership = try membership()
        return NodeAccountTrustSync(now: now, trust: try trust(), client: NodeTrustClient(sender: try transport(), accountID: membership.accountID, nodeID: membership.nodeID), membership: membership, nodeAccounts: nodeAccounts)
    }

    func approver() throws -> SyncNodeJoinApprover {
        let membership = try membership()
        return SyncNodeJoinApprover(trust: try trust(), sync: try sync(), client: NodeTrustClient(sender: try transport(), accountID: membership.accountID, nodeID: membership.nodeID), origin: try NodeEndpointURL(FakeAccountNode.origin), nodeSigningKeyDigest: membership.nodeSigningKeyDigest, now: { [node] in node.now })
    }

    /// Admits `newcomer` with a code this device shows; returns its device ID.
    func admit(_ newcomer: NodeAccountTestDevice, label: String, admission: NodeJoinAdmission = .ownPerson) async throws -> AccountDeviceID {
        let approver = try self.approver()
        let code = try await approver.createCode()
        try await newcomer.joiner().request(code: code, label: label)
        _ = try await approver.waitForRequest()
        _ = try await approver.approve(admission: admission, authenticationConfirmed: true)
        guard case .joined(let membership) = try await newcomer.joiner().poll() else { throw AccountRuntimeError.secretUnavailable }
        return membership.deviceID
    }

    func joiner() -> SyncNodeJoiner {
        SyncNodeJoiner(credentials: credentials, nodeAccounts: nodeAccounts, endpointStore: endpointStore, platform: platform, transportClient: tls, now: { [node] in node.now })
    }
}

struct MissingValue: Error {}
func XCTUnwrapThrowing<T>(_ value: T?) throws -> T {
    guard let value else { throw MissingValue() }
    return value
}

/// One device with a membership on each of two Nodes (#76): `first` set up on `a`'s Node, then `second` on `b`'s, in
/// one Keychain. `a` and `b` are that device over each Node.
struct TwoMembershipDevice {
    let a: NodeAccountTestDevice
    let b: NodeAccountTestDevice
    let first: NodeAccountMembership
    let second: NodeAccountMembership

    static func make(platform: AccountPlatform = .ios, linked: Bool = false) async throws -> TwoMembershipDevice {
        let nodeA = FakeAccountNode()
        let nodeB = FakeAccountNode(nodeID: try AccountDeviceID("0f0f0f0f-0000-4000-8000-00000000000b"))
        // Its own Server Setup file: a file works once on a device.
        nodeB.newSetupFile()
        nodeA.centralLinkSupported = linked
        nodeB.centralLinkSupported = linked
        let a = try NodeAccountTestDevice(node: nodeA, platform: platform)
        let b = try NodeAccountTestDevice(node: nodeB, platform: platform, secrets: a.secrets)
        let first = try await a.genesis()
        let second = try await b.genesis(label: "Olha's iPhone at work")
        return TwoMembershipDevice(a: a, b: b, first: first, second: second)
    }

    /// The device's trust actions: the active membership over `a`'s Node, and each membership over its own Node.
    func actions(sessionEnded: @escaping @Sendable () async -> Void = {}) -> NodeAccountTrustActions {
        var environment = NodeAccountTrustActions.Environment(
            credentials: a.credentials, nodeAccounts: a.nodeAccounts, endpointStore: a.endpointStore,
            profileStore: a.profileStore, platform: a.platform, createsIdentity: true, transportClient: a.tls,
            trustSender: { [a, first] in try a.transport(accountID: first.accountID) },
            sessionEnded: sessionEnded,
            now: { [node = a.node] in node.now }, requestWaitMilliseconds: 0, requestWaitRounds: 1)
        environment.membershipSender = { [a, b, first] accountID in
            accountID == first.accountID ? try a.transport(accountID: accountID) : try b.transport(accountID: accountID)
        }
        return NodeAccountTrustActions(environment: environment)
    }
}

final class LockedCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    var value: Int { lock.withLock { count } }
    func increment() { lock.withLock { count += 1 } }
}
