import Foundation
@testable import PlainpostDB
import XCTest

/// An approval queue write (agent-actions #71) logs `approvalChanged`: the replay posts the `operations` scope, which
/// reloads both apps' approval queues, and names no operation (its IDs are approvals). Shared by both apps.
final class ApprovalChangeSignalTests: XCTestCase {
    func testAnApprovalChangeSignalsOperationsAndNamesNoOperation() {
        let set = MailChangeSet.replaying([
            CoreChangeEntry(seq: 1, kind: CoreChangeKind.approvalChanged, ids: ["ea3addeb-4a68-59e2-8c85-3e8ad44bdd04"],
                            created: Date(timeIntervalSince1970: 1_795_000_000)),
        ])
        XCTAssertEqual(set.scopes, [.operations])
        XCTAssertEqual(set.unnamedScopes, [], "the undo ledger and the journal markers have nothing to reload")
        XCTAssertEqual(set.operationIDs, [])
        XCTAssertTrue(set.kinds.contains(CoreChangeKind.approvalChanged))
        XCTAssertEqual(CoreChangeReplayer.scope(of: CoreChangeKind.approvalChanged), .operations)
    }
}
