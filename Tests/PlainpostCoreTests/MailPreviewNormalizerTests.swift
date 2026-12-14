import XCTest
@testable import PlainpostCore

final class MailPreviewNormalizerTests: XCTestCase {
    func testParagraphBreaksBecomeOneSpace() {
        XCTAssertEqual(
            MailPreviewNormalizer.normalized("Hello,\n\nThe engineer will come"),
            "Hello, The engineer will come"
        )
    }

    func testEveryWhitespaceRunCollapses() {
        XCTAssertEqual(MailPreviewNormalizer.normalized("a \t\r\n  b\u{00A0}\u{00A0}c"), "a b c")
    }

    func testTrimsAndLimitsAfterCollapsing() {
        let text = "  " + String(repeating: "word ", count: 200) + "  "
        let result = MailPreviewNormalizer.normalized(text, limit: 20)
        XCTAssertEqual(result.count, 20)
        XCTAssertFalse(result.hasPrefix(" "))
    }

    func testEmptyStaysEmpty() {
        XCTAssertEqual(MailPreviewNormalizer.normalized(" \n\n "), "")
    }

    func testMarkupInThePlainTextPartPreviewsAsItsReadableText() {
        let markup = """
        <div style='font-size:16px;font-family:-apple-system, "Segoe UI", sans-serif'>
        <style>p { color: red; }</style>
        <table><tr><td><p>Dein Kaffeeabo steht morgen an.</p><p>Bis bald &amp; viel Genuss</p></td></tr></table></div>
        """
        XCTAssertEqual(MailPreviewNormalizer.normalized(markup), "Dein Kaffeeabo steht morgen an. Bis bald & viel Genuss")
    }

    func testAStoredPreviewCutInsideATagOrAStylesheetShowsNoMarkup() {
        XCTAssertEqual(MailPreviewNormalizer.normalized("<div style='a:b'> <p>Hello there</p> <table style='color:rg"), "Hello there")
        XCTAssertEqual(MailPreviewNormalizer.normalized("<html><head><style>body { margin: 0"), "")
    }

    func testPlainTextThatOnlyLooksAngledIsKept() {
        XCTAssertEqual(MailPreviewNormalizer.normalized("<https://example.com/> Hello"), "Hello")
        XCTAssertEqual(MailPreviewNormalizer.normalized("<3 thanks"), "<3 thanks")
        XCTAssertEqual(MailPreviewNormalizer.normalized("Use a <div> here"), "Use a <div> here")
    }

    /// A marketing sender's plain-text part is its HTML as text: the title, then the
    /// stylesheet, then the message.
    func testAStylesheetOpeningThePlainTextPartIsLeftOut() {
        let text = """
        Coop

        .ExternalClass {

        width: 100%;

        background-color: #ffffff;
        }
        .ExternalClass, .ExternalClass p, .ExternalClass span {

        line-height: 100%;
        }
        /* Outlook link fix */
        #outlook a {
        padding: 0;
        }
        @media only screen and (max-width: 480px) {
        .h5 {
        height: 5px !important;
        }
        .fs14 {
        font-size: 14px !important;
        line-height: 18px !important;
        }
        }
        Einkauf bewerten
        Sehr geehrter Herr Oleh
        """
        XCTAssertEqual(MailPreviewNormalizer.normalized(text), "Coop Einkauf bewerten Sehr geehrter Herr Oleh")
    }

    func testAStylesheetWithCommentsInItsSelectorsOrStrayClosingBracesIsLeftOut() {
        let commented = """
        96
        /* What it does: Remove spaces around the email design. */
        html, body {
        margin: 0 auto !important;
        }
        *[x-apple-data-detectors], /* iOS */
        .x-gmail-data-detectors, /* Gmail */
        .aBn {
        border-bottom: none !important;
        }
        li {
        text-indent: -1em; /* Normalise space between bullets and text */
        }
        div[style*="Margin: 16px 0"] {
        Margin:0 !important;
        }
        How to find your people
        """
        XCTAssertEqual(MailPreviewNormalizer.normalized(commented), "How to find your people")
        let stray = ".hero-title { margin: 0 30px !important; } .space { padding-top: 60px !important; } background-color: #ffffff !important; } 96\nHow to find your people"
        XCTAssertEqual(MailPreviewNormalizer.normalized(stray), "How to find your people")
    }

    func testAStylesheetAfterAPaddedPreheaderIsLeftOut() {
        let padding = String(repeating: "\u{200C} ", count: 150)
        let text = "Here's the plan for the next few months\n\r\n\(padding)\n96 .mj-outlook-group-fix { width:100% !important; }\nRead this code"
        XCTAssertEqual(MailPreviewNormalizer.normalized(text), "Here's the plan for the next few months Read this code")
    }

    func testOutlooksPixelDensityBetweenTwoStylesheetsIsLeftOut() {
        let text = "@media only screen and (min-width:480px) { .mj-column-px-600 { width:600px !important; } } 96 .mj-outlook-group-fix { width:100% !important; } You’ve been waiting"
        XCTAssertEqual(MailPreviewNormalizer.normalized(text), "You’ve been waiting")
    }

    func testWordsBeforeAStylesheetAreNotTakenForItsSelector() {
        XCTAssertEqual(
            MailPreviewNormalizer.normalized("Support tuition with a fast, secure transfer 96 * * sup { font-size: 100% !important; } PAYSEND Welcome!"),
            "Support tuition with a fast, secure transfer PAYSEND Welcome!"
        )
        XCTAssertEqual(
            MailPreviewNormalizer.normalized("Coop html, body { margin: 0; } u + .body a { color: inherit; } Hallo"),
            "Coop Hallo"
        )
    }

    func testEveryStyleRuleIsLeftOutWhereverItIs() {
        XCTAssertEqual(MailPreviewNormalizer.normalized("* { word-break: break-word; } hey Oleg,"), "hey Oleg,")
        XCTAssertEqual(
            MailPreviewNormalizer.normalized("Thanks for shopping on Etsy! 96 Etsy Template 12 a {text-decoration: none;} Etsy Home & Living"),
            "Thanks for shopping on Etsy! 96 Etsy Template 12 Etsy Home & Living"
        )
        let opening = String(repeating: "Your trip to Valencia is coming up. ", count: 10)
        XCTAssertEqual(
            MailPreviewNormalizer.normalized(opening + "table { margin:0; } div, td { padding:0; } Check in now"),
            opening + "Check in now"
        )
    }

    func testAStyleElementInThePlainTextIsLeftOut() {
        XCTAssertEqual(
            MailPreviewNormalizer.normalized("Спасибо за регистрацию <style type=\"text/css\">div.footer{color:#888888;font-style: italic;}</style> Ваше имя"),
            "Спасибо за регистрацию Ваше имя"
        )
        XCTAssertEqual(MailPreviewNormalizer.normalized("Спасибо <style>div.footer{color:#8"), "Спасибо")
    }

    /// A row of selector-like characters is read once, not tried split every possible way.
    func testARowOfAsterisksDoesNotStallThePreview() {
        let row = String(repeating: "*", count: 80)
        let text = "PAYSEND Welcome! \(row) \(String(repeating: ".a", count: 40)) \(row) Hello {name}"
        XCTAssertEqual(MailPreviewNormalizer.normalized(text), text)
    }

    func testInvisiblePaddingIsLeftOutButAJoinerInsideAWordStays() {
        XCTAssertEqual(MailPreviewNormalizer.normalized("Sale \u{200C} \u{034F} \u{00AD} today"), "Sale today")
        XCTAssertEqual(MailPreviewNormalizer.normalized("می\u{200C}خواهم"), "می\u{200C}خواهم")
    }

    func testAStoredPreviewCutInsideAPlainTextStylesheetShowsNoStyles() {
        XCTAssertEqual(
            MailPreviewNormalizer.normalized("Coop .ExternalClass { width: 100%; background-color: #feffff; } .ExternalClass, .E"),
            "Coop"
        )
        XCTAssertEqual(
            MailPreviewNormalizer.normalized("Coop .ExternalClass { width: 100%; } .ExternalClass p { line-he"),
            "Coop"
        )
    }

    func testBracesInOrdinaryTextOrCodeAreKept() {
        let review = "@andresenra commented on this pull request. > + return { prominentEntries, otherEntries }; + }"
        XCTAssertEqual(MailPreviewNormalizer.normalized(review), review)
        let code = "interface PdfPager { previousPage: string; } is what I meant, see below."
        XCTAssertEqual(MailPreviewNormalizer.normalized(code), code)
        XCTAssertEqual(MailPreviewNormalizer.normalized("Fun {at} the party #summer"), "Fun {at} the party #summer")
        let unclosed = "> + /* TODO > + const style = { width: 100 }; div { color: red; }"
        XCTAssertEqual(MailPreviewNormalizer.normalized(unclosed), "> + /* TODO > + const style = { width: 100 };")
    }

    // MARK: - Links and "View in browser"

    func testDropsBareURLsWithTrackingParams() {
        XCTAssertEqual(MailPreviewNormalizer.normalized("Hi https://x.com/a?utm_source=n&utm_medium=e there"), "Hi there")
        XCTAssertEqual(MailPreviewNormalizer.normalized("Read www.x.com/a?utm_campaign=fall now"), "Read now")
        XCTAssertEqual(MailPreviewNormalizer.normalized("HTTP://X.COM/A first"), "first")
    }

    func testDropsLeadingViewInBrowserLine() {
        XCTAssertEqual(MailPreviewNormalizer.normalized("View this email in your browser. Big sale today"), "Big sale today")
        XCTAssertEqual(MailPreviewNormalizer.normalized("View in browser: https://x.com/v?id=1 Big sale today"), "Big sale today")
        XCTAssertEqual(MailPreviewNormalizer.normalized("view online | Big sale today"), "Big sale today")
        XCTAssertEqual(MailPreviewNormalizer.normalized("View it in your browser <https://x.com/v> Big sale"), "Big sale")
        XCTAssertEqual(MailPreviewNormalizer.normalized("  \nView in browser\n\nBig sale today"), "Big sale today")
    }

    func testKeepsViewInTheMiddleOfText() {
        XCTAssertEqual(
            MailPreviewNormalizer.normalized("Big sale today. View in browser if images are off"),
            "Big sale today. View in browser if images are off"
        )
        XCTAssertEqual(MailPreviewNormalizer.normalized("View online banking changes"), "View online banking changes")
    }

    func testKeepsDomainWordsWithoutScheme() {
        XCTAssertEqual(MailPreviewNormalizer.normalized("Ask anna about x.com"), "Ask anna about x.com")
        XCTAssertEqual(MailPreviewNormalizer.normalized("Mail me at anna@www.example.com"), "Mail me at anna@www.example.com")
    }
}
