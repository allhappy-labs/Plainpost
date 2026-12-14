import Combine
import Foundation
import PlainpostAI
import PlainpostCore
#if os(iOS)
import UIKit
#endif

/// Whether the compose writing menu shows, and where its text goes.
public enum ComposeAIStatus: Equatable, Sendable {
    /// AI is off or unavailable: the menu isn't shown (spec D6).
    case hidden
    case available(runsLocally: Bool, providerName: String)
}

/// What the writing menu needs from the app: its status, the rewrite, and the Translate
/// languages. The runtime builds the live one (`PlainpostAppRuntime.makeComposeAIServices()`);
/// tests pass fakes.
public struct ComposeAIServices: Sendable {
    public var status: @MainActor @Sendable () -> ComposeAIStatus
    public var rewrite: @Sendable (_ text: String, _ action: ComposeAIAction) async throws -> String
    public var translationLanguages: @MainActor @Sendable () -> [TranslationLanguageOption]
    /// Drafts a reply to the message the composer answers and returns its body. Nil hides
    /// Draft reply. Throws `ComposerAIDraftFailure` with a reason the composer shows.
    public var draftReply: (@MainActor @Sendable (_ messageID: MessageID) async throws -> String)?

    public init(
        status: @escaping @MainActor @Sendable () -> ComposeAIStatus,
        rewrite: @escaping @Sendable (_ text: String, _ action: ComposeAIAction) async throws -> String,
        translationLanguages: @escaping @MainActor @Sendable () -> [TranslationLanguageOption],
        draftReply: (@MainActor @Sendable (_ messageID: MessageID) async throws -> String)? = nil
    ) {
        self.status = status
        self.rewrite = rewrite
        self.translationLanguages = translationLanguages
        self.draftReply = draftReply
    }

    /// No AI: the menu stays hidden.
    public static let unavailable = ComposeAIServices(
        status: { .hidden },
        rewrite: { _, _ in throw AIProviderError.unavailable },
        translationLanguages: { [] }
    )

    /// Draft reply through the reader's assistant, as the open composer's new body. The
    /// reader's draft path checks AI availability and throws `ComposerAIDraftFailure`. The
    /// runtime (both platforms) and the tests use this one adapter.
    @MainActor
    static func draftReplyBody(from assistant: ThreadAIAssistantViewModel, for messageID: MessageID) async throws -> String {
        let draft = try await assistant.draftReplyBody(for: messageID)
        return draft.bodyMarkdown ?? draft.bodyPlain
    }
}

/// The body editor's selection, so a non-empty selection is rewritten instead of the whole
/// body. The same editor on iPhone, iPad and Mac lends it (`ComposeEditorController`).
@MainActor
protocol ComposeAITextSelecting: AnyObject {
    func selectedText() -> MarkdownEditorSelection?
    /// Replaces `subrange` of `original`, which must still be exactly the editor's selection.
    func replaceSelection(_ original: MarkdownEditorSelection, subrange: NSRange, with replacement: String) -> Bool
    /// Writing Tools is working on the text: AI ghost text neither starts nor shows then.
    var isWritingToolsActive: Bool { get }
}

extension ComposeAITextSelecting {
    var isWritingToolsActive: Bool { false }
}

/// The compose writing menu and ✦ AI bar, shared by the iPhone sheet, the iPad composer and the
/// Mac window. It owns which entries show, the action running, its failure or notice, Undo, and
/// AI ghost text. Platforms only draw it and lend it the editor's selection (spec D8).
///
/// An action either applies its text at once (`Output.apply`, the writing menu) or offers it as
/// ghost text in the editor (`Output.ghost`, the AI bar): grey, with Keep and Undo, and Send
/// waits until one is chosen. Keep goes through the same checks and Undo as applying.
///
/// Only text the person wrote reaches the provider. Quoted mail (a forward's message, a
/// reopened reply's quote) is split off with `MailQuoteParts` and put back unchanged,
/// and a Mac selection that reaches into it is cut back to the text above it.
@MainActor
public final class ComposeAIMenuModel: ObservableObject {
    /// What the last AI change replaced, offered back while the body still equals `applied`.
    struct Undo: Equatable {
        let previous: String
        let applied: String
        let message: String
    }

    @Published private(set) var status: ComposeAIStatus = .hidden
    @Published private(set) var translationLanguages: [TranslationLanguageOption] = []
    /// What the status row says while an action runs; nil when nothing runs.
    @Published private(set) var progressText: String? { didSet { announceIfNew(progressText, was: oldValue) } }
    @Published private(set) var failure: String? { didSet { announceIfNew(failure, was: oldValue) } }
    @Published private(set) var notice: String? { didSet { announceIfNew(notice, was: oldValue) } }
    @Published private(set) var undo: Undo?
    @Published var isAskingForInstruction = false
    @Published var instruction = ""
    @Published var isConfirmingDraftReply = false

    /// `.unavailable` until the runtime connects AI.
    var services: ComposeAIServices
    /// Reads the status row's progress, failure and notice lines to VoiceOver as they appear:
    /// focus stays in the message. Tests replace it.
    var announce: @MainActor (String) -> Void = { MailAnnouncement.post($0) }
    /// The Mac editor, when the host has one.
    weak var textSelection: (any ComposeAITextSelecting)?
    let composer: ComposerViewModel
    /// Advances when an action starts or `stop()` runs, so a late answer is dropped.
    private var generation: UInt64 = 0
    /// This model set `composer.isDraftingAIBody` and must clear it.
    private var holdsComposerFlag = false

    static let changedMessage = "The message changed while the AI was writing, so its text wasn't used."
    static let quotedSelectionMessage = "Select only text you wrote. Quoted mail isn't sent to AI."
    static let needsTextMessage = "Write something first, then ask AI to change it."
    static let noChangeMessage = "AI suggested no changes."
    static let failureFallback = "AI couldn't change your text. Try again."
    static let rewriteUndoMessage = "AI changed your text. Review it before sending."
    static let draftUndoMessage = "AI draft added. Review it before sending."
    static let draftProgress = "Drafting a reply with AI…"
    /// The words Draft with AI has always used.
    static let draftChangedMessage = "The message changed while the AI was writing, so its draft wasn't used."
    static let draftFailureFallback = "Reply draft unavailable. Try again."
    static let writingToolsMessage = "Finish with Writing Tools first, then ask AI."

    /// Where an action's text goes: into the body at once, or into ghost text for Keep or Undo.
    enum Output: Equatable { case apply, ghost }

    public init(composer: ComposerViewModel, services: ComposeAIServices) {
        self.composer = composer
        self.services = services
    }

    var isVisible: Bool { status != .hidden }
    var isRunning: Bool { progressText != nil }
    var canStart: Bool { !isRunning && !composer.isWorking && !composer.isDraftingAIBody && composer.body.ghost == nil }
    /// First in the menu whenever the composer answers a message, on iPhone and Mac alike.
    var showsDraftReply: Bool { services.draftReply != nil && composer.replyContext != nil }
    /// Rewrites need text the person wrote. Draft reply and Adjust can start from nothing.
    var canRewrite: Bool { canStart && composer.hasAuthoredBodyText }
    var showsUndo: Bool {
        guard let undo, !isRunning else { return false }
        return composer.bodyMarkdown == undo.applied
    }
    var footer: String? { Self.footer(for: status, device: Self.deviceName) }

    /// Where the text goes, so the person sees it before choosing (spec §4.4).
    static func footer(for status: ComposeAIStatus, device: String) -> String? {
        switch status {
        case .hidden: nil
        case let .available(runsLocally, providerName): runsLocally ? "On this \(device)" : "Sent to \(providerName)"
        }
    }

    static var deviceName: String {
        #if os(macOS)
        "Mac"
        #else
        UIDevice.current.userInterfaceIdiom == .pad ? "iPad" : "iPhone"
        #endif
    }

    /// Reads the provider's status and languages; hosts call it when the composer appears.
    func refresh() {
        status = services.status()
        translationLanguages = services.translationLanguages()
    }

    func perform(_ action: ComposeAIAction, output: Output = .apply) {
        Task { await run(action, output: output) }
    }

    func submitInstruction(output: Output = .apply) {
        let text = instruction.trimmingCharacters(in: .whitespacesAndNewlines)
        instruction = ""
        guard !text.isEmpty else { return }
        perform(.adjust(instruction: text), output: output)
    }

    // MARK: Ghost text

    /// The AI text waiting for Keep or Undo.
    var ghost: ComposeGhost? { composer.body.ghost }

    /// The AI bar's Finish it: a reply with nothing written yet is drafted; otherwise what's
    /// written is expanded. Either way as ghost text.
    func finishIt() async {
        if showsDraftReply, !composer.hasAuthoredBodyText {
            await runDraftReply(output: .ghost)
        } else {
            await run(.expand, output: .ghost)
        }
    }

    /// Keep: the ghost text becomes the body, through the same path as applying, so a body
    /// that changed meanwhile is refused and Undo is offered.
    func keepGhost() {
        guard let ghost = composer.body.ghost else { return }
        composer.body.ghost = nil
        guard composer.bodyMarkdown == ghost.source, !composer.isSendScheduled else {
            show(failure: Self.changedMessage)
            return
        }
        let proposed = MarkdownEmailRenderer.canonicalize(ghost.proposed)
        guard composer.applyAIDraftBody(proposed) else {
            show(failure: Self.changedMessage)
            return
        }
        if let selection = ghost.selectionAfterKeep {
            composer.body.selection = ComposeEditorController.clamp(selection, to: composer.bodyMarkdown)
        }
        undo = Undo(previous: ghost.source, applied: composer.bodyMarkdown, message: ghost.keptMessage)
    }

    /// Undo on ghost text (or closing the bar): the body stays exactly as it was.
    func discardGhost() {
        guard composer.body.ghost != nil else { return }
        composer.body.ghost = nil
    }

    /// Offers `ghost` for Keep or Undo, unless Writing Tools has the text.
    private func offer(_ ghost: ComposeGhost) {
        guard textSelection?.isWritingToolsActive != true else {
            failure = Self.writingToolsMessage
            return
        }
        composer.body.ghost = ghost
    }

    /// The ghost for `output` written over the text above any quoted mail of `body`.
    static func bodyGhost(source: String, authored output: String, quoted: String?, keptMessage: String) -> ComposeGhost {
        let proposed = MarkdownEmailRenderer.canonicalize(MailQuoteParts.joined(authored: output, quoted: quoted))
        let length = min((MarkdownEmailRenderer.canonicalize(output) as NSString).length, (proposed as NSString).length)
        return ComposeGhost(
            source: source,
            proposed: proposed,
            range: NSRange(location: 0, length: length),
            selectionAfterKeep: nil,
            keptMessage: keptMessage
        )
    }

    private enum Target {
        case body(authored: String, quoted: String?)
        /// `selection` is the part of the editor's selection that isn't quoted mail; `original`
        /// is the whole selection as the editor held it, to check nothing moved.
        case selection(_ selection: MarkdownEditorSelection, original: MarkdownEditorSelection)

        var text: String {
            switch self {
            case let .body(authored, _): authored
            case let .selection(selection, _): selection.text
            }
        }
    }

    /// Runs `action` on the editor's selection if there is one, else on the text above any
    /// quoted mail. The answer replaces it only when nothing changed meanwhile, at once or as
    /// ghost text (`output`). No question is asked first: Undo covers it (spec D4).
    func run(_ action: ComposeAIAction, output: Output = .apply) async {
        guard canStart else { return }
        if output == .ghost, textSelection?.isWritingToolsActive == true {
            show(failure: Self.writingToolsMessage)
            return
        }
        let target: Target
        if let original = textSelection?.selectedText() {
            guard let selection = Self.authoredPart(of: original) else {
                show(failure: Self.quotedSelectionMessage)
                return
            }
            target = .selection(selection, original: original)
        } else {
            let parts = MailQuoteParts.split(composer.bodyMarkdown)
            if parts.authored.isEmpty, action.needsText {
                show(failure: Self.needsTextMessage)
                return
            }
            target = .body(authored: parts.authored, quoted: parts.quoted)
        }
        let started = begin(progress: action.progressText)
        composer.isDraftingAIBody = true
        holdsComposerFlag = true
        let before = composer.bodyMarkdown
        defer { finish(started) }

        let rewritten: String
        do {
            rewritten = try await services.rewrite(target.text, action)
        } catch {
            if started == generation { failure = Self.failureMessage(error) }
            return
        }
        guard started == generation else { return }
        guard composer.bodyMarkdown == before, !composer.isSendScheduled else {
            failure = Self.changedMessage
            return
        }
        let text = rewritten.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty,
              text != target.text.trimmingCharacters(in: .whitespacesAndNewlines) else {
            notice = Self.noChangeMessage
            return
        }
        if output == .ghost {
            switch target {
            case let .body(_, quoted):
                offer(Self.bodyGhost(source: before, authored: text, quoted: quoted, keptMessage: Self.rewriteUndoMessage))
            case let .selection(selection, original):
                let replacement = MailQuoteParts.keepingEdges(of: selection.text, around: text)
                let proposed = (original.source as NSString).replacingCharacters(in: selection.range, with: replacement)
                let inserted = NSRange(location: selection.range.location, length: (replacement as NSString).length)
                offer(ComposeGhost(
                    source: before, proposed: proposed, range: inserted,
                    selectionAfterKeep: inserted, keptMessage: Self.rewriteUndoMessage
                ))
            }
            return
        }
        let applied: Bool
        switch target {
        case let .body(_, quoted):
            composer.applyAIDraftBody(MailQuoteParts.joined(authored: text, quoted: quoted))
            applied = true
        case let .selection(selection, original):
            let replacement = MailQuoteParts.keepingEdges(of: selection.text, around: text)
            applied = composer.applyAIBodyEdit {
                textSelection?.replaceSelection(original, subrange: selection.range, with: replacement) ?? false
            }
        }
        guard applied else {
            failure = Self.changedMessage
            return
        }
        undo = Undo(previous: before, applied: composer.bodyMarkdown, message: Self.rewriteUndoMessage)
    }

    /// `selection` cut back to the text above any quoted mail, or nil when nothing the person
    /// wrote is left in it.
    private static func authoredPart(of selection: MarkdownEditorSelection) -> MarkdownEditorSelection? {
        guard let quote = MailQuoteParts.quoteStart(in: selection.source),
              NSMaxRange(selection.range) > quote else { return selection }
        let kept = NSRange(location: selection.range.location, length: max(0, quote - selection.range.location))
        return MarkdownEditorFormatting.selection(in: selection.source, range: kept)
    }

    /// Draft reply: straight away into an empty body; over text, only after the person
    /// confirms (spec D4).
    public func requestDraftReply() async {
        guard showsDraftReply, canStart else { return }
        if composer.bodyMarkdown.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            await runDraftReply()
        } else {
            isConfirmingDraftReply = true
        }
    }

    /// Drafts a reply to the composer's own reply message (never the reader's selection) and
    /// fills only the body. Recipients, subject, attachments and a saved draft's identity stay.
    /// The answer is dropped when the composer closed (`stop()`), now answers another message,
    /// had its body edited, or was scheduled to send.
    func runDraftReply(output: Output = .apply) async {
        guard let draftReply = services.draftReply, let context = composer.replyContext, canStart else { return }
        if output == .ghost, textSelection?.isWritingToolsActive == true {
            show(failure: Self.writingToolsMessage)
            return
        }
        let started = begin(progress: Self.draftProgress)
        composer.isDraftingAIBody = true
        holdsComposerFlag = true
        let before = composer.bodyMarkdown
        defer { finish(started) }

        let body: String
        do {
            body = try await draftReply(context.sourceMessageID)
        } catch {
            if started == generation { failure = Self.draftFailureMessage(error) }
            return
        }
        guard started == generation else { return }
        guard composer.replyContext == context, composer.bodyMarkdown == before, !composer.isSendScheduled else {
            failure = Self.draftChangedMessage
            return
        }
        if output == .ghost {
            // Finish it drafts only into a reply with nothing written: quoted mail stays below.
            let quoted = MailQuoteParts.split(before).quoted
            let draft = body.trimmingCharacters(in: .whitespacesAndNewlines)
            offer(Self.bodyGhost(source: before, authored: draft, quoted: quoted, keptMessage: Self.draftUndoMessage))
            return
        }
        composer.applyAIDraftBody(body)
        undo = Undo(previous: before, applied: composer.bodyMarkdown, message: Self.draftUndoMessage)
    }

    /// Stop on a running Draft reply: its answer is dropped when it comes, Send is free at once,
    /// and the body stays as it was.
    func cancelDraftReply() {
        guard isRunning else { return }
        generation &+= 1
        progressText = nil
        releaseComposerFlag()
    }

    static func draftFailureMessage(_ error: Error) -> String {
        if let failure = error as? ComposerAIDraftFailure { return failure.message }
        return AIFailureText.message(for: error, fallback: draftFailureFallback)
    }

    func undoLastChange() {
        guard showsUndo, let undo else { return }
        composer.undoAIDraftBody(undo.previous)
        self.undo = nil
    }

    /// The composer closed: a late answer is dropped, Send is unblocked, and nothing from
    /// this draft is shown in the next one.
    func stop() {
        discardGhost()
        generation &+= 1
        progressText = nil
        releaseComposerFlag()
        failure = nil
        notice = nil
        undo = nil
        isAskingForInstruction = false
        isConfirmingDraftReply = false
        instruction = ""
    }

    static func failureMessage(_ error: Error) -> String {
        if let error = error as? ComposeAIRewriteError { return error.message }
        return AIFailureText.message(for: error, fallback: failureFallback)
    }

    private func begin(progress: String) -> UInt64 {
        generation &+= 1
        failure = nil
        notice = nil
        undo = nil
        progressText = progress
        return generation
    }

    private func finish(_ started: UInt64) {
        guard started == generation else { return }
        progressText = nil
        releaseComposerFlag()
    }

    private func announceIfNew(_ line: String?, was old: String?) {
        guard let line, line != old else { return }
        announce(line)
    }

    private func releaseComposerFlag() {
        guard holdsComposerFlag else { return }
        composer.isDraftingAIBody = false
        holdsComposerFlag = false
    }

    private func show(failure message: String) {
        notice = nil
        undo = nil
        failure = message
    }
}

extension ComposeAIAction {
    /// What the status row says while this action runs.
    var progressText: String {
        switch self {
        case .adjust: "Changing your text with AI…"
        case .proofread: "Proofreading with AI…"
        case .breakIntoParagraphs: "Breaking into paragraphs with AI…"
        case let .translate(code):
            "Translating to \(Locale.current.localizedString(forLanguageCode: code) ?? code) with AI…"
        case .expand: "Expanding with AI…"
        case .shorten: "Shortening with AI…"
        case .makeFriendlier, .makeNeutral, .makeFormal: "Changing the tone with AI…"
        case .makeClearer: "Making it clearer with AI…"
        }
    }
}
