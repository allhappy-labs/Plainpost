import Foundation
import Observation
import PlainpostCore
#if os(macOS)
import AppKit
typealias ComposePlatformTextView = NSTextView
#else
import UIKit
typealias ComposePlatformTextView = UITextView
#endif

/// The body editor's brain, the same on iPhone, iPad and Mac. The text view (`UITextView`,
/// or the Mac's TextKit 1 `NSTextView`) forwards its edits here; this keeps the composer's body
/// in step, re-styles the edited paragraph, applies formatting at the selection, inserts
/// snippets at the caret, shows AI ghost text, lends the AI its selection, and watches for ";".
///
/// Programmatic edits (formatting, snippets, AI) are refused while an input method is
/// composing (marked text), and while ghost text shows the editor takes no edits at all.
@MainActor
@Observable
final class ComposeEditorController {
    /// The open snippet picker; nil when closed.
    private(set) var snippet: ComposeSnippetSession?

    @ObservationIgnored private(set) weak var textView: ComposePlatformTextView?
    @ObservationIgnored private(set) weak var composer: ComposerViewModel?
    /// The templates ";" finds. Empty keeps ";" an ordinary character.
    @ObservationIgnored var snippetTemplates: () -> [MailTemplate] = { [] }
    /// Escape in the editor with nothing else to close (the Mac composer closes).
    @ObservationIgnored var onCancel: () -> Void = {}
    @ObservationIgnored var style: MarkdownHighlighter.Style = .composer
    @ObservationIgnored private lazy var delegate = ComposeTextViewDelegate(controller: self)
    /// The canonical body this editor last wrote or showed, so the body coming back from the
    /// composer isn't pushed into the text view again.
    @ObservationIgnored private var lastText = ""
    /// What the next text change edited, for styling only its paragraph; nil styles all.
    @ObservationIgnored private var pendingEdit: NSRange?
    @ObservationIgnored private var pendingEditCount = 0
    /// Set while this controller changes the text view itself, so its callbacks are ignored.
    @ObservationIgnored private var isApplyingChange = false
    /// Set while this controller makes an edit through the text view (formatting, a snippet,
    /// an AI selection rewrite), which may happen while AI holds the body.
    @ObservationIgnored private var isEditing = false
    @ObservationIgnored private(set) var displayedGhost: ComposeGhost?
    /// The text view's own text and selection while ghost text covers them.
    @ObservationIgnored private var beforeGhost: (text: String, selection: NSRange)?
    /// Where the ";" of a picker closed with Escape (or a space with no match) is, so it stays
    /// closed while the caret stays in that word.
    @ObservationIgnored private var dismissedSnippetStart: Int?

    init() {}

    // MARK: Attaching

    /// Makes `textView` this composer's body editor and loads the body into it.
    func attach(_ textView: ComposePlatformTextView, composer: ComposerViewModel) {
        self.textView = textView
        self.composer = composer
        composer.body.editor = self
        textView.delegate = delegate
        displayedGhost = nil
        beforeGhost = nil
        textView.composeSuspendsUndo = false
        load(composer.bodyMarkdown, selection: composer.body.selection)
        if let ghost = composer.body.ghost { showGhost(ghost) }
    }

    /// Follows the composer: a body changed elsewhere (a template, an agent, AI Keep or Undo)
    /// is loaded; ghost text appears and goes. The host calls it on each update; it compares
    /// first, so a keystroke that came from this editor costs nothing here.
    func sync() {
        guard let composer, textView != nil else { return }
        let ghost = composer.body.ghost
        if ghost != displayedGhost {
            if let ghost {
                showGhost(ghost)
            } else {
                hideGhost()
            }
            return
        }
        guard ghost == nil else { return }
        let text = composer.bodyMarkdown
        guard text != lastText else { return }
        // A template or an AI body is one step Undo takes back; anything else (another
        // draft, a restore, an agent) starts the editor's history afresh.
        if composer.body.takeUndoableReplacement(), replaceUndoably(with: text, selection: composer.body.selection) {
            return
        }
        load(text, selection: composer.body.selection)
    }

    // MARK: Reading the editor

    var selectedRange: NSRange {
        guard let textView else { return composer?.body.selection ?? NSRange(location: 0, length: 0) }
        return textView.composeSelectedRange
    }

    var hasMarkedText: Bool { textView?.composeHasMarkedText ?? false }

    /// Writing Tools is working on the text: no AI ghost text then.
    var isWritingToolsActive: Bool { textView?.isWritingToolsActive ?? false }

    #if os(macOS)
    /// Whether the footer offers Writing Tools: Apple Intelligence is on, and no AI text waits.
    static var isWritingToolsAvailable: Bool { NSWritingToolsCoordinator.isWritingToolsAvailable }

    /// The footer's Writing Tools button: the editor takes the keyboard and Writing Tools opens
    /// on its selection (on the whole text when nothing is selected).
    func showWritingTools() {
        guard let textView, displayedGhost == nil else { return }
        textView.window?.makeFirstResponder(textView)
        textView.showWritingTools(nil)
    }
    #endif

    /// The editor's text: the text view's when there is one, else the body.
    private var currentText: String { textView?.composeString ?? composer?.bodyMarkdown ?? "" }

    /// The caret's rectangle in the editor view's own coordinates (top-left origin), for
    /// anchoring the snippet picker; nil when the editor isn't on screen.
    func caretRect() -> CGRect? {
        guard let textView else { return nil }
        let range = textView.composeSelectedRange
        #if os(macOS)
        guard let window = textView.window else { return nil }
        let caret = NSRange(location: NSMaxRange(range), length: 0)
        let onScreen = textView.firstRect(forCharacterRange: caret, actualRange: nil)
        let root: NSView = textView.enclosingScrollView ?? textView
        var rect = root.convert(window.convertFromScreen(onScreen), from: nil)
        if !root.isFlipped { rect.origin.y = root.bounds.height - rect.maxY }
        rect.size.width = max(rect.size.width, 1)
        return rect
        #else
        guard let position = textView.selectedTextRange?.end else { return nil }
        let caret = textView.caretRect(for: position)
        return caret.offsetBy(dx: -textView.contentOffset.x, dy: -textView.contentOffset.y)
        #endif
    }

    // MARK: Editing

    /// Applies a formatting command at the selection (wrapping it, or a placeholder at the caret).
    func apply(_ command: MarkdownEditorCommand) {
        guard !hasMarkedText, displayedGhost == nil else { return }
        let result = MarkdownEditorFormatting.apply(command, to: currentText, selection: selectedRange)
        replaceAll(with: result.markdown, selection: result.selection)
    }

    /// The selected text, for AI: nil when nothing (or only whitespace) is selected.
    func selectedText() -> MarkdownEditorSelection? {
        guard displayedGhost == nil else { return nil }
        return MarkdownEditorFormatting.selection(in: currentText, range: selectedRange)
    }

    /// Puts `replacement` where `selection` was and selects it. Refuses (false) when the text or
    /// selection changed since `selection` was read, or while an input method is composing.
    func replaceSelection(_ selection: MarkdownEditorSelection, with replacement: String) -> Bool {
        replaceSelection(selection, subrange: selection.range, with: replacement)
    }

    /// Like `replaceSelection(_:with:)` for only `subrange` of `original` (AI leaves quoted mail
    /// out of a selection that reached into it). The text and selection must still be exactly
    /// `original`, and `subrange` must lie inside it.
    func replaceSelection(_ original: MarkdownEditorSelection, subrange: NSRange, with replacement: String) -> Bool {
        guard !hasMarkedText, displayedGhost == nil, currentText == original.source,
              selectedRange == original.range,
              NSIntersectionRange(subrange, original.range) == subrange,
              MarkdownEditorFormatting.selection(in: original.source, range: subrange) != nil else { return false }
        return edit(subrange, with: replacement, selectingInserted: true)
    }

    // MARK: Snippets

    /// Opens the picker from the snippets button or ⌘;: the chosen snippet goes in at the caret.
    func openSnippetPicker() {
        snippet = ComposeSnippetSession(tokenRange: nil, query: "", highlighted: 0, anchor: caretRect())
    }

    /// The snippets button: a second press closes the picker it opened.
    func toggleSnippetPicker() {
        if let session = snippet, session.tokenRange == nil {
            closeSnippetPicker()
        } else {
            openSnippetPicker()
        }
    }

    func closeSnippetPicker() {
        if let token = snippet?.tokenRange { dismissedSnippetStart = token.location }
        snippet = nil
    }

    /// Moves the picker's highlight by `offset` rows.
    func moveSnippetHighlight(by offset: Int) {
        guard var session = snippet else { return }
        let count = ComposeSnippetMatcher.matches(snippetTemplates(), query: session.query).count
        guard count > 0 else { return }
        session.highlighted = min(max(session.highlighted + offset, 0), count - 1)
        snippet = session
    }

    /// Puts `template` in through the composer, over the ";query" typed to find it.
    func chooseSnippet(_ template: MailTemplate) {
        let range = snippet?.tokenRange
        snippet = nil
        dismissedSnippetStart = nil
        composer?.insertSnippet(template, replacing: range)
    }

    /// The highlighted match, for Return.
    private var highlightedSnippet: MailTemplate? {
        guard let session = snippet else { return nil }
        let matches = ComposeSnippetMatcher.matches(snippetTemplates(), query: session.query)
        guard !matches.isEmpty else { return nil }
        return matches[min(session.highlighted, matches.count - 1)]
    }

    /// After an edit or a caret move: opens, filters or closes the picker for a ";" word.
    private func updateSnippet(textChanged: Bool) {
        guard let textView, !textView.composeHasMarkedText else { return }
        let selection = textView.composeSelectedRange
        if let session = snippet, session.tokenRange == nil {
            // The button's picker closes once the person types on instead.
            if textChanged { snippet = nil }
            return
        }
        let templates = snippetTemplates()
        guard !templates.isEmpty, selection.length == 0,
              let token = ComposeSnippetTrigger.token(in: textView.composeString, caret: selection.location) else {
            if snippet != nil { snippet = nil }
            dismissedSnippetStart = nil
            return
        }
        guard token.range.location != dismissedSnippetStart else { return }
        let matches = ComposeSnippetMatcher.matches(templates, query: token.query)
        if token.query.last?.isWhitespace == true, matches.isEmpty {
            snippet = nil
            dismissedSnippetStart = token.range.location
            return
        }
        let highlighted = snippet?.query == token.query ? (snippet?.highlighted ?? 0) : 0
        let session = ComposeSnippetSession(tokenRange: token.range, query: token.query, highlighted: highlighted, anchor: caretRect())
        if snippet != session { snippet = session }
    }

    // MARK: Text view callbacks

    func textDidChange() {
        guard !isApplyingChange, let textView, let composer else { return }
        guard displayedGhost == nil else { return }
        let string = textView.composeString
        let canonical = MarkdownEmailRenderer.canonicalize(string)
        lastText = canonical
        if composer.bodyMarkdown != canonical { composer.bodyMarkdown = canonical }
        if !textView.composeHasMarkedText {
            restyle(textView)
        }
        textView.composeTextDidChangeProgrammatically()
        recordSelection(textView)
        updateSnippet(textChanged: true)
    }

    /// Escape: closes the snippet picker if it is open, else whatever the host closes.
    func escape() {
        if snippet != nil {
            closeSnippetPicker()
        } else {
            onCancel()
        }
    }

    func selectionDidChange() {
        guard !isApplyingChange, let textView, displayedGhost == nil else { return }
        recordSelection(textView)
        updateSnippet(textChanged: false)
    }

    /// Whether the text view may make an edit. Return picks the highlighted snippet while the
    /// picker is open for a ";" word; nothing is edited while ghost text shows.
    func shouldChangeText(in range: NSRange, replacement: String) -> Bool {
        // While AI writes the body, or its text waits for Keep or Undo, the body holds still.
        guard displayedGhost == nil, isEditing || composer?.isDraftingAIBody != true else { return false }
        if !isEditing, replacement == "\n", snippet != nil, let template = highlightedSnippet {
            chooseSnippet(template)
            return false
        }
        pendingEditCount += 1
        pendingEdit = NSRange(location: range.location, length: (replacement as NSString).length)
        return true
    }

    #if os(macOS)
    /// The Mac's key commands: the picker's Return, arrows and Escape; then Escape closes the
    /// composer, as before, unless an input method is composing.
    func doCommand(_ selector: Selector) -> Bool {
        if snippet != nil {
            switch selector {
            case #selector(NSResponder.insertNewline(_:)), #selector(NSResponder.insertTab(_:)):
                if let template = highlightedSnippet {
                    chooseSnippet(template)
                    return true
                }
            case #selector(NSResponder.moveUp(_:)):
                moveSnippetHighlight(by: -1)
                return true
            case #selector(NSResponder.moveDown(_:)):
                moveSnippetHighlight(by: 1)
                return true
            case #selector(NSResponder.cancelOperation(_:)):
                closeSnippetPicker()
                return true
            default:
                break
            }
        }
        guard selector == #selector(NSResponder.cancelOperation(_:)), let textView, !textView.hasMarkedText() else {
            return false
        }
        onCancel()
        return true
    }
    #endif

    /// Writing Tools finished: its edits may have reached anywhere, so the whole text is styled.
    func writingToolsDidEnd() {
        guard let textView, displayedGhost == nil else { return }
        pendingEdit = nil
        restyle(textView)
    }

    // MARK: Internals

    private func recordSelection(_ textView: ComposePlatformTextView) {
        guard let composer else { return }
        let selection = textView.composeSelectedRange
        if composer.body.selection != selection { composer.body.selection = selection }
    }

    private func restyle(_ textView: ComposePlatformTextView) {
        guard let storage = textView.composeTextStorage else { return }
        if pendingEditCount == 1, let edit = pendingEdit {
            MarkdownHighlighter.highlightEdit(storage, editedRange: edit, style: style)
        } else {
            MarkdownHighlighter.highlightAll(storage, style: style)
        }
        pendingEdit = nil
        pendingEditCount = 0
        textView.composeResetTypingAttributes(style)
    }

    /// Shows `text` (the body) in the text view, styled, with `selection`.
    private func load(_ text: String, selection: NSRange) {
        lastText = text
        guard let textView else { return }
        isApplyingChange = true
        defer { isApplyingChange = false }
        if textView.composeString != text {
            textView.composeString = text
            // Undo steps recorded against the old text would land on ranges that no longer
            // mean anything: the history starts here.
            textView.undoManager?.removeAllActions()
        }
        pendingEdit = nil
        pendingEditCount = 0
        if let storage = textView.composeTextStorage { MarkdownHighlighter.highlightAll(storage, style: style) }
        textView.composeResetTypingAttributes(style)
        textView.composeSelectedRange = Self.clamp(selection, to: text)
        textView.composeTextDidChangeProgrammatically()
    }

    private func showGhost(_ ghost: ComposeGhost) {
        guard let textView else { return }
        if displayedGhost == nil {
            beforeGhost = (textView.composeString, textView.composeSelectedRange)
        }
        displayedGhost = ghost
        snippet = nil
        isApplyingChange = true
        defer { isApplyingChange = false }
        // The ghost isn't an edit: Undo is off while it shows, so the history (recorded
        // against the text underneath) is never applied to it.
        textView.composeSuspendsUndo = true
        textView.composeString = ghost.proposed
        if let storage = textView.composeTextStorage {
            MarkdownHighlighter.highlightAll(storage, style: style)
            let length = storage.length
            let location = min(ghost.range.location, length)
            let range = NSRange(location: location, length: min(ghost.range.length, length - location))
            storage.addAttribute(.foregroundColor, value: style.ghostColor, range: range)
        }
        textView.composeSelectedRange = NSRange(location: min(NSMaxRange(ghost.range), (ghost.proposed as NSString).length), length: 0)
        textView.composeTextDidChangeProgrammatically()
    }

    private func hideGhost() {
        displayedGhost = nil
        guard let composer else { return }
        let saved = beforeGhost
        beforeGhost = nil
        if let saved, let textView {
            // The text view gets back exactly what it held, which the undo history matches.
            isApplyingChange = true
            textView.composeString = saved.text
            if let storage = textView.composeTextStorage { MarkdownHighlighter.highlightAll(storage, style: style) }
            textView.composeResetTypingAttributes(style)
            textView.composeSelectedRange = Self.clamp(saved.selection, to: saved.text)
            textView.composeTextDidChangeProgrammatically()
            isApplyingChange = false
        }
        textView?.composeSuspendsUndo = false
        let text = composer.bodyMarkdown
        guard text != lastText else { return }
        // Keep: the AI's text goes in as one edit, so Undo takes it back in one step.
        _ = composer.body.takeUndoableReplacement()
        if saved == nil || !replaceUndoably(with: text, selection: composer.body.selection) {
            load(text, selection: composer.body.selection)
        }
    }

    /// Replaces the whole text with `text` as one undoable edit, then selects `selection`.
    /// False when it can't (an input method is composing, ghost text shows, no text view).
    private func replaceUndoably(with text: String, selection: NSRange) -> Bool {
        guard let textView, !textView.composeHasMarkedText, displayedGhost == nil else { return false }
        if textView.composeString == text {
            lastText = MarkdownEmailRenderer.canonicalize(text)
            return true
        }
        #if os(macOS)
        textView.breakUndoCoalescing()
        #endif
        let full = NSRange(location: 0, length: (textView.composeString as NSString).length)
        guard edit(full, with: text, selectingInserted: false) else { return false }
        #if os(macOS)
        textView.breakUndoCoalescing()
        #endif
        textView.composeSelectedRange = Self.clamp(selection, to: textView.composeString)
        recordSelection(textView)
        return true
    }

    /// Replaces the whole text as one edit (formatting), then selects `selection`.
    private func replaceAll(with text: String, selection: NSRange) {
        guard let textView else {
            guard let composer else { return }
            composer.bodyMarkdown = MarkdownEmailRenderer.canonicalize(text)
            composer.body.selection = Self.clamp(selection, to: composer.bodyMarkdown)
            return
        }
        let full = NSRange(location: 0, length: (textView.composeString as NSString).length)
        guard edit(full, with: text, selectingInserted: false) else { return }
        textView.composeSelectedRange = Self.clamp(selection, to: textView.composeString)
        recordSelection(textView)
    }

    /// Replaces `range` with `text` through the text view, so it is undoable and the body
    /// follows. Selects the inserted text, or puts the caret after it.
    @discardableResult
    private func edit(_ range: NSRange, with text: String, selectingInserted: Bool) -> Bool {
        guard let textView, !textView.composeHasMarkedText, displayedGhost == nil else { return false }
        let length = (textView.composeString as NSString).length
        guard NSMaxRange(range) <= length else { return false }
        let inserted = NSRange(location: range.location, length: (text as NSString).length)
        isEditing = true
        defer { isEditing = false }
        #if os(macOS)
        guard textView.shouldChangeText(in: range, replacementString: text) else { return false }
        textView.textStorage?.replaceCharacters(in: range, with: text)
        textView.setSelectedRange(selectingInserted ? inserted : NSRange(location: NSMaxRange(inserted), length: 0))
        textView.didChangeText()
        #else
        guard let start = textView.position(from: textView.beginningOfDocument, offset: range.location),
              let end = textView.position(from: start, offset: range.length),
              let textRange = textView.textRange(from: start, to: end) else { return false }
        pendingEditCount += 1
        pendingEdit = inserted
        textView.replace(textRange, withText: text)
        textView.selectedRange = selectingInserted ? inserted : NSRange(location: NSMaxRange(inserted), length: 0)
        textDidChange()
        #endif
        return true
    }

    static func clamp(_ range: NSRange, to text: String) -> NSRange {
        let length = (text as NSString).length
        let location = min(max(range.location, 0), length)
        return NSRange(location: location, length: min(max(range.length, 0), length - location))
    }
}

extension ComposeEditorController: ComposeBodyEditing {
    func insertText(_ text: String, replacing range: NSRange?) -> Bool {
        guard textView != nil else { return false }
        let target = Self.clamp(range ?? selectedRange, to: currentText)
        return edit(target, with: text, selectingInserted: false)
    }
}

extension ComposeEditorController: ComposeAITextSelecting {}

// MARK: - The text view's delegate

#if os(macOS)
@MainActor
final class ComposeTextViewDelegate: NSObject, NSTextViewDelegate {
    unowned let controller: ComposeEditorController

    init(controller: ComposeEditorController) { self.controller = controller }

    func textDidChange(_ notification: Notification) { controller.textDidChange() }

    func textViewDidChangeSelection(_ notification: Notification) { controller.selectionDidChange() }

    func textView(_ textView: NSTextView, shouldChangeTextIn affectedCharRange: NSRange, replacementString: String?) -> Bool {
        controller.shouldChangeText(in: affectedCharRange, replacement: replacementString ?? "")
    }

    func textView(_ textView: NSTextView, doCommandBy commandSelector: Selector) -> Bool {
        controller.doCommand(commandSelector)
    }

    func textViewWritingToolsDidEnd(_ textView: NSTextView) { controller.writingToolsDidEnd() }
}
#else
@MainActor
final class ComposeTextViewDelegate: NSObject, UITextViewDelegate {
    unowned let controller: ComposeEditorController
    /// Keeps the host's focus binding in step with the text view.
    var focusChanged: (Bool) -> Void = { _ in }

    init(controller: ComposeEditorController) { self.controller = controller }

    func textViewDidChange(_ textView: UITextView) { controller.textDidChange() }

    func textViewDidChangeSelection(_ textView: UITextView) { controller.selectionDidChange() }

    func textView(_ textView: UITextView, shouldChangeTextIn range: NSRange, replacementText text: String) -> Bool {
        controller.shouldChangeText(in: range, replacement: text)
    }

    func textViewDidBeginEditing(_ textView: UITextView) { focusChanged(true) }

    func textViewDidEndEditing(_ textView: UITextView) { focusChanged(false) }

    func textViewWritingToolsDidEnd(_ textView: UITextView) { controller.writingToolsDidEnd() }
}
#endif

extension ComposeEditorController {
    #if os(iOS)
    /// The host's focus binding follows the text view.
    var focusChanged: (Bool) -> Void {
        get { delegate.focusChanged }
        set { delegate.focusChanged = newValue }
    }
    #endif
}

/// A body text view whose Undo can be switched off for a while.
@MainActor
protocol ComposeUndoSuspending: AnyObject {
    var suspendsUndo: Bool { get set }
}

// MARK: - One vocabulary over UITextView and NSTextView

extension ComposePlatformTextView {
    var composeString: String {
        get {
            #if os(macOS)
            string
            #else
            text ?? ""
            #endif
        }
        set {
            #if os(macOS)
            string = newValue
            #else
            text = newValue
            #endif
        }
    }

    var composeSelectedRange: NSRange {
        get {
            #if os(macOS)
            selectedRange()
            #else
            selectedRange
            #endif
        }
        set {
            #if os(macOS)
            setSelectedRange(newValue)
            #else
            selectedRange = newValue
            #endif
        }
    }

    var composeHasMarkedText: Bool {
        #if os(macOS)
        hasMarkedText()
        #else
        markedTextRange != nil
        #endif
    }

    var composeTextStorage: NSTextStorage? { textStorage }

    /// Undo and Redo do nothing while set (AI ghost text shows).
    var composeSuspendsUndo: Bool {
        get { (self as? any ComposeUndoSuspending)?.suspendsUndo ?? false }
        set { (self as? any ComposeUndoSuspending)?.suspendsUndo = newValue }
    }

    func composeResetTypingAttributes(_ style: MarkdownHighlighter.Style) {
        typingAttributes = style.baseAttributes
    }

    /// Redraws what depends on the text (the Mac's placeholder) after it changed. On iPhone and
    /// iPad the placeholder follows the composer's body (`ComposeTextView`).
    func composeTextDidChangeProgrammatically() {
        #if os(macOS)
        needsDisplay = true
        #endif
    }
}
