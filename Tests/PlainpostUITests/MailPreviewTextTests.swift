import XCTest
@testable import PlainpostUI

/// The row preview both apps show: one line that runs on, and one "…" where it was cut.
final class MailPreviewTextTests: XCTestCase {
    func testALineBreakNoLongerEndsThePreview() {
        // The seeded mail's body: the row stopped at "7pm?" and drew "…" after it, 470 pt early.
        XCTAssertEqual(
            MailPreviewText.oneLine("Hey! Are you free Saturday evening? Main St. 7pm?\n\nTom", limit: 300),
            "Hey! Are you free Saturday evening? Main St. 7pm? Tom"
        )
        XCTAssertEqual(MailPreviewText.oneLine("Dear Sam,\n\nYour appointment", limit: 300), "Dear Sam, Your appointment")
        XCTAssertEqual(MailPreviewText.oneLine("a \t b\u{00A0}\u{00A0}c  ", limit: 300), "a b c")
    }

    func testPlainPreviewsAreLeftAsTheyAre() {
        XCTAssertEqual(MailPreviewText.oneLine("The viewing moved to 11:00. See you there!", limit: 300),
                       "The viewing moved to 11:00. See you there!")
        XCTAssertEqual(MailPreviewText.oneLine("Agreed, moved it. Final version goes out Friday.", limit: 300),
                       "Agreed, moved it. Final version goes out Friday.", "a sentence's own full stop stays")
        XCTAssertEqual(MailPreviewText.oneLine("", limit: 300), "")
        XCTAssertEqual(MailPreviewText.oneLine("Café — “quoted” ✓", limit: 300), "Café — “quoted” ✓")
    }

    func testACutShortEndingBecomesOneEllipsis() {
        XCTAssertEqual(MailPreviewText.ellipsized("I'll bring printed copies on Thursday at 10:00...."),
                       "I'll bring printed copies on Thursday at 10:00\u{2026}")
        XCTAssertEqual(MailPreviewText.ellipsized("Ana Rivera has invited you to Design review...."),
                       "Ana Rivera has invited you to Design review\u{2026}")
        XCTAssertEqual(MailPreviewText.ellipsized("them..."), "them\u{2026}")
        XCTAssertEqual(MailPreviewText.ellipsized("them.\u{2026}"), "them\u{2026}")
        XCTAssertEqual(MailPreviewText.ellipsized("Dear Sam,..."), "Dear Sam\u{2026}", "the comma before the dots goes")
        XCTAssertEqual(MailPreviewText.ellipsized("Dear Sam, \u{2026} "), "Dear Sam\u{2026}")
        XCTAssertEqual(MailPreviewText.ellipsized("7pm?..."), "7pm?\u{2026}", "a question mark is the sender's: kept")
        XCTAssertEqual(MailPreviewText.ellipsized("..."), "", "nothing but dots: nothing")
        XCTAssertEqual(MailPreviewText.ellipsized("Done."), "Done.")
    }

    func testAPreviewCutAtItsLimitEndsInOneEllipsisAfterAWholeCharacter() {
        let cut = MailPreviewText.oneLine("Hello, world. This runs on", limit: 13)
        XCTAssertEqual(cut, "Hello, world\u{2026}")
        XCTAssertEqual(MailPreviewText.oneLine("Hello, world", limit: 12), "Hello, world", "exactly the limit: not cut")
    }

    func testTheIPhonePreviewGetsTheSameEnding() {
        XCTAssertEqual(MailPreviewText.display("Good catch, updated.\n\nThursday at 10:00...."),
                       "Good catch, updated. Thursday at 10:00\u{2026}")
    }
}
