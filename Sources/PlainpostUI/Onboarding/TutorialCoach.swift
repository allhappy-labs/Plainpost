import Combine
import Foundation

/// How the keyboard tour ended: Get started on the recap, or Esc.
public enum TutorialEnding: Equatable, Sendable {
    case completed, ended
}

/// The tour's line in the hint strip: what to press, with its keys drawn as keycaps where the
/// text names them, and "↩ Continue" between steps.
struct TutorialCoachLine: Equatable {
    let text: String
    let keys: [String]
    let showsContinue: Bool
    /// Esc ends the tour; in a composer it closes the reply, and End Tour is a button alone.
    var escEndsTour = true

    enum Segment: Equatable {
        case text(String)
        case key(String)
    }

    /// The text split around its keys, in order; a key counts only as a word of its own.
    var segments: [Segment] {
        var result: [Segment] = []
        var rest = Substring(text)
        for key in keys {
            guard let range = Self.wordRange(of: key, in: rest) else { continue }
            if range.lowerBound > rest.startIndex { result.append(.text(String(rest[rest.startIndex..<range.lowerBound]))) }
            result.append(.key(key))
            rest = rest[range.upperBound...]
        }
        if !rest.isEmpty { result.append(.text(String(rest))) }
        return result
    }

    private static func wordRange(of key: String, in text: Substring) -> Range<Substring.Index>? {
        var searchStart = text.startIndex
        while let range = text.range(of: key, range: searchStart..<text.endIndex) {
            let before = range.lowerBound == text.startIndex ? nil : text[text.index(before: range.lowerBound)]
            let after = range.upperBound == text.endIndex ? nil : text[range.upperBound]
            let isBoundary: (Character?) -> Bool = { $0 == nil || $0!.isWhitespace || $0!.isPunctuation }
            if isBoundary(before), isBoundary(after) { return range }
            searchStart = range.upperBound
        }
        return nil
    }
}

#if os(macOS)
/// The keyboard tour over the real Inbox (onboarding, or Settings › General › Replay the tour):
/// E marks Done for real, then H (with Remind Me) or S, ↩ to open and reply, ⌘K, and a recap.
/// The root offers every single key to `consume` first; the tour keeps only ↩ on a Continue
/// line (and on the recap) and Esc outside text. Everything else acts as usual and is
/// reported back through `didPerform`.
@MainActor
final class TutorialCoach: ObservableObject {
    typealias Ending = TutorialEnding

    enum Stage: Equatable {
        case waitingForMail, done, doneExplained, remindOrStar, open, reply, commandCenter, recap, finished
    }

    struct RecapRow: Equatable {
        let keys: String
        let title: String
    }

    @Published private(set) var stage: Stage = .finished
    @Published private(set) var line: TutorialCoachLine?
    /// The second step was H (Remind Me), not S.
    private(set) var usesRemind = false

    private var remindCanRunNow: @MainActor () -> Bool
    private var inboxHasRows: @MainActor () -> Bool
    private var isSyncing: @MainActor () -> Bool
    private var readerIsOpen: @MainActor () -> Bool
    private var composeFocused: @MainActor () -> Bool
    /// The conversation the keys act on (the focused row, or the open one) can be replied to.
    private var focusedCanReply: @MainActor () -> Bool
    /// The first conversation in the list that can be replied to.
    private var replyCandidate: @MainActor () -> String?
    /// Puts the list's focus on a conversation, leaving the reader if it is open.
    private var focusConversation: @MainActor (String) -> Void
    /// ↩ in the conversation is Reply All, not Reply.
    private var replyGoesToAll: @MainActor () -> Bool
    private var onFinish: @MainActor (Ending) -> Void

    init(
        remindCanRunNow: @escaping @MainActor () -> Bool,
        inboxHasRows: @escaping @MainActor () -> Bool,
        isSyncing: @escaping @MainActor () -> Bool,
        readerIsOpen: @escaping @MainActor () -> Bool = { false },
        composeFocused: @escaping @MainActor () -> Bool = { false },
        focusedCanReply: @escaping @MainActor () -> Bool = { true },
        replyCandidate: @escaping @MainActor () -> String? = { nil },
        focusConversation: @escaping @MainActor (String) -> Void = { _ in },
        replyGoesToAll: @escaping @MainActor () -> Bool = { false },
        onFinish: @escaping @MainActor (Ending) -> Void
    ) {
        self.remindCanRunNow = remindCanRunNow
        self.inboxHasRows = inboxHasRows
        self.isSyncing = isSyncing
        self.readerIsOpen = readerIsOpen
        self.composeFocused = composeFocused
        self.focusedCanReply = focusedCanReply
        self.replyCandidate = replyCandidate
        self.focusConversation = focusConversation
        self.replyGoesToAll = replyGoesToAll
        self.onFinish = onFinish
    }

    /// The window's coach is made before its state exists: the root connects it as the tour starts.
    func connect(
        remindCanRunNow: @escaping @MainActor () -> Bool,
        inboxHasRows: @escaping @MainActor () -> Bool,
        isSyncing: @escaping @MainActor () -> Bool,
        readerIsOpen: @escaping @MainActor () -> Bool,
        composeFocused: @escaping @MainActor () -> Bool,
        focusedCanReply: @escaping @MainActor () -> Bool,
        replyCandidate: @escaping @MainActor () -> String?,
        focusConversation: @escaping @MainActor (String) -> Void,
        replyGoesToAll: @escaping @MainActor () -> Bool,
        onFinish: @escaping @MainActor (Ending) -> Void
    ) {
        self.remindCanRunNow = remindCanRunNow
        self.inboxHasRows = inboxHasRows
        self.isSyncing = isSyncing
        self.readerIsOpen = readerIsOpen
        self.composeFocused = composeFocused
        self.focusedCanReply = focusedCanReply
        self.replyCandidate = replyCandidate
        self.focusConversation = focusConversation
        self.replyGoesToAll = replyGoesToAll
        self.onFinish = onFinish
    }

    var isActive: Bool { stage != .finished }

    /// The recap card's rows: E, H or S (whichever the tour used), ⌘K and ?.
    var recapRows: [RecapRow] {
        typealias Copy = OnboardingCopy.Tutorial
        return [
            RecapRow(keys: "E", title: Copy.recapDone),
            usesRemind ? RecapRow(keys: "H", title: Copy.recapRemind) : RecapRow(keys: "S", title: Copy.recapStar),
            RecapRow(keys: "⌘K", title: Copy.recapCommand),
            RecapRow(keys: "?", title: Copy.recapShortcuts),
        ]
    }

    func start() {
        usesRemind = false
        if inboxHasRows() {
            move(to: .done)
        } else if isSyncing() {
            move(to: .waitingForMail)
        } else {
            move(to: .commandCenter)
        }
    }

    /// Whether the tour keeps the key: ↩ on a Continue line or the recap, Esc outside text.
    /// The key monitor already lets keys through while a sheet or palette is up.
    func consume(_ command: MailKeyCommand, focus: MailKeyFocus, textInputFocused: Bool) -> Bool {
        guard isActive else { return false }
        if stage == .recap {
            // The card is up: ↩ is Get started, Esc ends; no mail key reaches the mail behind.
            switch command {
            case .back: end()
            case .open, .replyAll: getStarted()
            default: break
            }
            return true
        }
        switch command {
        case .back:
            guard !textInputFocused else { return false }
            end()
            return true
        case .open, .replyAll:
            if stage == .recap {
                getStarted()
                return true
            }
            guard line?.showsContinue == true else { return false }
            continueTour()
            return true
        default:
            return false
        }
    }

    /// A key's command ran.
    func didPerform(_ command: MailKeyCommand) {
        switch (stage, command) {
        case (.done, .done):
            move(to: .doneExplained)
        case (.remindOrStar, .remind) where usesRemind, (.remindOrStar, .star) where !usesRemind:
            moveToOpen()
        case (.open, .open):
            moveToReply()
        default:
            break
        }
    }

    /// A composer opened: a reply on the ↩ step (or ↩ pressed in the reader on the open step).
    func didOpenComposer() {
        guard stage == .reply || stage == .open else { return }
        move(to: .commandCenter)
    }

    func didOpenCommandCenter() {
        guard stage == .commandCenter else { return }
        move(to: .recap)
    }

    /// The open conversation changed (a click, J or K): the coach follows it, so ↩ always does
    /// what the line says.
    func readerChanged() {
        guard readerIsOpen(), stage == .open || stage == .reply else { return }
        moveToReply()
    }

    /// A composer took or left the keyboard: the ⌘K line says to close it first.
    func composeFocusChanged() {
        guard stage == .commandCenter else { return }
        line = Self.line(for: .commandCenter, usesRemind: usesRemind, composeFocused: composeFocused())
    }

    /// The Inbox's rows or the sync changed: the wait ends with mail, or empty once synced.
    func inboxChanged() {
        guard stage == .waitingForMail else { return }
        if inboxHasRows() {
            move(to: .done)
        } else if !isSyncing() {
            move(to: .commandCenter)
        }
    }

    /// "↩ Continue": the next step.
    func continueTour() {
        guard stage == .doneExplained else { return }
        if inboxHasRows() {
            usesRemind = remindCanRunNow()
            move(to: .remindOrStar)
        } else {
            move(to: .commandCenter)
        }
    }

    /// The recap's Get started: on to Get Me To Zero.
    func getStarted() {
        guard stage == .recap else { return }
        finish(.completed)
    }

    /// Esc, or End Tour: the tour stops here.
    func end() {
        guard isActive else { return }
        finish(.ended)
    }

    private func finish(_ ending: Ending) {
        stage = .finished
        line = nil
        onFinish(ending)
    }

    private func moveToOpen() {
        guard inboxHasRows() else { return move(to: .commandCenter) }
        if readerIsOpen(), focusedCanReply() { return move(to: .reply) }
        guard let candidate = replyCandidate() else {
            // Nothing to reply to: ↩ can still open a row, then the tour goes on.
            return move(to: readerIsOpen() ? .commandCenter : .open)
        }
        focusConversation(candidate)
        move(to: .open)
    }

    /// In a conversation: its reply, or on to ⌘K where ↩ would do nothing.
    private func moveToReply() {
        move(to: focusedCanReply() ? .reply : .commandCenter)
    }

    private func move(to next: Stage) {
        stage = next
        line = Self.line(
            for: next, usesRemind: usesRemind, composeFocused: composeFocused(),
            replyGoesToAll: next == .reply && replyGoesToAll()
        )
    }

    static func line(for stage: Stage, usesRemind: Bool, composeFocused: Bool, replyGoesToAll: Bool = false) -> TutorialCoachLine? {
        typealias Copy = OnboardingCopy.Tutorial
        switch stage {
        case .waitingForMail: return TutorialCoachLine(text: Copy.waiting, keys: [], showsContinue: false)
        case .done: return TutorialCoachLine(text: Copy.done, keys: ["E"], showsContinue: false)
        case .doneExplained: return TutorialCoachLine(text: Copy.doneExplained, keys: ["G", "E"], showsContinue: true)
        case .remindOrStar:
            return usesRemind
                ? TutorialCoachLine(text: Copy.remind, keys: ["H"], showsContinue: false)
                : TutorialCoachLine(text: Copy.star, keys: ["S"], showsContinue: false)
        case .open: return TutorialCoachLine(text: Copy.open, keys: ["↩"], showsContinue: false)
        case .reply: return TutorialCoachLine(text: replyGoesToAll ? Copy.replyAll : Copy.reply, keys: ["↩"], showsContinue: false)
        case .commandCenter:
            return composeFocused
                ? TutorialCoachLine(text: Copy.closeReplyThenCommand, keys: ["Esc", "⌘K"], showsContinue: false, escEndsTour: false)
                : TutorialCoachLine(text: Copy.commandCenter, keys: ["⌘K"], showsContinue: false)
        case .recap, .finished: return nil
        }
    }
}
#endif
