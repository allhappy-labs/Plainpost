import XCTest
@testable import PlainpostUI

final class PlainpostApplicationPresenceTests: XCTestCase {
    #if os(macOS)
    func testVisibleMainCapableWindowCountsAsUserFacing() {
        XCTAssertTrue(
            PlainpostApplicationPresence.isUserFacingWindow(
                presence(canBecomeMain: true, isVisible: true)
            )
        )
    }
    #endif

    #if os(macOS)
    func testMiniaturizedMainCapableWindowCountsAsUserFacing() {
        XCTAssertTrue(
            PlainpostApplicationPresence.isUserFacingWindow(
                presence(canBecomeMain: true, isMiniaturized: true)
            )
        )
    }
    #endif

    #if os(macOS)
    func testHiddenMainCapableWindowDoesNotCountAsUserFacing() {
        XCTAssertFalse(
            PlainpostApplicationPresence.isUserFacingWindow(
                presence(canBecomeMain: true)
            )
        )
    }
    #endif

    #if os(macOS)
    func testVisibleInternalWindowDoesNotCountAsUserFacing() {
        XCTAssertFalse(
            PlainpostApplicationPresence.isUserFacingWindow(
                presence(canBecomeMain: false, isVisible: true)
            )
        )
    }
    #endif

    #if os(macOS)
    func testAnyUserFacingWindowKeepsApplicationPresent() {
        XCTAssertTrue(
            PlainpostApplicationPresence.hasUserFacingWindow(
                in: [
                    presence(canBecomeMain: false, isVisible: true),
                    presence(canBecomeMain: true, isVisible: true),
                    presence(canBecomeMain: true)
                ]
            )
        )
    }
    #endif

    #if os(macOS)
    func testEmptyAndHiddenWindowCollectionsDoNotKeepApplicationPresent() {
        XCTAssertFalse(
            PlainpostApplicationPresence.hasUserFacingWindow(
                in: [] as [PlainpostWindowPresence]
            )
        )
        XCTAssertFalse(
            PlainpostApplicationPresence.hasUserFacingWindow(
                in: [
                    presence(canBecomeMain: true),
                    presence(canBecomeMain: false, isVisible: true)
                ]
            )
        )
    }
    #endif

    #if os(macOS)
    private func presence(
        canBecomeMain: Bool,
        isVisible: Bool = false,
        isMiniaturized: Bool = false
    ) -> PlainpostWindowPresence {
        PlainpostWindowPresence(
            canBecomeMain: canBecomeMain,
            isVisible: isVisible,
            isMiniaturized: isMiniaturized
        )
    }
    #endif
}
