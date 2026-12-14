#if os(macOS)
import AppKit
import SwiftUI
import XCTest
import PlainpostCore
@testable import PlainpostUI
import PlainpostAI

@MainActor
final class ComposeAIMacSelectionTests: XCTestCase {
    func testTheMenuRewritesOnlyTheEditorsSelectionAndUndoes() async throws {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello team.\n\nsee you tuesday"
        let controller = ComposeEditorController()
        let textView = NSTextView()
        controller.attach(textView, composer: composer)
        XCTAssertEqual(textView.string, composer.bodyMarkdown, "attaching loads the body")
        textView.setSelectedRange(NSRange(location: 13, length: 15))

        let menu = ComposeAIMenuModel(composer: composer, services: ComposeAIServices(
            status: { .available(runsLocally: true, providerName: "Apple Foundation Models") },
            rewrite: { text, _ in text == "see you tuesday" ? "See you Tuesday." : "unexpected: \(text)" },
            translationLanguages: { [] }
        ))
        menu.textSelection = controller

        await menu.run(.proofread)

        XCTAssertEqual(textView.string, "Hello team.\n\nSee you Tuesday.")
        XCTAssertEqual(textView.selectedRange(), NSRange(location: 13, length: 16), "the new text stays selected")
        XCTAssertEqual(composer.bodyMarkdown, "Hello team.\n\nSee you Tuesday.")
        XCTAssertTrue(menu.showsUndo)
        menu.undoLastChange()
        XCTAssertEqual(composer.bodyMarkdown, "Hello team.\n\nsee you tuesday")
    }

    func testASelectionOverQuotedMailIsCutBackInTheRealEditor() async throws {
        let quote = "On Sep 26, Maria Chen wrote:\n> Secret plans"
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello team.\n\nsee you tuesday\n\n" + quote
        let controller = ComposeEditorController()
        let textView = NSTextView()
        controller.attach(textView, composer: composer)
        XCTAssertEqual(textView.string, composer.bodyMarkdown, "attaching loads the body")
        textView.setSelectedRange(NSRange(location: 13, length: (composer.bodyMarkdown as NSString).length - 13))

        let sent = SentTexts()
        let menu = ComposeAIMenuModel(composer: composer, services: ComposeAIServices(
            status: { .available(runsLocally: true, providerName: "Apple Foundation Models") },
            rewrite: { text, _ in
                await sent.record(text)
                return "See you Tuesday."
            },
            translationLanguages: { [] }
        ))
        menu.textSelection = controller

        await menu.run(.proofread)

        let texts = await sent.texts
        XCTAssertEqual(texts, ["see you tuesday\n\n"])
        XCTAssertEqual(textView.string, "Hello team.\n\nSee you Tuesday.\n\n" + quote)
        XCTAssertEqual(composer.bodyMarkdown, textView.string)
        menu.undoLastChange()
        XCTAssertEqual(composer.bodyMarkdown, "Hello team.\n\nsee you tuesday\n\n" + quote)
    }

    /// The AI bar's text waits in the real editor as grey ghost text over the selection; the
    /// editor takes no typing meanwhile; Undo gives the text view back exactly what it held.
    func testGhostTextShowsInTheEditorAndUndoRestoresIt() async throws {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello team.\n\nsee you tuesday"
        let controller = ComposeEditorController()
        let textView = NSTextView()
        controller.attach(textView, composer: composer)
        textView.setSelectedRange(NSRange(location: 13, length: 15))
        let menu = ComposeAIMenuModel(composer: composer, services: ComposeAIServices(
            status: { .available(runsLocally: true, providerName: "Apple Foundation Models") },
            rewrite: { _, _ in "See you Tuesday." },
            translationLanguages: { [] }
        ))
        menu.textSelection = controller

        await menu.run(.proofread, output: .ghost)
        controller.sync()

        XCTAssertEqual(composer.bodyMarkdown, "Hello team.\n\nsee you tuesday", "the body waits for Keep")
        XCTAssertEqual(textView.string, "Hello team.\n\nSee you Tuesday.", "the editor shows the AI text")
        XCTAssertFalse(composer.canSend)
        XCTAssertFalse(controller.shouldChangeText(in: NSRange(location: 0, length: 0), replacement: "x"),
                       "the editor is read-only while ghost text shows")

        menu.discardGhost()
        controller.sync()
        XCTAssertEqual(textView.string, "Hello team.\n\nsee you tuesday")
        XCTAssertEqual(composer.bodyMarkdown, "Hello team.\n\nsee you tuesday")
        XCTAssertEqual(textView.selectedRange(), NSRange(location: 13, length: 15), "the selection comes back too")
    }

    func testKeepingGhostTextOverASelectionAppliesItAndOffersUndo() async throws {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello team.\n\nsee you tuesday"
        let controller = ComposeEditorController()
        let textView = NSTextView()
        controller.attach(textView, composer: composer)
        textView.setSelectedRange(NSRange(location: 13, length: 15))
        let menu = ComposeAIMenuModel(composer: composer, services: ComposeAIServices(
            status: { .available(runsLocally: true, providerName: "Apple Foundation Models") },
            rewrite: { _, _ in "See you Tuesday." },
            translationLanguages: { [] }
        ))
        menu.textSelection = controller

        await menu.run(.proofread, output: .ghost)
        controller.sync()
        menu.keepGhost()
        controller.sync()

        XCTAssertEqual(composer.bodyMarkdown, "Hello team.\n\nSee you Tuesday.")
        XCTAssertEqual(textView.string, composer.bodyMarkdown)
        XCTAssertEqual(textView.selectedRange(), NSRange(location: 13, length: 16), "the kept text is selected")
        XCTAssertTrue(menu.showsUndo)
        menu.undoLastChange()
        controller.sync()
        XCTAssertEqual(textView.string, "Hello team.\n\nsee you tuesday")
    }

    /// Formatting applies at the selection in the real editor, and the body follows.
    func testFormattingWrapsTheSelectionInTheEditor() {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello team, see you"
        let controller = ComposeEditorController()
        let textView = NSTextView()
        controller.attach(textView, composer: composer)
        textView.setSelectedRange(NSRange(location: 6, length: 4))

        controller.apply(.bold)

        XCTAssertEqual(textView.string, "Hello **team**, see you")
        XCTAssertEqual(composer.bodyMarkdown, "Hello **team**, see you")
        XCTAssertEqual(textView.selectedRange(), NSRange(location: 8, length: 4))

        textView.setSelectedRange(NSRange(location: 23, length: 0))
        controller.apply(.italic)
        XCTAssertEqual(composer.bodyMarkdown, "Hello **team**, see you*italic text*", "at the caret, not anywhere else")
    }

    /// A snippet goes in at the editor's caret, replacing the ";query" typed to find it.
    func testASnippetReplacesTheSemicolonWordAtTheCaret() throws {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hi ;tha there"
        let controller = ComposeEditorController()
        let textView = NSTextView()
        controller.attach(textView, composer: composer)
        let template = MailTemplate(name: "Thanks", bodyMarkdown: "Thank you!", createdAt: Date())
        controller.snippetTemplates = { [template] }
        textView.setSelectedRange(NSRange(location: 7, length: 0))
        controller.selectionDidChange()

        let session = try XCTUnwrap(controller.snippet, "the caret sits in a \";\" word")
        XCTAssertEqual(session.tokenRange, NSRange(location: 3, length: 4))
        XCTAssertEqual(session.query, "tha")
        XCTAssertFalse(controller.shouldChangeText(in: NSRange(location: 7, length: 0), replacement: "\n"),
                       "Return picks the highlighted snippet")

        XCTAssertNil(controller.snippet)
        XCTAssertEqual(composer.bodyMarkdown, "Hi Thank you! there")
        XCTAssertEqual(textView.selectedRange(), NSRange(location: 13, length: 0), "the caret is after the snippet")
    }

    /// While an input method is composing, a snippet changes nothing, not even the subject.
    func testASnippetIsRefusedWhileAnInputMethodIsComposing() {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hi "
        let controller = ComposeEditorController()
        let textView = NSTextView()
        controller.attach(textView, composer: composer)
        textView.setSelectedRange(NSRange(location: 3, length: 0))
        textView.setMarkedText("に", selectedRange: NSRange(location: 1, length: 0), replacementRange: NSRange(location: 3, length: 0))
        XCTAssertTrue(textView.hasMarkedText())
        let body = composer.bodyMarkdown
        let text = textView.string

        composer.insertSnippet(MailTemplate(name: "Thanks", subject: "Thanks", bodyMarkdown: "Thank you!", createdAt: Date()), replacing: nil)

        XCTAssertEqual(textView.string, text)
        XCTAssertEqual(composer.bodyMarkdown, body)
        XCTAssertEqual(composer.subject, "")
    }

    func testEscapeClosesThePickerBeforeItClosesTheComposer() throws {
        var closed = false
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hi ;t"
        let controller = ComposeEditorController()
        controller.onCancel = { closed = true }
        let textView = NSTextView()
        controller.attach(textView, composer: composer)
        controller.snippetTemplates = { [MailTemplate(name: "Thanks", bodyMarkdown: "Thank you!", createdAt: Date())] }
        textView.setSelectedRange(NSRange(location: 5, length: 0))
        controller.selectionDidChange()
        XCTAssertNotNil(controller.snippet)

        XCTAssertTrue(controller.doCommand(#selector(NSResponder.cancelOperation(_:))))
        XCTAssertNil(controller.snippet)
        XCTAssertFalse(closed)
        controller.selectionDidChange()
        XCTAssertNil(controller.snippet, "it stays closed for that word")
        XCTAssertTrue(controller.doCommand(#selector(NSResponder.cancelOperation(_:))))
        XCTAssertTrue(closed)
    }
}

private actor SentTexts {
    private(set) var texts: [String] = []
    func record(_ text: String) { texts.append(text) }
}
#endif
