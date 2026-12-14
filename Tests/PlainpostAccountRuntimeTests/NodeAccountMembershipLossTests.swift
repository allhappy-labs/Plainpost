import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport
import PlainpostServiceIPC

/// The owner's iPhone stopped being a Sync Node member on its own (2026-11-12): its membership
/// went from the Keychain with nobody choosing Stop Using, both accounts were released to Direct
/// in the same second, and the Node kept listing the phone and pushing to it. These pin the two
/// halves: a session this device merely can't open is never "the Node forgot this device" (whose
/// remedies end the membership), and an absent membership alone releases nothing.
final class NodeAccountMembershipLossTests: XCTestCase {
    private final class Events: @unchecked Sendable {
        private let lock = NSLock()
        private var ended = 0
        func sessionEnded() { lock.withLock { ended += 1 } }
        var endedCount: Int { lock.withLock { ended } }
    }

    private func actions(
        _ device: NodeAccountTestDevice, events: Events = Events(),
        trustSender: (@Sendable () async throws -> any NodeSignedRequestCapturing)? = nil
    ) -> NodeAccountTrustActions {
        NodeAccountTrustActions(environment: .init(
            credentials: device.credentials, nodeAccounts: device.nodeAccounts, endpointStore: device.endpointStore,
            profileStore: device.profileStore, platform: device.platform, createsIdentity: true,
            transportClient: device.tls,
            trustSender: trustSender ?? { try device.transport() },
            sessionEnded: { events.sessionEnded() },
            now: { [node = device.node] in node.now },
            requestWaitMilliseconds: 0, requestWaitRounds: 1
        ))
    }

    private func setUp(_ device: NodeAccountTestDevice) async throws {
        let profile = try device.node.profile()
        try device.profileStore.importProfile(profile)
        let reply = try await actions(device).performNodeTrustCommand(.setUp(capabilityID: profile.capabilityID, label: "Olha's iPhone", noOperatorAdmission: false))
        XCTAssertNil(reply.failure)
    }

    private func runtime(_ device: NodeAccountTestDevice) -> NodeAccountBrokerRuntime {
        NodeAccountBrokerRuntime(credentials: device.credentials, endpointStore: device.endpointStore, platform: device.platform, nodeAccounts: device.nodeAccounts)
    }

    // MARK: A session this device can't open is not a Node that forgot it

    /// The iPhone's trust sender throws `noEnrolledNode` while its membership doesn't read, and the
    /// Mac service's while its Node client isn't running. The Node still knows the device: the page
    /// must not say it was forgotten, since that state offers only Set Up Again and Stop Using.
    func testASessionThisDeviceCantOpenIsNotANodeThatForgotIt() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        try await setUp(phone)
        let unopened = actions(phone, trustSender: { throw NodeSessionBrokerError.noEnrolledNode })

        let checked = try await unopened.performNodeTrustCommand(.checkNow)
        XCTAssertEqual(checked.state.membership, .member)
        XCTAssertNotEqual(checked.state.sync, .notKnown, "the Node never refused this device")
    }

    /// The reproduction: a member whose session can't be opened right now picks a Server Setup file
    /// (the page said its server no longer knew it, and offered Set Up Again). The setup used to end
    /// the membership as Stop Using does (the Keychain item gone, every account released) and then
    /// fail against the Node that still holds the account, leaving the first-time setup on the page.
    func testASetupFileNeverForgetsAMembershipTheNodeStillKnows() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        try await setUp(phone)
        let before = try phone.membership()
        let events = Events()
        let unopened = actions(phone, events: events, trustSender: { throw NodeSessionBrokerError.noEnrolledNode })
        node.newSetupFile()
        let profile = try node.profile()
        try phone.profileStore.importProfile(profile)

        let reply = try await unopened.performNodeTrustCommand(.setUp(capabilityID: profile.capabilityID, label: "Olha's iPhone", noOperatorAdmission: false))

        XCTAssertEqual(reply.failure, .alreadyMember)
        XCTAssertEqual(try phone.nodeAccounts.loadActiveMembership(), before, "the membership stays in the Keychain")
        XCTAssertEqual(reply.state.membership, .member, "not the first-time setup")
        XCTAssertEqual(events.endedCount, 0, "no session ended, so nothing was released")
        XCTAssertNoThrow(try phone.endpointStore.loadReference(accountID: before.accountID, nodeID: before.nodeID, trustEpoch: before.trustEpoch), "the session stays")
    }

    /// The Node itself refusing this device (erased and set up again) still lets a file replace it,
    /// and that replacement is a leave this device chose: its release goes ahead.
    func testANodeThatRefusedThisDeviceStillLetsASetupFileReplaceIt() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        try await setUp(phone)
        let events = Events()
        let runner = actions(phone, events: events)
        node.reset()
        let fresh = try node.profile()
        try phone.profileStore.importProfile(fresh)

        let replaced = try await runner.performNodeTrustCommand(.setUp(capabilityID: fresh.capabilityID, label: "Olha's iPhone", noOperatorAdmission: false))
        XCTAssertNil(replaced.failure)
        XCTAssertEqual(events.endedCount, 1)
        XCTAssertEqual(replaced.state.membership, .member)
        XCTAssertFalse(try phone.nodeAccounts.hasLeft(), "the new membership clears the leave: nothing of it is released later")
    }

    // MARK: An absent membership alone releases nothing

    func testAMembershipThatVanishesKeepsTheNodeBackedAccountsAndSaysSo() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        try await setUp(phone)
        let broker = runtime(phone)
        let member = await broker.formerNodeRelease(nodeBackedAccounts: 2)
        XCTAssertEqual(member, .keep, "a member of a Node its chain still names keeps its accounts")

        // The item goes, as on the owner's iPhone; nobody chose to leave.
        try phone.secrets.delete(AccountSecretKey(service: "com.marynavdovenko.Plainpost.NodeAccount", account: "memberships.v2"))
        XCTAssertEqual(broker.readActiveMembership(), .none)
        let missing = await broker.formerNodeRelease(nodeBackedAccounts: 2)
        XCTAssertEqual(missing, .membershipMissing, "the accounts are kept")
        XCTAssertEqual(try phone.nodeAccounts.loadMissingMembership()?.nodeBackedAccounts, 2)
        let again = await broker.formerNodeRelease(nodeBackedAccounts: 2)
        XCTAssertEqual(again, .membershipMissing, "still kept on every later pass")

        // The page says so instead of offering a first-time setup.
        let state = try await actions(phone).performNodeTrustCommand(.state).state
        XCTAssertEqual(state.membership, .none)
        XCTAssertTrue(state.membershipMissing)
        XCTAssertNotNil(state.membershipMissingSince, "the incident, for its one alert")

        // Stop Using is the person's choice: it records the leave, ends the session, and the release goes ahead.
        let events = Events()
        let stopped = try await actions(phone, events: events).performNodeTrustCommand(.stopUsing)
        XCTAssertNil(stopped.failure)
        XCTAssertEqual(events.endedCount, 1, "the hosts release now")
        XCTAssertFalse(stopped.state.membershipMissing)
        let released = await broker.formerNodeRelease(nodeBackedAccounts: 2)
        XCTAssertEqual(released, .release)
        broker.formerNodeReleased()
        XCTAssertFalse(try phone.nodeAccounts.hasLeft())
        let after = await broker.formerNodeRelease(nodeBackedAccounts: 0)
        XCTAssertEqual(after, .keep)
    }

    func testStopUsingAMemberReleasesItsAccountsEvenAfterACrash() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        try await setUp(phone)
        let events = Events()
        _ = try await actions(phone, events: events).performNodeTrustCommand(.stopUsing)
        XCTAssertEqual(events.endedCount, 1)
        XCTAssertNil(try phone.nodeAccounts.loadActiveMembership())

        // The host's release didn't run (a crash): the next pass, in a new process, still releases.
        let broker = runtime(try NodeAccountTestDevice(cloning: phone))
        let decision = await broker.formerNodeRelease(nodeBackedAccounts: 1)
        XCTAssertEqual(decision, .release)
    }

    func testRemovedErasedAndUnreadableMembershipsKeepTheirRules() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        try await setUp(phone)
        let membership = try phone.membership()
        let broker = runtime(phone)

        // Unreadable: nothing goes, nothing is recorded as missing.
        let key = AccountSecretKey(service: "com.marynavdovenko.Plainpost.NodeAccount", account: "memberships.v2")
        let saved = try XCTUnwrap(try phone.secrets.load(key))
        try phone.secrets.replace(Data("corrupt".utf8), key: key, attributes: .deviceOnly)
        XCTAssertEqual(broker.readActiveMembership(), .unreadable)
        let unreadable = await broker.formerNodeRelease(nodeBackedAccounts: 2)
        XCTAssertEqual(unreadable, .keep)
        XCTAssertNil(try phone.nodeAccounts.loadMissingMembership())
        try phone.secrets.replace(saved.value, key: key, attributes: .deviceOnly)

        // The verified chain removed this device: its accounts are released.
        try phone.nodeAccounts.markRemoved(accountID: membership.accountID, deviceID: membership.deviceID)
        let removed = await broker.formerNodeRelease(nodeBackedAccounts: 2)
        XCTAssertEqual(removed, .release)
    }

    /// Several memberships (TF-11, #76): an ended membership beside a live one releases its own Node's accounts
    /// (`ReleaseNodeAccounts{nodeID}`), only while that Node still has accounts here; every Node's go only once no
    /// membership here is live.
    func testAnEndedMembershipBesideALiveOneReleasesOnlyItsNode() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        try await setUp(phone)
        let live = try phone.membership()
        let ended = try NodeAccountMembership(
            accountID: PlainpostAccountID("6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"), deviceID: AccountDeviceID("7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"),
            platform: .ios, nodeID: AccountDeviceID("8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"), nodeSigningKeyDigest: Data(repeating: 7, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "iPhone", removed: true)
        try phone.nodeAccounts.saveMembership(ended)
        let broker = runtime(phone)
        let beside = await broker.formerNodeRelease(nodeBackedAccounts: 2)
        XCTAssertEqual(beside, .releaseNodes(["8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"]))
        let elsewhere = await broker.formerNodeRelease(nodeBackedAccounts: 2, nodeBackedNodes: [live.nodeID.rawValue.lowercased()])
        XCTAssertEqual(elsewhere, .keep, "the ended Node has no account here any more")

        try phone.nodeAccounts.markRemoved(accountID: live.accountID, deviceID: live.deviceID)
        let none = await broker.formerNodeRelease(nodeBackedAccounts: 2)
        XCTAssertEqual(none, .release, "no live membership is left")
    }

    /// The personal release rule (owner decision 2026-11-21): only a membership this device ended by erasing its Node
    /// names that Node erased, so the core drops its unsent conversation-object writes; a removal keeps them queued
    /// for this device joining the same Node again.
    func testOnlyAnErasedMembershipNamesItsNodeErased() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        try await setUp(phone)
        let membership = try phone.membership()
        let broker = runtime(phone)
        XCTAssertEqual(broker.erasedNodes(), [], "a live membership")
        try phone.nodeAccounts.markRemoved(accountID: membership.accountID, deviceID: membership.deviceID)
        XCTAssertEqual(broker.erasedNodes(), [], "a removal keeps the writes")
        try phone.nodeAccounts.markErased(accountID: membership.accountID, deviceID: membership.deviceID)
        XCTAssertEqual(broker.erasedNodes(), [membership.nodeID.rawValue.lowercased()])
    }

    /// A join (or a recovery) saving a live membership ends a missing one.
    func testANewMembershipEndsAMissingOne() throws {
        let phone = try NodeAccountTestDevice(node: FakeAccountNode(), platform: .ios)
        try phone.nodeAccounts.recordMissingMembership(nodeBackedAccounts: 1)
        try phone.nodeAccounts.recordLeave()
        try phone.nodeAccounts.saveMembership(try NodeAccountMembership(
            accountID: PlainpostAccountID("6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"), deviceID: AccountDeviceID("7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"),
            platform: .ios, nodeID: AccountDeviceID("8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"), nodeSigningKeyDigest: Data(repeating: 7, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "iPhone"))
        XCTAssertNil(try phone.nodeAccounts.loadMissingMembership())
        XCTAssertFalse(try phone.nodeAccounts.hasLeft())
    }
}
