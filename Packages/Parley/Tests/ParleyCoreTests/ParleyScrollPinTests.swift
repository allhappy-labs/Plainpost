import ParleyCore
import XCTest

/// The transcript follows new content only while the reader is at the bottom.
final class ParleyScrollPinTests: XCTestCase {
    private func geometry(offset: Double, content: Double, viewport: Double = 500) -> ParleyScrollPin.Geometry {
        ParleyScrollPin.Geometry(offset: offset, contentHeight: content, viewportHeight: viewport)
    }

    func testPinnedAtTheBottomNewContentAsksForAScroll() {
        var pin = ParleyScrollPin()
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 500, content: 1_000)), "already at the bottom")
        XCTAssertTrue(pin.geometryChanged(geometry(offset: 500, content: 1_300)), "the reply grew below the fold")
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 800, content: 1_300)), "the scroll landed")
        XCTAssertTrue(pin.isPinned)
    }

    func testContentShorterThanTheViewportAsksForNothing() {
        var pin = ParleyScrollPin()
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 0, content: 120)))
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 0, content: 300)))
        XCTAssertTrue(pin.isPinned)
    }

    func testAfterScrollingUpNewContentAsksForNothing() {
        var pin = ParleyScrollPin()
        _ = pin.geometryChanged(geometry(offset: 500, content: 1_000))
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 200, content: 1_000)), "the reader scrolled up")
        XCTAssertFalse(pin.isPinned)
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 200, content: 1_400)), "new content leaves the reader where they are")
        XCTAssertFalse(pin.isPinned)
    }

    func testScrollingBackToTheBottomPinsAgain() {
        var pin = ParleyScrollPin()
        _ = pin.geometryChanged(geometry(offset: 500, content: 1_000))
        _ = pin.geometryChanged(geometry(offset: 200, content: 1_000))
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 490, content: 1_000)), "near enough to the bottom")
        XCTAssertTrue(pin.isPinned)
        XCTAssertTrue(pin.geometryChanged(geometry(offset: 490, content: 1_200)))
    }

    func testSendingPinsAgainAndAsksForAScroll() {
        var pin = ParleyScrollPin()
        _ = pin.geometryChanged(geometry(offset: 500, content: 1_000))
        _ = pin.geometryChanged(geometry(offset: 100, content: 1_000))
        XCTAssertFalse(pin.isPinned)
        XCTAssertTrue(pin.sent())
        XCTAssertTrue(pin.isPinned)
        XCTAssertTrue(pin.geometryChanged(geometry(offset: 100, content: 1_060)), "the sent message's row follows")
    }

    /// A streaming reply replaced by its shorter finished form: the scroll view clamps the
    /// offset upwards with the content. That is not the reader scrolling up.
    func testContentThatShrinksKeepsThePin() {
        var pin = ParleyScrollPin()
        _ = pin.geometryChanged(geometry(offset: 800, content: 1_300))
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 700, content: 1_200)), "clamped, still at the bottom")
        XCTAssertTrue(pin.isPinned)
        XCTAssertTrue(pin.geometryChanged(geometry(offset: 800, content: 1_200)), "left past the end: come back to it")
        XCTAssertTrue(pin.isPinned)
    }

    /// The keyboard takes room from the viewport: the last row stays in view.
    func testAShrinkingViewportFollowsWhilePinned() {
        var pin = ParleyScrollPin()
        _ = pin.geometryChanged(geometry(offset: 500, content: 1_000))
        XCTAssertTrue(pin.geometryChanged(geometry(offset: 500, content: 1_000, viewport: 250)))
    }

    /// The reader drags up while the reply is still growing: the drag wins.
    func testDraggingUpWhileContentGrowsUnpins() {
        var pin = ParleyScrollPin()
        _ = pin.geometryChanged(geometry(offset: 500, content: 1_000))
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 380, content: 1_040)))
        XCTAssertFalse(pin.isPinned)
    }

    /// While a finger is down nothing scrolls under it, wherever it is.
    func testNothingScrollsWhileTheReaderIsScrolling() {
        var pin = ParleyScrollPin()
        _ = pin.geometryChanged(geometry(offset: 500, content: 1_000))
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 500, content: 1_200), isUserScrolling: true))
        XCTAssertFalse(pin.isPinned, "200 pt of new content below: no longer at the bottom")
        XCTAssertFalse(pin.geometryChanged(geometry(offset: 700, content: 1_200), isUserScrolling: true))
        XCTAssertTrue(pin.isPinned, "scrolled down to it")
    }
}
