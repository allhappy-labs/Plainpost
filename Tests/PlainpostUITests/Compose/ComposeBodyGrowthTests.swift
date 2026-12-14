@testable import PlainpostUI
import XCTest

/// r2 review: an empty inline reply opened about 330 pt tall, 180 pt of it blank; r3 review: then
/// its ~50 pt body read as a form field. Its body now starts with 120 pt of writing room and
/// grows with the text up to 60% of the reader, then scrolls.
final class ComposeBodyGrowthTests: XCTestCase {
    func testAnEmptyReplyHas120PointsOfWritingRoom() {
        XCTAssertEqual(ComposeBodyGrowth.height(content: 0, viewport: 900), ComposeBodyGrowth.minimumHeight)
        XCTAssertEqual(ComposeBodyGrowth.height(content: 33, viewport: 900), 80, "one line keeps the floor")
        XCTAssertEqual(ComposeBodyGrowth.minimumHeight, 80)
    }

    func testItGrowsWithTheTextUpToSixtyPercentOfTheViewport() {
        XCTAssertEqual(ComposeBodyGrowth.height(content: 200.2, viewport: 900), 201)
        XCTAssertEqual(ComposeBodyGrowth.height(content: 800, viewport: 900), 540, "then the editor scrolls")
        XCTAssertEqual(ComposeBodyGrowth.height(content: 800, viewport: 0), 80, "before the viewport is known")
    }
}
