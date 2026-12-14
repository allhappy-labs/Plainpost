import PlainpostCore
import XCTest

final class MarkdownEmailQuoteTests: XCTestCase {
    private let open = #"<blockquote type="cite" style="margin:0 0 0 0.8ex;border-left:1px solid #ccc;padding-left:1ex">"#

    func testAQuotedReplyIsOneQuoteWithItsParagraphs() {
        let html = MarkdownEmailRenderer.html(from: """
        Thanks.

        On 11 Oct 2026 at 03:09, Shaurya wrote:
        > Hi there!
        >
        > I was checking your website
        > and it looks great.
        """)
        XCTAssertEqual(html, """
        <p>Thanks.</p>
        <p>On 11 Oct 2026 at 03:09, Shaurya wrote:</p>
        \(open)<p>Hi there!</p><p>I was checking your website<br>
        and it looks great.</p></blockquote>
        """)
        XCTAssertFalse(html.contains("&gt;"), "no quote marker is left as text")
    }

    func testAQuoteInsideAQuoteNests() {
        let html = MarkdownEmailRenderer.html(from: "> newer\n> > older\n>> oldest line\n> back")
        XCTAssertEqual(html, "\(open)<p>newer</p>\(open)<p>older<br>\noldest line</p></blockquote><p>back</p></blockquote>")
    }

    func testQuotedTextIsEscapedAndNotFormatted() {
        let html = MarkdownEmailRenderer.html(from: "> a *b* <i>c</i>")
        XCTAssertEqual(html, "\(open)<p>a *b* &lt;i&gt;c&lt;/i&gt;</p></blockquote>")
    }

    func testLinesWithoutABlankBetweenAreOneParagraph() {
        XCTAssertEqual(MarkdownEmailRenderer.html(from: "Anna Li\nAcme\n\nNext"), "<p>Anna Li<br>\nAcme</p>\n<p>Next</p>")
        XCTAssertEqual(MarkdownEmailRenderer.html(from: "Intro\n- one\nAfter"), "<p>Intro</p>\n<ul>\n<li>one</li>\n</ul>\n<p>After</p>")
    }

    func testAMarkerWithoutASpaceIsNotAQuote() {
        XCTAssertEqual(MarkdownEmailRenderer.html(from: ">5 items"), "<p>&gt;5 items</p>")
    }
}
