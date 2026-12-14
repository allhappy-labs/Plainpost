import Foundation
import XCTest
@testable import PlainpostServiceIPC

/// The status line's status. Since P6-h2 the app reads it from the core (`NodeClientStatus` through its reader core),
/// so it no longer crosses XPC: the route and its DTO are gone.
final class NodeMailModeStatusTests: XCTestCase {
    func testStateRawValuesAreStable() {
        XCTAssertEqual(PlainpostNodeMailModeStatus.State.reconnectRequired.rawValue, "reconnect_required")
        XCTAssertEqual(PlainpostNodeMailModeStatus.State.connectedDirectly.rawValue, "connected_directly")
        XCTAssertEqual(PlainpostNodeMailModeStatus.State.updateRequired.rawValue, "update_required")
        XCTAssertEqual(PlainpostNodeMailModeStatus.State.noNode.rawValue, "no_node")
        XCTAssertEqual(PlainpostNodeMailModeStatus.State.clockWrong.rawValue, "clock_wrong")
        XCTAssertEqual(PlainpostNodeMailModeStatus.State.appUpdateRequired.rawValue, "app_update_required")
    }

    func testDescriptionContainsNoIdentity() {
        let status = PlainpostNodeMailModeStatus(state: .connectedDirectly, nodeBackedAccountCount: 1, waitingIntentCount: 3)
        for text in [String(describing: status), String(reflecting: status)] {
            XCTAssertTrue(text.contains("connected_directly"), text)
            for forbidden in ["@", "node_id", "nodeID", "logical", "provider", "token", "password", "path", "/"] {
                XCTAssertFalse(text.contains(forbidden), "\(forbidden) in \(text)")
            }
        }
        let fields = Mirror(reflecting: status).children.compactMap(\.label).sorted()
        XCTAssertEqual(fields, ["nodeBackedAccountCount", "state", "waitingIntentCount"])
    }

    func testTheXPCStatusRouteIsGone() {
        XCTAssertFalse(PlainpostServiceMethod.allCases.map(\.rawValue).contains("nodeMailModeStatus"))
        let interface = PlainpostServiceXPCInterface.make()
        XCTAssertFalse(protocol_getMethodDescription(interface.protocol, NSSelectorFromString("nodeMailModeStatusWithReply:"), true, true).name != nil)
    }
}
