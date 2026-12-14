import Foundation
import Observation

/// AI text shown in the body editor in grey, waiting for Keep or Undo. The body itself is
/// unchanged until Keep; Undo drops this and leaves the body byte for byte as it was.
public struct ComposeGhost: Equatable, Sendable {
    /// The body when the AI started. Keep applies only while the body still equals it.
    let source: String
    /// The body Keep would make, as the editor shows it.
    let proposed: String
    /// The AI's part of `proposed` (UTF-16), drawn in grey.
    let range: NSRange
    /// Where the selection goes after Keep: the AI's text, when it replaced a selection.
    let selectionAfterKeep: NSRange?
    /// The line the AI status row shows once Keep applied it, beside Undo.
    let keptMessage: String
}

/// What the body editor edits through, so text inserted by the composer (a snippet) lands
/// where the editor's caret is. The editor's text can differ from the canonical body (lines
/// can end in spaces the body drops), so insertions go through it while one is attached.
@MainActor
protocol ComposeBodyEditing: AnyObject {
    /// Replaces `range` (the selection when nil) in the editor's text with `text`, leaving the
    /// caret after it. False while an input method is composing, or the editor shows AI text.
    func insertText(_ text: String, replacing range: NSRange?) -> Bool
}

/// The body's text, the editor's selection, and AI ghost text, owned by `ComposerViewModel`.
/// Only the editor and what draws the ghost read it, so typing redraws nothing else.
///
/// Write the text through `ComposerViewModel.bodyMarkdown`, which keeps the draft's
/// bookkeeping (unsaved changes, autosave, Send's state) in step.
@MainActor
@Observable
public final class ComposeBody {
    /// The canonical Markdown body.
    public internal(set) var text: String {
        didSet {
            let length = (text as NSString).length
            if NSMaxRange(selection) > length {
                selection = NSRange(location: min(selection.location, length), length: 0)
            }
        }
    }
    /// The editor's selection (UTF-16, in the editor's text). Kept by the editor as it moves;
    /// where a snippet goes when no editor is attached.
    public var selection = NSRange(location: 0, length: 0)
    /// AI text waiting for Keep or Undo. Send waits while it shows.
    public internal(set) var ghost: ComposeGhost?
    /// The next wholesale change to `text` (a template, an AI body) is one undoable edit in the
    /// editor rather than a fresh start. Set through `ComposerViewModel`; the editor takes it.
    @ObservationIgnored var replacementIsUndoable = false

    /// Reads and clears `replacementIsUndoable`.
    func takeUndoableReplacement() -> Bool {
        defer { replacementIsUndoable = false }
        return replacementIsUndoable
    }

    /// The editor showing this body, when one is on screen.
    @ObservationIgnored weak var editor: (any ComposeBodyEditing)?

    init(text: String) {
        self.text = text
    }
}
