import SwiftUI
import WebKit
import XCTest
@testable import PlainpostUI

/// The reader's fold for the history quoted under an HTML reply.
final class HTMLQuotedHistoryFoldTests: XCTestCase {
    /// Outlook puts a "From: … Sent: …" header over the earlier message instead of a quote block.
    private static let outlookReply = """
    <div><p>Guten Tag, wir haben den Termin gebucht.</p>
    <p>M. Shah | Med. Praxisassistentin<br>Telefon 044 881 21 21</p>
    <p><i>Es ist wichtig, vertrauliche Informationen zu schützen.</i></p>
    <p>&nbsp;</p>
    <hr>
    <div style="border-top:solid #E1E1E1 1.0pt"><p><b>Von:</b> "Oleh Vdovenko" &lt;o@example.com&gt;<br>
    <b>An:</b> "Praxis" &lt;praxis@example.com&gt;<br>
    <b>Gesendet:</b> Mittwoch, 7. Oktober 2026 18:40:17<br>
    <b>Betreff:</b> Re: Anmeldung</p></div>
    <p>Hello. Can we book an appointment?</p>
    <div>On Oct 7, 2026 at 08:25 +0200, Praxis, wrote:</div>
    <blockquote type="cite"><p>Dear Mr Oleh</p></blockquote></div>
    """

    @MainActor
    func testAnOutlookReplyFoldsFromItsHeaderDownAndTheButtonShowsItAgain() async throws {
        let reader = try await Reader(html: Self.outlookReply)
        defer { reader.close() }

        let folded = try await reader.text()
        XCTAssertTrue(folded.contains("wir haben den Termin gebucht"))
        XCTAssertTrue(folded.contains("vertrauliche Informationen"), "the signature stays")
        XCTAssertFalse(folded.contains("Gesendet:"))
        XCTAssertFalse(folded.contains("Can we book an appointment"))
        XCTAssertFalse(folded.contains("Dear Mr Oleh"))
        let rule = try await reader.evaluate("getComputedStyle(document.querySelector('hr')).display") as? String
        XCTAssertEqual(rule, "none", "the rule above the header folds with it")
        let label = try await reader.evaluate("document.querySelector('[data-plainpost-quoted-history]').getAttribute('aria-label')") as? String
        XCTAssertEqual(label, "Show quoted text")
        let foldedHeight = try await reader.settledHeight()

        try await reader.tapFold()
        let shown = try await reader.text()
        XCTAssertTrue(shown.contains("Gesendet:"))
        XCTAssertTrue(shown.contains("Can we book an appointment"))
        XCTAssertTrue(shown.contains("Dear Mr Oleh"))
        let shownHeight = try await reader.settledHeight()
        XCTAssertGreaterThan(shownHeight, foldedHeight + 40, "the reader grows to hold the history")

        try await reader.tapFold()
        // The view is still tall when the page next reports its height for any other reason.
        _ = try await reader.evaluate("setTimeout(() => window.dispatchEvent(new Event('load')), 30); true")
        let refolded = try await reader.text()
        XCTAssertFalse(refolded.contains("Gesendet:"))
        let refoldedHeight = try await reader.settledHeight()
        XCTAssertEqual(refoldedHeight, foldedHeight, accuracy: 2, "and gives the space back when it folds again")
    }

    /// Mail that brings its own `<html>` and no doctype lays out in quirks mode, where the page
    /// and its body are always as tall as the view.
    @MainActor
    func testAMessageWithoutADoctypeGivesItsSpaceBackWhenItFoldsAgain() async throws {
        let reader = try await Reader(html: "<html><body>\(Self.outlookReply)</body></html>")
        defer { reader.close() }
        let mode = try await reader.evaluate("document.compatMode") as? String
        XCTAssertEqual(mode, "BackCompat")

        let foldedHeight = try await reader.settledHeight()
        XCTAssertLessThan(foldedHeight, 400)
        try await reader.tapFold()
        let shownHeight = try await reader.settledHeight()
        XCTAssertGreaterThan(shownHeight, foldedHeight + 40)
        try await reader.tapFold()
        _ = try await reader.evaluate("setTimeout(() => window.dispatchEvent(new Event('load')), 30); true")
        let refoldedHeight = try await reader.settledHeight()
        XCTAssertEqual(refoldedHeight, foldedHeight, accuracy: 2)
    }

    /// A reader opens at a placeholder height. A short message must give back what it doesn't
    /// use, with or without a doctype: the page's own box is never shorter than its view.
    @MainActor
    func testAShortMessageShrinksTheReaderToItsText() async throws {
        let short = "<div>testing</div><div><br></div><div>Best regards, Oleh</div>"
        for html in ["<!doctype html><html><body>\(short)</body></html>", "<html><body>\(short)</body></html>", short] {
            let reader = try await Reader(html: html, foldsQuotedHistory: false, viewHeight: 180)
            defer { reader.close() }
            let height = try await reader.settledHeight()
            // Three 26 px lines and the body's padding (28 px a side on the Mac, 12 on iPhone).
            XCTAssertLessThan(height, 150, html)
            XCTAssertGreaterThan(height, 60, "three lines still show: \(html)")
        }
    }

    /// Store mail wraps itself in a table as tall as the page (`height: 100%`). The page is as
    /// tall as the view, so the table must not hold a reader that opened tall at that height,
    /// with its rows stretched apart, whatever the doctype.
    @MainActor
    func testAFullHeightWrapperDoesNotHoldTheReaderAtItsViewHeight() async throws {
        let wrapper = """
        <table class="body" style="height: 100% !important; width: 100% !important;"><tr><td>
        <table style="width: 100%"><tr><td><h1>Kaffeemacher</h1></td></tr></table>
        <table style="width: 100%"><tr><td><p>Your order is on the way</p></td></tr></table>
        </td></tr></table>
        """
        let documents = [
            #"<!DOCTYPE html PUBLIC "-//W3C//DTD HTML 4.0 Transitional//EN" "http://www.w3.org/TR/REC-html40/loose.dtd"><html><head></head><body style="margin: 0;">\#(wrapper)</body></html>"#,
            "<!doctype html><html style=\"height:100%\"><head><style>html, body { height: 100% !important; }</style></head><body style=\"height:100%\">\(wrapper)</body></html>",
            wrapper,
        ]
        for html in documents {
            let reader = try await Reader(html: html, foldsQuotedHistory: false, viewHeight: 900)
            defer { reader.close() }
            let height = try await reader.settledHeight()
            XCTAssertLessThan(height, 300, html)
            let top = try await reader.evaluate("document.querySelector('h1').getBoundingClientRect().top") as? Double
            XCTAssertLessThan(try XCTUnwrap(top), 100, "the header starts at the top: \(html)")
        }
    }

    @MainActor
    func testALongMessageStillTakesItsFullHeight() async throws {
        let long = (1...40).map { "<p>Paragraph \($0) of a long message.</p>" }.joined()
        let reader = try await Reader(html: long, foldsQuotedHistory: false, viewHeight: 180)
        defer { reader.close() }
        let height = try await reader.settledHeight()
        XCTAssertGreaterThan(height, 1000)
    }

    @MainActor
    func testAGmailReplyFoldsItsQuote() async throws {
        let reader = try await Reader(html: """
        <div dir="ltr">Sounds good, see you then.</div><br>
        <div class="gmail_quote gmail_quote_container"><div class="gmail_attr">On Tue, Maria wrote:<br></div>
        <blockquote class="gmail_quote"><div>Lunch on Friday?</div></blockquote></div>
        """)
        defer { reader.close() }

        let folded = try await reader.text()
        XCTAssertTrue(folded.contains("Sounds good"))
        XCTAssertFalse(folded.contains("Maria wrote"))
        XCTAssertFalse(folded.contains("Lunch on Friday"))
    }

    @MainActor
    func testTheAttributionLineAboveAQuoteFoldsWithIt() async throws {
        let reader = try await Reader(html: """
        <p>Thanks, that works.</p>
        <p>On Oct 7, 2026, Maria wrote:</p>
        <blockquote><p>Does Friday work?</p></blockquote>
        """)
        defer { reader.close() }

        let folded = try await reader.text()
        XCTAssertTrue(folded.contains("Thanks, that works."))
        XCTAssertFalse(folded.contains("Maria wrote"))
        XCTAssertFalse(folded.contains("Does Friday work"))
    }

    /// The fold's button says what it does, not "…".
    @MainActor
    func testTheFoldButtonSaysWhatItDoes() async throws {
        let reader = try await Reader(html: Self.outlookReply)
        defer { reader.close() }
        let label = "document.querySelector('[data-plainpost-quoted-history]').textContent"

        let folded = try await reader.evaluate(label) as? String
        XCTAssertEqual(folded, "Show quoted text")

        try await reader.tapFold()
        let shown = try await reader.evaluate(label) as? String
        XCTAssertEqual(shown, "Hide quoted text")
    }

    /// An older Plainpost reply: every quoted line its own block, the empty ones a bare ">".
    @MainActor
    func testAQuoteSentAsOneBlockPerLineFoldsAsAWhole() async throws {
        let reader = try await Reader(html: """
        <p>Thanks for the help.</p>
        <p>On Oct 5 at 12:26, Furrer Jeremy Shawn wrote:</p>
        <blockquote><p>Hello Mr. Vdovenko</p></blockquote>
        <p>&gt;</p>
        <blockquote><p>I will check in the afternoon.</p></blockquote>
        <p>&gt;</p>
        <blockquote><p>From: Oleh Vdovenko</p></blockquote>
        <blockquote><p>Sent: Monday, October 5, 2026 12:22 PM</p></blockquote>
        <p>&gt;</p>
        <blockquote><p>Best regards</p></blockquote>
        <p>&gt;</p>
        """)
        defer { reader.close() }

        let folded = try await reader.text()
        XCTAssertEqual(folded.replacingOccurrences(of: "Show quoted text", with: "").trimmingCharacters(in: .whitespacesAndNewlines), "Thanks for the help.")
    }

    @MainActor
    func testTheSendersOwnLineEndingInAColonStaysAboveTheFold() async throws {
        let reader = try await Reader(html: "<p>My answers are below:</p><blockquote><p>Does Friday work?</p></blockquote>")
        defer { reader.close() }

        let folded = try await reader.text()
        XCTAssertTrue(folded.contains("My answers are below:"))
        XCTAssertFalse(folded.contains("Does Friday work"))
    }

    @MainActor
    func testAFooterBelowTheQuoteStaysVisible() async throws {
        let reader = try await Reader(html: """
        <p>Thanks, that works.</p>
        <blockquote type="cite"><p>Does Friday work?</p></blockquote>
        <p>This message is confidential.</p>
        """)
        defer { reader.close() }

        let folded = try await reader.text()
        XCTAssertFalse(folded.contains("Does Friday work"))
        XCTAssertTrue(folded.contains("This message is confidential."))
    }

    @MainActor
    func testMessagesThatAreNotARepliedHistoryStayWhole() async throws {
        let whole = [
            // Nothing above the quote: the quote is the message.
            "<blockquote type=\"cite\"><p>Only a quote</p></blockquote>",
            // A forward is read for what it forwards.
            "<p>FYI</p><div class=\"gmail_quote\">---------- Forwarded message ---------<br>From: Maria<br>Date: Tue<br><br>Only a quote</div>",
            "<p>FYI</p><p>---------- Forwarded message ----------</p><p>From: Maria<br>Date: Tue</p><p>Only a quote</p>",
            // Replies written between the quotes.
            "<p>Inline:</p><blockquote type=\"cite\">First?</blockquote><p>Yes.</p><blockquote type=\"cite\">Only a quote</blockquote><p>No.</p>",
            // A pull quote in the middle of a newsletter.
            "<p>Our story</p><blockquote>Only a quote</blockquote><p>And it goes on.</p>",
        ]
        for html in whole {
            let reader = try await Reader(html: html)
            let text = try await reader.text()
            let button = try await reader.evaluate("document.querySelector('[data-plainpost-quoted-history]') === null") as? Bool
            XCTAssertTrue(text.contains("Only a quote"), html)
            XCTAssertEqual(button, true, html)
            reader.close()
        }
    }

    @MainActor
    func testAReaderThatDoesNotFoldShowsTheWholeMessage() async throws {
        let reader = try await Reader(html: Self.outlookReply, foldsQuotedHistory: false)
        defer { reader.close() }

        let text = try await reader.text()
        XCTAssertTrue(text.contains("Gesendet:"))
        XCTAssertTrue(text.contains("Dear Mr Oleh"))
    }

    @MainActor
    func testAFoldedDarkModeMessageShowsItsHistoryInTheColoursOfAnUnfoldedOne() async throws {
        let folding = try await Reader(html: Self.outlookReply, colorScheme: .dark)
        let whole = try await Reader(html: Self.outlookReply, foldsQuotedHistory: false, colorScheme: .dark)
        defer { folding.close(); whole.close() }

        try await folding.tapFold()
        let color = "getComputedStyle(document.querySelector('blockquote p')).color"
        let shown = try await folding.evaluate(color) as? String
        let expected = try await whole.evaluate(color) as? String
        XCTAssertNotNil(shown)
        XCTAssertEqual(shown, expected)
    }
}

/// A reader web view showing one message, as the conversation builds it.
@MainActor
private final class Reader {
    private final class Height { var value: CGFloat = 120 }

    private let height = Height()
    private let coordinator: HTMLMessageView.Coordinator
    private let webView: WKWebView

    /// `viewHeight` is the frame the reader opens at, before the page reports its own.
    init(
        html: String, foldsQuotedHistory: Bool = true, colorScheme: ColorScheme = .light,
        viewHeight: CGFloat = 120
    ) async throws {
        let height = height
        height.value = viewHeight
        coordinator = HTMLMessageView.Coordinator(
            contentHeight: Binding(get: { height.value }, set: { height.value = $0 })
        )
        webView = HTMLMessageView.makeWebView(coordinator: coordinator, foldsQuotedHistory: foldsQuotedHistory)
        webView.frame = CGRect(x: 0, y: 0, width: 390, height: viewHeight)
        coordinator.load(html: html, allowsRemoteContent: false, colorScheme: colorScheme, in: webView)
        for _ in 0..<200 {
            let ready = try? await webView.evaluateJavaScript(
                "document.readyState === 'complete' && document.body.innerText.trim() !== ''"
            ) as? Bool
            if ready == true { return }
            try await Task.sleep(for: .milliseconds(20))
        }
        XCTFail("Timed out waiting for the message to load")
    }

    func evaluate(_ script: String) async throws -> Any? {
        try await webView.evaluateJavaScript(script)
    }

    /// What the reader shows: `innerText` leaves folded content out.
    func text() async throws -> String {
        try await evaluate("document.body.innerText") as? String ?? ""
    }

    func tapFold() async throws {
        _ = try await evaluate("document.querySelector('[data-plainpost-quoted-history]').click(); true")
    }

    /// The height the reader asked for, once the view has taken it as the conversation does.
    func settledHeight() async throws -> CGFloat {
        for _ in 0..<3 {
            try await Task.sleep(for: .milliseconds(150))
            webView.frame.size.height = height.value
        }
        return height.value
    }

    func close() {
#if os(macOS)
        HTMLMessageView.dismantleNSView(webView, coordinator: coordinator)
#else
        HTMLMessageView.dismantleUIView(webView, coordinator: coordinator)
#endif
    }
}
