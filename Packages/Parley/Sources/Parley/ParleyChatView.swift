import SwiftUI

public struct ParleyChatActions {
    public var send: (String) -> Void
    public var stop: () -> Void
    public var selectScope: (ParleyScope?) -> Void
    public var suggestion: (ParleySuggestion) -> Void
    public var resolveConfirmation: (String, Bool) -> Void
    /// A pending review card's ticked count, by card ID; nil for plain cards.
    public var confirmationSelection: (String) -> ParleyConfirmationSelection?
    public var undo: (String) -> Void
    public var errorAction: (ParleyAction) -> Void
    /// Puts a reply's text on the clipboard; the system pasteboard unless the host says otherwise.
    public var copy: @MainActor (String) -> Void

    public init(send: @escaping (String) -> Void = { _ in }, stop: @escaping () -> Void = {},
                selectScope: @escaping (ParleyScope?) -> Void = { _ in },
                suggestion: @escaping (ParleySuggestion) -> Void = { _ in },
                resolveConfirmation: @escaping (String, Bool) -> Void = { _, _ in },
                confirmationSelection: @escaping (String) -> ParleyConfirmationSelection? = { _ in nil },
                undo: @escaping (String) -> Void = { _ in },
                errorAction: @escaping (ParleyAction) -> Void = { _ in },
                copy: @escaping @MainActor (String) -> Void = { ParleyPasteboard.copy($0) }) {
        self.send = send; self.stop = stop; self.selectScope = selectScope; self.suggestion = suggestion
        self.resolveConfirmation = resolveConfirmation; self.confirmationSelection = confirmationSelection; self.undo = undo; self.errorAction = errorAction
        self.copy = copy
    }
}

/// Layout A: user bubbles, unbubbled assistant text, each run of tool steps folded under one
/// quiet line (or, without step rows, a "Thinking…" line while no reply text is coming),
/// full-width cards, suggestions after the last reply (under the empty state's message while the chat is empty), and a composer.
/// Opens at the bottom and follows new content while the reader is at the bottom.
public struct ParleyChatView<Header: View, Empty: View>: View {
    let transcript: ParleyTranscript
    @Binding var draft: String
    let placeholder: String
    let scope: ParleyScope?
    let scopeMenu: [ParleyScope]
    let suggestions: [ParleySuggestion]
    let isEnabled: Bool
    let actions: ParleyChatActions
    let renderBlock: (ParleyBlock) -> AnyView
    let header: Header
    let empty: Empty
    /// Whether tool steps show as rows. Without them the chat says "Thinking…" while a turn
    /// works and no reply text is coming in.
    let showsToolSteps: Bool
    let thinkingLabel: String
    /// Changes when the host wants the cursor in the composer, e.g. after New chat.
    let composerFocusRequest: Int
    @State private var scrollPosition = ScrollPosition(edge: .bottom)
    /// Kept by reference: the pin changes on every scroll frame and must not redraw the chat.
    @State private var pinning = ParleyScrollPinning()
    /// The empty chat's own heights, for `ParleyFittingHeightKey`.
    @State private var headerHeight: CGFloat = 0
    @State private var emptyHeight: CGFloat = 0
    @State private var composerHeight: CGFloat = 0

    public init(transcript: ParleyTranscript, draft: Binding<String>, placeholder: String, scope: ParleyScope?,
                scopeMenu: [ParleyScope], suggestions: [ParleySuggestion], isEnabled: Bool, actions: ParleyChatActions,
                renderBlock: @escaping (ParleyBlock) -> AnyView, showsToolSteps: Bool = true,
                thinkingLabel: String = "Thinking…", composerFocusRequest: Int = 0,
                @ViewBuilder header: () -> Header, @ViewBuilder empty: () -> Empty) {
        self.transcript = transcript; _draft = draft; self.placeholder = placeholder; self.scope = scope
        self.scopeMenu = scopeMenu; self.suggestions = suggestions; self.isEnabled = isEnabled
        self.actions = actions; self.renderBlock = renderBlock; self.header = header(); self.empty = empty()
        self.showsToolSteps = showsToolSteps; self.thinkingLabel = thinkingLabel
        self.composerFocusRequest = composerFocusRequest
    }

    /// The rows drawn: each item, with each run of tool steps folded into one, or left out.
    private var rows: [ParleyChatRow] {
        ParleyChatRow.rows(transcript.items, showsToolSteps: showsToolSteps)
    }

    public var body: some View {
        VStack(spacing: 0) {
            header
                .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { headerHeight = $0 }
            if transcript.items.isEmpty {
                emptyState
            } else {
                transcriptScroll
            }
            // A turn waiting on a card waits for the user, so Send stays: a message then is the
            // user's answer, and the host decides what it does to the card.
            ParleyComposer(text: $draft, placeholder: placeholder, scope: scope, scopeMenu: scopeMenu,
                           isResponding: transcript.isResponding && !transcript.isAwaitingConfirmation, isEnabled: isEnabled,
                           onSend: actions.send, onStop: actions.stop, onSelectScope: actions.selectScope,
                           focusRequest: composerFocusRequest)
                .padding(.horizontal, 12)
                .padding(.top, 6)
                .padding(.bottom, 12)
                .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { composerHeight = $0 }
        }
        .preference(key: ParleyFittingHeightKey.self, value: fittingHeight)
    }

    /// The height the empty chat needs to show all of itself without scrolling; zero once the
    /// chat has items, or before it has been laid out.
    private var fittingHeight: CGFloat {
        guard transcript.items.isEmpty, emptyHeight > 0, composerHeight > 0 else { return 0 }
        return (headerHeight + emptyHeight + composerHeight).rounded(.up)
    }

    /// The empty state. Without suggestions it sits in the middle of the room between the
    /// header and the composer. With them, on the Mac the message and the rows under it sit
    /// as one block in the middle of the panel (r10 panel: bottom-anchored it left ~600 pt of
    /// void above it; top-anchored, r7, the same void below). On the iPhone the block stays
    /// anchored to the bottom, straight above the composer (10 pt between the rows and the
    /// field): the choices are where the thumb is.
    /// With less room than it needs (a small window, the keyboard up) it scrolls instead of
    /// drawing over its neighbours.
    private var emptyState: some View {
        GeometryReader { proxy in
            ScrollView {
                Group {
                    if suggestions.isEmpty {
                        empty
                            .padding(.vertical, ParleyStyle.emptyStatePadding)
                    } else {
                        VStack(alignment: .leading, spacing: ParleyStyle.emptyToRowsSpacing) {
                            empty
                            ParleySuggestionRows(suggestions: suggestions, onSelect: actions.suggestion)
                        }
                        .padding(.top, ParleyStyle.emptyStatePadding)
                        .padding(.bottom, ParleyStyle.suggestionsAboveComposer)
                    }
                }
                .padding(.horizontal, 16)
                // Its own height, before it is stretched to the room it is given.
                .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { emptyHeight = $0 }
                .frame(maxWidth: .infinity, minHeight: proxy.size.height,
                       alignment: anchorsSuggestionsToBottom ? .bottom : .center)
            }
            .scrollBounceBehavior(.basedOnSize)
            .scrollDismissesKeyboard(.interactively)
            .defaultScrollAnchor(anchorsSuggestionsToBottom ? .bottom : .top)
        }
        .clipped()
    }

    /// Whether the empty state with suggestions hugs the composer: on the iPhone only.
    private var anchorsSuggestionsToBottom: Bool {
        #if os(macOS)
        false
        #else
        !suggestions.isEmpty
        #endif
    }

    /// The transcript, pinned to its newest content while the reader is at the bottom.
    ///
    /// The rows sit in a plain `VStack`, not a lazy one: a lazy stack estimates the heights of
    /// rows it hasn't laid out, and a reply that changes height as it streams and finishes
    /// left the view scrolled past the end, over blank space. A transcript is short enough to
    /// lay out whole. `ParleyScrollPin` decides from the real geometry when to scroll.
    private var transcriptScroll: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 0) {
                let rows = rows
                let leads = rows.map(\.lead)
                ForEach(Array(rows.enumerated()), id: \.element.id) { index, row in
                    self.row(row, isLast: index == rows.count - 1).padding(.top, ParleyChatSpacing.before(index, in: leads))
                }
                if ParleyChatSpacing.showsThinking(transcript, showsToolSteps: showsToolSteps) {
                    ParleyThinkingRow(label: thinkingLabel)
                        .padding(.top, leads.isEmpty ? 0 : ParleyChatSpacing.thinking(after: leads.last))
                }
                // Follow-ups come straight after the answer and scroll with it. Under the
                // transcript instead, they covered its last line whenever it wasn't at its end.
                if !suggestions.isEmpty, !transcript.isResponding {
                    ParleySuggestionChips(suggestions: suggestions, alignment: .leading, onSelect: actions.suggestion)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.top, ParleyStyle.followUpSpacing)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, 16)
            .padding(.vertical, 12)
        }
        .scrollPosition($scrollPosition)
        .defaultScrollAnchor(.bottom, for: .initialOffset)
        .defaultScrollAnchor(.bottom, for: .alignment)
        .scrollDismissesKeyboard(.interactively)
        .onScrollPhaseChange { _, phase in
            pinning.isUserScrolling = phase == .interacting || phase == .tracking || phase == .decelerating
        }
        .onScrollGeometryChange(for: ParleyScrollPin.Geometry.self) { geometry in
            ParleyScrollPin.Geometry(
                offset: geometry.contentOffset.y + geometry.contentInsets.top,
                contentHeight: geometry.contentSize.height + geometry.contentInsets.top + geometry.contentInsets.bottom,
                viewportHeight: geometry.containerSize.height
            )
        } action: { _, geometry in
            if pinning.pin.geometryChanged(geometry, isUserScrolling: pinning.isUserScrolling) { scrollToBottom() }
        }
        .onChange(of: lastUserMessageID) { _, _ in
            if pinning.pin.sent() { scrollToBottom() }
        }
        // A transcript shown anew (the first message of a new chat) or another one in its
        // place (a saved chat reopened) starts pinned at its end, wherever the last one was left.
        .onAppear { startPinned() }
        .onChange(of: transcript.items.first?.id) { _, _ in startPinned() }
    }

    private var lastUserMessageID: String? {
        transcript.items.last { if case .user = $0 { true } else { false } }?.id
    }

    private func startPinned() {
        // Pinned again, keeping the geometry it last saw: the next scroll is then still read
        // against it, as the reader's.
        pinning.isUserScrolling = false
        if pinning.pin.sent() { scrollToBottom() }
    }

    /// Jumps rather than animates: while a reply streams this runs on every growth, and an
    /// animated scroll's in-between offsets would read as the reader scrolling away.
    private func scrollToBottom() {
        var transaction = Transaction()
        transaction.disablesAnimations = true
        withTransaction(transaction) { scrollPosition.scrollTo(edge: .bottom) }
    }

    @ViewBuilder private func row(_ row: ParleyChatRow, isLast: Bool) -> some View {
        switch row {
        case let .item(item): self.row(item)
        case let .steps(steps):
            // A run is still being worked on while a step of it runs, or while it is last and
            // no text follows it.
            let isRunning = steps.contains { if case .running = $0.state { true } else { false } }
            ParleyStepGroupRow(steps: steps, isActive: transcript.isWaitingForText && (isLast || isRunning),
                               thinkingLabel: thinkingLabel, renderBlock: renderBlock)
        }
    }

    @ViewBuilder private func row(_ item: ParleyItem) -> some View {
        switch item {
        case let .user(_, text): ParleyUserBubble(text: text)
        case let .assistant(id, text, isStreaming):
            ParleyAssistantRow(id: id, text: text, isStreaming: isStreaming, transcript: transcript, copy: actions.copy)
        case let .tool(call, state): ParleyToolRow(call: call, state: state, renderBlock: renderBlock)
        case let .confirmation(confirmation, state):
            ParleyConfirmationCard(confirmation: confirmation, state: state,
                                   selection: state == .pending ? actions.confirmationSelection(confirmation.id) : nil,
                                   renderBlock: renderBlock) {
                actions.resolveConfirmation(confirmation.id, $0)
            }
        case let .block(block): renderBlock(block)
        case let .undo(undo, state): ParleyUndoBar(undo: undo, state: state) { actions.undo(undo.id) }
        case let .scopeDivider(_, title): ParleyScopeDivider(title: title)
        case let .error(error): ParleyErrorCard(error: error, onAction: actions.errorAction)
        }
    }
}

/// An assistant text, with Copy under it when it is the last finished reply.
struct ParleyAssistantRow: View {
    let id: String
    let text: String
    let isStreaming: Bool
    let transcript: ParleyTranscript
    let copy: @MainActor (String) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            ParleyAssistantText(text: text, isStreaming: isStreaming)
                .contextMenu {
                    if !isStreaming {
                        Button("Copy", systemImage: "doc.on.doc") { copy(transcript.replyText(containing: id)) }
                    }
                }
            if id == transcript.lastReplyItemID {
                ParleyCopyButton(text: transcript.replyText(containing: id), copy: copy)
            }
        }
    }
}

/// The space above each row, given the item that stands for it: a question and its answer have
/// more room around them than the parts of one answer.
enum ParleyChatSpacing {
    static func before(_ index: Int, in items: [ParleyItem]) -> CGFloat {
        guard index > 0, index < items.count else { return 0 }
        if case .user = items[index] { return ParleyStyle.turnSpacing }
        if case .user = items[index - 1] { return ParleyStyle.turnSpacing }
        return ParleyStyle.spacing
    }

    /// Above "Thinking…": as much as above the reply it stands in for.
    static func thinking(after last: ParleyItem?) -> CGFloat {
        if case .user = last { return ParleyStyle.turnSpacing }
        return ParleyStyle.spacing
    }

    /// Whether "Thinking…" shows: while the turn waits for text, unless the last row is a run
    /// of steps or a step is running: that run's own line says what is happening.
    static func showsThinking(_ transcript: ParleyTranscript, showsToolSteps: Bool) -> Bool {
        guard transcript.isWaitingForText else { return false }
        guard showsToolSteps else { return true }
        if case .tool = transcript.items.last { return false }
        return !transcript.items.contains { if case .tool(_, .running) = $0 { true } else { false } }
    }
}

/// The transcript's pin and whether the reader is scrolling right now.
@MainActor
final class ParleyScrollPinning {
    var pin = ParleyScrollPin()
    var isUserScrolling = false
}

/// The height a `ParleyChatView` needs to show its empty state, suggestions and composer
/// without scrolling, so a host can size a sheet to fit. Zero when the chat has items.
public struct ParleyFittingHeightKey: PreferenceKey {
    public static let defaultValue: CGFloat = 0
    public static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}
