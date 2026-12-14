import XCTest
import PlainpostCore
import PlainpostNodeMailMode
@testable import PlainpostService
import PlainpostServiceIPC

final class NodeDraftUploadMappingTests: XCTestCase {
    func testOnlyANodeConfirmationIsConfirmed() {
        typealias Ops = PlainpostServiceOperations
        XCTAssertEqual(Ops.nodeDraftUploadResult(draftID: "d", outcome: .confirmed, route: .node).state, .confirmed)
        XCTAssertEqual(Ops.nodeDraftUploadResult(draftID: "d", outcome: .confirmed, route: nil).state, .confirmed)
        XCTAssertEqual(Ops.nodeDraftUploadResult(draftID: "d", outcome: .confirmed, route: .direct).state, .nodeUnreachable,
                       "a fallback save reached the provider, not the Node")
        XCTAssertEqual(Ops.nodeDraftUploadResult(draftID: "d", outcome: .waitingForNode, route: nil).state, .nodeUnreachable)
        let failed = Ops.nodeDraftUploadResult(draftID: "d", outcome: .failed("Refused"), route: .node)
        XCTAssertEqual(failed.state, .failed)
        XCTAssertEqual(failed.message, "Refused")
        XCTAssertEqual(Ops.nodeDraftUploadResult(draftID: "d", outcome: .uncertain, route: .node).state, .failed)
        let saving = Ops.nodeDraftUploadResult(draftID: "d", outcome: .waitingForNode, route: .node, state: .admitted)
        XCTAssertEqual(saving.state, .failed, "taken but still saving is not unreachable")
        XCTAssertEqual(saving.message, "Your own server is still saving this message. Try again in a moment.")
    }
}
