import XCTest
@testable import PlainpostUI

final class MobileNavigatorScheduledRoutesTests: XCTestCase {
    func testPoppingScheduledOrRemindersHasNoSideEffects() {
        var navigator = MobileNavigator()
        _ = navigator.applySystemPath([.scheduled])
        XCTAssertEqual(navigator.applySystemPath([]), [])
        _ = navigator.applySystemPath([.reminders])
        XCTAssertEqual(navigator.applySystemPath([]), [])
    }

    func testAConversationOpenedFromRemindersStacksAboveItAndBackReturnsThere() {
        var navigator = MobileNavigator()
        _ = navigator.applySystemPath([.reminders])
        navigator.reconcile(destination: .allInboxes, route: .reader(messageID: "m1", returnContext: .mailbox(destination: .allInboxes)))
        XCTAssertEqual(navigator.path, [.reminders, .conversation(messageID: "m1")])
        XCTAssertEqual(navigator.applySystemPath([.reminders]), [.returnFromConversation])
        navigator.reconcile(destination: .allInboxes, route: .list(.mailbox(destination: .allInboxes)))
        XCTAssertEqual(navigator.path, [.reminders])
    }

    func testAScheduledScreenIsNotReplacedByAListRoute() {
        var navigator = MobileNavigator()
        _ = navigator.applySystemPath([.scheduled])
        navigator.reconcile(destination: .allInboxes, route: .list(.mailbox(destination: .allInboxes)))
        XCTAssertEqual(navigator.path, [.scheduled])
    }
}
