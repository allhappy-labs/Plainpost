import XCTest
import UIKit

/// Whether this UI test run is on an iPhone-class idiom. iPad still shows the split-view
/// root, while the iPhone shell exposes different accessibility identifiers; `PlainpostUITests`
/// and `ContactAutocompleteAcceptanceTests` both branch on this. Ledger Task 25: one place
/// instead of two copies that could drift.
var isPhone: Bool { UIDevice.current.userInterfaceIdiom == .phone }

extension XCTestCase {
    /// Taps a row of the drawer, opening the drawer and scrolling to the row as needed: its rows
    /// are built as they come on screen.
    func tapDrawerRow(_ id: String, in app: XCUIApplication) {
        if !app.navigationBars["Mailboxes"].exists {
            app.buttons["mail.topbar.menu"].tap()
            XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5), app.debugDescription)
        }
        let row = app.buttons["mailboxes.row.\(id)"]
        let list = app.collectionViews["mail.drawer.list"]
        for _ in 0..<8 where !(row.exists && row.isHittable) {
            list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.7))
                .press(forDuration: 0.05, thenDragTo: list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.4)))
        }
        XCTAssertTrue(row.isHittable, "\(id): \(app.debugDescription)")
        row.tap()
    }
}
