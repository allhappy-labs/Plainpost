@testable import PlainpostUI
import XCTest

final class MobileScrollChromeTests: XCTestCase {
    private let maxOffset: CGFloat = 5_000

    private func scroll(_ chrome: inout MobileScrollChrome, through offsets: [CGFloat], userDriven: Bool = true) {
        for offset in offsets {
            chrome.scrolled(to: offset, maxOffset: maxOffset, isUserDriven: userDriven)
        }
    }

    func testScrollingDownPastTheThresholdTucksAndScrollingUpBringsBack() {
        var chrome = MobileScrollChrome()
        scroll(&chrome, through: [0, 20, 40])
        XCTAssertFalse(chrome.isHidden, "less than the threshold down")
        scroll(&chrome, through: [20 + MobileScrollChrome.threshold])
        XCTAssertTrue(chrome.isHidden)
        scroll(&chrome, through: [400, 600])
        XCTAssertTrue(chrome.isHidden)
        scroll(&chrome, through: [590])
        XCTAssertTrue(chrome.isHidden, "a wobble back up stays tucked")
        scroll(&chrome, through: [600 - MobileScrollChrome.threshold])
        XCTAssertFalse(chrome.isHidden)
    }

    func testTheThresholdCountsFromTheTurningPoint() {
        var chrome = MobileScrollChrome()
        scroll(&chrome, through: [0, 200, 300])
        XCTAssertTrue(chrome.isHidden)
        // Down further, then back up: measured from the furthest point down, 900.
        scroll(&chrome, through: [900, 890, 880])
        XCTAssertTrue(chrome.isHidden)
        scroll(&chrome, through: [876])
        XCTAssertFalse(chrome.isHidden)
        // Up further, then down: measured from 700.
        scroll(&chrome, through: [700, 710, 720])
        XCTAssertFalse(chrome.isHidden)
        scroll(&chrome, through: [724])
        XCTAssertTrue(chrome.isHidden)
    }

    func testTheTopAlwaysShows() {
        var chrome = MobileScrollChrome()
        scroll(&chrome, through: [0, 300])
        XCTAssertTrue(chrome.isHidden)
        scroll(&chrome, through: [MobileScrollChrome.topZone], userDriven: false)
        XCTAssertFalse(chrome.isHidden, "a scroll to the top shows them, even when it isn't the reader's")
        scroll(&chrome, through: [-60])
        XCTAssertFalse(chrome.isHidden, "nor does pulling past the top hide them")
    }

    func testMovesTheReaderDidNotMakeLeaveTheBarsAlone() {
        var chrome = MobileScrollChrome()
        scroll(&chrome, through: [0, 300])
        XCTAssertTrue(chrome.isHidden)
        scroll(&chrome, through: [100], userDriven: false)
        XCTAssertTrue(chrome.isHidden, "rows loading above shift the offset, not the bars")
        scroll(&chrome, through: [90])
        XCTAssertTrue(chrome.isHidden, "and the next scroll counts from where the list was left")
    }

    func testTheBounceAtTheBottomIsNotAScrollUp() {
        var chrome = MobileScrollChrome()
        for offset: CGFloat in [0, 300, maxOffset, maxOffset + 80, maxOffset + 20, maxOffset] {
            chrome.scrolled(to: offset, maxOffset: maxOffset, isUserDriven: true)
        }
        XCTAssertTrue(chrome.isHidden)
    }

    func testAListThatHardlyScrollsKeepsTheBars() {
        var chrome = MobileScrollChrome()
        for offset: CGFloat in [0, 10, 20] {
            chrome.scrolled(to: offset, maxOffset: 20, isUserDriven: true)
        }
        XCTAssertFalse(chrome.isHidden)
    }

    func testShowingFromOutsideStartsTheNextMoveAfresh() {
        var chrome = MobileScrollChrome()
        scroll(&chrome, through: [0, 300])
        XCTAssertTrue(chrome.isHidden)
        chrome.show()
        XCTAssertFalse(chrome.isHidden)
        scroll(&chrome, through: [1_000])
        XCTAssertFalse(chrome.isHidden, "the jump since the last move isn't a scroll down")
        scroll(&chrome, through: [1_000 + MobileScrollChrome.threshold])
        XCTAssertTrue(chrome.isHidden)
    }
}
