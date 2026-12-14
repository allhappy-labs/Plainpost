import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime

/// The `memberships.v2` layout (team-foundations design §4.4): a device holds one membership per tenant, each with its
/// own items, and one of them is the active one its Node client serves and its Sync Node page shows.
final class NodeAccountStoreMembershipsTests: XCTestCase {
    private static let personal = "11111111-1111-4111-8111-111111111111"
    private static let team = "22222222-2222-4222-8222-222222222222"
    private static let personalNode = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
    private static let teamNode = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

    private func membership(
        account: String, node: String, device: String = UUID().uuidString.lowercased(), removed: Bool = false, role: String? = "admin"
    ) throws -> NodeAccountMembership {
        try NodeAccountMembership(
            accountID: PlainpostAccountID(account), deviceID: AccountDeviceID(device), platform: .macos,
            nodeID: AccountDeviceID(node), nodeSigningKeyDigest: Data(repeating: 7, count: 32),
            trustEpoch: AccountTrustEpoch(wire: "1"), label: "Mac", removed: removed,
            personID: AccountPersonID(UUID().uuidString.lowercased()), role: role)
    }

    private func store(_ backing: InMemoryAccountSecretStore = InMemoryAccountSecretStore()) -> NodeAccountStore {
        NodeAccountStore(secretStore: backing, service: "test.node-account.memberships")
    }

    func testTwoMembershipsAreKeptSideBySideUnderTheirOwnAccountIDs() throws {
        let backing = InMemoryAccountSecretStore()
        let store = store(backing)
        let personal = try membership(account: Self.personal, node: Self.personalNode)
        let team = try membership(account: Self.team, node: Self.teamNode, role: "member")
        try store.saveMembership(personal)
        try store.saveMembership(team)

        XCTAssertEqual(try store.loadMemberships(), [personal, team], "oldest first")
        XCTAssertEqual(try store.loadMembership(accountID: team.accountID), team)
        XCTAssertEqual(try store.loadMembership(nodeAccountID: Self.personal), personal)
        XCTAssertNil(try store.loadMembership(nodeAccountID: "not-an-account"))
        XCTAssertEqual(try store.loadActiveMembership(), personal, "the oldest live one")
        XCTAssertEqual(team.role, "member")

        // The layout: the list of account IDs, and each membership's item under its own ID.
        let list = try XCTUnwrap(backing.load(AccountSecretKey(service: "test.node-account.memberships", account: "memberships.v2")))
        XCTAssertEqual(try JSONDecoder().decode([String].self, from: list.value), [Self.personal, Self.team])
        XCTAssertNotNil(try backing.load(AccountSecretKey(service: "test.node-account.memberships", account: "membership.v2.\(Self.team)")))

        // A store over the same Keychain reads the same list (the Mac app and its service).
        XCTAssertEqual(try self.store(backing).loadMemberships(), [personal, team])
    }

    func testPerMembershipItemsStayWithTheirMembership() throws {
        let store = store()
        let personal = try membership(account: Self.personal, node: Self.personalNode)
        let team = try membership(account: Self.team, node: Self.teamNode)
        try store.saveMembership(personal)
        try store.saveMembership(team)
        let device = try AccountDeviceID("cccccccc-cccc-4ccc-8ccc-cccccccccccc")

        try store.mergeLabels([device: "Team iPad"], accountID: team.accountID)
        try store.recordNotices([.removedBySetupTool(deviceID: device, revision: 4)], through: 4, accountID: team.accountID)
        XCTAssertEqual(try store.loadLabels(accountID: team.accountID), [device: "Team iPad"])
        XCTAssertEqual(try store.loadLabels(accountID: personal.accountID), [:])
        XCTAssertEqual(try store.loadNotices(accountID: team.accountID).count, 1)
        XCTAssertEqual(try store.loadNotices(accountID: personal.accountID), [])
        XCTAssertEqual(try store.noticeHighWater(accountID: team.accountID), 4)
        XCTAssertEqual(try store.noticeHighWater(accountID: personal.accountID), 0)

        // A removal ends only its own membership; the active one moves to the live one.
        try store.markRemoved(accountID: personal.accountID, deviceID: personal.deviceID)
        XCTAssertEqual(try store.loadMembership(accountID: personal.accountID)?.removed, true)
        XCTAssertEqual(try store.loadMembership(accountID: team.accountID)?.removed, false)
        XCTAssertEqual(try store.loadActiveMembership()?.accountID, team.accountID)
        XCTAssertEqual(try store.loadEndReason(accountID: personal.accountID), .removed)
        XCTAssertNil(try store.loadEndReason(accountID: team.accountID))

        // Forgetting one leaves the other's items.
        try store.removeMembership(accountID: team.accountID)
        XCTAssertEqual(try store.loadMemberships().map(\.accountID), [personal.accountID])
        XCTAssertEqual(try store.loadLabels(accountID: team.accountID), [:])
        XCTAssertEqual(try store.loadNotices(accountID: team.accountID), [])
        XCTAssertEqual(try store.loadActiveMembership()?.accountID, personal.accountID, "only an ended one: the page says why")
    }

    func testTheSameAccountUnderAnotherDeviceIsRefusedWhileLive() throws {
        let store = store()
        let first = try membership(account: Self.personal, node: Self.personalNode)
        try store.saveMembership(first)
        XCTAssertThrowsError(try store.saveMembership(try membership(account: Self.personal, node: Self.personalNode)))
        try store.markRemoved(accountID: first.accountID, deviceID: first.deviceID)
        let again = try membership(account: Self.personal, node: Self.personalNode)
        try store.saveMembership(again)
        XCTAssertEqual(try store.loadMemberships(), [again], "a removed device joins its account again in place")
    }

    func testALiveMembershipReplacesTheEndedOnesOfItsNode() throws {
        let store = store()
        let erased = try membership(account: Self.personal, node: Self.personalNode)
        let team = try membership(account: Self.team, node: Self.teamNode)
        try store.saveMembership(erased)
        try store.saveMembership(team)
        try store.markErased(accountID: erased.accountID, deviceID: erased.deviceID)
        XCTAssertEqual(try store.loadEndReason(accountID: erased.accountID), .erased)

        // The same Node set up again under a new account: the ended membership of that Node goes.
        let fresh = try membership(account: "33333333-3333-4333-8333-333333333333", node: Self.personalNode)
        try store.saveMembership(fresh)
        XCTAssertEqual(try store.loadMemberships().map(\.accountID), [team.accountID, fresh.accountID])
        XCTAssertNil(try store.loadEndReason(accountID: erased.accountID))
    }

    func testRemovingTheLastMembershipForgetsTheDevicesSetupItemsAndKeepsALeave() throws {
        let store = store()
        let personal = try membership(account: Self.personal, node: Self.personalNode)
        let team = try membership(account: Self.team, node: Self.teamNode)
        try store.saveMembership(personal)
        try store.saveMembership(team)
        try store.recordMissingMembership(nodeBackedAccounts: 2)
        try store.recordLeave()

        try store.removeMembership(accountID: personal.accountID)
        XCTAssertNotNil(try store.loadMissingMembership(), "another membership remains: the device's items stay")
        try store.removeMembership(accountID: team.accountID)
        XCTAssertNil(try store.loadMissingMembership())
        XCTAssertTrue(try store.hasLeft(), "the release that follows the leave still runs")
        XCTAssertEqual(try store.loadMemberships(), [])
    }

    func testTheListIsCapped() throws {
        let store = store()
        for index in 0 ..< NodeAccountStore.maximumMemberships {
            try store.saveMembership(try membership(
                account: String(format: "%08x-0000-4000-8000-000000000000", index), node: String(format: "%08x-1111-4111-8111-111111111111", index)))
        }
        XCTAssertThrowsError(try store.saveMembership(try membership(account: Self.team, node: Self.teamNode)))
    }

    func testActiveIsTheOldestLiveOneElseTheNewestEnded() throws {
        let a = try membership(account: Self.personal, node: Self.personalNode, removed: true)
        let b = try membership(account: Self.team, node: Self.teamNode, removed: true)
        let c = try membership(account: "33333333-3333-4333-8333-333333333333", node: "dddddddd-dddd-4ddd-8ddd-dddddddddddd")
        XCTAssertNil(NodeAccountStore.active(in: []))
        XCTAssertEqual(NodeAccountStore.active(in: [a, b]), b)
        XCTAssertEqual(NodeAccountStore.active(in: [a, c, b]), c)
    }

    /// The person ID and role go with the membership, and a zero person ID is refused.
    func testTheMembershipKeepsItsPersonAndRole() throws {
        let personal = try membership(account: Self.personal, node: Self.personalNode, role: "admin")
        let decoded = try JSONDecoder().decode(NodeAccountMembership.self, from: JSONEncoder().encode(personal))
        XCTAssertEqual(decoded, personal)
        XCTAssertNotNil(decoded.personID)
        XCTAssertThrowsError(try NodeAccountMembership(
            accountID: personal.accountID, deviceID: personal.deviceID, platform: .macos, nodeID: personal.nodeID,
            nodeSigningKeyDigest: personal.nodeSigningKeyDigest, trustEpoch: personal.trustEpoch, label: "Mac", personID: .zero))
    }
}
