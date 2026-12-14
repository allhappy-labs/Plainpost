import Foundation
import PlainpostAccountProtocol
import XCTest

/// "Badge and in-app counts are out of sync": a Sync Node push set the badge to the Node's whole
/// mailbox (376) while the iPhone lists only its recent mail (35). A push now counts from the
/// app's own last count.
final class NotificationBadgeLedgerTests: XCTestCase {
    func testNewMailCountsOneMoreThanTheAppsLastCount() {
        let ledger = Self.ledger()
        ledger.record(35)
        XCTAssertEqual(ledger.badge(forCategory: PlainpostNotificationKind.newMail.categoryIdentifier), 36)
        XCTAssertEqual(ledger.badge(forCategory: PlainpostNotificationKind.newMail.categoryIdentifier), 37)
        XCTAssertEqual(ledger.recorded, 37)
        // The app counts again: its number replaces the guess.
        ledger.record(36)
        XCTAssertEqual(ledger.recorded, 36)
    }

    func testOtherKindsLeaveTheBadge() {
        let ledger = Self.ledger()
        ledger.record(5)
        for kind in [PlainpostNotificationKind.followUpDue, .snoozeReturned, .scheduledSendSent, .serviceNotice] {
            XCTAssertNil(ledger.badge(forCategory: kind.categoryIdentifier))
        }
        XCTAssertNil(ledger.badge(forCategory: nil))
        XCTAssertEqual(ledger.recorded, 5)
    }

    func testWithoutTheAppsCountAPushLeavesTheBadge() {
        let ledger = Self.ledger()
        XCTAssertNil(ledger.badge(forCategory: PlainpostNotificationKind.newMail.categoryIdentifier))
        XCTAssertNil(ledger.recorded)
    }

    func testTheCountStaysWithinZeroAnd999() {
        let ledger = Self.ledger()
        ledger.record(999)
        XCTAssertEqual(ledger.countingNewMail(), 999)
        ledger.record(-3)
        XCTAssertEqual(ledger.recorded, 0)
    }

    func testAnUnreadableItemLeavesTheBadge() {
        let ledger = NotificationBadgeLedger(load: { Data("not a number".utf8) }, save: { _ in })
        XCTAssertNil(ledger.countingNewMail())
    }

    /// Scroll past the window, decision 6: a Node's push badges its unread inbox conversations, the
    /// number the app counts for that Node's accounts. The push shows the other accounts' part plus
    /// that badge (274 + 100 unread on the reported phone: the Node's part is replaced, not added to).
    func testANewMailPushFromANodeWithAPartShowsTheRestPlusItsBadge() {
        let ledger = Self.ledger()
        let node = "30000000-0000-4000-8000-000000000003"
        ledger.record(40, nodeParts: [node: 35])
        let newMail = PlainpostNotificationKind.newMail.categoryIdentifier
        XCTAssertEqual(ledger.badge(forCategory: newMail, nodeID: node.uppercased(), nodeBadge: 36), 41)
        // The next push from it: its new badge replaces its part again.
        XCTAssertEqual(ledger.badge(forCategory: newMail, nodeID: node, nodeBadge: 36), 41)
        XCTAssertEqual(ledger.recordedState, NotificationBadgeLedger.Record(total: 41, nodes: [node: 36]))
        // A Node mail read elsewhere: the push's lower badge lowers the count too.
        XCTAssertEqual(ledger.badge(forCategory: newMail, nodeID: node, nodeBadge: 30), 35)
    }

    func testAPushFromANodeWithoutAPartOrABadgeAddsOne() {
        let ledger = Self.ledger()
        ledger.record(40, nodeParts: ["30000000-0000-4000-8000-000000000003": 35])
        let newMail = PlainpostNotificationKind.newMail.categoryIdentifier
        // An older Node (its badge counts messages; the app recorded no part for it), or a Node of
        // several memberships here (the extension names none).
        XCTAssertEqual(ledger.badge(forCategory: newMail, nodeID: "30000000-0000-4000-8000-000000000009", nodeBadge: 376), 41)
        XCTAssertEqual(ledger.badge(forCategory: newMail, nodeID: nil, nodeBadge: 376), 42)
        // A push without a badge.
        XCTAssertEqual(ledger.badge(forCategory: newMail, nodeID: "30000000-0000-4000-8000-000000000003", nodeBadge: nil), 43)
        XCTAssertEqual(ledger.recordedState?.nodes, ["30000000-0000-4000-8000-000000000003": 35])
    }

    func testAnEarlierBuildsPlainCountReadsWithoutParts() {
        let ledger = NotificationBadgeLedger(load: { Data("35".utf8) }, save: { _ in })
        XCTAssertEqual(ledger.recordedState, NotificationBadgeLedger.Record(total: 35))
        XCTAssertEqual(ledger.countingNewMail(nodeID: "n", nodeBadge: 9), 36)
    }

    private static func ledger() -> NotificationBadgeLedger {
        final class Box: @unchecked Sendable { var data: Data? }
        let box = Box()
        return NotificationBadgeLedger(load: { box.data }, save: { box.data = $0 })
    }
}
