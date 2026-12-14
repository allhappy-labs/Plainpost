import XCTest
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
@testable import PlainpostNodeMailMode

/// The Node's copy of a local account is the one with its address, whatever its case or spacing.
final class NodeAccountSwitchTests: XCTestCase {
    private func node(_ identity: String, byte: UInt8) -> NodeMailAccount {
        NodeMailAccount(logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: byte, count: 32))!, providerIdentity: identity,
                        providerKind: "generic", isPrimary: false, state: .ready, mailboxes: [])
    }

    func testTheNodeCopyMatchesTheAddressIgnoringCaseAndSpace() throws {
        let copy = node("  Pat@Example.TEST ", byte: 1)
        XCTAssertEqual(try NodeAccountSwitch.nodeAccount(for: EmailAddress("pat@example.test"), in: [copy, node("sam@example.test", byte: 2)]), copy)
        XCTAssertThrowsError(try NodeAccountSwitch.nodeAccount(for: EmailAddress("lee@example.test"), in: [copy])) {
            XCTAssertEqual($0 as? NodeAccountSwitch.Failure, .accountNotOnNode(email: "lee@example.test"))
        }
        XCTAssertThrowsError(try NodeAccountSwitch.nodeAccount(for: EmailAddress("pat@example.test"), in: [copy, node("pat@example.test", byte: 3)])) {
            XCTAssertEqual($0 as? NodeAccountSwitch.Failure, .ambiguousAccount(email: "pat@example.test"))
        }
    }

    func testMessagesNameThisDevice() {
        let message = NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.passwordMissing, email: "pat@example.test")
        XCTAssertTrue(message.hasPrefix("This \(ThisDevice.name) has no saved password"), message)
        XCTAssertNil(NodeAccountMoveMessages.reportCode(for: NodeAccountSwitch.Failure.accountNotOnNode(email: "pat@example.test")))
    }
}
