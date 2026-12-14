import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport

/// Checks the Batch 4 review asked to be covered: the two history kinds don't
/// mix, the monitor can't loop, and each Node-document and join check is
/// load-bearing.
final class NodeAccountReviewTests: XCTestCase {
    // MARK: Genesis evidence

    /// A chain is taken only from a genesis that carries its Node's presentation: a genesis valid under the chain rules
    /// alone, or one whose evidence names another Node's keys, is refused, and nothing is stored.
    func testAGenesisWithoutItsNodesPresentationIsRefused() async throws {
        let owner = try AccountDeviceIdentity.generate()
        let accountID = try PlainpostAccountID("90000000-0000-4000-8000-000000000001")
        let ownerID = try AccountDeviceID("90000000-0000-4000-8000-000000000003")
        let nodeID = try AccountDeviceID("90000000-0000-4000-8000-000000000002")
        let nodeSigning = P256.Signing.PrivateKey(), nodeAgreement = P256.KeyAgreement.PrivateKey()
        let origin = "https://node.example.ts.net:8443"
        let noise = Data(repeating: 4, count: 32), capability = Data(repeating: 3, count: 16)
        let transcript = NodeAccountTranscript.presentation(capabilityID: capability, nodeID: nodeID, signingKey: nodeSigning.publicKey.x963Representation, agreementKey: nodeAgreement.publicKey.x963Representation, noiseKey: noise, origin: origin, purpose: "genesis")
        let presentation = try NodeAccountPresentationV1(agreementPublicKey: nodeAgreement.publicKey.x963Representation, canonicalOrigin: origin, capabilityID: capability, nodeDeviceID: nodeID, noiseStaticPublicKey: noise, presentationSignature: AccountDeviceIdentity.normalizedLowS(try nodeSigning.signature(for: transcript).rawRepresentation), purpose: "genesis", signingPublicKey: nodeSigning.publicKey.x963Representation)
        let store = AccountTrustStore(secretStore: InMemoryAccountSecretStore(), service: "review.genesis", operationFence: NodeAccountTestFence())
        let trust = try AccountTrustCoordinator(accountID: accountID, deviceID: ownerID, platform: .ios, deviceIdentity: owner, trustStore: store)
        let good = try await trust.makeNodeGenesis(presentation: presentation, noOperatorAdmission: true)
        // The same state with no evidence can't be expressed (its transition names an evidence digest) ...
        XCTAssertThrowsError(try NodeTrustHistoryEntryV2(state: good.state, evidence: nil))
        // ... and a genesis signed without evidence verifies as a chain, but is no Node account's.
        let sign: AccountTrustBuilderV2.Sign = { try owner.signature(for: $0) }
        let bare = try AccountTrustBuilderV2.genesis(accountID: accountID, policy: good.state.policy, members: good.state.members, signerDeviceID: ownerID, evidenceDigest: nil, sign: sign)
        var chain = AccountTrustChainV2()
        XCTAssertNoThrow(try chain.append(bare))
        await expectNodeAccountError { try await trust.acceptHistory([try NodeTrustHistoryEntryV2(state: bare, evidence: nil)]) }
        // Evidence for another Node's keys.
        let otherSigning = P256.Signing.PrivateKey()
        let otherTranscript = NodeAccountTranscript.presentation(capabilityID: capability, nodeID: nodeID, signingKey: otherSigning.publicKey.x963Representation, agreementKey: nodeAgreement.publicKey.x963Representation, noiseKey: noise, origin: origin, purpose: "genesis")
        let other = NodeTrustEvidenceV2.genesis(try NodeGenesisEvidenceV2(accountID: accountID, nodeID: nodeID, signingKey: otherSigning.publicKey.x963Representation, agreementKey: nodeAgreement.publicKey.x963Representation, noiseStaticPublicKey: noise, capabilityID: capability, canonicalOrigin: origin, presentationSignature: AccountDeviceIdentity.normalizedLowS(try otherSigning.signature(for: otherTranscript).rawRepresentation)))
        let mismatched = try AccountTrustBuilderV2.genesis(accountID: accountID, policy: good.state.policy, members: good.state.members, signerDeviceID: ownerID, evidenceDigest: other.digest, sign: sign)
        await expectNodeAccountError { try await trust.acceptHistory([try NodeTrustHistoryEntryV2(state: mismatched, evidence: other)]) }
        let head = try await trust.currentState()
        XCTAssertNil(head)
        // The real one is taken.
        try await trust.acceptHistory([good])
        let installed = try await trust.currentState()
        XCTAssertEqual(installed, good.state)
    }

    // MARK: Monitor

    /// A removal answer that never verifies doesn't loop: the monitor's own
    /// requests don't signal it, and failed syncs back off.
    func testAnUnverifiableRemovalAnswerDoesNotLoop() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let joined = try await joinDevice(mac, owner: owner)
        try await NodeAccountDeviceRemoval(trust: owner.trust(), authority: NodeTrustAuthorityRemote(sync: owner.sync()), deviceID: owner.membership().deviceID).remove(joined.deviceID) { true }
        node.removalPageKey = P256.Signing.PrivateKey()
        let monitor = NodeAccountTrustMonitor(membership: joined, trust: try mac.trust(), nodeAccounts: mac.nodeAccounts, endpointStore: mac.endpointStore)
        let transport = try mac.transport(observer: monitor.responseObserver)
        monitor.attach(transport)
        let before = node.requests.filter { $0.client == joined.deviceID.rawValue }.count
        let deadline = ContinuousClock.now + .seconds(3)
        while ContinuousClock.now < deadline {
            monitor.signal()
            try await Task.sleep(for: .milliseconds(100))
        }
        let made = node.requests.filter { $0.client == joined.deviceID.rawValue }.count - before
        // Syncs at 0 s, ~1 s and ~3 s at most: one chain request each.
        XCTAssertGreaterThan(made, 0)
        XCTAssertLessThanOrEqual(made, 4, "the monitor kept syncing an unverifiable removal")
        XCTAssertFalse(monitor.hasEnded)
    }

    // MARK: Node documents

    func testAChainPageForAnotherRequestIsRefused() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        let membership = try await owner.genesis()
        let client = NodeTrustClient(sender: try owner.transport(), accountID: membership.accountID, nodeID: membership.nodeID)
        _ = try await client.chainPage(after: nil, pin: .key(node.signingPublicKey))
        node.chainPageRequestDigestOverride = Data(repeating: 1, count: 32)
        await expectNodeAccountError(NodeTrustClientError.untrustedResponse) { _ = try await client.chainPage(after: nil, pin: .key(node.signingPublicKey)) }
    }

    func testAPinnedDigestMustMatchTheNodesKey() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        let membership = try await owner.genesis()
        let client = NodeTrustClient(sender: try owner.transport(), accountID: membership.accountID, nodeID: membership.nodeID)
        let (_, key) = try await client.chainPage(after: nil, pin: .digest(node.signingKeyDigest))
        XCTAssertEqual(key, node.signingPublicKey)
        await expectNodeAccountError(NodeTrustClientError.untrustedResponse) { _ = try await client.chainPage(after: nil, pin: .digest(Data(repeating: 0xab, count: 32))) }
    }

    /// A joiner whose code pins another key gets a valid admission but stores
    /// nothing: no chain, no membership, no session.
    func testAJoinerStoresNoChainThatDoesNotMatchItsCode() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let approver = try owner.approver()
        let code = try await approver.createCode()
        let forged = try NodeJoinCode(origin: code.origin, nodeID: code.nodeID, nodeSigningKeyDigest: Data(repeating: 0xcd, count: 32), accountID: code.accountID, offerID: code.offerID, secret: code.secret, expiresAt: code.expiresAt)
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        try await mac.joiner().request(code: forged, label: "Mac")
        _ = try await approver.waitForRequest()
        _ = try await approver.approve(authenticationConfirmed: true)
        await expectNodeAccountError { _ = try await mac.joiner().poll() }
        XCTAssertNil(try mac.credentials.loadCurrentTrustHead(for: code.accountID))
        XCTAssertNil(try mac.nodeAccounts.loadActiveMembership())
    }

    // MARK: Join checks

    func testTheApproverRefusesARequestOutsideTheOffersWindow() async throws {
        let (trust, offer) = try await ownerWithOffer()
        let joiner = try AccountDeviceIdentity.generate()
        let inside = offer.offer.createdAt
        try await check(trust, offer, joiner, deviceID: "92000000-0000-4000-8000-000000000004", pendingCreated: inside)
        // Created before the offer, beyond the clock skew.
        await expectNodeAccountError { try await self.check(trust, offer, joiner, deviceID: "92000000-0000-4000-8000-000000000004", pendingCreated: inside.addingTimeInterval(-NodeAccountLimits.clockSkew - 60)) }
        // Created once the offer expired.
        await expectNodeAccountError { try await self.check(trust, offer, joiner, deviceID: "92000000-0000-4000-8000-000000000004", pendingCreated: offer.offer.expiresAt) }
    }

    func testTheApproverRefusesAMembersKeysUnderAnotherIDOrAMembersIDWithOtherKeys() async throws {
        let (trust, offer, owner, ownerID) = try await ownerWithOfferAndIdentity()
        await expectNodeAccountError { try await self.check(trust, offer, owner, deviceID: "93000000-0000-4000-8000-000000000004", pendingCreated: offer.offer.createdAt) }
        await expectNodeAccountError { try await self.check(trust, offer, AccountDeviceIdentity.generate(), deviceID: ownerID.rawValue, pendingCreated: offer.offer.createdAt) }
        // The member itself, with its own keys, is an existing member.
        let existing = try await check(trust, offer, owner, deviceID: ownerID.rawValue, pendingCreated: offer.offer.createdAt)
        XCTAssertTrue(existing.existingMember)
    }

    /// History never takes a member's keys under a new device ID, even from
    /// the Node's setup tool.
    func testHistoryRefusesAMembersKeysUnderANewID() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let ownerIdentity = try XCTUnwrap(owner.credentials.loadExistingDeviceIdentity())
        try node.appendOrdered(node.operatorAdmission(label: "Clone", identity: ownerIdentity))
        await expectNodeAccountError(NodeAccountTrustSync.Failure.untrustedChain) { _ = try await owner.sync().synchronize() }
    }

    // MARK: Genesis journal

    func testGenesisResumeRefusesAJournalWhoseMembershipIsNotItsBody() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .macos)
        let lossy = ReviewAnswerDroppingTransport(node: node, dropPath: "/v1/bootstrap/genesis")
        let genesis = NodeAccountGenesis(credentials: owner.credentials, nodeAccounts: owner.nodeAccounts, endpointStore: owner.endpointStore, profileStore: owner.profileStore, platform: .macos, bootstrap: NodeAccountBootstrapClient(client: NodeTLSClient(transport: lossy)))
        await expectNodeAccountError { try await genesis.setUp(profile: node.profile(), label: "Mac") }
        let journal = try XCTUnwrap(owner.nodeAccounts.loadGenesisJournal())
        let m = journal.membership
        let tampered = NodeAccountGenesisJournal(membership: try NodeAccountMembership(accountID: m.accountID, deviceID: AccountDeviceID("94000000-0000-4000-8000-000000000009"), platform: m.platform, nodeID: m.nodeID, nodeSigningKeyDigest: m.nodeSigningKeyDigest, trustEpoch: m.trustEpoch, label: m.label), origin: journal.origin, capabilityID: journal.capabilityID, body: journal.body)
        try owner.nodeAccounts.saveGenesisJournal(tampered)
        let resume = NodeAccountGenesis(credentials: owner.credentials, nodeAccounts: owner.nodeAccounts, endpointStore: owner.endpointStore, profileStore: owner.profileStore, platform: .macos, bootstrap: NodeAccountBootstrapClient(client: owner.tls))
        await expectNodeAccountError(NodeAccountGenesis.Failure.untrustedResponse) { _ = try await resume.resume() }
        XCTAssertNil(try owner.nodeAccounts.loadActiveMembership())
    }

    // MARK: Helpers

    private let placeholder = Data(repeating: 1, count: 64)

    private func ownerWithOffer() async throws -> (AccountTrustCoordinator, NodeJoinOfferCandidate) {
        let (trust, offer, _, _) = try await ownerWithOfferAndIdentity()
        return (trust, offer)
    }

    private func ownerWithOfferAndIdentity() async throws -> (AccountTrustCoordinator, NodeJoinOfferCandidate, AccountDeviceIdentity, AccountDeviceID) {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        let membership = try await owner.genesis()
        let trust = try owner.trust()
        return (trust, try await trust.makeNodeJoinOffer(), try XCTUnwrap(owner.credentials.loadExistingDeviceIdentity()), membership.deviceID)
    }

    /// The approver's check of a request from `identity` as `deviceID`, with
    /// the Node's pending record made at `pendingCreated`.
    @discardableResult
    private func check(_ trust: AccountTrustCoordinator, _ offer: NodeJoinOfferCandidate, _ identity: AccountDeviceIdentity, deviceID: String, pendingCreated: Date) async throws -> NodeJoinRequestCheck {
        let draft = try NodeJoinRequestV2(offerID: offer.offer.offerID, accountID: offer.offer.accountID, nodeID: offer.offer.nodeID, deviceID: AccountDeviceID(deviceID), platform: "ios", publicBundle: identity.publicBundle, label: "Device", issuedAt: pendingCreated, signature: placeholder)
        let request = try draft.signed(identity.signature(for: NodeAccountTranscript.joinRequest(draft)))
        let received = NodeAccountTime.truncated(pendingCreated)
        let pending = try NodeJoinPendingV2(offerID: request.offerID, accountID: request.accountID, deviceID: request.deviceID, requestDigest: NodeAccountTranscript.joinRequestDigest(request), receivedAt: received, expiresAt: received.addingTimeInterval(300))
        return try await trust.checkNodeJoinRequest(for: offer, requestWire: request.wire, pendingWire: pending.wire, requestMAC: NodeAccountCrypto.requestMAC(macKey: offer.macKey, request: request))
    }

    private func joinDevice(_ device: NodeAccountTestDevice, owner: NodeAccountTestDevice) async throws -> NodeAccountMembership {
        let approver = try owner.approver()
        let code = try await approver.createCode()
        try await device.joiner().request(code: code, label: "Mac")
        _ = try await approver.waitForRequest()
        _ = try await approver.approve(authenticationConfirmed: true)
        guard case .joined(let membership) = try await device.joiner().poll() else { throw MissingValue() }
        return membership
    }
}

private struct ReviewAnswerDroppingTransport: NodeHTTPTransport {
    let node: FakeAccountNode
    let dropPath: String
    func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        let response = try await node.send(request, maximumResponseBytes: maximumResponseBytes)
        if request.url?.path == dropPath { throw URLError(.networkConnectionLost) }
        return response
    }
}
