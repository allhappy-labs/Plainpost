#if os(macOS)
import AppKit
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// The Mac body editor's Undo after the composer replaces the body wholesale: a template or an
/// AI body is one step Undo takes back; anything else starts the history afresh; and nothing
/// can be undone while AI ghost text shows, so Undo never lands on ranges of other text.
@MainActor
final class ComposeEditorUndoTests: XCTestCase {
    private var windows: [NSWindow] = []

    override func tearDown() {
        windows.forEach { $0.close() }
        windows.removeAll()
        super.tearDown()
    }

    func testATemplateIsOneUndoableStep() throws {
        let (composer, controller, textView) = makeEditor()
        type("Hello", into: textView)
        XCTAssertEqual(composer.bodyMarkdown, "Hello")

        composer.applyTemplate(MailTemplate(id: "tpl_thanks", name: "Thanks", bodyMarkdown: "Thanks!", createdAt: Date(timeIntervalSince1970: 0)))
        controller.sync()
        XCTAssertEqual(textView.string, composer.bodyMarkdown)
        XCTAssertTrue(textView.string.contains("Thanks!"))

        let undo = try XCTUnwrap(textView.undoManager)
        XCTAssertTrue(undo.canUndo)
        undo.undo()
        XCTAssertEqual(textView.string, "Hello", "one Undo takes the template back, and only it")
        XCTAssertEqual(composer.bodyMarkdown, "Hello")
    }

    func testKeepingAIGhostTextIsOneUndoableStepAndUndoIsOffWhileItShows() throws {
        let (composer, controller, textView) = makeEditor()
        type("Draft", into: textView)
        let proposed = "Draft, finished by AI."
        composer.body.ghost = ComposeGhost(source: "Draft", proposed: proposed,
                                           range: NSRange(location: 5, length: 17), selectionAfterKeep: nil,
                                           keptMessage: "Finished")
        controller.sync()
        XCTAssertEqual(textView.string, proposed)
        XCTAssertNil(textView.undoManager, "no Undo while the ghost shows: the history belongs to the text underneath")

        // Keep, as ComposeAIMenuModel.keepGhost does it.
        composer.body.ghost = nil
        XCTAssertTrue(composer.applyAIDraftBody(proposed))
        controller.sync()
        XCTAssertEqual(textView.string, proposed)
        let undo = try XCTUnwrap(textView.undoManager)
        undo.undo()
        XCTAssertEqual(textView.string, "Draft", "Undo takes the AI's text back in one step")
        XCTAssertEqual(composer.bodyMarkdown, "Draft")
    }

    func testDiscardingGhostTextLeavesTheHistoryUsable() throws {
        let (composer, controller, textView) = makeEditor()
        type("Draft", into: textView)
        composer.body.ghost = ComposeGhost(source: "Draft", proposed: "Something else entirely",
                                           range: NSRange(location: 0, length: 23), selectionAfterKeep: nil,
                                           keptMessage: "")
        controller.sync()
        composer.body.ghost = nil
        controller.sync()
        XCTAssertEqual(textView.string, "Draft")
        let undo = try XCTUnwrap(textView.undoManager)
        XCTAssertTrue(undo.canUndo)
        undo.undo()
        XCTAssertEqual(textView.string, "", "Undo still undoes the typing, on the text it was recorded on")
    }

    func testAnotherDraftStartsTheHistoryAfresh() throws {
        let (composer, controller, textView) = makeEditor()
        type("Typed into the first draft", into: textView)
        composer.restore(from: ComposerRestoreSnapshot(
            to: "", cc: "", bcc: "", subject: "", bodyMarkdown: "Another draft", presentationMode: .newMessage,
            replyContext: nil, includesQuotedHistory: true))
        controller.sync()
        XCTAssertEqual(textView.string, "Another draft")
        XCTAssertEqual(textView.undoManager?.canUndo, false, "nothing recorded against the old text can be undone")
    }

    // MARK: Helpers

    private func makeEditor() -> (ComposerViewModel, ComposeEditorController, PlaceholderMarkdownTextView) {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = ""
        let controller = ComposeEditorController()
        let textView = PlaceholderMarkdownTextView(frame: NSRect(x: 0, y: 0, width: 300, height: 200))
        textView.allowsUndo = true
        textView.isRichText = false
        // A window gives the text view its undo manager; it is never shown.
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 300, height: 200), styleMask: [.titled],
                              backing: .buffered, defer: true)
        window.isReleasedWhenClosed = false
        window.contentView = textView
        windows.append(window)
        controller.attach(textView, composer: composer)
        window.makeFirstResponder(textView)
        return (composer, controller, textView)
    }

    /// Typing, as the keyboard does it: through the text view, which records Undo.
    private func type(_ text: String, into textView: NSTextView) {
        for character in text {
            textView.insertText(String(character), replacementRange: textView.selectedRange())
        }
        textView.breakUndoCoalescing()
        endEvent()
    }

    /// Ends the current event, as the run loop does between key presses and clicks: the undo
    /// manager closes its group for it.
    private func endEvent() {
        RunLoop.current.run(mode: .default, before: Date().addingTimeInterval(0.01))
    }
}

#endif
