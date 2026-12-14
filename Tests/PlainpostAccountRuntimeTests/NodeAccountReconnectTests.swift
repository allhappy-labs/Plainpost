import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport
import PlainpostServiceIPC

/// Reconnect This iPhone / This Mac: a device whose membership was lost rebuilds it from its own verified
/// chain, with nothing written on the Node and nothing new trusted (both apps; the trust actions run on the
/// iPhone in process and in the Mac's service). Also the two other ways back that used to refuse it: a recovery
/// key on a device the Node still lists, and a setup tool's code.
final class NodeAccountReconnectTests: XCTestCase {
    private let membershipKey = AccountSecretKey(service: "com.marynavdovenko.Plainpost.NodeAccount", account: "memberships.v2")

    private let lastMembershipKey = AccountSecretKey(service: "com.marynavdovenko.Plainpost.NodeAccount", account: "last-membership.v2")

    private final class Events: @unchecked Sendable {
        private let lock = NSLock()
        private var changed = 0
        private var ended = 0
        func sessionChanged() { lock.withLock { changed += 1 } }
        func sessionEnded() { lock.withLock { ended += 1 } }
        var changedCount: Int { lock.withLock { changed } }
        var endedCount: Int { lock.withLock { ended } }
    }

    private func actions(
        _ device: NodeAccountTestDevice, events: Events = Events(), tls: NodeTLSClient? = nil,
        evidence: NodeAccountReconnect.Evidence = NodeAccountReconnect.Evidence()
    ) -> NodeAccountTrustActions {
        var environment = NodeAccountTrustActions.Environment(
            credentials: device.credentials, nodeAccounts: device.nodeAccounts, endpointStore: device.endpointStore,
            profileStore: device.profileStore, platform: device.platform, createsIdentity: true,
            transportClient: tls ?? device.tls, trustSender: { try device.transport() },
            sessionChanged: { events.sessionChanged() }, sessionEnded: { events.sessionEnded() },
            now: { [node = device.node] in node.now }, requestWaitMilliseconds: 0, requestWaitRounds: 1)
        environment.reconnectEvidence = { evidence }
        return NodeAccountTrustActions(environment: environment)
    }

    private func setUp(_ device: NodeAccountTestDevice, on node: FakeAccountNode? = nil) async throws -> NodeAccountTrustActions {
        let node = node ?? device.node
        // Every fake Node starts with the same Server Setup capability, and a retired one is refused: a fresh one.
        if node !== device.node { node.newSetupFile() }
        let runner = actions(device, tls: NodeTLSClient(transport: node))
        let profile = try node.profile()
        try device.profileStore.importProfile(profile)
        let reply = try await runner.performNodeTrustCommand(.setUp(capabilityID: profile.capabilityID, label: "Olha's iPhone", noOperatorAdmission: false))
        XCTAssertNil(reply.failure)
        return runner
    }

    /// Only GET requests went to the Node after `since`: nothing was written there.
    private func onlyReads(_ node: FakeAccountNode, since: Int, file: StaticString = #filePath, line: UInt = #line) {
        let writes = node.requests.dropFirst(since).filter { $0.method != "GET" }
        XCTAssertTrue(writes.isEmpty, "the Node got \(writes.map { "\($0.method) \($0.path)" })", file: file, line: line)
    }

    // MARK: Reconnect

    func testALostMembershipComesBackFromTheChainWithItsStoredSession() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        let before = try phone.membership()
        try phone.secrets.delete(membershipKey)
        try phone.nodeAccounts.recordMissingMembership(nodeBackedAccounts: 2)
        let commits = node.chain.count, sent = node.requests.count
        let events = Events()

        let reply = try await actions(phone, events: events).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "Olha's iPhone", accountID: nil))

        XCTAssertNil(reply.failure)
        XCTAssertEqual(reply.outcome, .reconnected)
        XCTAssertEqual(reply.state.membership, .member)
        XCTAssertFalse(reply.state.membershipMissing)
        XCTAssertEqual(try phone.membership(), before, "the same account, device, Node, key pin and epoch")
        XCTAssertNil(try phone.nodeAccounts.loadMissingMembership(), "nothing is missing any more")
        XCTAssertEqual(events.changedCount, 1, "the host picks up the session (and push registration resumes)")
        XCTAssertEqual(node.chain.count, commits, "no commit")
        onlyReads(node, since: sent)
    }

    func testAfterStopUsingItAsksForTheAddressAndStartsAFreshSession() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        let before = try phone.membership()
        _ = try await runner.performNodeTrustCommand(.stopUsing)
        XCTAssertThrowsError(try phone.endpointStore.loadReference(accountID: before.accountID, nodeID: before.nodeID, trustEpoch: before.trustEpoch), "the session went too")
        let sent = node.requests.count

        let asked = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "Olha's iPhone", accountID: nil))
        XCTAssertEqual(asked.failure, .reconnectNeedsAddress)
        XCTAssertNil(try phone.nodeAccounts.loadActiveMembership())
        let wrong = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: "not a server", label: "Olha's iPhone", accountID: nil))
        XCTAssertEqual(wrong.failure, .reconnectWrongAddress)

        let reply = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "Olha's iPhone", accountID: nil))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(try phone.membership().deviceID, before.deviceID)
        XCTAssertNoThrow(try phone.endpointStore.loadReference(accountID: before.accountID, nodeID: before.nodeID, trustEpoch: before.trustEpoch))
        XCTAssertFalse(try phone.nodeAccounts.hasLeft(), "the new membership ends the leave: nothing of it is released later")
        onlyReads(node, since: sent)
        // The session works.
        let checked = try await actions(phone).performNodeTrustCommand(.checkNow)
        XCTAssertEqual(checked.state.sync, .current)
    }

    func testTheMacReconnectsTheSameWay() async throws {
        let node = FakeAccountNode()
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await setUp(mac)
        let before = try mac.membership()
        try mac.secrets.delete(membershipKey)
        let reply = try await actions(mac).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "Olha's Mac", accountID: nil))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(try mac.membership().deviceID, before.deviceID)
        XCTAssertEqual(try mac.membership().platform, .macos)
    }

    func testNoChainHereIsSaidPlainly() async throws {
        let node = FakeAccountNode()
        let fresh = try NodeAccountTestDevice(node: node, platform: .ios)
        let none = try await actions(fresh).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertEqual(none.failure, .reconnectNoChain, "no identity, no chain")
        _ = try fresh.credentials.loadOrCreateDeviceIdentity()
        let still = try await actions(fresh).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertEqual(still.failure, .reconnectNoChain)
        XCTAssertTrue(node.requests.isEmpty, "nothing went to the Node")
    }

    /// Attack: a copy of another device's Keychain (its chain admits the other device's keys, not this one's)
    /// never reconnects as that device.
    func testAChainThatAdmitsAnotherKeyNeverReconnects() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        let thief = try NodeAccountTestDevice(cloning: phone)
        try thief.secrets.delete(membershipKey)
        try thief.secrets.delete(AccountSecretKey(service: "test.node-account", account: "identity.signing.v1"))
        try thief.secrets.delete(AccountSecretKey(service: "test.node-account", account: "identity.agreement.v1"))
        _ = try thief.credentials.loadOrCreateDeviceIdentity()
        let sent = node.requests.count

        let reply = try await actions(thief).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertEqual(reply.failure, .reconnectNoChain)
        XCTAssertNil(try thief.nodeAccounts.loadActiveMembership())
        XCTAssertEqual(node.requests.count, sent, "nothing went to the Node")
    }

    /// Attack: a chain whose stored items were tampered with doesn't load, so nothing reconnects from it.
    func testATamperedChainNeverReconnects() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        let accountID = try phone.membership().accountID
        try phone.secrets.delete(membershipKey)
        try phone.secrets.replace(Data("{\"forged\":true}".utf8), key: AccountSecretKey(service: "test.node-account.trust", account: "trust-head.v4.\(accountID.rawValue)"), attributes: .deviceOnly)
        let reply = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertEqual(reply.failure, .reconnectNoChain)
        XCTAssertNil(try phone.nodeAccounts.loadActiveMembership())
        XCTAssertFalse(NodeAccountReconnect.hasSavedChain(credentials: phone.credentials, platform: .ios), "the setup page offers nothing")
    }

    /// The setup page's question (the owner's iPhone, 2026-11-18: no membership and no Node-backed accounts left, so
    /// the plain setup page showed): does this device still hold a verified chain that lists its own keys and a Sync
    /// Node? Answered from the Keychain alone, with nothing sent; a fresh device, another device's keys or another
    /// platform answer no.
    func testTheSetupPageFindsASavedChainHereWithoutAskingTheNode() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        XCTAssertFalse(NodeAccountReconnect.hasSavedChain(credentials: phone.credentials, platform: .ios), "no identity, no chain")
        _ = try await setUp(phone)
        try phone.secrets.delete(membershipKey)
        try phone.secrets.delete(lastMembershipKey)
        let sent = node.requests.count

        XCTAssertTrue(NodeAccountReconnect.hasSavedChain(credentials: phone.credentials, platform: .ios))
        XCTAssertFalse(NodeAccountReconnect.hasSavedChain(credentials: phone.credentials, platform: .macos), "this chain lists the iPhone")
        XCTAssertEqual(node.requests.count, sent, "nothing went to the Node")

        let fresh = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try fresh.credentials.loadOrCreateDeviceIdentity()
        XCTAssertFalse(NodeAccountReconnect.hasSavedChain(credentials: fresh.credentials, platform: .ios))

        let thief = try NodeAccountTestDevice(cloning: phone)
        try thief.secrets.delete(AccountSecretKey(service: "test.node-account", account: "identity.signing.v1"))
        try thief.secrets.delete(AccountSecretKey(service: "test.node-account", account: "identity.agreement.v1"))
        _ = try thief.credentials.loadOrCreateDeviceIdentity()
        XCTAssertFalse(NodeAccountReconnect.hasSavedChain(credentials: thief.credentials, platform: .ios), "the chain lists another device's keys")

        // What it offers works: Reconnect from here, with no kept accounts to say which Node.
        let reply = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "Olha's iPhone", accountID: nil))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(reply.state.membership, .member)
    }

    /// The setup page offers Reconnect after a loss, never right after the person chose Stop Using (its chain is kept,
    /// so Reconnect itself still works). Only this build's Stop Using records that choice: the owner's iPhone lost its
    /// membership to an older build that wrote nothing of the kind (it only removed the membership), so it reads as a
    /// loss and is offered Reconnect. A Stop Using on a device with no membership and no kept accounts records nothing.
    func testTheSetupPageOffersNoReconnectAfterTheStopUsingThePersonChose() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        func offered() -> Bool { NodeAccountReconnect.offeredOnSetUpPage(credentials: phone.credentials, nodeAccounts: phone.nodeAccounts, platform: .ios) }
        XCTAssertTrue(offered(), "the chain lists this device (the page shows only without a membership)")

        // Lost, as an older build lost it: offered.
        try phone.secrets.delete(membershipKey)
        XCTAssertTrue(offered())
        _ = try await runner.performNodeTrustCommand(.stopUsing)
        XCTAssertTrue(offered(), "Stop Using with nothing here to stop records no choice")
        XCTAssertFalse(try phone.nodeAccounts.stoppedByChoice())
        let back = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertNil(back.failure)

        // The person chooses Stop Using: no offer, even once the release is done and the leave cleared.
        _ = try await runner.performNodeTrustCommand(.stopUsing)
        try phone.nodeAccounts.clearLeaveAndMissing()
        XCTAssertTrue(NodeAccountReconnect.hasSavedChain(credentials: phone.credentials, platform: .ios), "the chain is kept")
        XCTAssertFalse(offered())
        // Reconnect still works where it's asked for, and a live membership ends the choice.
        let reconnected = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertNil(reconnected.failure)
        XCTAssertFalse(try phone.nodeAccounts.stoppedByChoice())

        // Stop Using on the missing-membership page is the person's choice too.
        try phone.secrets.delete(membershipKey)
        try phone.nodeAccounts.recordMissingMembership(nodeBackedAccounts: 2)
        _ = try await runner.performNodeTrustCommand(.stopUsing)
        XCTAssertTrue(try phone.nodeAccounts.stoppedByChoice())
        XCTAssertFalse(offered())
    }

    /// Attack: the address leads to an impostor that knows the chain (it accepts this device's signed requests) but
    /// signs with its own key: its pages fail the check against the Node key the chain names, the started session
    /// goes, and no membership is saved.
    func testAnImpostorThatKnowsTheChainNeverReconnects() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        let before = try phone.membership()
        _ = try await runner.performNodeTrustCommand(.stopUsing)
        let impostor = FakeAccountNode(nodeID: node.nodeID)
        impostor.impersonate(node)

        let reply = try await actions(phone, tls: NodeTLSClient(transport: impostor)).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertEqual(reply.failure, .untrusted)
        XCTAssertFalse(impostor.requests.isEmpty, "it was asked, and answered")
        XCTAssertNil(try phone.nodeAccounts.loadActiveMembership())
        XCTAssertThrowsError(try phone.endpointStore.loadReference(accountID: before.accountID, nodeID: before.nodeID, trustEpoch: before.trustEpoch), "the started session went")
    }

    /// A server at a just-typed address that refuses this device's signature (401) didn't recognise it: the
    /// address may be wrong. Never read as a removal (that would point to Stop Using).
    func testAServerAtATypedAddressThatDoesntKnowTheDeviceSaysCheckTheAddress() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        _ = try await runner.performNodeTrustCommand(.stopUsing)
        let stranger = FakeAccountNode(nodeID: node.nodeID)
        _ = try await NodeAccountTestDevice(node: stranger, platform: .macos).genesis()

        let reply = try await actions(phone, tls: NodeTLSClient(transport: stranger)).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertEqual(reply.failure, .reconnectNotRecognizedAtAddress)
        XCTAssertNil(try phone.nodeAccounts.loadActiveMembership())
    }

    func testAnUnreachableNodeSavesNothing() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        try phone.secrets.delete(membershipKey)
        node.unreachable = true
        let reply = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertEqual(reply.failure, .unreachable)
        XCTAssertNil(try phone.nodeAccounts.loadActiveMembership())
        node.unreachable = false
        let again = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertNil(again.failure, "the stored session was kept for the next try")
    }

    /// The Node's chain removed this device meanwhile: the verified sync says so, and it's recorded as a check
    /// records it (the membership reads removed, the session goes, the hosts release the Node's accounts).
    func testADeviceTheNodeRemovedIsToldSoAndItIsRecorded() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let owner = try await setUp(phone)
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let macDeviceID = try await phone.admit(mac, label: "Mac")
        try mac.secrets.delete(membershipKey)
        let removed = try await owner.performNodeTrustCommand(.removeDevice(deviceID: macDeviceID.rawValue, authenticated: true))
        XCTAssertEqual(removed.outcome, .removed(deviceID: macDeviceID.rawValue))

        let events = Events()
        let found = try await NodeAccountReconnect(credentials: mac.credentials, nodeAccounts: mac.nodeAccounts, endpointStore: mac.endpointStore, platform: .macos).candidates(label: "Mac")
        let lost = try XCTUnwrap(found.first)
        let reply = try await actions(mac, events: events).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "Mac", accountID: nil))
        XCTAssertEqual(reply.failure, .reconnectRemoved)
        XCTAssertEqual(try mac.nodeAccounts.loadActiveMembership()?.removed, true, "recorded as removed")
        XCTAssertEqual(reply.state.membership, .removed)
        XCTAssertEqual(events.endedCount, 1, "the hosts release the Node's accounts")
        XCTAssertThrowsError(try mac.endpointStore.loadReference(accountID: lost.accountID, nodeID: lost.nodeID, trustEpoch: lost.trustEpoch), "the session went")
    }

    func testALiveMembershipIsLeftAlone() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        let reply = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertEqual(reply.failure, .alreadyMember)
    }

    // MARK: Which chain

    private func otherNodeID(_ suffix: String) throws -> AccountDeviceID { try AccountDeviceID("0f0f0f0f-0000-4000-8000-0000000000\(suffix)") }

    /// A device that was in Node A, stopped using it, and set up Node B: both chains stay in its Keychain.
    private func twoChains() async throws -> (phone: NodeAccountTestDevice, a: FakeAccountNode, b: FakeAccountNode, inA: NodeAccountMembership, inB: NodeAccountMembership) {
        let a = FakeAccountNode(nodeID: try otherNodeID("a1")), b = FakeAccountNode(nodeID: try otherNodeID("b2"))
        let phone = try NodeAccountTestDevice(node: a, platform: .ios)
        let inA = try await setUp(phone, on: a)
        let membershipA = try phone.membership()
        _ = try await inA.performNodeTrustCommand(.stopUsing)
        _ = try await setUp(phone, on: b)
        let membershipB = try phone.membership()
        XCTAssertNotEqual(membershipA.accountID, membershipB.accountID)
        return (phone, a, b, membershipA, membershipB)
    }

    func testTheLastMembershipPicksItsChainAmongOlderOnes() async throws {
        let (phone, _, b, _, inB) = try await twoChains()
        try phone.secrets.delete(membershipKey)
        let reply = try await actions(phone, tls: NodeTLSClient(transport: b)).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(try phone.membership().accountID, inB.accountID, "the last membership's chain, never the older one")
    }

    /// The owner's case: no record of the last membership (an older build), several chains. The kept accounts'
    /// Node decides; a chain of another Node is refused (its client would release the kept accounts).
    func testTheKeptAccountsNodeDecidesAndAnotherNodesChainIsRefused() async throws {
        let (phone, a, b, inA, inB) = try await twoChains()
        try phone.secrets.delete(membershipKey)
        try phone.secrets.delete(lastMembershipKey)

        let elsewhere = try await actions(phone, tls: NodeTLSClient(transport: b), evidence: .init(keptNodeIDs: ["0f0f0f0f-0000-4000-8000-0000000000ff"]))
            .performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertEqual(elsewhere.failure, .reconnectOtherServer)
        let wrongPick = try await actions(phone, tls: NodeTLSClient(transport: b), evidence: .init(keptNodeIDs: [inB.nodeID.rawValue]))
            .performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: inA.accountID.rawValue))
        XCTAssertEqual(wrongPick.failure, .reconnectOtherServer, "a pick outside the kept accounts' Node is refused too")
        XCTAssertNil(try phone.nodeAccounts.loadActiveMembership())

        let reply = try await actions(phone, tls: NodeTLSClient(transport: a), evidence: .init(keptNodeIDs: [inA.nodeID.rawValue.uppercased()]))
            .performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(try phone.membership().accountID, inA.accountID)
    }

    /// No evidence, several chains, no stored session: the address is asked for, and the Node there picks (the
    /// other chain's attempt is refused by it and leaves nothing behind).
    func testWithSeveralChainsTheNodeAtTheAddressPicks() async throws {
        let (phone, _, b, inA, inB) = try await twoChains()
        try phone.secrets.delete(membershipKey)
        try phone.secrets.delete(lastMembershipKey)
        try NodeAccountSession.remove(membership: inB, store: phone.endpointStore)

        let asked = try await actions(phone, tls: NodeTLSClient(transport: b)).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertEqual(asked.failure, .reconnectNeedsAddress)
        let reply = try await actions(phone, tls: NodeTLSClient(transport: b)).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(try phone.membership().accountID, inB.accountID)
        XCTAssertThrowsError(try phone.endpointStore.loadReference(accountID: inA.accountID, nodeID: inA.nodeID, trustEpoch: inA.trustEpoch), "the other chain's attempt left nothing")
    }

    /// Three chains, each with a stored session, nothing else to go on: the person picks; then only that one.
    func testThreeChainsWithSessionsAreAPickAndTheNodeLastUsedIsPreferred() async throws {
        let (phone, a, b, inA, inB) = try await twoChains()
        let c = FakeAccountNode(nodeID: try otherNodeID("c3"))
        _ = try await actions(phone, tls: NodeTLSClient(transport: b)).performNodeTrustCommand(.stopUsing)
        _ = try await setUp(phone, on: c)
        let inC = try phone.membership()
        try phone.secrets.delete(membershipKey)
        try phone.secrets.delete(lastMembershipKey)
        let identity = try XCTUnwrap(try phone.credentials.loadExistingDeviceIdentity())
        for membership in [inA, inB] {
            try NodeAccountSession.save(membership: membership, endpoint: try NodeEndpointURL(FakeAccountNode.origin), identity: identity, store: phone.endpointStore)
        }

        let picked = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertEqual(picked.failure, .reconnectChoose)
        guard case .reconnectChoices(let choices) = picked.outcome else { return XCTFail("choices") }
        XCTAssertEqual(Set(choices.map(\.accountID)), Set([inA, inB, inC].map(\.accountID.rawValue)))
        XCTAssertTrue(choices.allSatisfy { $0.host == "node.example.ts.net" })
        XCTAssertNil(try phone.nodeAccounts.loadActiveMembership(), "nothing guessed")

        // The Node the device last used is preferred over a pick.
        let recent = try await actions(phone, tls: NodeTLSClient(transport: b), evidence: .init(recentNodeIDs: [inB.nodeID.rawValue]))
            .performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertNil(recent.failure)
        XCTAssertEqual(try phone.membership().accountID, inB.accountID)
        _ = a
    }

    // MARK: A stored session, a rollback, a substituted chain

    /// A half-written session (its record without its endpoint) never wedges Reconnect: it is dropped, the address
    /// is asked for, and a fresh one works.
    func testAHalfWrittenSessionIsReplacedNotReused() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        let before = try phone.membership()
        try phone.secrets.delete(membershipKey)
        try phone.secrets.delete(AccountSecretKey(service: "test.node-account.session", account: "endpoint.v1.\(before.accountID.rawValue).\(before.nodeID.rawValue).\(before.trustEpoch.wireValue)"))

        let asked = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertEqual(asked.failure, .reconnectNeedsAddress, "the half session isn't counted as usable")
        XCTAssertThrowsError(try phone.endpointStore.loadReference(accountID: before.accountID, nodeID: before.nodeID, trustEpoch: before.trustEpoch), "and it went")
        let reply = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(try phone.membership().deviceID, before.deviceID)
    }

    /// A Node restored from an older backup: Reconnect says so as Check Now does, not "current".
    func testARolledBackNodeIsSaidAsCheckNowSaysIt() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        // A change this device signed, which the restored Node lost.
        let key = try RecoveryKey.generate()
        _ = try await phone.sync().submit(try await phone.trust().makeRecoveryMemberAdmission(recoveryDeviceID: key.deviceID, recovery: key.identity, authenticationConfirmed: true))
        try phone.secrets.delete(membershipKey)
        node.rollBack(1)
        let reply = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: nil, label: "iPhone", accountID: nil))
        XCTAssertNil(reply.failure)
        guard case .rollback? = reply.state.sync else { return XCTFail("rollback, got \(String(describing: reply.state.sync))") }
    }

    // MARK: The recovery key on a device the Node still lists

    func testARecoveryKeyOnADeviceTheNodeStillListsSaysReconnect() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        let membership = try phone.membership()
        let key = try RecoveryKey.generate()
        let identity = try XCTUnwrap(try phone.credentials.loadExistingDeviceIdentity())
        let trust = try phone.credentials.makeTrustCoordinator(accountID: membership.accountID, deviceID: membership.deviceID, platform: .ios, identity: identity)
        _ = try await phone.sync().submit(try await trust.makeRecoveryMemberAdmission(recoveryDeviceID: key.deviceID, recovery: key.identity, authenticationConfirmed: true))
        try phone.secrets.delete(membershipKey)
        let commits = node.chain.count

        let recovery = NodeAccountRecovery(credentials: phone.credentials, nodeAccounts: phone.nodeAccounts, endpointStore: phone.endpointStore, platform: .ios, transportClient: phone.tls, now: { [node] in node.now })
        do {
            _ = try await recovery.recover(key: key, origin: try NodeEndpointURL(FakeAccountNode.origin), label: "iPhone")
            XCTFail("a device the Node still lists reconnects instead")
        } catch NodeAccountRecovery.Failure.stillInChain(let accountID) {
            XCTAssertEqual(accountID, membership.accountID, "the account the Node there lists this device in")
        }
        XCTAssertEqual(node.chain.count, commits, "the key wasn't spent")

        let reply = try await actions(phone).performNodeTrustCommand(.reconnect(serverAddress: FakeAccountNode.origin, label: "iPhone", accountID: nil))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(try phone.membership().deviceID, membership.deviceID)
    }

    // MARK: A setup tool's code (F1)

    /// The setup tool's code joins this device back under its own ID: the Node takes it as the existing member,
    /// with no new commit. Its keys under a new ID would be refused.
    func testASetupToolCodeRejoinsUnderTheSameDeviceWithNoNewCommit() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        let before = try phone.membership()
        try phone.secrets.delete(membershipKey)
        let commits = node.chain.count

        let code = try node.operatorCode()
        try await phone.joiner().request(code: code, label: "Olha's iPhone")
        guard case .joined(let joined) = try await phone.joiner().poll() else { return XCTFail("joined") }
        XCTAssertEqual(joined.deviceID, before.deviceID)
        XCTAssertEqual(node.chain.count, commits, "no new commit")
        XCTAssertEqual(try phone.membership().deviceID, before.deviceID)
    }
}
