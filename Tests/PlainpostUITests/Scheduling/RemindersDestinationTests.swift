import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

final class RemindersDestinationTests: XCTestCase {
    func testRemindersIsAScheduledMailDestination() {
        XCTAssertEqual(PlainpostDestination.reminders.workAreaKind, .scheduledMail)
        XCTAssertFalse(PlainpostDestination.reminders.usesMailboxList)
        XCTAssertFalse(PlainpostDestination.reminders.showsThreadReader)
        XCTAssertFalse(PlainpostDestination.iOSPrimaryDestinations.contains(.reminders), "iPhone uses MobileRoute instead")
    }

    func testPoppingSnoozedHasNoSideEffects() {
        var navigator = MobileNavigator()
        _ = navigator.applySystemPath([.reminders])
        XCTAssertEqual(navigator.applySystemPath([]), [])
    }

    func testAConversationOpenedFromSnoozedStacksAboveIt() {
        var navigator = MobileNavigator(path: [.reminders])
        navigator.reconcile(destination: .allInboxes, route: .reader(
            messageID: "m2", returnContext: .mailbox(destination: .allInboxes)
        ))
        XCTAssertEqual(navigator.path, [.reminders, .conversation(messageID: "m2")], "Back returns to Snoozed")
    }

    func testAConfirmedRowOffersUnsnoozeAndChangeTimeAndAHeldOneNothing() {
        let row = SnoozedRow(jobID: "sjob-1", accountID: AccountID("acc"), messageID: MessageID("m2"), subject: "Plans",
                             sender: "Ada", wakeAt: Date(timeIntervalSince1970: 1_792_400_000))
        let state = SnoozedRowActionsState(row: row, availability: .available)
        XCTAssertEqual(state.actions, [.unsnooze, .changeTime])
        XCTAssertTrue(state.isEnabled(.unsnooze))
        let unreachable = SnoozedRowActionsState(row: row, availability: .unavailable(reason: "Your own server isn't reachable"))
        XCTAssertEqual(unreachable.actions, [.unsnooze, .changeTime])
        XCTAssertFalse(unreachable.isEnabled(.unsnooze))
        XCTAssertFalse(unreachable.isEnabled(.changeTime))
        let held = SnoozedRow(jobID: "sjob-2", accountID: AccountID("acc"), messageID: MessageID("m3"), subject: "", sender: "",
                              wakeAt: Date(timeIntervalSince1970: 1_792_400_000), isConfirmed: false)
        XCTAssertEqual(SnoozedRowActionsState(row: held, availability: .available).actions, [], "a maybe-snoozed row offers nothing")
    }
}
