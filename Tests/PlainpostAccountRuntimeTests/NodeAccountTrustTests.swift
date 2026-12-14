import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport

/// Batch 4 of "The Node is the account": genesis, joins, chain sync,
/// removal and the removal answer, against a fake Node, with no Central.
final class NodeAccountTrustTests: XCTestCase {
    /// Issue #3 M4: a monitor that can't be made is logged once per run of failures (both apps' Node clients ask on
    /// every Node answer), and again after one was made.
    func testAMonitorThatCantBeMadeIsLoggedOncePerRun() {
        let failures = NodeAccountTrustMonitorFailures()
        XCTAssertTrue(failures.failed(), "the first failure says so")
        XCTAssertFalse(failures.failed())
        XCTAssertFalse(failures.failed(), "the same run stays quiet")
        failures.succeeded()
        XCTAssertTrue(failures.failed(), "a new run says so again")
    }

    // MARK: Genesis

    func testGenesisRoundTripAgainstAFakeNode() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        let membership = try await owner.genesis()

        XCTAssertEqual(membership.nodeID, node.nodeID)
        XCTAssertEqual(membership.accountID, node.accountID)
        XCTAssertEqual(membership.nodeSigningKeyDigest, node.signingKeyDigest)
        // One trust v2 genesis: this device as the first admin of a new person, and the Node.
        XCTAssertEqual(node.chain.count, 1)
        let trust = try owner.trust()
        let head = try await trust.currentState()
        XCTAssertEqual(head, node.head)
        XCTAssertEqual(head?.members.map(\.kind).sorted(), ["device", "node"])
        let own = try XCTUnwrap(head?.member(membership.deviceID))
        XCTAssertEqual(own.platform, "ios")
        XCTAssertEqual(own.role, "admin")
        XCTAssertFalse(own.personID.isZero)
        XCTAssertEqual(head?.policy, AccountTrustPolicyV2(audience: .personal, noOperatorAdmission: false))
        guard case .genesis? = node.chain.first?.evidence else { return XCTFail("the genesis carries the Node's presentation") }
        XCTAssertEqual(node.labels[membership.deviceID], "Olha's iPhone")
        // The Server Setup file is single use: it is retired once the account exists.
        XCTAssertNil(try owner.profileStore.load())
        XCTAssertNil(try owner.nodeAccounts.loadGenesisJournal())

        // The session has no Central documents and starts at sequence 1; a signed request is served.
        let stored = try owner.endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch)
        XCTAssertEqual(stored.session.origin, .joined)
        XCTAssertEqual(stored.session.nextSequence, 1)
        let outcome = try await owner.sync().synchronize()
        XCTAssertEqual(outcome, .current(head: NodeTrustCheckpointV1(try XCTUnwrap(head))))
    }

    func testGenesisResumesAfterTheNodeTookItButTheAnswerWasLost() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .macos)
        // A Node that takes the genesis and then drops the answer.
        let lossy = AnswerDroppingTransport(node: node, dropPath: "/v1/bootstrap/genesis")
        let genesis = NodeAccountGenesis(credentials: owner.credentials, nodeAccounts: owner.nodeAccounts, endpointStore: owner.endpointStore, profileStore: owner.profileStore, platform: .macos, bootstrap: NodeAccountBootstrapClient(client: NodeTLSClient(transport: lossy)))
        await expectNodeAccountError { try await genesis.setUp(profile: node.profile(), label: "Mac") }
        XCTAssertNotNil(try owner.nodeAccounts.loadGenesisJournal())
        XCTAssertNil(try owner.nodeAccounts.loadActiveMembership())

        let resumed = try await NodeAccountGenesis(credentials: owner.credentials, nodeAccounts: owner.nodeAccounts, endpointStore: owner.endpointStore, profileStore: owner.profileStore, platform: .macos, bootstrap: NodeAccountBootstrapClient(client: owner.tls)).resume()
        XCTAssertEqual(resumed?.accountID, node.accountID)
        let head = try await owner.trust().currentState()
        XCTAssertEqual(head, node.head)
    }

    func testGenesisRefusesAPresentationThatDoesNotMatchTheFile() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        let other = FakeAccountNode()
        // The file pins another Node's key: the presentation can't satisfy it.
        let mismatched = try SyncNodeBootstrapProfile(canonicalOrigin: NodeEndpointURL(FakeAccountNode.origin), nodeDeviceID: node.nodeID, signingKeyDigest: other.signingKeyDigest, capabilityID: node.capabilityID, capability: node.capability, purpose: .genesis)
        let genesis = NodeAccountGenesis(credentials: owner.credentials, nodeAccounts: owner.nodeAccounts, endpointStore: owner.endpointStore, profileStore: owner.profileStore, platform: .ios, bootstrap: NodeAccountBootstrapClient(client: owner.tls))
        await expectNodeAccountError { try await genesis.setUp(profile: mismatched, label: "iPhone") }
        XCTAssertTrue(node.chain.isEmpty)
    }

    // MARK: Joining

    func testJoinAsANewMember() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let joined = try await join(mac, approvedBy: owner, label: "Olha's MacBook Pro")

        XCTAssertEqual(node.chain.count, 2)
        guard case .join(let evidence)? = node.chain.last?.evidence else { return XCTFail("the admission carries join evidence") }
        XCTAssertEqual(evidence.offer.creatorDeviceID, try owner.membership().deviceID)
        let macHead = try await mac.trust().currentState()
        XCTAssertEqual(macHead, node.head)
        // The approver admits for its own person with its own role; the joiner takes both from the chain.
        let ownerRecord = try XCTUnwrap(macHead?.member(try owner.membership().deviceID))
        let macRecord = try XCTUnwrap(macHead?.member(joined.deviceID))
        XCTAssertEqual(macRecord.platform, "macos")
        XCTAssertEqual(macRecord.personID, ownerRecord.personID)
        XCTAssertEqual(macRecord.role, "admin")
        XCTAssertEqual(node.labels[joined.deviceID], "Olha's MacBook Pro")
        // The joiner keeps a checkpoint at the head and the latest entries.
        let checkpoint = try await mac.trust().checkpoint()
        XCTAssertEqual(checkpoint?.commitDigest, macHead?.commitDigest)
        let history = try await mac.trust().recentHistory()
        XCTAssertEqual(history.count, 2)
        XCTAssertNil(try mac.nodeAccounts.loadPendingJoin())
    }

    func testJoinAsAnExistingMemberMakesNoCommit() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let first = try await join(mac, approvedBy: owner, label: "Mac")
        // "Disconnect This Mac" drops only the local session; the Mac stays a member.
        try NodeAccountSession.remove(membership: first, store: mac.endpointStore)
        try mac.nodeAccounts.removeAllMemberships()
        let commits = node.chain.count

        let approver = try owner.approver()
        let code = try await approver.createCode()
        try await mac.joiner().request(code: code, label: "Mac", deviceID: first.deviceID)
        let request = try await approver.waitForRequest()
        XCTAssertEqual(request?.existingMember, true)
        let approved = try await approver.approve(authenticationConfirmed: true)
        XCTAssertTrue(approved.existingMember)
        guard case .joined(let again) = try await mac.joiner().poll() else { return XCTFail("an existing member is admitted at once") }
        XCTAssertEqual(again.deviceID, first.deviceID)
        XCTAssertEqual(node.chain.count, commits)
    }

    func testJoinRequestWithAWrongCodeIsRefused() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let approver = try owner.approver()
        let code = try await approver.createCode()
        // The same offer with another secret: the MAC can't match.
        let forged = try NodeJoinCode(origin: code.origin, nodeID: code.nodeID, nodeSigningKeyDigest: code.nodeSigningKeyDigest, accountID: code.accountID, offerID: code.offerID, secret: Data(repeating: 0x33, count: 32), expiresAt: code.expiresAt)
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        await expectNodeAccountError { try await mac.joiner().request(code: forged, label: "Mac") }
    }

    func testApproverRefusesARequestWhoseMACIsNotTheCodes() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let trust = try owner.trust()
        let offer = try await trust.makeNodeJoinOffer()
        let joiner = try AccountDeviceIdentity.generate()
        // Any v2 device platform may join.
        let unsigned = try NodeJoinRequestV2(offerID: offer.offer.offerID, accountID: offer.offer.accountID, nodeID: offer.offer.nodeID, deviceID: AccountDeviceID("1a1a1a1a-0000-4000-8000-000000000001"), platform: "android", publicBundle: joiner.publicBundle, label: "Pixel", issuedAt: Date(), signature: Data(repeating: 1, count: 64))
        let request = try unsigned.signed(joiner.signature(for: NodeAccountTranscript.joinRequest(unsigned)))
        let pending = try NodeJoinPendingV2(offerID: request.offerID, accountID: request.accountID, deviceID: request.deviceID, requestDigest: NodeAccountTranscript.joinRequestDigest(request), receivedAt: Date(), expiresAt: Date().addingTimeInterval(300))
        let goodMAC = NodeAccountCrypto.requestMAC(macKey: offer.macKey, request: request)
        let check = try await trust.checkNodeJoinRequest(for: offer, requestWire: request.wire, pendingWire: pending.wire, requestMAC: goodMAC)
        XCTAssertFalse(check.existingMember)
        XCTAssertEqual(check.request.platform, "android")
        var badMAC = goodMAC
        badMAC[0] ^= 1
        await expectNodeAccountError { _ = try await trust.checkNodeJoinRequest(for: offer, requestWire: request.wire, pendingWire: pending.wire, requestMAC: badMAC) }
    }

    // MARK: Chain verification

    func testSyncReportsARolledBackNodeAndResendsThisDevicesCommits() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await join(mac, approvedBy: owner, label: "Mac")
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let joined = try await join(phone, approvedBy: owner, label: "Phone")
        try await removal(owner).remove(joined.deviceID) { true }
        let head = try XCTUnwrap(node.head)
        _ = try await mac.sync().synchronize()
        // The Node is restored from a backup taken before the removal.
        node.rollBack(1)
        let lagging = try XCTUnwrap(node.head)

        // The Mac didn't sign the missing removal: it reports and waits.
        let macOutcome = try await mac.sync().synchronize()
        XCTAssertEqual(macOutcome, .rollbackDetected(nodeHead: NodeTrustCheckpointV1(lagging), resent: 0, waitingForOtherDevices: true))
        let macHead = try await mac.trust().currentState()
        XCTAssertEqual(macHead, head)
        // The owner signed it and sends it again.
        let outcome = try await owner.sync().synchronize()
        XCTAssertEqual(outcome, .rollbackDetected(nodeHead: NodeTrustCheckpointV1(head), resent: 1, waitingForOtherDevices: false))
        XCTAssertEqual(node.head, head)
        let after = try await mac.sync().synchronize()
        XCTAssertEqual(after, .current(head: NodeTrustCheckpointV1(head)))
    }

    func testSyncReportsAForkAndKeepsTheDevicesHead() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let earlier = try NodeAccountTestDevice(cloning: owner)
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await join(mac, approvedBy: owner, label: "Mac")
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await join(phone, approvedBy: owner, label: "Phone")
        let ownerHead = try await owner.trust().currentState()

        // Another history from revision 2, shorter than the owner's: a copy
        // of the owner from before the joins admits a different device.
        node.rollBack(2)
        let other = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await join(other, approvedBy: earlier, label: "Other")
        let outcome = try await owner.sync().synchronize()
        guard case .forkDetected = outcome else { return XCTFail("\(outcome)") }
        let after = try await owner.trust().currentState()
        XCTAssertEqual(after, ownerHead)
    }

    func testCoordinatorRefusesARolledBackOrEquivocatingEntry() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let earlier = try NodeAccountTestDevice(cloning: owner)
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await join(mac, approvedBy: owner, label: "Mac")
        let trust = try owner.trust()
        let chain = node.chain
        let held = try await trust.currentState()
        // An older entry this device holds is skipped; the head stays.
        _ = try await trust.acceptHistory([chain[0]])
        let after = try await trust.currentState()
        XCTAssertEqual(after, held)
        // The same revision with other bytes: another join, built on the same parent.
        node.rollBack(1)
        let other = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await join(other, approvedBy: earlier, label: "Other")
        let fork = try XCTUnwrap(node.chain.last)
        await expectNodeAccountError(AccountProtocolError.equivocation) { try await trust.acceptHistory([fork]) }
    }

    /// A join or recovery verifies a whole chain from this device's checkpoint before it keeps any of it; meanwhile the
    /// other process (the Mac service's trust sync) may install what the Node serves it. The Node here serves two
    /// branches from revision 1: the chain a join paged is kept only when it continues what the other process installed.
    func testAWholeChainInstallKeepsOnlyAChainThatContinuesWhatTheOtherProcessInstalled() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let earlier = try NodeAccountTestDevice(cloning: owner)
        let forked = try NodeAccountTestDevice(cloning: owner)
        let continued = try NodeAccountTestDevice(cloning: owner)
        // Branch A: two joins the owner approves. Branch B, from revision 1: two other joins a copy of the owner approves.
        _ = try await join(try NodeAccountTestDevice(node: node, platform: .macos), approvedBy: owner, label: "Mac")
        _ = try await join(try NodeAccountTestDevice(node: node, platform: .ios), approvedBy: owner, label: "Phone")
        let branchA = node.chain
        node.rollBack(2)
        _ = try await join(try NodeAccountTestDevice(node: node, platform: .ios), approvedBy: earlier, label: "Other")
        _ = try await join(try NodeAccountTestDevice(node: node, platform: .macos), approvedBy: earlier, label: "Another")
        let branchB = node.chain
        XCTAssertEqual(branchA.count, 3)
        XCTAssertEqual(branchB.count, 3)
        XCTAssertNotEqual(branchA[1].commitDigest, branchB[1].commitDigest)

        // Paged branch B from revision 1 while the other process installed branch A's revision 2: an equivocation, and
        // the store keeps what the other process installed.
        let joining = try forked.trust()
        let (fromOne, start) = try await joining.chainFromHead()
        var chain = fromOne
        for entry in branchB.dropFirst() { _ = try AccountTrustCoordinator.append(entry, to: &chain) }
        _ = try await forked.trust().acceptHistory([branchA[1]])
        await expectNodeAccountError(AccountProtocolError.equivocation) { try await joining.installVerified(chain, from: start, tail: Array(branchB.dropFirst())) }
        let kept = try await forked.trust().currentState()
        XCTAssertEqual(kept, branchA[1].state)

        // Paged branch A while the other process installed its revision 2: the rest continues it and is kept.
        let rejoining = try continued.trust()
        let (again, from) = try await rejoining.chainFromHead()
        var chainA = again
        for entry in branchA.dropFirst() { _ = try AccountTrustCoordinator.append(entry, to: &chainA) }
        _ = try await continued.trust().acceptHistory([branchA[1]])
        try await rejoining.installVerified(chainA, from: from, tail: Array(branchA.dropFirst()))
        let head = try await continued.trust().currentState()
        XCTAssertEqual(head, branchA[2].state)
        let history = try await continued.trust().recentHistory()
        XCTAssertEqual(history.map(\.commitDigest), branchA.map(\.commitDigest))
        // The other process is already at that head: nothing to install, and no error.
        try await rejoining.installVerified(chainA, from: from, tail: Array(branchA.dropFirst()))
        // Branch B's head over a store already at revision 3 of branch A: an equivocation.
        await expectNodeAccountError(AccountProtocolError.equivocation) { try await rejoining.installVerified(chain, from: from, tail: Array(branchB.dropFirst())) }
    }

    func testAPageNotSignedByTheNodeIsRefused() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        let membership = try await owner.genesis()
        let client = NodeTrustClient(sender: try owner.transport(), accountID: membership.accountID, nodeID: membership.nodeID)
        let otherKey = P256.Signing.PrivateKey().publicKey.x963Representation
        await expectNodeAccountError(NodeTrustClientError.untrustedResponse) { _ = try await client.chainPage(after: nil, pin: .key(otherKey)) }
        _ = try await client.chainPage(after: nil, pin: .key(node.signingPublicKey))
    }

    // MARK: Checkpoint and kept entries

    func testTheHeadAndCheckpointFollowManyChanges() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        for index in 0 ..< 4 {
            let device = try NodeAccountTestDevice(node: node, platform: .macos)
            let joined = try await join(device, approvedBy: owner, label: "Mac \(index)")
            try await removal(owner).remove(joined.deviceID) { true }
        }
        let trust = try owner.trust()
        let history = try await trust.recentHistory()
        XCTAssertEqual(history.count, node.chain.count)
        XCTAssertEqual(history.count, 1 + 4 * 2)
        let storedCheckpoint = try await trust.checkpoint()
        let storedHead = try await trust.currentState()
        let checkpoint = try XCTUnwrap(storedCheckpoint)
        let head = try XCTUnwrap(storedHead)
        XCTAssertEqual(checkpoint.revision.value, 9)
        XCTAssertEqual(checkpoint.commitDigest, head.commitDigest)
        // The head is trusted from the device's own checkpoint.
        XCTAssertNoThrow(try AccountTrustChainV2(checkpoint: checkpoint, head: head))
        // The window is bounded: only the latest entries stay.
        XCTAssertEqual(AccountTrustStore.window(Array(repeating: history, count: 10).flatMap { $0 }).count, history.count)
    }

    // MARK: Removal

    func testRemovalFlowWithoutCentral() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let joined = try await join(mac, approvedBy: owner, label: "Mac")

        // Refused without local authentication, for this device, and for the Node.
        await expectNodeAccountError(NodeAccountDeviceRemoval.Failure.notAuthenticated) { try await self.removal(owner).remove(joined.deviceID) { false } }
        await expectNodeAccountError(NodeAccountDeviceRemoval.Failure.cannotRemoveThisDevice) { try await self.removal(owner).remove(owner.membership().deviceID) { true } }
        await expectNodeAccountError(NodeAccountDeviceRemoval.Failure.cannotRemoveNode) { try await self.removal(owner).remove(node.nodeID) { true } }

        let head = try await removal(owner).remove(joined.deviceID) { true }
        XCTAssertEqual(head, node.head)
        XCTAssertNil(head.member(joined.deviceID))
        XCTAssertTrue(node.requests.allSatisfy { !$0.path.contains("central") })

        // The removed device learns it from the Node, verifies it, and its session ends.
        let monitor = NodeAccountTrustMonitor(membership: joined, trust: try mac.trust(), nodeAccounts: mac.nodeAccounts, endpointStore: mac.endpointStore)
        monitor.attach(try mac.transport(observer: monitor.responseObserver))
        let outcome = try await monitor.synchronize()
        XCTAssertEqual(outcome, .removed(head: NodeTrustCheckpointV1(head)))
        XCTAssertTrue(monitor.hasEnded)
        XCTAssertTrue(try mac.membership().removed)
        XCTAssertThrowsError(try mac.endpointStore.loadReference(accountID: joined.accountID, nodeID: joined.nodeID, trustEpoch: joined.trustEpoch))
    }

    /// P6-h2 review: with the lane in Go, the core's `NodeTrustSignal` carries what the session's response observer
    /// read. A status head equal to this device's syncs nothing; a removal the lane saw ends the session at once,
    /// not at the next 15-minute check.
    func testTheLanesAnswersSyncTheChainAsTheSessionsObserverDid() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let joined = try await join(mac, approvedBy: owner, label: "Mac")
        let monitor = NodeAccountTrustMonitor(membership: joined, trust: try mac.trust(), nodeAccounts: mac.nodeAccounts, endpointStore: mac.endpointStore)
        monitor.attach(try mac.transport())

        let commit = try await mac.trust().currentState()
        let local = NodeTrustCheckpointV1(try XCTUnwrap(commit))
        monitor.observeLaneAnswer(statusHead: try NodeSyncTrustHead(
            commitDigest: AccountWireCodec.encodeBase64URL(local.commitDigest), epoch: local.epoch.wireValue,
            revision: local.revision.wireValue))
        try await Task.sleep(for: .milliseconds(300))
        XCTAssertNil(monitor.outcome, "the Node's head is this device's: no sync")

        _ = try await removal(owner).remove(joined.deviceID) { true }
        monitor.observeLaneAnswer(statusHead: nil)
        let deadline = ContinuousClock.now + .seconds(10)
        while !monitor.hasEnded, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(20)) }
        XCTAssertTrue(monitor.hasEnded, "the lane's removal answer ended the session")
        XCTAssertTrue(try mac.membership().removed)
    }

    func testRemovalAnswerEndsTheSessionOnlyWithAValidChain() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let joined = try await join(mac, approvedBy: owner, label: "Mac")
        _ = try await removal(owner).remove(joined.deviceID) { true }

        // A device-removed answer whose page another key signed.
        node.removalPageKey = P256.Signing.PrivateKey()
        var monitor = NodeAccountTrustMonitor(membership: joined, trust: try mac.trust(), nodeAccounts: mac.nodeAccounts, endpointStore: mac.endpointStore)
        monitor.attach(try mac.transport(observer: monitor.responseObserver))
        await expectNodeAccountError { _ = try await monitor.synchronize() }
        XCTAssertFalse(monitor.hasEnded)
        XCTAssertFalse(try mac.membership().removed)
        XCTAssertNoThrow(try mac.endpointStore.loadReference(accountID: joined.accountID, nodeID: joined.nodeID, trustEpoch: joined.trustEpoch))

        // A Node-signed device-removed page that says nothing changed: the
        // verified chain still holds the device.
        node.removalPageKey = nil
        node.removalPageEntriesOverride = []
        let macHead = try await mac.trust().currentState()
        node.removalPageHeadOverride = NodeTrustCheckpointV1(try XCTUnwrap(macHead))
        monitor = NodeAccountTrustMonitor(membership: joined, trust: try mac.trust(), nodeAccounts: mac.nodeAccounts, endpointStore: mac.endpointStore)
        monitor.attach(try mac.transport(observer: monitor.responseObserver))
        await expectNodeAccountError { _ = try await monitor.synchronize() }
        XCTAssertFalse(monitor.hasEnded)
        XCTAssertFalse(try mac.membership().removed)

        // The real chain ends it.
        node.removalPageEntriesOverride = nil
        node.removalPageHeadOverride = nil
        let outcome = try await monitor.synchronize()
        guard case .removed = outcome else { return XCTFail("\(outcome)") }
        XCTAssertTrue(try mac.membership().removed)
    }

    // MARK: Setup tool notices

    func testOperatorAdmissionIsVerifiedAndNoticed() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        let entry = try node.operatorAdmission(label: "Spare iPhone")
        try node.appendOrdered(entry)
        let outcome = try await owner.sync().synchronize()
        guard case .advanced(_, let notices) = outcome, case .addedBySetupTool(_, "ios", "Spare iPhone", 2)? = notices.first else { return XCTFail("\(outcome)") }
        XCTAssertEqual(try owner.nodeAccounts.activeNotices(), notices)
        try owner.nodeAccounts.acknowledgeActiveNotices(notices)
        XCTAssertTrue(try owner.nodeAccounts.activeNotices().isEmpty)
    }

    func testNodeSignedAdmissionWithoutOperatorEvidenceIsRefused() async throws {
        let node = FakeAccountNode()
        let owner = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await owner.genesis()
        // The Node signs a join that claims a member approved it.
        let entry = try node.operatorAdmission(label: "Spare iPhone", claimDeviceApproval: true)
        try node.appendOrdered(entry)
        await expectNodeAccountError(NodeAccountTrustSync.Failure.untrustedChain) { _ = try await owner.sync().synchronize() }
    }

    // MARK: Helpers

    private func join(_ device: NodeAccountTestDevice, approvedBy owner: NodeAccountTestDevice, label: String) async throws -> NodeAccountMembership {
        let approver = try owner.approver()
        let code = try await approver.createCode()
        XCTAssertEqual(try NodeJoinCode.parse(code.url), code)
        try await device.joiner().request(code: code, label: label)
        guard case .waiting = try await device.joiner().poll() else { throw MissingValue() }
        let request = try await approver.waitForRequest()
        XCTAssertEqual(request?.label, label)
        _ = try await approver.approve(authenticationConfirmed: true)
        guard case .joined(let membership) = try await device.joiner().poll() else { throw MissingValue() }
        return membership
    }

    private func removal(_ device: NodeAccountTestDevice) throws -> NodeAccountDeviceRemoval {
        NodeAccountDeviceRemoval(trust: try device.trust(), authority: NodeTrustAuthorityRemote(sync: try device.sync()), deviceID: try device.membership().deviceID)
    }
}

/// Lets the Node apply a request, then loses its answer.
private struct AnswerDroppingTransport: NodeHTTPTransport {
    let node: FakeAccountNode
    let dropPath: String
    func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        let response = try await node.send(request, maximumResponseBytes: maximumResponseBytes)
        if request.url?.path == dropPath { throw URLError(.networkConnectionLost) }
        return response
    }
}

extension FakeAccountNode {
    /// An admission the Node signs itself, as the setup tool's admit-device does (`LocalAuthority.OperatorAdmit`), on
    /// its own offer: on a personal chain a device of its person, on a team chain a new person as member. With `claimDeviceApproval` its evidence names an offer a member created,
    /// which the evidence rules refuse.
    func operatorAdmission(label: String, claimDeviceApproval: Bool = false, identity: AccountDeviceIdentity? = nil, platform: String = "ios") throws -> NodeTrustHistoryEntryV2 {
        let previous = try XCTUnwrapThrowing(head)
        let accountID = try XCTUnwrapThrowing(self.accountID)
        let device = try identity ?? AccountDeviceIdentity.generate()
        let deviceID = try AccountDeviceID("2b2b2b2b-0000-4000-8000-000000000002")
        let secret = Data(repeating: 0x44, count: 32)
        let macKey = NodeAccountCrypto.macKey(secret: secret)
        let created = NodeAccountTime.truncated(now)
        let firstDevice = try XCTUnwrapThrowing(previous.members.first { $0.kind == AccountTrustV2.kindDevice })
        let creator = claimDeviceApproval ? firstDevice.deviceID : nodeID
        let unsignedOffer = try NodeJoinOfferV1(offerID: NodeJoinOfferID("3c3c3c3c-0000-4000-8000-000000000003"), accountID: accountID, nodeID: nodeID, creatorDeviceID: creator, macKeyDigest: NodeAccountTranscript.macKeyDigest(macKey), createdAt: created, expiresAt: created.addingTimeInterval(600), signature: Data(repeating: 1, count: 64))
        let offer = try unsignedOffer.signed(sign(NodeAccountTranscript.joinOffer(unsignedOffer)))
        let unsignedRequest = try NodeJoinRequestV2(offerID: offer.offerID, accountID: accountID, nodeID: nodeID, deviceID: deviceID, platform: platform, publicBundle: device.publicBundle, label: label, issuedAt: created, signature: Data(repeating: 1, count: 64))
        let request = try unsignedRequest.signed(device.signature(for: NodeAccountTranscript.joinRequest(unsignedRequest)))
        let pending = try NodeJoinPendingV2(offerID: offer.offerID, accountID: accountID, deviceID: deviceID, requestDigest: NodeAccountTranscript.joinRequestDigest(request), receivedAt: created, expiresAt: created.addingTimeInterval(300))
        let evidence = NodeTrustEvidenceV2.join(try NodeJoinEvidenceV2(offer: offer, request: request, pending: pending))
        let record = try AccountTrustBuilderV2.record(
            accountID: accountID, epoch: previous.epoch, revision: try AccountTrustBuilderV2.nextRevision(previous.revision), deviceID: deviceID,
            // On a personal chain the setup tool admits a device of its one person, with that person's role.
            personID: previous.policy.audience == .personal ? firstDevice.personID : AccountPersonID("4d4d4d4d-0000-4000-8000-000000000004"),
            kind: AccountTrustV2.kindDevice, platform: platform, role: previous.policy.audience == .personal ? firstDevice.role : AccountTrustV2.roleMember,
            bundle: device.publicBundle, signerDeviceID: nodeID, sign: { self.sign($0) }
        )
        let state = try AccountTrustBuilderV2.successor(of: previous, kind: AccountTrustV2.admission, members: previous.members + [record], targets: [deviceID], priorOf: [], evidenceDigest: evidence.digest, signerDeviceID: nodeID, sign: { self.sign($0) })
        return try NodeTrustHistoryEntryV2(state: state, evidence: evidence)
    }

    /// The Node removing a device on its own say: what the setup tool does, or a compromised Node forges.
    func operatorRemoval(of target: AccountDeviceID) throws -> NodeTrustHistoryEntryV2 {
        try forgeNodeRemoval(previous: try XCTUnwrapThrowing(head), target: target, nodeID: nodeID, issuedAt: now, signingKey: signingKey)
    }
}

/// A removal signed by the Node with its operator evidence.
func forgeNodeRemoval(previous: AccountTrustStateV2, target: AccountDeviceID, nodeID: AccountDeviceID, issuedAt: Date, signingKey: P256.Signing.PrivateKey) throws -> NodeTrustHistoryEntryV2 {
    let sign = { (transcript: Data) throws -> Data in AccountDeviceIdentity.normalizedLowS(try signingKey.signature(for: transcript).rawRepresentation) }
    let evidence = NodeTrustEvidenceV2.operatorRemoval(try NodeOperatorRemovalEvidenceV2(accountID: previous.accountID, nodeID: nodeID, targetDeviceID: target, issuedAt: issuedAt))
    let state = try AccountTrustBuilderV2.successor(of: previous, kind: AccountTrustV2.revocation, members: previous.members.filter { $0.deviceID != target }, targets: [target], priorOf: [target], evidenceDigest: evidence.digest, signerDeviceID: nodeID, sign: sign)
    return try NodeTrustHistoryEntryV2(state: state, evidence: evidence)
}

func expectNodeAccountError(_ expression: () async throws -> Void, file: StaticString = #filePath, line: UInt = #line) async {
    do {
        try await expression()
        XCTFail("expected an error", file: file, line: line)
    } catch {}
}

func expectNodeAccountError<E: Error & Equatable>(_ expected: E, _ expression: () async throws -> Void, file: StaticString = #filePath, line: UInt = #line) async {
    do {
        try await expression()
        XCTFail("expected \(expected)", file: file, line: line)
    } catch let error as E {
        XCTAssertEqual(error, expected, file: file, line: line)
    } catch {
        XCTFail("expected \(expected), got \(error)", file: file, line: line)
    }
}
