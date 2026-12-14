import XCTest
#if os(macOS)
import AppKit
#endif
import SwiftUI
@testable import PlainpostUI

final class MarkdownEditorFormattingTests: XCTestCase {
    func testInlineFormattingSerializesToCanonicalMarkdown() {
        let bold = MarkdownEditorFormatting.apply(.bold, to: "Hello", selection: NSRange(location: 0, length: 5))
        let italic = MarkdownEditorFormatting.apply(.italic, to: "Hello", selection: NSRange(location: 0, length: 5))
        let link = MarkdownEditorFormatting.apply(.link, to: "Docs", selection: NSRange(location: 0, length: 4))
        let code = MarkdownEditorFormatting.apply(.code, to: "value", selection: NSRange(location: 0, length: 5))

        XCTAssertEqual(bold.markdown, "**Hello**")
        XCTAssertEqual(italic.markdown, "*Hello*")
        XCTAssertEqual(link.markdown, "[Docs](https://)")
        XCTAssertEqual(code.markdown, "`value`")
    }

    func testBlockFormattingSerializesListsAndQuotes() {
        let bullets = MarkdownEditorFormatting.apply(.bulletList, to: "One\nTwo", selection: NSRange(location: 0, length: 7))
        let numbers = MarkdownEditorFormatting.apply(.numberedList, to: "One\nTwo", selection: NSRange(location: 0, length: 7))
        let quote = MarkdownEditorFormatting.apply(.quote, to: "One\nTwo", selection: NSRange(location: 0, length: 7))

        XCTAssertEqual(bullets.markdown, "- One\n- Two")
        XCTAssertEqual(numbers.markdown, "1. One\n2. Two")
        XCTAssertEqual(quote.markdown, "> One\n> Two")
    }

    #if os(macOS)
    @MainActor
    func testPlaceholderUsesTheTextContainersInsertionOrigin() {
        let storage = NSTextStorage()
        let layoutManager = NSLayoutManager()
        let container = NSTextContainer(containerSize: NSSize(width: 300, height: 300))
        storage.addLayoutManager(layoutManager)
        layoutManager.addTextContainer(container)
        container.lineFragmentPadding = 0
        let textView = PlaceholderMarkdownTextView(frame: NSRect(x: 0, y: 0, width: 300, height: 120), textContainer: container)
        textView.textContainerInset = NSSize(width: 4, height: 8)
        textView.placeholder = "Write your reply..."

        layoutManager.ensureLayout(for: container)
        let extraOrigin = layoutManager.extraLineFragmentUsedRect.origin
        let expectedOrigin = NSPoint(
            x: textView.textContainerOrigin.x + extraOrigin.x,
            y: textView.textContainerOrigin.y + extraOrigin.y
        )

        XCTAssertEqual(textView.placeholderDrawingOrigin, expectedOrigin)
        XCTAssertTrue(textView.isPlaceholderVisible)
        XCTAssertEqual(textView.accessibilityPlaceholderValue(), "Write your reply...")

        textView.string = "Reply"
        XCTAssertFalse(textView.isPlaceholderVisible)
    }
    #endif

    #if os(macOS)
    @MainActor
    func testEscapeCommandInvokesComposerCloseWhileTextViewIsFocused() {
        var didClose = false
        let controller = ComposeEditorController()
        controller.onCancel = { didClose = true }
        attach(NSTextView(), to: controller)

        let handled = controller.doCommand(#selector(NSResponder.cancelOperation(_:)))

        XCTAssertTrue(handled)
        XCTAssertTrue(didClose)
    }
    #endif

    #if os(macOS)
    @MainActor
    func testEscapeLeavesMarkedTextForTheInputMethodToCancel() {
        var didClose = false
        let controller = ComposeEditorController()
        controller.onCancel = { didClose = true }
        let textView = NSTextView()
        attach(textView, to: controller)
        textView.setMarkedText(
            "に",
            selectedRange: NSRange(location: 1, length: 0),
            replacementRange: NSRange(location: NSNotFound, length: 0)
        )

        let handled = controller.doCommand(#selector(NSResponder.cancelOperation(_:)))

        XCTAssertFalse(handled)
        XCTAssertFalse(didClose)
    }
    #endif

    func testSelectionIsTheSelectedTextOrNothing() {
        XCTAssertEqual(
            MarkdownEditorFormatting.selection(in: "Hello team", range: NSRange(location: 6, length: 4)),
            MarkdownEditorSelection(text: "team", range: NSRange(location: 6, length: 4), source: "Hello team")
        )
        XCTAssertNil(MarkdownEditorFormatting.selection(in: "Hello team", range: NSRange(location: 5, length: 0)))
        XCTAssertNil(MarkdownEditorFormatting.selection(in: "Hello   team", range: NSRange(location: 5, length: 3)), "only spaces")
        XCTAssertEqual(MarkdownEditorFormatting.selection(in: "Hi", range: NSRange(location: 1, length: 99))?.text, "i")
        XCTAssertEqual(MarkdownEditorFormatting.selection(in: "👋 team", range: NSRange(location: 3, length: 4))?.text, "team",
                       "ranges count UTF-16 units, as NSTextView does")
    }

    func testReplacingASelectionSelectsTheNewText() {
        let selection = MarkdownEditorSelection(text: "team", range: NSRange(location: 6, length: 4), source: "Hello team!")
        XCTAssertEqual(
            MarkdownEditorFormatting.replacing(selection, with: "everyone"),
            MarkdownEditorFormattingResult(markdown: "Hello everyone!", selection: NSRange(location: 6, length: 8))
        )
    }

    #if os(macOS)
    @MainActor
    func testControllerReadsAndReplacesTheTextViewsSelection() throws {
        let controller = ComposeEditorController()
        let textView = NSTextView()
        textView.string = "Hello team!"
        textView.setSelectedRange(NSRange(location: 6, length: 4))
        attach(textView, to: controller)

        let selection = try XCTUnwrap(controller.selectedText())
        XCTAssertEqual(selection.text, "team")
        XCTAssertTrue(controller.replaceSelection(selection, with: "everyone"))

        XCTAssertEqual(textView.string, "Hello everyone!")
        XCTAssertEqual(textView.selectedRange(), NSRange(location: 6, length: 8))
    }
    #endif

    #if os(macOS)
    @MainActor
    func testControllerRefusesASelectionThatMovedOrWhoseTextChanged() throws {
        let controller = ComposeEditorController()
        let textView = NSTextView()
        textView.string = "Hello team!"
        textView.setSelectedRange(NSRange(location: 6, length: 4))
        attach(textView, to: controller)
        let selection = try XCTUnwrap(controller.selectedText())

        textView.setSelectedRange(NSRange(location: 0, length: 5))
        XCTAssertFalse(controller.replaceSelection(selection, with: "everyone"))

        textView.string = "Hello team! More"
        textView.setSelectedRange(NSRange(location: 6, length: 4))
        XCTAssertFalse(controller.replaceSelection(selection, with: "everyone"))
        XCTAssertEqual(textView.string, "Hello team! More")
    }
    #endif

    #if os(macOS)
    @MainActor
    func testControllerRefusesToReplaceWhileAnInputMethodIsComposing() throws {
        let controller = ComposeEditorController()
        let textView = NSTextView()
        textView.string = "Hello team!"
        attach(textView, to: controller)
        textView.setMarkedText(
            "に",
            selectedRange: NSRange(location: 1, length: 0),
            replacementRange: NSRange(location: 11, length: 0)
        )
        XCTAssertTrue(textView.hasMarkedText())
        // A selection that matches the editor exactly as it now is, so only the marked text can refuse it.
        let selection = MarkdownEditorSelection(text: "に", range: textView.selectedRange(), source: textView.string)

        XCTAssertFalse(controller.replaceSelection(selection, with: "everyone"))
        XCTAssertEqual(textView.string, selection.source)
    }
    #endif

    #if os(macOS)
    @MainActor
    func testControllerReplacesOnlyASubrangeOfTheSelectionItWasRead() throws {
        let controller = ComposeEditorController()
        let textView = NSTextView()
        textView.string = "Hello team! Quoted"
        textView.setSelectedRange(NSRange(location: 6, length: 12))
        attach(textView, to: controller)
        let selection = try XCTUnwrap(controller.selectedText())

        XCTAssertTrue(controller.replaceSelection(selection, subrange: NSRange(location: 6, length: 5), with: "everyone"))
        XCTAssertEqual(textView.string, "Hello everyone Quoted")
        XCTAssertEqual(textView.selectedRange(), NSRange(location: 6, length: 8))
    }
    #endif

    #if os(macOS)
    @MainActor
    func testControllerRefusesASubrangeWhenTheSelectionGrewShrankOrFellOutside() throws {
        let controller = ComposeEditorController()
        let textView = NSTextView()
        textView.string = "Hello team! Quoted"
        textView.setSelectedRange(NSRange(location: 6, length: 5))
        attach(textView, to: controller)
        let selection = try XCTUnwrap(controller.selectedText())

        textView.setSelectedRange(NSRange(location: 0, length: 18))  // a superset of what was read
        XCTAssertFalse(controller.replaceSelection(selection, subrange: selection.range, with: "everyone"))
        textView.setSelectedRange(NSRange(location: 6, length: 2))  // a subset of it
        XCTAssertFalse(controller.replaceSelection(selection, subrange: selection.range, with: "everyone"))
        textView.setSelectedRange(selection.range)
        XCTAssertFalse(controller.replaceSelection(selection, subrange: NSRange(location: 6, length: 12), with: "everyone"),
                       "a subrange must lie inside the selection")
        XCTAssertEqual(textView.string, "Hello team! Quoted")
    }
    #endif

    @MainActor
    func testControllerWithoutAnEditorHasNoSelection() {
        let controller = ComposeEditorController()
        XCTAssertNil(controller.selectedText())
    }

    /// Composers the attached controllers write to; a controller holds its composer weakly.
    private var composers: [ComposerViewModel] = []

    #if os(macOS)
    /// Makes `textView` the body editor of a composer holding its text, keeping its selection.
    @MainActor
    private func attach(_ textView: NSTextView, to controller: ComposeEditorController) {
        let selection = textView.selectedRange()
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = textView.string
        composers.append(composer)
        controller.attach(textView, composer: composer)
        textView.setSelectedRange(selection)
    }
    #endif
}
