import XCTest
@testable import PlainpostCore

final class EmailBodyRendererTests: XCTestCase {
    func testASubjectOnlyMessageHasNoVisibleContent() {
        XCTAssertFalse(EmailBodyRenderer.render(.html(#"<div dir="ltr"><br></div>"#)).hasVisibleContent)
        XCTAssertFalse(EmailBodyRenderer.render(.html("<p>&nbsp;</p>\u{200B}<style>p{}</style>")).hasVisibleContent)
        XCTAssertFalse(EmailBodyRenderer.render(.html("")).hasVisibleContent)
        XCTAssertFalse(EmailBodyRenderer.render(.plainText(" \n\n ")).hasVisibleContent)
    }

    /// A tracking pixel is no content; a real image styled with `border-width: 0` still is.
    func testATrackingPixelIsNoVisibleContent() {
        XCTAssertFalse(EmailBodyRenderer.render(.html(#"<div></div><img src="https://t.example/o" width="1" height="1" border="0">"#)).hasVisibleContent)
        XCTAssertFalse(EmailBodyRenderer.render(.html(#"<img alt="" src="https://t.example/o" style="height:1px !important;width:1px !important">"#)).hasVisibleContent)
        XCTAssertTrue(EmailBodyRenderer.render(.html(#"<img src="cid:banner" width="600" style="border-width:0;max-height:2px">"#)).hasVisibleContent)
        XCTAssertTrue(EmailBodyRenderer.render(.html(#"<img src="cid:logo" width="120" height="20">"#)).hasVisibleContent)
    }

    func testTextImagesAndBackgroundsAreVisibleContent() {
        XCTAssertTrue(EmailBodyRenderer.render(.plainText("Hi")).hasVisibleContent)
        XCTAssertTrue(EmailBodyRenderer.render(.html("<div>Hi</div>")).hasVisibleContent)
        XCTAssertTrue(EmailBodyRenderer.render(.html(#"<img src="cid:logo">"#)).hasVisibleContent)
        XCTAssertTrue(EmailBodyRenderer.render(.html(#"<table background="https://x/y.png"><tr><td></td></tr></table>"#)).hasVisibleContent)
        XCTAssertTrue(EmailBodyRenderer.render(.html(#"<div style="background-image: url(x.png)"></div>"#)).hasVisibleContent)
        XCTAssertTrue(EmailBodyRenderer.render(.html("<hr>")).hasVisibleContent)
    }

    func testPlainTextBodyHasNoBlockedRemoteImages() {
        let rendered = EmailBodyRenderer.render(.plainText("Hello Alice\nCan you meet Tuesday?"))

        XCTAssertEqual(rendered.kind, .plainText)
        XCTAssertEqual(rendered.safeText, "Hello Alice\nCan you meet Tuesday?")
        XCTAssertEqual(rendered.blockedRemoteImageURLs, [])
    }

    func testSanitizesHTMLAndBlocksRemoteImages() {
        let input = """
        <html>
          <head>
            <style>.tracking { display: none; }</style>
            <script>alert("x")</script>
          </head>
          <body>
            <p>Hello <strong>Alice</strong></p>
            <img src="https://tracker.example/pixel.png">
            <img src="cid:inline-image">
          </body>
        </html>
        """

        let rendered = EmailBodyRenderer.render(.html(input))

        XCTAssertEqual(rendered.kind, .html)
        XCTAssertTrue(rendered.safeText.contains("Hello Alice"))
        XCTAssertFalse(rendered.safeText.contains("script"))
        XCTAssertFalse(rendered.safeText.contains("tracking"))
        XCTAssertFalse(rendered.safeText.contains("tracker.example"))
        XCTAssertEqual(rendered.blockedRemoteImageURLs, ["https://tracker.example/pixel.png"])
        XCTAssertTrue(rendered.safeHTML?.contains("<style>") == true)
        XCTAssertTrue(rendered.safeHTML?.contains("<img src=\"https://tracker.example/pixel.png\">") == true)
        XCTAssertFalse(rendered.safeHTML?.contains("<script") == true)
    }

    func testRemovesHTMLCommentsAndTemplateTokensWhilePreservingParagraphs() {
        let rendered = EmailBodyRenderer.render(
            .html("<!-- 96 *|MC:SUBJECT|* --> <p>Hello Alice</p><p>Second paragraph</p>")
        )

        XCTAssertFalse(rendered.safeText.contains("MC:SUBJECT"))
        XCTAssertFalse(rendered.safeText.contains("-->"))
        XCTAssertEqual(rendered.safeText, "Hello Alice\n\nSecond paragraph")
        XCTAssertEqual(rendered.safeHTML, " <p>Hello Alice</p><p>Second paragraph</p>")
    }

    /// Outlook, and many other senders, wrap their whole stylesheet in an HTML comment, which
    /// CSS ignores. The stylesheet stays; a comment outside it still goes.
    func testKeepsAStylesheetWrappedInAnHTMLComment() {
        let rendered = EmailBodyRenderer.render(.html("""
        <html><head><style><!--
        p.MsoNormal { margin:0cm; font-size:11.0pt; }
        --></style><!--[if gte mso 9]><xml><o:shapedefaults /></xml><![endif]--></head>
        <body><p class="MsoNormal">Hello</p><!-- note --></body></html>
        """))

        let html = try? XCTUnwrap(rendered.safeHTML)
        XCTAssertTrue(html?.contains("p.MsoNormal { margin:0cm; font-size:11.0pt; }") == true, html ?? "")
        XCTAssertFalse(html?.contains("<!--") == true, html ?? "")
        XCTAssertFalse(html?.contains("shapedefaults") == true, html ?? "")
        XCTAssertFalse(html?.contains("note") == true, html ?? "")
        XCTAssertEqual(rendered.safeText, "Hello")
    }

    /// A comment that hides markup inside a stylesheet can't bring it out.
    func testAStylesheetCommentNeverUncoversMarkup() {
        let rendered = EmailBodyRenderer.render(
            .html("<style><!-- </style><img src=x onerror=alert(1)><style> --></style><p>Hi</p>")
        )
        XCTAssertFalse(rendered.safeHTML?.contains("onerror") == true, rendered.safeHTML ?? "")
    }

    func testRemovesGeneratedMarkupFromPlainTextWhilePreservingParagraphs() {
        let rendered = EmailBodyRenderer.render(
            .plainText("Intro\n\n<!-- hidden metadata -->\n96 *|MC:SUBJECT|*\nMessage body")
        )

        XCTAssertFalse(rendered.safeText.contains("hidden metadata"))
        XCTAssertFalse(rendered.safeText.contains("MC:SUBJECT"))
        XCTAssertEqual(rendered.safeText, "Intro\n\nMessage body")
    }
}

final class EmailBodyQuotableTextTests: XCTestCase {
    // The plain-text part of a shop's "subscription due" mail, which is its HTML page.
    private let htmlInPlainPart = """
    <div style='font-size:16px;font-family:-apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif'>
    <div style='max-width:560px;margin:0 auto;padding:2em 0;color:rgb(119,119,119);'>
    <table style='color:rgb(85,85,85);width:100%;margin: 1em 0;'>
    <tr>
    <td style='font-weight: normal;font-size:1.5em;margin: 0 0 1em 0;color:black;'>
    Your subscription order is due tomorrow
    </td>
    <td style='color:rgb(153,153,153);text-align:right;'>
    Subscription #2343
    </td>
    </tr>
    </table>
    <p>Edit it before it ships.</p>
    </div>
    </div>
    """

    func testHTMLInThePlainTextPartIsQuotedAsTheTextItShows() {
        let quoted = EmailBodyRenderer.quotableText(htmlInPlainPart)
        XCTAssertFalse(quoted.contains("<"), quoted)
        XCTAssertFalse(quoted.contains("style="), quoted)
        XCTAssertTrue(quoted.contains("Your subscription order is due tomorrow"), quoted)
        XCTAssertTrue(quoted.contains("Subscription #2343"), quoted)
        XCTAssertTrue(quoted.contains("Edit it before it ships."), quoted)
    }

    func testAnHTMLOnlyMessageIsQuotedFromItsHTML() {
        let quoted = EmailBodyRenderer.quotableText("", html: "<p>Hello</p><p>See you <b>soon</b></p>")
        XCTAssertEqual(quoted.trimmingCharacters(in: .whitespacesAndNewlines), "Hello\n\nSee you soon")
    }

    func testPlainTextIsQuotedUnchanged() {
        let body = "Hi,\n\nThe meeting is at <10:00> tomorrow.\n> earlier quote\nThanks"
        XCTAssertEqual(EmailBodyRenderer.quotableText(body, html: "<p>ignored</p>"), body)
    }
}
