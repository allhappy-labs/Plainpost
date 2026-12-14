@testable import PlainpostAgent
import XCTest

final class AgentToolContextTests: XCTestCase {
    func testUnknownIDsAreRefused() {
        let context = AgentToolContext(knownIDs: ["m1"], scope: nil)
        XCTAssertNoThrow(try context.requireKnown(["m1"]))
        XCTAssertThrowsError(try context.requireKnown(["m1", "m9"])) { error in
            XCTAssertEqual((error as? AgentToolError)?.code, "unknown_id")
        }
    }

    func testScopeLimitsIDsOnlyWhenSet() {
        let scoped = AgentToolContext(knownIDs: ["m1", "m2"], scope: AgentScope(key: "k", title: "T", messageIDs: ["m1"]))
        XCTAssertNoThrow(try scoped.requireInScope(["m1"]))
        XCTAssertThrowsError(try scoped.requireInScope(["m2"])) { error in
            XCTAssertEqual((error as? AgentToolError)?.code, "out_of_scope")
        }
        XCTAssertNoThrow(try AgentToolContext(knownIDs: [], scope: nil).requireInScope(["anything"]))
    }

    func testToolErrorsPrintAsJSONForTheModel() {
        XCTAssertEqual(AgentToolError.unknownID(["m9"]).json.compactString,
                       #"{"error":"unknown_id","message":"These IDs did not come from an earlier tool result: m9"}"#)
    }
}
