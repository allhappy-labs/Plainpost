import Foundation
import XCTest
import PlainpostCore
import PlainpostNodeMailMode
import PlainpostNodeTransport
@testable import PlainpostService

/// The Mac's service follows its own Node: a status that lists a hosted state makes the words it
/// builds (account moves, refusals) say "Plainpost Sync" (P1-6 fix round 1, I2).
final class ServiceNodeWordingTests: XCTestCase {
    func testAHostedNodeStatusMakesTheServiceSayPlainpostSync() throws {
        let previous = PlainpostNodeWording.process
        defer { PlainpostNodeWording.process = previous }

        PlainpostServiceComposition.followNodeWording(try NodeSyncStatusResult(revision: "1", state: "ready", hosted: NodeSyncHostedState(state: "active")))
        XCTAssertEqual(PlainpostNodeWording.process, .hosted)
        let hosted = NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.nodeStillSyncing, email: "pat@example.test")
        XCTAssertEqual(hosted, "Plainpost Sync is still syncing pat@example.test for the first time. Move it again in a few minutes; you won’t need to sign in again.")
        XCTAssertEqual(MailIntentRouterRefusal.genericMessage, "Plainpost Sync didn’t make this change. Try again later.")

        PlainpostServiceComposition.followNodeWording(try NodeSyncStatusResult(revision: "1", state: "ready"))
        XCTAssertEqual(PlainpostNodeWording.process, .selfHost)
        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.nodeStillSyncing, email: "pat@example.test"),
                       "Your own server is still syncing pat@example.test for the first time. Move it again in a few minutes; you won’t need to sign in again.")
    }

    /// Final review I3: the service's own move refusals follow its Node too.
    func testTheServicesMoveRefusalsFollowTheWording() {
        let previous = PlainpostNodeWording.process
        defer { PlainpostNodeWording.process = previous }
        PlainpostNodeWording.process = .hosted
        XCTAssertEqual(ServiceNodeAccounts.alreadyMovingMessage, "This account is already moving to Plainpost Sync.")
        XCTAssertEqual(ServiceNodeAccounts.alreadyChangingMessage, "Plainpost Sync is already changing this account. Wait a minute, then try again.")
        PlainpostNodeWording.process = .selfHost
        XCTAssertEqual(ServiceNodeAccounts.alreadyMovingMessage, "This account is already moving to your own server.")
        XCTAssertEqual(ServiceNodeAccounts.alreadyChangingMessage, "Your own server is already changing this account. Wait a minute, then try again.")
    }
}
