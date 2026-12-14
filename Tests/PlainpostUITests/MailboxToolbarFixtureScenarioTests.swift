import SwiftUI

// PlainpostDesignSnapshot, the Mac's design-snapshot tool, is a dependency on the Mac only.
#if os(macOS)
import XCTest
@testable import PlainpostDesignSnapshot
@testable import PlainpostUI

final class MailboxToolbarFixtureScenarioTests: XCTestCase {
    func testToolbarFixtureScenarios() {
        XCTAssertEqual(
            MailboxToolbarFixtureScenario.all,
            [.focusedList, .board, .splitBoard]
        )
    }

    func testToolbarFixtureUsesTheConfigurationWidth() {
        XCTAssertEqual(
            MailboxToolbarFixtureScenario.focusedList.renderWidth(
                for: CGSize(width: 900, height: 640)
            ),
            900
        )
        XCTAssertEqual(
            MailboxToolbarFixtureScenario.focusedList.renderWidth(
                for: CGSize(width: 1_180, height: 720)
            ),
            1_180
        )
    }

    @MainActor
    func testToolbarFixtureKeepsLeadingFrameAlignment() {
        XCTAssertEqual(
            PlainpostDesignSnapshot.mailboxToolbarFixtureFrameAlignment,
            .leading
        )
    }
}
#endif
