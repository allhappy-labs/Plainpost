import PlainpostNodeTransport
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostCoreNodeStore

/// The per-answer trust check (the Node-account design's 4.3 and 6.3; P6-h2's `NodeTrustSignal`): what each lane answer
/// asks of the device's trust monitor, for both shells.
final class CoreNodeTrustSignalsTests: XCTestCase {
    private let node = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

    func testA401ARemovalAndAMovedHeadSyncAtOnce() {
        for reason in [CoreAPIV1.NodeTrustSignalReason.unauthorized, .deviceRemoved, .trustHeadChanged] {
            XCTAssertEqual(CoreNodeTrustSignals.action(for: .init(nodeID: node, reason: reason), membershipNodeID: node), .sync, "\(reason)")
        }
    }

    func testAStatusHeadIsComparedAndAnUnreadableOneIgnored() throws {
        let digest = String(repeating: "A", count: 43)
        let signal = CoreAPIV1.NodeTrustSignal(nodeID: node.uppercased(), reason: .statusHead, commitDigest: digest, epoch: "1", revision: "3")
        let head = try NodeSyncTrustHead(commitDigest: digest, epoch: "1", revision: "3")
        XCTAssertEqual(CoreNodeTrustSignals.action(for: signal, membershipNodeID: node), .compare(head), "node IDs compare without case")
        XCTAssertEqual(CoreNodeTrustSignals.action(for: .init(nodeID: node, reason: .statusHead), membershipNodeID: node), .ignore)
    }

    func testAnotherNodesAnswerOrNoMembershipChangesNothing() {
        let signal = CoreAPIV1.NodeTrustSignal(nodeID: node, reason: .deviceRemoved)
        XCTAssertEqual(CoreNodeTrustSignals.action(for: signal, membershipNodeID: "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee"), .ignore)
        XCTAssertEqual(CoreNodeTrustSignals.action(for: signal, membershipNodeID: nil), .ignore)
    }
}
