@testable import PlainpostAgent
import XCTest

final class AgentCitationsTests: XCTestCase {
    private let citations = AgentCitations(cite: { number, _ in "[\(number)]" }, sources: { _ in nil })

    /// Some models write their own citation markers in private-use characters; they never show.
    func testModelCitationMarkersAreRemoved() {
        var numbers: [String: Int] = [:]
        XCTAssertEqual(citations.cited("Many more. \u{E200}cite\u{E202}turn0\u{E201}", resolve: { _ in nil }, numbers: &numbers),
                       "Many more. ")
    }

    /// A marker split across streamed pieces is held back until it ends, then dropped.
    func testAMarkerSplitAcrossPiecesIsDropped() {
        var text = CitingText(citations: citations)
        XCTAssertEqual(text.add("Done \u{E200}ci", resolve: { _ in nil }), "Done ")
        XCTAssertEqual(text.add("te\u{E202}turn0\u{E201} ok", resolve: { _ in nil }), " ok")
        XCTAssertEqual(text.flush(resolve: { _ in nil }), "")
    }
}
