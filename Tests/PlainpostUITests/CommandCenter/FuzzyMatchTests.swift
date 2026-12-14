import XCTest
@testable import PlainpostUI

final class FuzzyMatchTests: XCTestCase {
    func testSubsequenceMatches() {
        XCTAssertNotNil(FuzzyMatch.score(query: "mkd", in: "Mark Done"))
    }

    func testWordStartsRankHigher() throws {
        let markDone = try XCTUnwrap(FuzzyMatch.score(query: "md", in: "Mark Done"))
        let remind = try XCTUnwrap(FuzzyMatch.score(query: "md", in: "Remind"))
        XCTAssertGreaterThan(markDone, remind)
    }

    func testContiguousRunsRankHigher() throws {
        let contiguous = try XCTUnwrap(FuzzyMatch.score(query: "ar", in: "Mark"))
        let scattered = try XCTUnwrap(FuzzyMatch.score(query: "ar", in: "Matrix"))
        XCTAssertGreaterThan(contiguous, scattered)
    }

    func testNoMatchIsNil() {
        XCTAssertNil(FuzzyMatch.score(query: "xyz", in: "Mark Done"))
        XCTAssertNil(FuzzyMatch.score(query: "enod", in: "Done"))
    }

    func testCaseInsensitiveAndEmptyQueryMatches() {
        XCTAssertNotNil(FuzzyMatch.score(query: "DONE", in: "mark done"))
        XCTAssertEqual(FuzzyMatch.score(query: "", in: "Anything"), 0)
    }
}
