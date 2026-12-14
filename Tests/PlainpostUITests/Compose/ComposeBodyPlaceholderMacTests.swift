#if os(macOS)
import AppKit
import SwiftUI
import PlainpostCore
import XCTest
@testable import PlainpostUI
import PlainpostDB

/// The Mac composer's empty body says "Write a message…" (a reply's, "Write a reply…"),
/// and stops once there is text.
@MainActor
final class ComposeBodyPlaceholderMacTests: XCTestCase {
    func testAnEmptyNewMessageShowsItsPlaceholder() async throws {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        let view = ComposeSurface(composer: composer, aiMenu: nil,
                                  suggestions: RecipientSuggestionProvider(contacts: nil, history: { .empty }),
                                  style: .window, close: {})
        let hosting = NSHostingView(rootView: view.frame(width: 760, height: 480))
        hosting.frame = NSRect(x: 0, y: 0, width: 760, height: 480)
        let window = NSWindow(contentRect: NSRect(x: -30_000, y: -30_000, width: 760, height: 480),
                              styleMask: [.borderless], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = hosting
        window.orderFrontRegardless()
        defer { window.orderOut(nil) }
        func settle() async throws {
            for _ in 0..<20 {
                try await Task.sleep(for: .milliseconds(25))
                hosting.layoutSubtreeIfNeeded()
            }
        }
        func find(_ view: NSView) -> PlaceholderMarkdownTextView? {
            if let textView = view as? PlaceholderMarkdownTextView { return textView }
            for subview in view.subviews { if let found = find(subview) { return found } }
            return nil
        }
        try await settle()
        let body = try XCTUnwrap(find(hosting))
        XCTAssertEqual(body.placeholder, ComposePlaceholder.message)
        XCTAssertTrue(body.isPlaceholderVisible)
        // r2 review: the placeholder was louder than the fields. It is the body's size at 40%
        // primary; r7 panel: the body is 14 pt, a step over the 13 pt fields and labels.
        XCTAssertEqual(body.font?.pointSize, 14)
        var alpha: CGFloat = 0
        body.effectiveAppearance.performAsCurrentDrawingAppearance {
            alpha = body.placeholderColor.usingColorSpace(.sRGB)?.alphaComponent ?? 0
        }
        // 40% of the primary label colour, which is itself ~85% opaque in light.
        XCTAssertEqual(alpha, 0.4 * 0.85, accuracy: 0.03)
        XCTAssertEqual(PlainpostTokens.Typography.composeBodySize, 14)

        composer.bodyMarkdown = "Hello"
        try await settle()
        XCTAssertFalse(body.isPlaceholderVisible, "the placeholder goes once there is text")
    }

    /// r1 review: "on focus the placeholder disappears and the caret drops a line". Focusing an
    /// empty reply keeps "Write a reply…" until the first keystroke, and the caret sits on its
    /// line, not one below. (The capture's Return went into an already-focused reply as a newline.)
    func testFocusingAnEmptyReplyKeepsThePlaceholderAndTheCaretOnTheFirstLine() async throws {
        let composer = ComposerViewModel.preview()
        composer.prepareReply(context: ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID("m1"), rfcMessageID: "<m1@x>",
            references: [], recipient: "priya@x.example", subject: "Plans", senderName: "Priya Shah",
            dateLabel: "Oct 1", quotedBody: "Agreed."
        ))
        let view = ComposeSurface(composer: composer, aiMenu: nil,
                                  suggestions: RecipientSuggestionProvider(contacts: nil, history: { .empty }),
                                  style: .inline, close: {})
        let hosting = NSHostingView(rootView: view.frame(width: 760, height: 420))
        hosting.frame = NSRect(x: 0, y: 0, width: 760, height: 420)
        let window = NSWindow(contentRect: NSRect(x: -30_000, y: -30_000, width: 760, height: 420),
                              styleMask: [.titled], backing: .buffered, defer: false)
        window.isReleasedWhenClosed = false
        window.contentView = hosting
        window.orderFrontRegardless()
        defer { window.orderOut(nil) }
        func settle() async throws {
            for _ in 0..<20 {
                try await Task.sleep(for: .milliseconds(25))
                hosting.layoutSubtreeIfNeeded()
            }
        }
        func find(_ view: NSView) -> PlaceholderMarkdownTextView? {
            if let textView = view as? PlaceholderMarkdownTextView { return textView }
            for subview in view.subviews { if let found = find(subview) { return found } }
            return nil
        }
        try await settle()
        let body = try XCTUnwrap(find(hosting))
        window.makeFirstResponder(body)
        try await settle()
        XCTAssertTrue(window.firstResponder === body)
        XCTAssertEqual(body.string, "", "focusing adds nothing to the body")
        XCTAssertEqual(body.placeholder, ComposePlaceholder.reply)
        XCTAssertTrue(body.isPlaceholderVisible, "the placeholder stays until the first keystroke")

        let caret = body.layoutManager!.extraLineFragmentRect.origin.y + body.textContainerOrigin.y
        XCTAssertEqual(caret, body.placeholderDrawingOrigin.y, accuracy: 1, "the caret is on the placeholder's line")
        XCTAssertLessThan(caret, 12, "the first line, under the top inset only")

        body.insertText("H", replacementRange: body.selectedRange())
        try await settle()
        XCTAssertFalse(body.isPlaceholderVisible)
        body.deleteBackward(nil)
        try await settle()
        XCTAssertTrue(body.isPlaceholderVisible, "back to empty, the placeholder returns")
    }
}
#endif
