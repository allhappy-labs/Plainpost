import XCTest
@testable import PlainpostUI

final class ScheduledDestinationsTests: XCTestCase {
    func testScheduledDestinationsAreTheirOwnWorkArea() {
        XCTAssertEqual(PlainpostDestination.scheduled.title, "Scheduled")
        XCTAssertEqual(PlainpostDestination.reminders.title, "Reminders")
        XCTAssertEqual(PlainpostDestination.scheduled.systemImage, "clock.arrow.circlepath")
        XCTAssertEqual(PlainpostDestination.reminders.systemImage, "clock")
        for destination in [PlainpostDestination.scheduled, .reminders] {
            XCTAssertEqual(destination.workAreaKind, .scheduledMail)
            XCTAssertFalse(destination.usesMailboxList)
            XCTAssertFalse(destination.showsThreadReader)
            XCTAssertNil(destination.syncMailboxPath())
        }
        XCTAssertFalse(PlainpostDestination.iOSPrimaryDestinations.contains(.scheduled), "iPhone uses MobileRoute instead")
        XCTAssertFalse(PlainpostDestination.iOSPrimaryDestinations.contains(.reminders))
        XCTAssertFalse(PlainpostDestination.mailboxDestinations.contains(.scheduled))
        XCTAssertFalse(PlainpostDestination.utilityDestinations.contains(.reminders))
    }

    func testTheSidebarListsOnlyScheduledAndCountsReminders() {
        let hidden = ScheduledMailSidebarState(showsScheduled: false, scheduledCount: 4, dueFollowUpCount: 2)
        XCTAssertEqual(hidden.destinations, [])
        XCTAssertNil(hidden.counts[.scheduled])
        XCTAssertEqual(hidden.counts[.reminders], 2)
        let shown = ScheduledMailSidebarState(showsScheduled: true, scheduledCount: 3, dueFollowUpCount: 1)
        XCTAssertEqual(shown.destinations, [.scheduled])
        XCTAssertEqual(shown.adding(reminderCount: 4).counts, [.scheduled: 3, .reminders: 5], "live reminders + due follow-ups")
    }
}
