import XCTest
@testable import PlainpostUI

final class NotificationAlertSettingsTests: XCTestCase {
    func testCompletedSyncAlertsAreNeverEnabled() {
        UserDefaults.standard.set(true, forKey: "Plainpost.notifications.syncCompleted")
        defer { UserDefaults.standard.removeObject(forKey: "Plainpost.notifications.syncCompleted") }
        XCTAssertFalse(PlainpostNotificationPreference.isEnabled(categoryIdentifier: "sync_completed"))
        XCTAssertTrue(PlainpostNotificationPreference.isEnabled(categoryIdentifier: "sync_failed"))
    }

    func testAlertRowsHaveNoRetiredCaptions() throws {
        let source = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/NotificationAlertSettingsTests.swift",
            with: "Sources/PlainpostUI/Settings/InboxSettingsPage.swift"))
        for banned in ["Completed mail syncs", "Initial account imports", "remain visible in approvals", "New messages"] {
            XCTAssertFalse(source.contains(banned), banned)
        }
    }
}
