import PlainpostCore
import PlainpostNodeMailMode
import XCTest

/// The iPhone's bridge and the Mac's service answer the account rows from one function.
final class DeviceNodeAccountStatesTests: XCTestCase {
    private func source(_ id: String, node: Bool, fallback: Bool = false) throws -> AccountMailSource {
        let direct = try AccountMailSource(accountID: AccountID(id), kind: .direct, mode: nil, nodeID: nil,
                                           logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        guard node else { return direct }
        let backed = direct.nodeBacked(nodeID: "00112233-4455-6677-8899-aabbccddeeff",
                                           logicalMailboxID: String(repeating: "A", count: 43), providerIdentity: "\(id)@example.test")
        return fallback ? backed.withMode(.fallback) : backed
    }

    func testNodeAccountsFollowTheMirrorAndAnUnlistedOneSaysSo() throws {
        // An account in fallback syncs with its provider here: no Node state.
        let sources = [try source("direct", node: false), try source("node", node: true), try source("gone", node: true),
                       try source("fallback", node: true, fallback: true)]
        XCTAssertEqual(
            DeviceNodeAccountStates.states(sources: sources, reachable: true, unlisted: [AccountID("gone"), AccountID("direct")]),
            [AccountID("node"): .ready, AccountID("gone"): .noLongerOnSyncNode]
        )
        XCTAssertEqual(
            DeviceNodeAccountStates.states(sources: sources, reachable: false, unlisted: []),
            [AccountID("node"): .unreachable, AccountID("gone"): .unreachable]
        )
    }

    /// An account the Node holds but can't serve (issue #68) says so while the Node answers. A Node that doesn't
    /// answer is said first, an unlisted account stays unlisted, and an account in fallback or a Direct one has no
    /// Node state.
    func testAnAccountTheNodeCannotServeSaysSo() throws {
        let sources = [try source("direct", node: false), try source("node", node: true), try source("stuck", node: true),
                       try source("gone", node: true), try source("fallback", node: true, fallback: true)]
        let unavailable: Set<AccountID> = [AccountID("stuck"), AccountID("gone"), AccountID("fallback"), AccountID("direct")]
        XCTAssertEqual(
            DeviceNodeAccountStates.states(sources: sources, reachable: true, unlisted: [AccountID("gone")], unavailable: unavailable),
            [AccountID("node"): .ready, AccountID("stuck"): .unavailableOnSyncNode, AccountID("gone"): .noLongerOnSyncNode]
        )
        XCTAssertEqual(
            DeviceNodeAccountStates.states(sources: sources, reachable: false, unlisted: [], unavailable: unavailable),
            [AccountID("node"): .unreachable, AccountID("stuck"): .unreachable, AccountID("gone"): .unreachable]
        )
    }
}
