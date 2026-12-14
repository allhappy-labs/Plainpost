@testable import PlainpostRootAuthorityCore
import XCTest

final class RootAuthorityCommandRoutingTests: XCTestCase {
    func testFixedAccountAndSessionCommandsSelectOnlyTheirCompileTimeIdentities() {
        XCTAssertEqual(RootAuthorityCommandRouting.keyCommand("diagnose"), .init(operation: .diagnose, identity: .account))
        XCTAssertEqual(RootAuthorityCommandRouting.keyCommand("inspect"), .init(operation: .inspect, identity: .account))
        XCTAssertEqual(RootAuthorityCommandRouting.keyCommand("create"), .init(operation: .create, identity: .account))
        XCTAssertEqual(RootAuthorityCommandRouting.keyCommand("self-test"), .init(operation: .selfTest, identity: .account))
        XCTAssertEqual(RootAuthorityCommandRouting.keyCommand("diagnose-session"), .init(operation: .diagnose, identity: .session))
        XCTAssertEqual(RootAuthorityCommandRouting.keyCommand("inspect-session"), .init(operation: .inspect, identity: .session))
        XCTAssertEqual(RootAuthorityCommandRouting.keyCommand("create-session"), .init(operation: .create, identity: .session))
        XCTAssertEqual(RootAuthorityCommandRouting.keyCommand("self-test-session"), .init(operation: .selfTest, identity: .session))
        XCTAssertNil(RootAuthorityCommandRouting.keyCommand("inspect-arbitrary-tag"))
        XCTAssertNil(RootAuthorityCommandRouting.keyCommand("create-session-other"))
    }
}
