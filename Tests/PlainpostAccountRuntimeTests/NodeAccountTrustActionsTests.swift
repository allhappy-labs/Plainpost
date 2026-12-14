import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport
import PlainpostServiceIPC

/// Batch 5: the Sync Node page's trust actions, as the Mac service and the iPhone run them,
/// against the in-memory Node: setup, join by code and approval, removal, erase, and the
/// page states the checks report.
final class NodeAccountTrustActionsTests: XCTestCase {
    private final class Events: @unchecked Sendable {
        private let lock = NSLock()
        private var changed = 0
        private var ended = 0
        func sessionChanged() { lock.withLock { changed += 1 } }
        func sessionEnded() { lock.withLock { ended += 1 } }
        var counts: (changed: Int, ended: Int) { lock.withLock { (changed, ended) } }
    }

    private func actions(_ device: NodeAccountTestDevice, createsIdentity: Bool = true, events: Events = Events()) -> NodeAccountTrustActions {
        NodeAccountTrustActions(environment: .init(
            credentials: device.credentials, nodeAccounts: device.nodeAccounts, endpointStore: device.endpointStore,
            profileStore: device.profileStore, platform: device.platform, createsIdentity: createsIdentity,
            transportClient: device.tls,
            trustSender: { try device.transport() },
            sessionChanged: { events.sessionChanged() }, sessionEnded: { events.sessionEnded() },
            now: { [node = device.node] in node.now },
            requestWaitMilliseconds: 0, requestWaitRounds: 1
        ))
    }

    private func setUp(_ device: NodeAccountTestDevice, label: String = "Olha's iPhone", events: Events = Events()) async throws -> NodeAccountTrustActions {
        let runner = actions(device, events: events)
        let profile = try device.node.profile()
        try device.profileStore.importProfile(profile)
        let reply = try await runner.performNodeTrustCommand(.setUp(capabilityID: profile.capabilityID, label: label, noOperatorAdmission: false))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(reply.outcome, .setUp)
        return runner
    }

    /// The code an owner shows, and the request the other device sends with it.
    private func join(_ newcomer: NodeAccountTrustActions, approvedBy owner: NodeAccountTrustActions, label: String) async throws -> PlainpostNodeTrustReply.JoinRequest {
        guard case .code(let code) = try await owner.performNodeTrustCommand(.createCode).outcome else { throw MissingValue() }
        XCTAssertTrue(code.url.hasPrefix("plainpost-join:v1?"))
        let r1 = try await newcomer.performNodeTrustCommand(.join(code: code.url, label: label))
        XCTAssertEqual(r1.outcome, .joinRequested)
        let r2 = try await newcomer.performNodeTrustCommand(.pollJoin)
        XCTAssertEqual(r2.outcome, .joinWaiting)
        guard case .joinRequest(let request) = try await owner.performNodeTrustCommand(.waitForJoinRequest).outcome else { throw MissingValue() }
        return request
    }

    func testSetUpMakesThisDeviceTheFirstMember() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let events = Events()
        let runner = try await setUp(phone, events: events)

        let state = try await runner.performNodeTrustCommand(.state).state
        XCTAssertEqual(state.membership, .member)
        XCTAssertTrue(state.hasSession)
        XCTAssertEqual(state.host, "node.example.ts.net")
        XCTAssertEqual(state.devices.map(\.label), ["Olha's iPhone"])
        XCTAssertEqual(state.devices.first?.isThisDevice, true)
        XCTAssertEqual(events.counts.changed, 1)
        XCTAssertNil(try phone.profileStore.load(), "the single-use file is retired")
    }

    /// Adds a key as the app does: the app holds the seed, the runner gets only evidence.
    private func addRecoveryKey(_ runner: NodeAccountTrustActions, key: RecoveryKey, at date: Date) async throws {
        guard case .recoveryKeyBinding(let accountID, let personID, let role, let nodeID, let digest, _) = try await runner.performNodeTrustCommand(.recoveryKeyBinding).outcome else { throw MissingValue() }
        let evidence = try key.memberEvidence(binding: .init(accountID: accountID, personID: personID, role: role, nodeID: nodeID, nodeSigningKeyDigest: digest), issuedAt: date)
        let reply = try await runner.performNodeTrustCommand(.addRecoveryKey(evidence: evidence.wire, authenticated: true))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(reply.outcome, .recoveryKeyAdded)
    }

    /// Several memberships (TF-11): the page keeps showing the active one and lists them all, with the addresses this
    /// device has through each Node and a warning for one address under two memberships.
    func testTheStateListsEveryMembershipAndAnAddressInTwo() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        let personal = try phone.membership()
        let teamNode = "8b2c3d4e-5f6a-4b7c-9d8e-0f1a2b3c4d5e"
        try phone.nodeAccounts.saveMembership(try NodeAccountMembership(
            accountID: PlainpostAccountID("6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"), deviceID: AccountDeviceID("7a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"),
            platform: .ios, nodeID: AccountDeviceID(teamNode), nodeSigningKeyDigest: Data(repeating: 7, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "Olha's iPhone", role: "member"))
        let personalNode = personal.nodeID.rawValue.lowercased()
        let runner = NodeAccountTrustActions(environment: {
            var environment = NodeAccountTrustActions.Environment(
                credentials: phone.credentials, nodeAccounts: phone.nodeAccounts, endpointStore: phone.endpointStore,
                profileStore: phone.profileStore, platform: phone.platform, createsIdentity: true, transportClient: phone.tls,
                trustSender: { try phone.transport() }, now: { [node] in node.now })
            environment.addressesByNode = { [personalNode: ["me@example.com"], teamNode: ["me@example.com", "support@example.com"]] }
            return environment
        }())

        let state = try await runner.performNodeTrustCommand(.state).state
        XCTAssertEqual(state.membership, .member)
        XCTAssertEqual(state.memberships.map(\.id), [personal.accountID.rawValue, "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"])
        XCTAssertEqual(state.memberships.map(\.isActive), [true, false])
        XCTAssertEqual(state.memberships.first?.audience, "personal")
        XCTAssertEqual(state.memberships.first?.role, "admin")
        XCTAssertNotNil(state.memberships.first?.host)
        XCTAssertNil(state.memberships.last?.audience, "no verified head here for the second one")
        XCTAssertEqual(state.memberships.last?.role, "member", "the membership's own role without a head")
        XCTAssertEqual(state.memberships.last?.addresses, ["me@example.com", "support@example.com"])
        XCTAssertEqual(state.sharedAddresses, ["me@example.com"])
    }

    /// #76: a command for the membership the page chose acts on that membership's Node; without one, the active
    /// one's. The state it answers describes that membership.
    func testACommandForAMembershipActsOnItsOwnNode() async throws {
        let device = try await TwoMembershipDevice.make()
        let runner = device.actions()
        let second = device.second.accountID.rawValue

        let active = try await runner.performNodeTrustCommand(.state).state
        XCTAssertEqual(active.memberships.map(\.isActive), [true, false])
        let shown = try await runner.performNodeTrustCommand(.forMembership(accountID: second, command: .state)).state
        XCTAssertEqual(shown.memberships.map(\.isActive), [false, true], "the state describes the named membership")
        XCTAssertEqual(shown.devices.map(\.label), ["Olha's iPhone at work"])
        XCTAssertEqual(shown.role, "admin")

        let beforeA = device.a.node.requests.count, beforeB = device.b.node.requests.count
        let checked = try await runner.performNodeTrustCommand(.forMembership(accountID: second, command: .checkNow))
        XCTAssertEqual(checked.state.sync, .current)
        XCTAssertGreaterThan(device.b.node.requests.count, beforeB, "the second membership's Node was asked")
        XCTAssertEqual(device.a.node.requests.count, beforeA, "the active one's was not")
        // Its check is its own: the active membership has none yet.
        let activeAfter = try await runner.performNodeTrustCommand(.state).state
        XCTAssertNil(activeAfter.sync)

        // A recovery key goes into the named membership's chain only.
        let key = try RecoveryKey.generate()
        guard case .recoveryKeyBinding(let accountID, let personID, let role, let nodeID, let digest, _) = try await runner.performNodeTrustCommand(.forMembership(accountID: second, command: .recoveryKeyBinding)).outcome else { throw MissingValue() }
        XCTAssertEqual(accountID, second)
        XCTAssertEqual(nodeID, device.b.node.nodeID.rawValue)
        let evidence = try key.memberEvidence(binding: .init(accountID: accountID, personID: personID, role: role, nodeID: nodeID, nodeSigningKeyDigest: digest), issuedAt: device.b.node.now)
        let added = try await runner.performNodeTrustCommand(.forMembership(accountID: second, command: .addRecoveryKey(evidence: evidence.wire, authenticated: true)))
        XCTAssertNil(added.failure)
        XCTAssertTrue(added.state.hasRecoveryKey)
        let activeKey = try await runner.performNodeTrustCommand(.state).state
        XCTAssertFalse(activeKey.hasRecoveryKey, "the active membership's chain has no key")

        // One nested in another, or one for a membership this device doesn't hold, is refused.
        let nested = try await runner.performNodeTrustCommand(.forMembership(accountID: second, command: .forMembership(accountID: second, command: .checkNow)))
        XCTAssertEqual(nested.failure, .refused)
        let unknown = try await runner.performNodeTrustCommand(.forMembership(accountID: "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b", command: .createCode))
        XCTAssertEqual(unknown.failure, .notMember)
    }

    /// #76: Stop Using one of two memberships ends only that one (its Node's accounts are released, then it goes);
    /// the device stays a member of the other, and nothing records a device-wide leave.
    func testStopUsingOneOfTwoMembershipsEndsOnlyThatOne() async throws {
        let device = try await TwoMembershipDevice.make()
        let ended = LockedCounter()
        let runner = device.actions(sessionEnded: { ended.increment() })
        let reply = try await runner.performNodeTrustCommand(.forMembership(accountID: device.second.accountID.rawValue, command: .stopUsing))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(ended.value, 1)
        let store = device.a.nodeAccounts
        XCTAssertEqual(try store.loadMembership(accountID: device.second.accountID)?.removed, true)
        XCTAssertEqual(try store.loadEndReason(accountID: device.second.accountID), .left)
        XCTAssertEqual(try store.loadMembership(accountID: device.first.accountID)?.removed, false, "the other stays live")
        XCTAssertFalse(try store.hasLeft(), "no device-wide leave")
        XCTAssertFalse(try store.stoppedByChoice())
        // Once its Node's accounts are released, it goes; an erased or removed one stays.
        try store.removeLeftMemberships(nodeIDs: [device.first.nodeID.rawValue.lowercased()])
        XCTAssertNotNil(try store.loadMembership(accountID: device.second.accountID), "another Node's release leaves it")
        try store.removeLeftMemberships(nodeIDs: [device.second.nodeID.rawValue.lowercased()])
        XCTAssertNil(try store.loadMembership(accountID: device.second.accountID))
        XCTAssertEqual(try store.loadMemberships().map(\.accountID), [device.first.accountID])
    }

    func testTheSharedAddressRuleCountsLiveMembershipsOnDifferentNodes() {
        func summary(_ id: String, node: String, ended: Bool = false, _ addresses: [String]) -> PlainpostNodeAccountState.MembershipSummary {
            .init(id: id, nodeID: node, host: nil, label: "Mac", audience: nil, role: nil, ended: ended, isActive: false, addresses: addresses)
        }
        XCTAssertEqual(NodeMembershipList.sharedAddresses([summary("a", node: "n1", ["x@e.com"]), summary("b", node: "n1", ["x@e.com"])]), [], "one Node's accounts")
        XCTAssertEqual(NodeMembershipList.sharedAddresses([summary("a", node: "n1", ["x@e.com"]), summary("b", node: "N2", ["x@e.com", "y@e.com"])]), ["x@e.com"])
        XCTAssertEqual(NodeMembershipList.sharedAddresses([summary("a", node: "n1", ["x@e.com"]), summary("b", node: "n2", ended: true, ["x@e.com"])]), [], "an ended membership's leftovers")
    }

    func testDeviceListHidesTheRecoveryMember() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        let key = try RecoveryKey.generate()
        let date = Date(timeIntervalSince1970: 1_800_000_000)
        try await addRecoveryKey(runner, key: key, at: date)
        let state = try await runner.performNodeTrustCommand(.state).state
        XCTAssertEqual(state.devices.map(\.label), ["Olha's iPhone"])
        XCTAssertFalse(state.devices.contains { $0.id == key.deviceID.rawValue })
        XCTAssertTrue(state.hasRecoveryKey)
        XCTAssertNotEqual(state.recoveryKeySavedAt, date, "the date is when this device saw it, not one the signer chose")
        XCTAssertNotNil(state.recoveryKeySavedAt)
    }

    func testRecoveryKeyCommandsNeedAuthentication() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        let add = try await runner.performNodeTrustCommand(.addRecoveryKey(evidence: Data("{}".utf8), authenticated: false))
        XCTAssertEqual(add.failure, .notAuthenticated)
        let remove = try await runner.performNodeTrustCommand(.removeRecoveryKey(authenticated: false))
        XCTAssertEqual(remove.failure, .notAuthenticated)
    }

    func testRemovingTheRecoveryKeyLeavesTheHeadWithoutIt() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        try await addRecoveryKey(runner, key: try RecoveryKey.generate(), at: Date())
        let reply = try await runner.performNodeTrustCommand(.removeRecoveryKey(authenticated: true))
        XCTAssertNil(reply.failure)
        XCTAssertEqual(reply.outcome, .recoveryKeyRemoved)
        let state = try await runner.performNodeTrustCommand(.state).state
        XCTAssertFalse(state.hasRecoveryKey)
        // Nothing of the seed is in anything this device stores.
    }

    func testSetUpUsesOnlyTheImportedFile() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = actions(phone)
        let reply = try await runner.performNodeTrustCommand(.setUp(capabilityID: node.capabilityID, label: "iPhone", noOperatorAdmission: false))
        XCTAssertEqual(reply.failure, .wrongServerSetup)
        XCTAssertEqual(reply.state.membership, PlainpostNodeAccountState.Membership.none)
        XCTAssertTrue(node.chain.isEmpty)
    }

    /// §6.4: the Mac service never creates the device identity. Without one the app made
    /// first, a setup and a join stop before anything is sent, and no identity appears.
    func testTheServiceRunnerNeverCreatesAnIdentity() async throws {
        let node = FakeAccountNode()
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let service = actions(mac, createsIdentity: false)
        let profile = try node.profile()
        try mac.profileStore.importProfile(profile)

        let setUp = try await service.performNodeTrustCommand(.setUp(capabilityID: profile.capabilityID, label: "Mac", noOperatorAdmission: false))
        XCTAssertEqual(setUp.failure, .noDeviceIdentity)
        XCTAssertNil(try mac.credentials.loadExistingDeviceIdentity())
        XCTAssertTrue(node.chain.isEmpty)

        // Once the app created it, the same runner sets up.
        _ = try mac.credentials.loadOrCreateDeviceIdentity()
        let r3 = try await service.performNodeTrustCommand(.setUp(capabilityID: profile.capabilityID, label: "Mac", noOperatorAdmission: false))
        XCTAssertEqual(r3.outcome, .setUp)
    }

    func testJoinByCodeAfterLocalAuthentication() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let owner = try await setUp(phone)
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let events = Events()
        let newcomer = actions(mac, events: events)

        let request = try await join(newcomer, approvedBy: owner, label: "Olha's MacBook Pro")
        XCTAssertEqual(request.label, "Olha's MacBook Pro")
        XCTAssertEqual(request.platform, "macos")
        XCTAssertFalse(request.existingMember)

        // Without local authentication nothing is signed.
        let refused = try await owner.performNodeTrustCommand(.approveJoin(authenticated: false))
        XCTAssertEqual(refused.failure, .notAuthenticated)
        XCTAssertEqual(node.chain.count, 1)

        guard case .approved(let approved) = try await owner.performNodeTrustCommand(.approveJoin(authenticated: true)).outcome else { return XCTFail("approved") }
        XCTAssertEqual(approved.deviceID, request.deviceID)
        XCTAssertEqual(node.chain.count, 2)
        let r4 = try await newcomer.performNodeTrustCommand(.pollJoin)
        XCTAssertEqual(r4.outcome, .joined)
        XCTAssertEqual(events.counts.changed, 1)

        let ownerState = try await owner.performNodeTrustCommand(.state).state
        XCTAssertEqual(Set(ownerState.devices.compactMap(\.label)), ["Olha's iPhone", "Olha's MacBook Pro"])
        let macState = try await newcomer.performNodeTrustCommand(.checkNow).state
        XCTAssertEqual(macState.membership, .member)
        XCTAssertEqual(macState.sync, .current)
        XCTAssertEqual(macState.devices.first?.isThisDevice, true)
        XCTAssertEqual(macState.devices.first(where: { !$0.isThisDevice })?.label, "Olha's iPhone", "the Node's labels are kept")
    }

    /// Issue 4: Check Now reads when the Node last heard from each device, and the state carries
    /// it on every device but this one. An older Node, a refused read or a failed check leave it
    /// unknown, never a guess.
    func testCheckNowReadsWhenTheNodeLastHeardFromEachDevice() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let owner = try await setUp(phone)
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let newcomer = actions(mac)
        _ = try await join(newcomer, approvedBy: owner, label: "Olha's MacBook Pro")
        _ = try await owner.performNodeTrustCommand(.approveJoin(authenticated: true))
        _ = try await newcomer.performNodeTrustCommand(.pollJoin)
        let ids = try await owner.performNodeTrustCommand(.state).state.devices
        let phoneID = try XCTUnwrap(ids.first { $0.isThisDevice }?.id), macID = try XCTUnwrap(ids.first { !$0.isThisDevice }?.id)
        let days = [phoneID: "2026-11-18", macID: "2026-10-26"].sorted { $0.key < $1.key }
        let answer = try NodeSyncPlatformCodec.encodeDeviceActivity(NodeSyncDeviceActivity(devices: days.map { .init(deviceID: $0.key, lastSeenDay: $0.value) }))
        node.answers["GET /v1/devices/activity"] = (200, answer)

        // A Node without device_activity.v1 isn't asked.
        let older = try await owner.performNodeTrustCommand(.checkNow).state
        XCTAssertEqual(older.sync, .current)
        XCTAssertEqual(older.devices.map(\.lastSeenDay), [nil, nil])
        XCTAssertFalse(node.answered.contains { $0.route == "GET /v1/devices/activity" })

        node.features = ["account_trust.v1", "device_activity.v1"]
        let state = try await owner.performNodeTrustCommand(.checkNow).state
        XCTAssertEqual(state.devices.first { $0.id == macID }?.lastSeenDay, "2026-10-26")
        XCTAssertNil(state.devices.first { $0.id == phoneID }?.lastSeenDay, "this device is never 'not seen'")
        XCTAssertTrue(node.requests.contains { $0.path == "/v1/devices/activity" && $0.client != nil }, "a signed member request")
        // The state between checks keeps what the last one read.
        let between = try await owner.performNodeTrustCommand(.state).state
        XCTAssertEqual(between.devices.first { $0.id == macID }?.lastSeenDay, "2026-10-26")

        // A refused read: unknown again.
        node.answers["GET /v1/devices/activity"] = (503, Data(#"{"category":"unavailable","kind":"node-sync.problem.v1"}"#.utf8))
        let refused = try await owner.performNodeTrustCommand(.checkNow).state
        XCTAssertEqual(refused.devices.map(\.lastSeenDay), [nil, nil])
        // An answer this reader can't read: unknown.
        node.answers["GET /v1/devices/activity"] = (200, Data(#"{"devices":[{"deviceID":"\#(macID)","lastSeenDay":"2026-02-30"}],"kind":"node-sync.device-activity.v1"}"#.utf8))
        let unreadable = try await owner.performNodeTrustCommand(.checkNow).state
        XCTAssertEqual(unreadable.devices.map(\.lastSeenDay), [nil, nil])
    }

    func testABadCodeAndAnExpiredOneAreSaidPlainly() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let owner = try await setUp(phone)
        let mac = actions(try NodeAccountTestDevice(node: node, platform: .macos))
        let r5 = try await mac.performNodeTrustCommand(.join(code: "https://example.com", label: "Mac"))
        XCTAssertEqual(r5.failure, .invalidCode)

        guard case .code(let code) = try await owner.performNodeTrustCommand(.createCode).outcome else { return XCTFail("code") }
        node.now = node.now.addingTimeInterval(11 * 60)
        let r6 = try await mac.performNodeTrustCommand(.join(code: code.url, label: "Mac"))
        XCTAssertEqual(r6.failure, .expired)
        let r7 = try await owner.performNodeTrustCommand(.waitForJoinRequest)
        XCTAssertEqual(r7.failure, .expired)
    }

    func testRemovalNeedsLocalAuthenticationAndAnotherDevice() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let owner = try await setUp(phone)
        let mac = try NodeAccountTestDevice(node: node, platform: .macos)
        let newcomer = actions(mac)
        let request = try await join(newcomer, approvedBy: owner, label: "Mac")
        _ = try await owner.performNodeTrustCommand(.approveJoin(authenticated: true))
        _ = try await newcomer.performNodeTrustCommand(.pollJoin)
        let commits = node.chain.count

        let r8 = try await owner.performNodeTrustCommand(.removeDevice(deviceID: request.deviceID, authenticated: false))
        XCTAssertEqual(r8.failure, .notAuthenticated)
        XCTAssertEqual(node.chain.count, commits)
        let me = try phone.membership().deviceID.rawValue
        let r9 = try await owner.performNodeTrustCommand(.removeDevice(deviceID: me, authenticated: true))
        XCTAssertEqual(r9.failure, .cannotRemoveThisDevice)

        let removed = try await owner.performNodeTrustCommand(.removeDevice(deviceID: request.deviceID, authenticated: true))
        XCTAssertEqual(removed.outcome, .removed(deviceID: request.deviceID))
        XCTAssertEqual(removed.state.devices.map(\.isThisDevice), [true])

        // The removed Mac learns it from its own check and says so.
        let events = Events()
        let macState = try await actions(mac, events: events).performNodeTrustCommand(.checkNow).state
        XCTAssertEqual(macState.membership, .removed)
        XCTAssertEqual(events.counts.ended, 1)
    }

    func testEraseNeedsAuthenticationAndTheTypedConfirmation() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let events = Events()
        let owner = try await setUp(phone, events: events)

        let r10 = try await owner.performNodeTrustCommand(.erase(confirmation: "ERASE SYNC NODE", authenticated: false))
        XCTAssertEqual(r10.failure, .notAuthenticated)
        let r11 = try await owner.performNodeTrustCommand(.erase(confirmation: "erase", authenticated: true))
        XCTAssertEqual(r11.failure, .confirmationMismatch)
        XCTAssertFalse(node.erased)

        node.eraseState = "operator_action_required"
        let r12 = try await owner.performNodeTrustCommand(.erase(confirmation: "ERASE SYNC NODE", authenticated: true))
        XCTAssertEqual(r12.failure, .eraseNeedsOperator)
        let r13 = try await owner.performNodeTrustCommand(.state)
        XCTAssertEqual(r13.state.membership, .member)

        node.eraseState = "erased"
        let erased = try await owner.performNodeTrustCommand(.erase(confirmation: "ERASE SYNC NODE", authenticated: true))
        XCTAssertEqual(erased.outcome, .erased)
        XCTAssertEqual(erased.state.membership, .erased)
        XCTAssertTrue(node.erased)
        XCTAssertEqual(events.counts.ended, 1, "the Node's accounts are released")
        XCTAssertTrue(node.requests.contains { $0.path == "/v1/operations/erase" && $0.client != nil }, "a signed member request")
    }

    func testChecksReportAnUnreachableAndARolledBackNode() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let owner = try await setUp(phone)
        let newcomer = actions(try NodeAccountTestDevice(node: node, platform: .macos))
        let request = try await join(newcomer, approvedBy: owner, label: "Mac")
        _ = try await owner.performNodeTrustCommand(.approveJoin(authenticated: true))
        _ = try await newcomer.performNodeTrustCommand(.pollJoin)
        _ = try await owner.performNodeTrustCommand(.removeDevice(deviceID: request.deviceID, authenticated: true))

        node.unreachable = true
        let r14 = try await owner.performNodeTrustCommand(.checkNow)
        XCTAssertEqual(r14.state.sync, .unreachable)
        node.unreachable = false

        // A restore from an older backup: the owner's own removal is sent again. (A re-sent
        // join admission may be refused once its pending window passed: B4 notes.)
        node.rollBack(1)
        let r15 = try await owner.performNodeTrustCommand(.checkNow)
        XCTAssertEqual(r15.state.sync, .rollback(resent: 1, waitingForOtherDevices: false))
        XCTAssertEqual(node.chain.count, 3)
        let r16 = try await owner.performNodeTrustCommand(.checkNow)
        XCTAssertEqual(r16.state.sync, .current)
    }

    /// A Node restored from an older backup brings its old request records back with it: every
    /// device it hasn't heard from since would read as "not seen for weeks". While a check finds a
    /// rollback, when each device was last seen is unknown, and the Node isn't asked.
    func testARolledBackNodesDeviceActivityIsUnknown() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let owner = try await setUp(phone)
        let ipad = actions(try NodeAccountTestDevice(node: node, platform: .ios))
        _ = try await join(ipad, approvedBy: owner, label: "iPad")
        _ = try await owner.performNodeTrustCommand(.approveJoin(authenticated: true))
        _ = try await ipad.performNodeTrustCommand(.pollJoin)
        let mac = actions(try NodeAccountTestDevice(node: node, platform: .macos))
        let request = try await join(mac, approvedBy: owner, label: "Mac")
        _ = try await owner.performNodeTrustCommand(.approveJoin(authenticated: true))
        _ = try await mac.performNodeTrustCommand(.pollJoin)
        _ = try await owner.performNodeTrustCommand(.removeDevice(deviceID: request.deviceID, authenticated: true))
        let members = try await owner.performNodeTrustCommand(.state).state.devices
        let ipadID = try XCTUnwrap(members.first { !$0.isThisDevice }?.id)
        XCTAssertEqual(members.count, 2)
        node.features = ["account_trust.v1", "device_activity.v1"]
        node.answers["GET /v1/devices/activity"] = (200, try NodeSyncPlatformCodec.encodeDeviceActivity(NodeSyncDeviceActivity(devices: [.init(deviceID: ipadID, lastSeenDay: "2026-10-01")])))
        let before = try await owner.performNodeTrustCommand(.checkNow).state
        XCTAssertEqual(before.devices.first { $0.id == ipadID }?.lastSeenDay, "2026-10-01")
        let asked = node.answered.filter { $0.route == "GET /v1/devices/activity" }.count

        node.rollBack(1)
        let rolledBack = try await owner.performNodeTrustCommand(.checkNow).state
        XCTAssertEqual(rolledBack.sync, .rollback(resent: 1, waitingForOtherDevices: false))
        XCTAssertEqual(rolledBack.devices.map(\.lastSeenDay), [nil, nil], "unknown, never 'not seen'")
        XCTAssertEqual(node.answered.filter { $0.route == "GET /v1/devices/activity" }.count, asked, "the restored Node isn't asked")

        // Once the chain is current again, the Node is asked again.
        let current = try await owner.performNodeTrustCommand(.checkNow).state
        XCTAssertEqual(current.sync, .current)
        XCTAssertEqual(current.devices.first { $0.id == ipadID }?.lastSeenDay, "2026-10-01")
    }

    func testNoMembershipIsNoNodeAccount() async throws {
        let device = try NodeAccountTestDevice(node: FakeAccountNode(), platform: .macos)
        let reply = try await actions(device).performNodeTrustCommand(.state)
        XCTAssertEqual(reply.state, .none)
        let r17 = try await actions(device).performNodeTrustCommand(.createCode)
        XCTAssertEqual(r17.failure, .notMember)
    }

    // MARK: Review fixes

    /// The upgrade of a device that held the retired Plainpost Account: its old session item
    /// and a verified head with a Sync Node stay in the Keychain, unread. Nothing of it blocks
    /// setting up or joining a Node account; each command reaches its own checks.
    func testALeftoverPlainpostAccountNeverBlocksJoinOrSetUp() async throws {
        let node = FakeAccountNode()
        let device = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(device)
        let membership = try device.membership()
        try device.nodeAccounts.removeAllMemberships()
        // The retired session item an older build wrote, byte for byte as it was.
        try device.secrets.replace(
            Data(#"{"credentials":{"accessToken":"access"},"state":"active","version":2}"#.utf8),
            key: AccountSecretKey(service: "test.node-account", account: "session.credentials.v1"), attributes: .deviceOnly
        )

        let joined = try await runner.performNodeTrustCommand(.join(code: "plainpost-join:v1?x", label: "iPhone"))
        XCTAssertEqual(joined.failure, .invalidCode, "refused only as a bad code")
        let other = FakeAccountNode()
        let setUp = try await runner.performNodeTrustCommand(.setUp(capabilityID: other.capabilityID, label: "iPhone", noOperatorAdmission: false))
        XCTAssertEqual(setUp.failure, .wrongServerSetup, "refused only because that file isn't the imported one")
    }

    /// M4: a name the Node can't take is said as a name problem, not a code problem.
    func testAnInvalidNameIsSaidAsSuch() async throws {
        let node = FakeAccountNode()
        let device = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = actions(device)
        let profile = try node.profile()
        try device.profileStore.importProfile(profile)
        let reply = try await runner.performNodeTrustCommand(.setUp(capabilityID: profile.capabilityID, label: "", noOperatorAdmission: false))
        XCTAssertEqual(reply.failure, .invalidName)
        XCTAssertTrue(node.chain.isEmpty)
    }

    /// S1: a wait that started with a code cancelled and made again never clears the new
    /// code's approver.
    func testAnOldWaitNeverClearsTheNewCode() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        _ = try await setUp(phone)
        let gate = OfferPollGate()
        let runner = NodeAccountTrustActions(environment: .init(
            credentials: phone.credentials, nodeAccounts: phone.nodeAccounts, endpointStore: phone.endpointStore,
            profileStore: phone.profileStore, platform: .ios, createsIdentity: true, transportClient: phone.tls,
            trustSender: { GatedTrustSender(inner: try phone.transport(), gate: gate) },
            now: { [node] in node.now }, requestWaitMilliseconds: 0, requestWaitRounds: 1
        ))
        _ = try await runner.performNodeTrustCommand(.createCode)
        let oldWait = Task { try await runner.performNodeTrustCommand(.waitForJoinRequest) }
        while await gate.waiting == 0 { await Task.yield() }
        // The first code ends while its wait is held; the user makes a new one.
        _ = try await runner.performNodeTrustCommand(.cancelCode)
        node.endOffers()
        guard case .code = try await runner.performNodeTrustCommand(.createCode).outcome else { return XCTFail("a new code") }
        await gate.open()
        let old = try await oldWait.value
        XCTAssertEqual(old.failure, .expired, "the old wait ends with its own code")
        let next = try await runner.performNodeTrustCommand(.waitForJoinRequest)
        XCTAssertNil(next.failure, "the new code is still waiting")
        XCTAssertEqual(next.outcome, .waitingForRequest)
    }

    // MARK: Hosted Plainpost Sync (P1-6 Task 5)

    private static func json(_ text: String) -> (status: Int, body: Data) { (200, Data(text.utf8)) }

    func testSearchSettingsAreReadAndWrittenThroughTheTrustSender() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        let mailbox = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
        node.features = ["account_trust.v1", "hosted.v1", "search_settings.v1"]
        node.answers["GET /v1/search/settings"] = Self.json(#"{"accounts":[{"bodyIndex":false,"logicalMailboxID":"\#(mailbox)","override":"off","rebuilding":false}],"bodyIndex":false,"kind":"node-sync.search-settings.v1"}"#)
        node.answers["PUT /v1/search/settings"] = Self.json(#"{"accounts":[{"bodyIndex":false,"logicalMailboxID":"\#(mailbox)","override":"off","rebuilding":false}],"bodyIndex":true,"kind":"node-sync.search-settings.v1"}"#)

        let read = try await runner.performNodeTrustCommand(.searchSettings)
        XCTAssertNil(read.failure)
        XCTAssertEqual(read.outcome, .searchSettings(PlainpostNodeSearchSettings(bodyIndex: false, accounts: [
            .init(logicalMailboxID: mailbox, override: "off", bodyIndex: false, rebuilding: false),
        ])))
        let written = try await runner.performNodeTrustCommand(.updateSearchSettings(PlainpostNodeSearchSettingsUpdate(bodyIndex: true, overrides: [])))
        XCTAssertNil(written.failure)
        guard case .searchSettings(let after) = written.outcome else { return XCTFail("\(written.outcome)") }
        XCTAssertTrue(after.bodyIndex)
        XCTAssertEqual(node.answered.map(\.route), ["GET /v1/search/settings", "PUT /v1/search/settings"])
        XCTAssertEqual(node.answered.last?.body, try NodeSyncPlatformCodec.encodeSearchSettingsUpdate(NodeSyncSearchSettingsUpdate(bodyIndex: true, accounts: [])))
        XCTAssertTrue(node.requests.contains { $0.path == "/v1/search/settings" && $0.client != nil }, "a signed member request")

        // An override goes out with its mail account; one the Node doesn't know is refused here.
        let override = try await runner.performNodeTrustCommand(.updateSearchSettings(PlainpostNodeSearchSettingsUpdate(bodyIndex: true, overrides: [
            .init(logicalMailboxID: mailbox, override: "on", bodyIndex: true, rebuilding: false),
        ])))
        XCTAssertNil(override.failure)
        XCTAssertEqual(node.answered.last?.body, try NodeSyncPlatformCodec.encodeSearchSettingsUpdate(NodeSyncSearchSettingsUpdate(bodyIndex: true, accounts: [
            NodeSyncSearchAccountOverride(logicalMailboxID: NodeSyncCodec.decodeLogicalMailboxID(mailbox), override: .on),
        ])))
        let sent = node.answered.count
        let bad = try await runner.performNodeTrustCommand(.updateSearchSettings(PlainpostNodeSearchSettingsUpdate(bodyIndex: true, overrides: [
            .init(logicalMailboxID: mailbox, override: "sometimes", bodyIndex: true, rebuilding: false),
        ])))
        XCTAssertEqual(bad.failure, .unavailable)
        XCTAssertEqual(node.answered.count, sent, "nothing sent")

        // A Node without search settings.
        node.features = ["account_trust.v1", "hosted.v1"]
        let older = try await runner.performNodeTrustCommand(.searchSettings)
        XCTAssertEqual(older.failure, .unavailable)
        XCTAssertEqual(node.answered.count, sent, "no request")
    }

    func testTheExportIsReturnedAsTheNodeSentIt() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        // A payload string with NUL in it, which a full parse would refuse.
        let export = Data(#"{"accounts":[],"exportedAt":"2026-10-28T12:00:00Z","kind":"node-account.data-export.v1","pendingJobs":{"followUps":[],"reminders":[],"scheduledSends":[],"snoozes":[]},"searchSettings":{"accounts":[],"bodyIndex":true,"kind":"node-sync.search-settings.v1"},"userRecords":[{"payload":{"body":"a\u0000b","n":1.5},"recordID":"tpl-1","recordKind":"template.v1","revision":"4"}]}"#.utf8)
        node.answers["GET /v1/account/data-export"] = (200, export)

        node.features = ["account_trust.v1", "hosted.v1"]
        let older = try await runner.performNodeTrustCommand(.dataExport)
        XCTAssertEqual(older.failure, .unavailable)
        XCTAssertTrue(node.answered.isEmpty, "no request")

        node.features = ["account_trust.v1", "data_export.v1", "hosted.v1"]
        let reply = try await runner.performNodeTrustCommand(.dataExport)
        XCTAssertNil(reply.failure)
        XCTAssertEqual(reply.outcome, .dataExport(export), "byte for byte")
        XCTAssertEqual(node.answered.map(\.route), ["GET /v1/account/data-export"])
        XCTAssertEqual(node.answered.first?.body, Data())

        // Another kind, a refusal (too large) and a busy Node are unavailable.
        for answer in [(200, Data(#"{"kind":"node-sync.status-result.v1"}"#.utf8)),
                       (409, Data(#"{"category":"conflict","kind":"node-sync.problem.v1","reason":"data_export_too_large"}"#.utf8)),
                       (503, Data(#"{"category":"unavailable","kind":"node-sync.problem.v1"}"#.utf8))] {
            node.answers["GET /v1/account/data-export"] = answer
            let failed = try await runner.performNodeTrustCommand(.dataExport)
            XCTAssertEqual(failed.failure, .unavailable)
            XCTAssertEqual(failed.outcome, PlainpostNodeTrustReply.Outcome.none)
        }
    }

    /// The Node's own vectors (`Protocol/node-sync-v1/fixtures/data-export-v1.json`, copied from
    /// the Node branch): every valid export, and one more with NUL in a payload string, comes
    /// back byte for byte; only a wrong `kind` is refused, because the reader checks nothing else.
    func testTheNodesExportVectorsComeBackByteForByte() async throws {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Protocol/node-sync-v1/fixtures/data-export-v1.json")
        let fixture = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [String: Any])
        XCTAssertEqual(fixture["kind"] as? String, "node-sync-v1.data-export-vectors")
        let vectors = try XCTUnwrap(fixture["vectors"] as? [[String: Any]])
        var valid = vectors.filter { $0["expect"] as? String == "valid" }.compactMap { $0["json"] as? String }
        XCTAssertEqual(valid.count, 3)
        XCTAssertTrue(valid.contains { $0.contains(#"\u0000"#) }, "the Node's NUL vector")
        // One more: NUL at the start of another payload string of the filled vector.
        let filled = try XCTUnwrap(valid.first { $0.contains(#""payload":{"#) && !$0.contains(#"\u0000"#) })
        let first = try XCTUnwrap(filled.range(of: #""payload":{""#))
        let variant = filled.replacingCharacters(in: first, with: #""payload":{"\u0000":"\u0000x",""#)
        XCTAssertNotEqual(variant, filled)
        valid.append(variant)

        let node = FakeAccountNode()
        let runner = try await setUp(try NodeAccountTestDevice(node: node, platform: .ios))
        node.features = ["account_trust.v1", "data_export.v1", "hosted.v1"]
        for json in valid {
            let export = Data(json.utf8)
            node.answers["GET /v1/account/data-export"] = (200, export)
            let reply = try await runner.performNodeTrustCommand(.dataExport)
            XCTAssertNil(reply.failure, json)
            XCTAssertEqual(reply.outcome, .dataExport(export), json)
        }
        let wrongKind = try XCTUnwrap(vectors.first { ($0["note"] as? String)?.contains("wrong kind") == true }?["json"] as? String)
        node.answers["GET /v1/account/data-export"] = (200, Data(wrongKind.utf8))
        let refused = try await runner.performNodeTrustCommand(.dataExport)
        XCTAssertEqual(refused.failure, .unavailable)
    }

    func testTheEraseAuthorizationComesFromTheNode() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        let payload = Data(#"{"expiresAt":"2026-10-28T12:10:00Z","issuedAt":"2026-10-28T12:00:00Z","nodeID":"6f1c5d2e-8a3b-4c7d-9e0f-1a2b3c4d5e6f","nonce":"AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA","signingKey":"BMw3tXDR_o0FurrAYfAtWstv00lP17QkIE6FLLAdn2z6u4Pto0Y7y0YKiYqCMBIjD0FxTxYVzglSKnvuw4WyxYc"}"#.utf8)
        let document = try node.document("node-account.erase-authorization.v1", payload, key: P256.Signing.PrivateKey()).encoded
        node.answers["POST /v1/account/erase-authorization"] = (200, document)

        node.features = ["account_trust.v1", "hosted.v1"]
        let older = try await runner.performNodeTrustCommand(.eraseAuthorization)
        XCTAssertEqual(older.failure, .unavailable)
        XCTAssertTrue(node.answered.isEmpty, "no request")

        node.features = ["account_trust.v1", "erase_authorization.v1", "hosted.v1"]
        let reply = try await runner.performNodeTrustCommand(.eraseAuthorization)
        XCTAssertNil(reply.failure)
        XCTAssertEqual(reply.outcome, .eraseAuthorization(document), "byte for byte")
        XCTAssertEqual(node.answered.map(\.route), ["POST /v1/account/erase-authorization"])
        XCTAssertEqual(node.answered.first?.body, Data(#"{"kind":"node-account.erase-authorization-request.v1"}"#.utf8))

        // Another kind of document, not a document, or a refusal: unavailable.
        let other = try node.document("node.central-link-delete.v1", payload, key: P256.Signing.PrivateKey()).encoded
        for answer in [(200, other), (200, Data(#"{"kind":"node-account.erase-authorization.v1"}"#.utf8)),
                       (503, Data(#"{"category":"unavailable","kind":"node-sync.problem.v1"}"#.utf8))] {
            node.answers["POST /v1/account/erase-authorization"] = answer
            let failed = try await runner.performNodeTrustCommand(.eraseAuthorization)
            XCTAssertEqual(failed.failure, .unavailable)
            XCTAssertEqual(failed.outcome, PlainpostNodeTrustReply.Outcome.none)
        }
    }

    func testCancellingAScheduledEraseGoesToTheNode() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        let route = "POST /v1/account/erase-schedule/cancel"
        node.answers[route] = Self.json(#"{"kind":"node-account.erase-schedule-cancel-result.v1","state":"cancelled"}"#)

        node.features = ["account_trust.v1", "hosted.v1"]
        let older = try await runner.performNodeTrustCommand(.cancelEraseSchedule)
        XCTAssertEqual(older.failure, .unavailable)
        XCTAssertTrue(node.answered.isEmpty, "no request")

        node.features = ["account_trust.v1", "erase_schedule.v1", "hosted.v1"]
        let cancelled = try await runner.performNodeTrustCommand(.cancelEraseSchedule)
        XCTAssertNil(cancelled.failure)
        XCTAssertEqual(cancelled.outcome, .eraseScheduleCancelled(true))
        XCTAssertEqual(node.answered.map(\.route), [route])
        XCTAssertEqual(node.answered.first?.body, Data(#"{"kind":"node-account.erase-schedule-cancel-request.v1"}"#.utf8))
        XCTAssertTrue(node.requests.contains { $0.path == "/v1/account/erase-schedule/cancel" && $0.client != nil }, "a signed member request, no Apple sign-in")

        node.answers[route] = Self.json(#"{"kind":"node-account.erase-schedule-cancel-result.v1","state":"none"}"#)
        let none = try await runner.performNodeTrustCommand(.cancelEraseSchedule)
        XCTAssertNil(none.failure)
        XCTAssertEqual(none.outcome, .eraseScheduleCancelled(false))

        for answer in [(409, Data(#"{"category":"conflict","kind":"node-sync.problem.v1","reason":"erase_underway"}"#.utf8)),
                       (200, Data(#"{"kind":"node-account.erase-schedule-cancel-result.v1","state":"later"}"#.utf8)),
                       (200, Data(#"{"kind":"node-account.erase-authorization.v1","state":"cancelled"}"#.utf8))] {
            node.answers[route] = answer
            let failed = try await runner.performNodeTrustCommand(.cancelEraseSchedule)
            XCTAssertEqual(failed.failure, .unavailable)
            XCTAssertEqual(failed.outcome, PlainpostNodeTrustReply.Outcome.none)
            XCTAssertEqual(failed.state.membership, .member)
        }
        // The Swift codec reads the Node's new reasons.
        XCTAssertEqual(try NodeSyncCodec.decodeProblem(Data(#"{"category":"conflict","kind":"node-sync.problem.v1","reason":"erase_underway"}"#.utf8)).reason, .eraseUnderway)
    }

    func testLeavingAnErasedHostedNodeEndsTheSessionAndReleasesItsAccounts() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let events = Events()
        let runner = try await setUp(phone, events: events)
        let membership = try phone.membership()
        XCTAssertNoThrow(try phone.endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch))
        let sent = node.requests.count

        let reply = try await runner.performNodeTrustCommand(.leaveErasedHostedNode)
        XCTAssertNil(reply.failure)
        XCTAssertEqual(reply.outcome, .erased)
        XCTAssertEqual(reply.state.membership, .erased)
        XCTAssertFalse(reply.state.hasSession)
        XCTAssertEqual(events.counts.ended, 1, "the Node's accounts are released")
        XCTAssertThrowsError(try phone.endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch), "the session is gone")
        XCTAssertEqual(node.requests.count, sent, "the erased Node isn't asked")

        let again = try await runner.performNodeTrustCommand(.leaveErasedHostedNode)
        XCTAssertEqual(again.failure, .notMember)
        XCTAssertEqual(events.counts.ended, 1)
        let none = try await actions(try NodeAccountTestDevice(node: FakeAccountNode(), platform: .ios)).performNodeTrustCommand(.leaveErasedHostedNode)
        XCTAssertEqual(none.failure, .notMember)
    }

    // MARK: Stop Using, and a Node that no longer knows this device

    /// Stop Using forgets the Node on this device alone: the Node isn't asked to change the
    /// account and keeps everything (an iPhone only takes its push route off, best-effort),
    /// the session goes, the Node's accounts are released, and the device reads as before any
    /// setup.
    func testStoppingUseForgetsTheNodeHereAndNeverAsksIt() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let events = Events()
        let runner = try await setUp(phone, events: events)
        let membership = try phone.membership()
        let sent = node.requests.count

        let reply = try await runner.performNodeTrustCommand(.stopUsing)
        XCTAssertNil(reply.failure)
        XCTAssertEqual(reply.state, .none, "as before any setup")
        XCTAssertNil(try phone.nodeAccounts.loadActiveMembership())
        XCTAssertNil(try phone.nodeAccounts.activeEndReason())
        XCTAssertThrowsError(try phone.endpointStore.loadReference(accountID: membership.accountID, nodeID: membership.nodeID, trustEpoch: membership.trustEpoch), "the session is gone")
        XCTAssertEqual(events.counts.ended, 1, "the Node's accounts are released")
        XCTAssertEqual(node.requests.dropFirst(sent).map { "\($0.method) \($0.path)" }, ["DELETE /v1/devices/self/push-token"], "the Node is only asked to stop pushing here")
        XCTAssertFalse(node.erased)
        XCTAssertEqual(node.chain.count, 1, "the Node keeps this device in its list")

        // Again, or on a device that never had one: nothing to forget, and no failure.
        let again = try await runner.performNodeTrustCommand(.stopUsing)
        XCTAssertNil(again.failure)
        XCTAssertEqual(events.counts.ended, 1)
        let direct = try await actions(try NodeAccountTestDevice(node: FakeAccountNode(), platform: .macos)).performNodeTrustCommand(.stopUsing)
        XCTAssertNil(direct.failure)
        XCTAssertEqual(direct.state, .none)
    }

    /// A Node erased and set up again at the same address refuses this device's session: the
    /// check says the Node no longer knows it, and so does an action that fails for it.
    func testANodeThatWasResetNoLongerKnowsThisDevice() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let runner = try await setUp(phone)
        node.reset()

        let checked = try await runner.performNodeTrustCommand(.checkNow)
        XCTAssertEqual(checked.state.membership, .member)
        XCTAssertEqual(checked.state.sync, .notKnown)

        // A failed erase says so too, from a fresh runner that never checked.
        let fresh = actions(phone)
        let erase = try await fresh.performNodeTrustCommand(.erase(confirmation: "ERASE SYNC NODE", authenticated: true))
        XCTAssertNotNil(erase.failure)
        XCTAssertEqual(erase.state.sync, .notKnown)

        // A device whose session it can't open now (the Mac service before its Node client runs, the
        // iPhone while its membership doesn't read) is not one the Node forgot: no Node refused it, and
        // "forgotten" offers only remedies that end the membership (NodeAccountMembershipLossTests).
        let unenrolled = NodeAccountTrustActions(environment: .init(
            credentials: phone.credentials, nodeAccounts: phone.nodeAccounts, endpointStore: phone.endpointStore,
            profileStore: phone.profileStore, platform: phone.platform, createsIdentity: true, transportClient: phone.tls,
            trustSender: { throw NodeSessionBrokerError.noEnrolledNode }
        ))
        let r1 = try await unenrolled.performNodeTrustCommand(.checkNow)
        XCTAssertEqual(r1.state.sync, .notReady)
        let r2 = try await unenrolled.performNodeTrustCommand(.erase(confirmation: "ERASE SYNC NODE", authenticated: true))
        XCTAssertEqual(r2.failure, .notMember)
        XCTAssertEqual(r2.state.sync, .notReady)

        // An unreachable Node is only that.
        let other = FakeAccountNode()
        let mac = try NodeAccountTestDevice(node: other, platform: .macos)
        let reachable = try await setUp(mac)
        other.unreachable = true
        let r3 = try await reachable.performNodeTrustCommand(.checkNow)
        XCTAssertEqual(r3.state.sync, .unreachable)
    }

    /// A Server Setup file sets up again over a Node that no longer knows this device; while
    /// the Node still knows it, the file is refused and nothing changes.
    func testASetupFileReplacesOnlyAnEnrollmentTheNodeForgot() async throws {
        let node = FakeAccountNode()
        let phone = try NodeAccountTestDevice(node: node, platform: .ios)
        let events = Events()
        let runner = try await setUp(phone, events: events)
        let first = try phone.membership()

        // Still known: a new file is refused.
        node.newSetupFile()
        let profile = try node.profile()
        try phone.profileStore.importProfile(profile)
        let refused = try await runner.performNodeTrustCommand(.setUp(capabilityID: profile.capabilityID, label: "Olha's iPhone", noOperatorAdmission: false))
        XCTAssertEqual(refused.failure, .alreadyMember)
        XCTAssertEqual(try phone.membership(), first)
        XCTAssertEqual(events.counts.ended, 0)

        // Erased and set up again at the same address: the file replaces the old enrollment.
        node.reset()
        let fresh = try node.profile()
        try phone.profileStore.importProfile(fresh)
        let replaced = try await runner.performNodeTrustCommand(.setUp(capabilityID: fresh.capabilityID, label: "Olha's iPhone", noOperatorAdmission: false))
        XCTAssertNil(replaced.failure)
        XCTAssertEqual(replaced.outcome, .setUp)
        XCTAssertEqual(replaced.state.membership, .member)
        XCTAssertTrue(replaced.state.hasSession)
        XCTAssertEqual(replaced.state.sync, .current)
        let second = try phone.membership()
        XCTAssertNotEqual(second.accountID, first.accountID)
        XCTAssertEqual(events.counts.ended, 1, "the old Node's accounts were released")
        let checked = try await runner.performNodeTrustCommand(.checkNow)
        XCTAssertEqual(checked.state.sync, .current)
    }

    func testTheNodesStatusCarriesTheSchedule() throws {
        let both = try NodeSyncHostedState.decodeStatusMember(Data(#"{"eraseScheduleReason":"start_over","eraseScheduledAt":"2026-11-04T10:00:00Z","state":"active"}"#.utf8))
        XCTAssertEqual(both.state, "active")
        XCTAssertEqual(both.eraseScheduleReason, "start_over")
        XCTAssertEqual(both.eraseScheduledAt, try NodeAccountTime.parse("2026-11-04T10:00:00Z"))
        XCTAssertNil(both.erasesAt, "the lifecycle date is another member")
        for half in [#"{"eraseScheduleReason":"start_over","state":"active"}"#, #"{"eraseScheduledAt":"2026-11-04T10:00:00Z","state":"active"}"#] {
            let read = try NodeSyncHostedState.decodeStatusMember(Data(half.utf8))
            XCTAssertNil(read.eraseScheduledAt, half)
            XCTAssertNil(read.eraseScheduleReason, half)
            XCTAssertEqual(read.state, "active")
        }
        // A schedule member that doesn't read is no schedule; the hosted state is kept.
        for invalid in [
            #"{"eraseScheduleReason":"start_over","eraseScheduledAt":"next week","pausesAt":"2026-11-01T10:00:00Z","state":"active"}"#,
            #"{"eraseScheduleReason":"start_over","eraseScheduledAt":17,"pausesAt":"2026-11-01T10:00:00Z","state":"active"}"#,
            #"{"eraseScheduleReason":42,"eraseScheduledAt":"2026-11-04T10:00:00Z","pausesAt":"2026-11-01T10:00:00Z","state":"active"}"#,
            #"{"eraseScheduleReason":"\#(String(repeating: "a", count: 65))","eraseScheduledAt":"2026-11-04T10:00:00Z","pausesAt":"2026-11-01T10:00:00Z","state":"active"}"#,
        ] {
            let read = try NodeSyncHostedState.decodeStatusMember(Data(invalid.utf8))
            XCTAssertNil(read.eraseScheduledAt, invalid)
            XCTAssertNil(read.eraseScheduleReason, invalid)
            XCTAssertEqual(read.state, "active", invalid)
            XCTAssertEqual(read.pausesAt, try NodeAccountTime.parse("2026-11-01T10:00:00Z"), invalid)
            let wire = try NodeSyncCodec.encodeStatusResult(try NodeSyncStatusResult(revision: "1", state: "ready"))
            var members = try NodeAccountRawJSON.members(wire)
            members["hosted"] = Data(invalid.utf8)
            let whole = try NodeSyncCodec.decodeStatusResult(NodeAccountJSON.data(members.sorted { $0.key < $1.key }.map { ($0.key, NodeAccountJSON.raw($0.value)) }))
            XCTAssertEqual(whole.hosted?.state, "active", "the whole status keeps its hosted state: \(invalid)")
            XCTAssertNil(whole.hosted?.eraseScheduledAt, invalid)
        }
        // Read through the whole status, and written in the Node's key order.
        let status = try NodeSyncStatusResult(revision: "1", state: "ready", hosted: NodeSyncHostedState(state: "active", eraseScheduledAt: NodeAccountTime.parse("2026-11-04T10:00:00Z"), eraseScheduleReason: "start_over"))
        let wire = try NodeSyncCodec.encodeStatusResult(status)
        XCTAssertTrue(String(decoding: wire, as: UTF8.self).contains(#""hosted":{"eraseScheduleReason":"start_over","eraseScheduledAt":"2026-11-04T10:00:00Z","state":"active"}"#), String(decoding: wire, as: UTF8.self))
        XCTAssertEqual(try NodeSyncCodec.decodeStatusResult(wire).hosted, status.hosted)
        XCTAssertThrowsError(try NodeSyncHostedState(state: "active", eraseScheduledAt: Date(), eraseScheduleReason: nil), "both or neither")
        // The new reasons read as themselves.
        for reason in ["sending_limit_reached", "data_export_too_large", "erase_underway"] {
            XCTAssertEqual(NodeSyncProblemReason(wireReason: reason).rawValue, reason)
        }
    }

}

private actor OfferPollGate {
    private(set) var waiting = 0
    private var isOpen = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func pass() async {
        guard !isOpen else { return }
        waiting += 1
        await withCheckedContinuation { waiters.append($0) }
    }

    func open() {
        isOpen = true
        for waiter in waiters { waiter.resume() }
        waiters = []
    }
}

/// Holds the first join-code polls until the gate opens.
private struct GatedTrustSender: NodeSignedRequestCapturing {
    let inner: any NodeSignedRequestCapturing
    let gate: OfferPollGate

    func sendCapturingSignedRequest(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeSignedResponse {
        if method == "GET", path.hasPrefix("/v1/trust/join-offers/") { await gate.pass() }
        return try await inner.sendCapturingSignedRequest(method: method, path: path, body: body, maximumResponseBytes: maximumResponseBytes)
    }
}
