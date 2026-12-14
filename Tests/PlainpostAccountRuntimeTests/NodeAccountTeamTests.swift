import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport
import PlainpostServiceIPC

/// Trust v2's people and roles on a team chain (team-foundations design §2.3-2.4, Q1 c), end to end against the fake
/// Node: an admin admits a new person, a member admits and removes only their own devices with an admin notice, an admin
/// changes roles keeping one admin, erase is admin only, and a change a newer Plainpost made reads as "update required".
final class NodeAccountTeamTests: XCTestCase {
    private func runner(_ device: NodeAccountTestDevice) -> NodeAccountTrustActions {
        NodeAccountTrustActions(environment: .init(
            credentials: device.credentials, nodeAccounts: device.nodeAccounts, endpointStore: device.endpointStore,
            profileStore: device.profileStore, platform: device.platform, createsIdentity: true,
            transportClient: device.tls, trustSender: { try device.transport() },
            now: { [node = device.node] in node.now }, requestWaitMilliseconds: 0, requestWaitRounds: 1
        ))
    }

    /// An admin's Mac on a team chain, and a member (another person) on an Android-like platform's stand-in, an iPhone.
    private func team() async throws -> (node: FakeAccountNode, admin: NodeAccountTestDevice, member: NodeAccountTestDevice, memberID: AccountDeviceID) {
        let node = FakeAccountNode()
        let admin = try NodeAccountTestDevice(node: node, platform: .macos)
        _ = try await admin.genesis(label: "Admin's Mac", audience: .team)
        let member = try NodeAccountTestDevice(node: node, platform: .ios)
        let memberID = try await admin.admit(member, label: "Member's iPhone", admission: .newPerson(role: AccountTrustV2.roleMember))
        _ = try await admin.sync().synchronize()
        return (node, admin, member, memberID)
    }

    private func removal(_ device: NodeAccountTestDevice) throws -> NodeAccountDeviceRemoval {
        NodeAccountDeviceRemoval(trust: try device.trust(), authority: NodeTrustAuthorityRemote(sync: try device.sync()), deviceID: try device.membership().deviceID)
    }

    private func roles(_ device: NodeAccountTestDevice) throws -> NodeAccountRoleChange {
        NodeAccountRoleChange(trust: try device.trust(), authority: NodeTrustAuthorityRemote(sync: try device.sync()), deviceID: try device.membership().deviceID)
    }

    func testAnAdminAdmitsANewPersonAsMember() async throws {
        let (node, admin, _, memberID) = try await team()
        let head = try XCTUnwrap(node.head)
        let adminRecord = try XCTUnwrap(head.member(try admin.membership().deviceID))
        let memberRecord = try XCTUnwrap(head.member(memberID))
        XCTAssertNotEqual(memberRecord.personID, adminRecord.personID)
        XCTAssertEqual(memberRecord.role, "member")
        XCTAssertEqual(head.policy.audience, .team)
    }

    /// Q1 c: a member admits a device for their own person with their role; every admin is told.
    func testAMemberAdmitsTheirOwnDeviceAndAdminsAreTold() async throws {
        let (node, admin, member, memberID) = try await team()
        let laptop = try NodeAccountTestDevice(node: node, platform: .macos)
        let laptopID = try await member.admit(laptop, label: "Member's Mac")
        let head = try XCTUnwrap(node.head)
        XCTAssertEqual(head.member(laptopID)?.personID, head.member(memberID)?.personID)
        XCTAssertEqual(head.member(laptopID)?.role, "member")

        guard case .advanced(_, let notices) = try await admin.sync().synchronize() else { return XCTFail("the admin saw nothing") }
        guard case .addedByMember(let added, let platform, let label, let signer, _, _)? = notices.first else { return XCTFail("\(notices)") }
        XCTAssertEqual(added, laptopID)
        XCTAssertEqual(platform, "macos")
        XCTAssertEqual(label, "Member's Mac")
        XCTAssertEqual(signer, memberID)
        // The admin undoes it with an ordinary removal.
        try await removal(admin).remove(laptopID) { true }
        XCTAssertNil(node.head?.member(laptopID))
        // A member's other devices aren't told: only admins are.
        let memberNotices = try member.nodeAccounts.activeNotices()
        XCTAssertFalse(memberNotices.contains { if case .addedByMember = $0 { true } else { false } })
    }

    /// A device is shown only its own person's recovery key: never another person's, and none when the head doesn't hold
    /// the device (or, asked for no device, when the account has several people).
    func testARecoveryKeyStatusIsOnlyThisDevicesPersons() async throws {
        let (_, admin, member, memberID) = try await team()
        let key = try RecoveryKey.generate()
        let adminTrust = try admin.trust()
        let entry = try await adminTrust.makeRecoveryMemberAdmission(recoveryDeviceID: key.deviceID, recovery: key.identity, authenticationConfirmed: true)
        _ = try await admin.sync().submit(entry)
        _ = try await member.sync().synchronize()
        let accountID = try admin.membership().accountID
        let adminID = try admin.membership().deviceID

        XCTAssertEqual(try admin.credentials.loadRecoveryKeyStatus(for: accountID, deviceID: adminID)?.deviceID, key.deviceID)
        let memberHead = try member.credentials.loadCurrentTrustHead(for: accountID)
        XCTAssertNotNil(memberHead?.member(key.deviceID), "the member's device holds the head with the admin's key")
        XCTAssertNil(try member.credentials.loadRecoveryKeyStatus(for: accountID, deviceID: memberID), "the admin's key is not the member's")
        XCTAssertNil(try member.credentials.loadRecoveryKeyStatus(for: accountID, deviceID: AccountDeviceID("0dead000-0000-4000-8000-000000000001")), "a device the head doesn't hold")
        XCTAssertNil(try member.credentials.loadRecoveryKeyStatus(for: accountID), "two people: no only person")
    }

    func testAMemberRemovesOnlyTheirOwnPersonsDevices() async throws {
        let (node, admin, member, _) = try await team()
        let adminID = try admin.membership().deviceID
        await expectNodeAccountError(NodeAccountDeviceRemoval.Failure.notPermitted) { try await self.removal(member).remove(adminID) { true } }
        XCTAssertNotNil(node.head?.member(adminID))
        // Their own other device goes.
        let tablet = try NodeAccountTestDevice(node: node, platform: .ios)
        let tabletID = try await member.admit(tablet, label: "Member's iPad")
        try await removal(member).remove(tabletID) { true }
        XCTAssertNil(node.head?.member(tabletID))
        // And a forged removal of another person's device is refused by the chain on the Node too.
        let candidate = try? await member.trust().makeRemovalCandidate(adminID)
        XCTAssertNil(candidate, "the device's own verifier refuses to build it")
    }

    func testAnAdminChangesARoleAndNeverLeavesNoAdmin() async throws {
        let (node, admin, member, memberID) = try await team()
        let adminID = try admin.membership().deviceID
        // The only admin can't demote themselves.
        await expectNodeAccountError(NodeAccountRoleChange.Failure.lastAdmin) { try await self.roles(admin).change(adminID, to: "member") { true } }
        // A member can't change roles.
        await expectNodeAccountError(NodeAccountRoleChange.Failure.notAdmin) { try await self.roles(member).change(memberID, to: "admin") { true } }
        let head = try await roles(admin).change(memberID, to: "admin") { true }
        XCTAssertEqual(head.member(memberID)?.role, "admin")
        XCTAssertEqual(head.transition.kind, "role-change")
        XCTAssertEqual(node.head, head)
        // The member's device hears of its new role and now may erase.
        guard case .advanced(_, let notices) = try await member.sync().synchronize(), case .roleChanged(_, "admin", let signer, _, _)? = notices.first else { return XCTFail("no role notice") }
        XCTAssertEqual(signer, adminID)
        // With two admins, the first may step down.
        let after = try await roles(admin).change(adminID, to: "member") { true }
        XCTAssertEqual(after.member(adminID)?.role, "member")
    }

    /// Erase authorization is admin only (§2.4); a member is told why, and nothing reaches the Node.
    func testEraseIsAdminOnly() async throws {
        let (node, admin, member, _) = try await team()
        let memberRunner = runner(member)
        let state = try await memberRunner.performNodeTrustCommand(.state).state
        XCTAssertEqual(state.role, "member")
        XCTAssertFalse(state.isAdmin)
        XCTAssertEqual(state.devices.first { !$0.isThisDevice }?.role, "admin")
        XCTAssertEqual(state.devices.first { !$0.isThisDevice }?.isSamePerson, false)
        let sent = node.requests.count
        let reply = try await memberRunner.performNodeTrustCommand(.erase(confirmation: NodeAccountTrustActions.eraseConfirmation, authenticated: true))
        XCTAssertEqual(reply.failure, .notAdmin)
        let authorization = try await memberRunner.performNodeTrustCommand(.eraseAuthorization)
        XCTAssertEqual(authorization.failure, .notAdmin)
        XCTAssertEqual(node.requests.count, sent, "nothing went to the Node")
        let adminState = try await runner(admin).performNodeTrustCommand(.state).state
        XCTAssertTrue(adminState.isAdmin)
    }

    /// Account data export is admin only (owner decision 2026-11-20): a member's request never reaches the Node, and a
    /// Node's 403 (a role this device hasn't seen change yet) is `notAdmin` too, not "unavailable".
    func testDataExportIsAdminOnly() async throws {
        let (node, admin, member, _) = try await team()
        node.features = [NodeSyncCapabilities.dataExport]
        let sent = node.requests.count
        let refused = try await runner(member).performNodeTrustCommand(.dataExport)
        XCTAssertEqual(refused.failure, .notAdmin)
        XCTAssertEqual(node.requests.count, sent, "nothing went to the Node")

        node.answers["GET /v1/account/data-export"] = (403, Data(#"{"category":"unauthorized"}"#.utf8))
        let forbidden = try await runner(admin).performNodeTrustCommand(.dataExport)
        XCTAssertEqual(forbidden.failure, .notAdmin)
    }

    /// Only admin-only routes read a 403 as the role being refused: search settings are open to members, so a Node's
    /// 403 there is an ordinary refusal, never the admin-only reason.
    func testA403OnAMemberRouteIsNotTheAdminOnlyReason() async throws {
        let (node, _, member, _) = try await team()
        node.features = [NodeSyncCapabilities.searchSettings]
        node.answers["GET /v1/search/settings"] = (403, Data(#"{"category":"unauthorized"}"#.utf8))
        let reply = try await runner(member).performNodeTrustCommand(.searchSettings)
        XCTAssertEqual(reply.failure, .unavailable)
    }

    /// A change a newer Plainpost made (a member of a key suite this build doesn't know signs a state) is "update
    /// required": the device stays at its head and never calls it tampering.
    func testAChangeSignedUnderAnUnknownSuiteIsUpdateRequired() async throws {
        let (node, admin, _, _) = try await team()
        let head = try XCTUnwrap(node.head)
        let identity = try XCTUnwrap(admin.credentials.loadExistingDeviceIdentity())
        let adminID = try admin.membership().deviceID
        let adminRecord = try XCTUnwrap(head.member(adminID))
        // The admin's newer build admitted a device of the admin's person with a suite this build doesn't know.
        let futureID = try AccountDeviceID("5e5e5e5e-0000-4000-8000-000000000005")
        let unsigned = AccountTrustRecordV2(
            accountID: head.accountID, epoch: head.epoch, revision: try AccountTrustBuilderV2.nextRevision(head.revision), deviceID: futureID,
            personID: adminRecord.personID, kind: "device", platform: "macos", role: adminRecord.role, suite: "pq-v2",
            signingKey: Data(repeating: 7, count: 1200), agreementKey: Data(repeating: 8, count: 1200), signerDeviceID: adminID, signature: Data(count: 64)
        )
        let future = try AccountTrustBuilderV2.resigned(unsigned, revision: unsigned.revision, role: unsigned.role, signerDeviceID: adminID, sign: { try identity.signature(for: $0) })
        let admitted = try AccountTrustBuilderV2.successor(of: head, kind: "admission", members: head.members + [future], targets: [futureID], priorOf: [], evidenceDigest: nil, signerDeviceID: adminID, sign: { try identity.signature(for: $0) })
        // Then that device signed a removal; its signature is one this build can't read.
        let removalTarget = try XCTUnwrap(admitted.members.first { $0.kind == "device" && $0.deviceID != futureID && $0.deviceID != adminID }).deviceID
        let removal = try AccountTrustBuilderV2.successor(of: admitted, kind: "revocation", members: admitted.members.filter { $0.deviceID != removalTarget }, targets: [removalTarget], priorOf: [removalTarget], evidenceDigest: nil, signerDeviceID: futureID, sign: { _ in Data(repeating: 9, count: 64) })
        // The admission (no evidence) a device refuses anyway; append both as the newer Node ordered them, and check
        // the second alone from a chain that took the first.
        var chain = try AccountTrustChainV2(checkpoint: AccountTrustCheckpointV2(accountID: head.accountID, epoch: head.epoch, revision: head.revision, commitDigest: head.commitDigest, policy: head.policy), head: head)
        _ = try chain.append(admitted)
        XCTAssertThrowsError(try AccountTrustCoordinator.append(try NodeTrustHistoryEntryV2(state: removal, evidence: nil), to: &chain)) { error in
            XCTAssertEqual(error as? AccountTrustUpdateRequired, AccountTrustUpdateRequired(revision: removal.revision.value))
        }
        // The Node's own refusal of such a change reads the same way.
        XCTAssertEqual(NodeTrustClient.error(for: try NodeTrustProblemV1.decode(Data(#"{"code":"update-required","kind":"node.trust-problem.v1"}"#.utf8)), status: 422), .updateRequired)
        XCTAssertEqual(NodeAccountTrustActions.failure(for: AccountTrustUpdateRequired(revision: 3)), .updateRequired)
        XCTAssertEqual(NodeAccountTrustActions.failure(for: NodeTrustClientError.updateRequired), .updateRequired)
    }
}
