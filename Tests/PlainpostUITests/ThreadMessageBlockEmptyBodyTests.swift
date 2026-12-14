import ImageIO
import PlainpostCore
import SwiftUI
import XCTest
@testable import PlainpostUI

/// A subject-only message (Gmail's `<div dir="ltr"><br></div>`) reads as one muted line on both
/// apps, not the HTML body's empty 180 pt card.
@MainActor
final class ThreadMessageBlockEmptyBodyTests: XCTestCase {
    func testASubjectOnlyMessageShowsOneLineNotAnEmptyCard() throws {
        let message = ThreadMessageModel(
            id: "msg-empty",
            sender: "oleh@example.com",
            body: .html(#"<div dir="ltr"><br></div>"#)
        )
        let height = try renderedHeight(ThreadMessageBlock(message: message))
        XCTAssertGreaterThan(height, 8)
        XCTAssertLessThan(height, 60, "an empty body draws a card, not the notice line")
    }

    /// A page its web view found blank (height 0, as Superhuman's reminder on an iPhone, its one
    /// button hidden by its own stylesheet) shows the notice line, not an empty card; a page with
    /// a height keeps its card.
    func testAPageThatRendersNothingShowsTheNoticeNotAnEmptyCard() throws {
        let html = #"<div><a class="mobile-invisible" href="https://example.com">Go to Superhuman</a></div>"#
        let blank = ThreadMessageModel(id: "msg-rendered-blank", sender: "reminder@example.com", body: .html(html))
        HTMLMessageHeightCache.record(0, for: blank.id)
        let height = try renderedHeight(ThreadMessageBlock(message: blank))
        XCTAssertGreaterThan(height, 8, "the notice line")
        XCTAssertLessThan(height, 60, "no card")

        let shown = ThreadMessageModel(id: "msg-rendered-shown", sender: "reminder@example.com", body: .html(html))
        XCTAssertGreaterThan(try renderedHeight(ThreadMessageBlock(message: shown)), 150, "the card at its placeholder height")
    }

    func testAPlainTextBodyStillShowsItsText() throws {
        let message = ThreadMessageModel(
            id: "msg-text",
            sender: "oleh@example.com",
            body: .plainText("One\nTwo\nThree\nFour")
        )
        XCTAssertGreaterThan(try renderedHeight(ThreadMessageBlock(message: message)), 60)
    }

    func testAnImageOnlyHTMLBodyKeepsItsCard() {
        XCTAssertTrue(EmailBodyRenderer.render(.html(#"<div><img src="cid:a"></div>"#)).hasVisibleContent)
    }

    private func renderedHeight(_ view: some View) throws -> CGFloat {
        let renderer = ImageRenderer(content: view.frame(width: 360).padding(12))
        renderer.scale = 2
        #if os(macOS)
        let image = try XCTUnwrap(renderer.cgImage)
        #else
        let image = try XCTUnwrap(renderer.uiImage?.cgImage)
        #endif
        if let directory = ProcessInfo.processInfo.environment["PLAINPOST_CAPTURE_DIR"] {
            #if os(macOS)
            let platform = "mac"
            #else
            let platform = "ios"
            #endif
            let url = URL(fileURLWithPath: directory)
                .appendingPathComponent("empty-body-\(platform)-\(name.filter(\.isLetter)).png")
            if let destination = CGImageDestinationCreateWithURL(url as CFURL, "public.png" as CFString, 1, nil) {
                CGImageDestinationAddImage(destination, image, nil)
                CGImageDestinationFinalize(destination)
            }
        }
        return CGFloat(image.height) / renderer.scale - 24
    }
}
