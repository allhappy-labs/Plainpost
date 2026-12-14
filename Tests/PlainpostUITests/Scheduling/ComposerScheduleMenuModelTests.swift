import PlainpostCore
import XCTest
@testable import PlainpostUI

final class ComposerScheduleMenuModelTests: XCTestCase {
    func testHiddenUnavailableAndAvailable() {
        XCTAssertEqual(ComposerScheduleMenuState(sendLater: .hidden, followUp: .hidden, hasReminder: false, reminderText: nil).items, [])
        XCTAssertEqual(
            ComposerScheduleMenuState(sendLater: .unavailable(reason: "Your own server isn't reachable"),
                                      followUp: .unavailable(reason: "Your own server isn't reachable"),
                                      hasReminder: false, reminderText: nil).items,
            [.sendLater(enabled: false, footnote: "Your own server isn't reachable"),
             .remindMe(title: "Remind Me…", enabled: false, footnote: "Your own server isn't reachable")]
        )
        XCTAssertEqual(
            ComposerScheduleMenuState(sendLater: .available, followUp: .available, hasReminder: true, reminderText: "Mon 09:00").items,
            [.sendLater(enabled: true, footnote: nil), .remindMe(title: "Reminder: Mon 09:00", enabled: true, footnote: nil), .removeReminder]
        )
    }

    func testAReminderOnlyAccountOffersNoSendLater() {
        XCTAssertEqual(
            ComposerScheduleMenuState(sendLater: .hidden, followUp: .available, hasReminder: false, reminderText: nil).items,
            [.remindMe(title: "Remind Me…", enabled: true, footnote: nil)]
        )
    }

    func testAnUnavailableNodeOffersNoRemoveReminder() {
        // A reminder chosen before the Node became unreachable can't be removed from a disabled menu;
        // the composer clears it itself when From changes, and it is dropped from the send.
        XCTAssertEqual(
            ComposerScheduleMenuState(sendLater: .unavailable(reason: "r"), followUp: .unavailable(reason: "r"),
                                      hasReminder: true, reminderText: "Mon 09:00").items,
            [.sendLater(enabled: false, footnote: "r"), .remindMe(title: "Reminder: Mon 09:00", enabled: false, footnote: "r")]
        )
    }
}
