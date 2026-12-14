import Parley
import PlainpostAgent
import SwiftUI

/// Ask Mail's chat: Parley's chat view under the Ask Mail header, with mail message lists
/// rendered as tappable rows. Shown in the iPhone sheet and the Mac and iPad inspector.
///
/// It looks like Superhuman's Ask AI: a neutral palette with one accent (the post blue) on
/// Send and Stop, glass circles in the header, plain reply text with grey citation discs, and
/// each run of steps folded under one shimmering line ("Searching mail…", "Thinking…") that
/// settles to "Done thinking" once the reply follows.
struct AgentChatView: View {
    @ObservedObject var model: AgentChatModel
    let close: () -> Void
    /// Off where the view sits under a header of its own (the Mac's right panel).
    var showsHeader = true
    /// Read so turning AI on or off in Settings redraws the panel at once.
    @AppStorage(UserDefaultsAIProviderPreferenceStore.selectedProviderDefaultsKey) private var storedProviderID = ""
    @Environment(\.colorScheme) private var colorScheme

    /// Whether `block`'s messages show in the mail list rather than as rows in the chat: on the
    /// Mac (`reviewsInList`), a list of two or more that isn't a reply's sources.
    static func listsInMail(_ block: MailMessagesBlock, reviewsInList: Bool) -> Bool {
        reviewsInList && block.numbered != true && block.rows.count >= 2
    }

    /// The steps the agent takes (searching, reading, changing) show, folded under one line
    /// per run, so the user sees what it is doing while a long turn runs.
    static let showsToolSteps = true

    var body: some View {
        if model.isAIOff {
            aiOff
        } else {
            chat
        }
    }

    /// AI off: the chat's own frame, so the panel still reads as Ask Mail, with what's going on
    /// in the middle of it and the composer below, there but disabled. Nothing from the last
    /// chat shows, and nothing can be sent.
    private var aiOff: some View {
        ParleyChatView(
            transcript: ParleyTranscript(),
            draft: .constant(""),
            placeholder: AgentChatAIOffState.composerPlaceholder,
            scope: nil,
            scopeMenu: [],
            suggestions: [],
            isEnabled: false,
            actions: ParleyChatActions(),
            renderBlock: { _ in AnyView(EmptyView()) },
            header: { if showsHeader { header } },
            empty: { AgentChatAIOffState(turnOn: { model.openSettings?() }) }
        )
        .tint(PlainpostTokens.Palette.accent)
        .parleyComposerButtonFill(PlainpostTokens.Palette.accentFill)
        .parleyComposerSurface(ParleyComposerSurface(RaisedFaceLook.look(colorScheme)))
    }

    private var chat: some View {
        ParleyChatView(
            transcript: model.transcript,
            draft: $model.draft,
            placeholder: model.contextCopy.placeholder,
            scope: model.scope.map { ParleyScope(id: $0.key, title: $0.title, systemImage: $0.kind == .list ? "tray" : "envelope") },
            scopeMenu: [],
            suggestions: model.suggestions,
            isEnabled: true,
            actions: ParleyChatActions(
                send: { model.send($0) },
                stop: { model.stop() },
                selectScope: { _ in model.removeScope() },
                suggestion: { model.select($0) },
                resolveConfirmation: { model.resolveConfirmation($0, approved: $1) },
                confirmationSelection: { model.confirmationSelection($0) },
                undo: { model.undo($0) },
                errorAction: { model.handle(errorAction: $0) }
            ),
            renderBlock: { block in
                if block.kind == MailMessagesBlock.kind,
                   let decoded = try? JSONDecoder().decode(MailMessagesBlock.self, from: block.payload) {
                    if Self.listsInMail(decoded, reviewsInList: model.reviewsInList) {
                        return AnyView(MailMessagesInListLine(block: decoded) { model.showInList(decoded) })
                    }
                    return AnyView(MailMessagesBlockView(block: decoded, open: { _ = model.open($0) },
                                                         moved: { model.movedRows[$0] },
                                                         isTicked: { model.isTicked($0, onCard: $1) },
                                                         toggle: { model.toggleReview($0) }))
                }
                if block.kind == MailDraftBlock.kind,
                   let decoded = try? JSONDecoder().decode(MailDraftBlock.self, from: block.payload) {
                    return AnyView(MailDraftBlockView(block: decoded) { model.openDraft($0) })
                }
                return AnyView(EmptyView())
            },
            showsToolSteps: Self.showsToolSteps,
            composerFocusRequest: model.composerFocusRequest,
            header: { if showsHeader { header } },
            empty: { AgentChatEmptyState(question: model.contextCopy.question) }
        )
        // Dictation, as in compose: what was said goes into the field as said.
        .chatVoiceInput($model.draft, id: "ask-mail.voice")
        // The one accent: links wear compose's accent, the post blue; Send (once there is text)
        // and Stop the filled accent with a white glyph. At rest Send and the mic are grey.
        .tint(PlainpostTokens.Palette.accent)
        .parleyComposerButtonFill(PlainpostTokens.Palette.accentFill)
        // The kit's input bar face (`InputBar`), so Ask Mail's field and compose's AI prompt match.
        .parleyComposerSurface(ParleyComposerSurface(RaisedFaceLook.look(colorScheme)))
        .parleyCitationLinks(scheme: MailAgentCitations.scheme)
        // A citation in a reply opens its message, as its row under Sources does.
        .environment(\.openURL, OpenURLAction { url in
            guard let id = MailAgentCitations.messageID(in: url) else { return .systemAction }
            _ = model.open(id)
            return .handled
        })
        // No identifier on this container: SwiftUI stamps it over every descendant's own,
        // which hid the composer field and the message rows from the UI tests.
    }

    private var header: some View {
        headerBar
    }

    #if os(macOS)
    /// The title and lock at the leading edge, New chat and Close at the trailing one: the
    /// window's header look (`MailHeaderControls`), lined up with the list header.
    private var headerBar: some View {
        HStack(spacing: MailHeaderMetrics.iconSpacing) {
            HStack(spacing: 5) {
                Text(model.title)
                    .font(PlainpostTokens.Typography.panelTitle)
                    .lineLimit(1)
                    .truncationMode(.tail)
                if !model.isAIOff {
                    Image(systemName: "lock.fill")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
                        .foregroundStyle(.tertiary)
                        .help(Self.privacyNote)
                        .accessibilityLabel(Text("Private"))
                        .accessibilityHint(Text(Self.privacyNote))
                }
            }
            .padding(.leading, MailHeaderMetrics.tabHorizontalPadding)
            Spacer(minLength: 8)
            if !model.transcript.items.isEmpty {
                Button { model.newChat() } label: { PlainpostIconGlyph(systemImage: "square.and.pencil") }
                    .buttonStyle(.plainpostIcon(.tile))
                    .help("New chat")
                    .accessibilityLabel(Text("New chat"))
                    .transition(.opacity)
            }
            Button(action: close) { PlainpostIconGlyph(systemImage: "xmark") }
                .buttonStyle(.plainpostIcon(.tile))
                .help("Close")
                .accessibilityLabel(Text("Close"))
                .accessibilityIdentifier("ask-mail.close")
        }
        .frame(height: MailHeaderMetrics.controlSize)
        .animation(.easeOut(duration: 0.15), value: model.transcript.items.isEmpty)
        .padding(.horizontal, PlainpostTokens.Spacing.m)
        .padding(.top, MailHeaderMetrics.topPadding)
        .padding(.bottom, MailHeaderMetrics.bottomPadding)
    }
    #else

    /// Close on the left, the title in the middle, New chat on the right once there is a chat
    /// to leave. The lock beside the title says where asked-about mail goes.
    private var headerBar: some View {
        ZStack {
            HStack(spacing: 5) {
                Text(model.title)
                    .font(AgentChatHeaderButton.titleFont)
                    .lineLimit(1)
                    .truncationMode(.tail)
                // With AI off nothing is sent anywhere: no privacy lock to explain.
                if !model.isAIOff {
                    Image(systemName: "lock.fill")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
                        .foregroundStyle(.tertiary)
                        .help(Self.privacyNote)
                        .accessibilityLabel(Text("Private"))
                        .accessibilityHint(Text(Self.privacyNote))
                }
            }
            .padding(.horizontal, AgentChatHeaderButton.size + 24)
            HStack {
                AgentChatHeaderButton(systemImage: "xmark", label: "Close", action: close)
                    .accessibilityIdentifier("ask-mail.close")
                Spacer()
                if !model.transcript.items.isEmpty {
                    AgentChatHeaderButton(systemImage: "square.and.pencil", label: "New chat") { model.newChat() }
                        .transition(.opacity)
                }
            }
        }
        .animation(.easeOut(duration: 0.15), value: model.transcript.items.isEmpty)
        .padding(.horizontal, PlainpostTokens.Spacing.l)
        .padding(.top, AgentChatHeaderButton.topPadding)
        .padding(.bottom, PlainpostTokens.Spacing.s)
    }
    #endif

    static let privacyNote = "Mail you ask about is sent only to the AI provider you chose in Settings."
}

/// Ask Mail while AI is off: what's going on, and the way to turn it on (Settings › AI). It
/// fills the chat's empty slot, which centres it between the header and the composer, as the
/// kit's compact empty state on both apps.
struct AgentChatAIOffState: View {
    let turnOn: () -> Void

    static let message = "Ask Mail needs AI. Nothing is sent to any AI while it's off."
    /// The disabled composer's placeholder while AI is off.
    static let composerPlaceholder = "Turn on AI to ask about your mail"

    var body: some View {
        EmptyState(
            AIProviderSelection.offTitle, systemImage: "sparkles", message: Self.message,
            tint: MailEmptyStateTint.neutral, size: .compact
        ) {
            Button(AIProviderSelection.turnOnTitle, action: turnOn)
                // The one filled accent: white on the deeper post blue, 28 pt on the Mac.
                .buttonStyle(.plainpost(.primary))
                .accessibilityIdentifier("ask-mail.turnOnAI")
        }
        .accessibilityIdentifier("ask-mail.off")
    }
}

/// The empty chat: a quiet sparkle and the screen's question, left-aligned over the suggestion
/// rows Parley stacks under it (one block, centred on the Mac, by the composer on the iPhone). The sparkle is secondary
/// grey, not the accent: blue it was the only saturated mark on the screen (r8 panel).
struct AgentChatEmptyState: View {
    let question: String

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            Image(systemName: "sparkles")
                .font(PlainpostTokens.Typography.glyph(Self.sparkleSize))
                .foregroundStyle(Self.sparkleStyle)
                .accessibilityHidden(true)
            Text(question)
                .font(Self.questionFont)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .multilineTextAlignment(.leading)
                .fixedSize(horizontal: false, vertical: true)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
    }

    /// The sparkle's colour: the secondary grey of every glyph at rest.
    static var sparkleStyle: Color { PlainpostTokens.Palette.secondaryText }
    static let sparkleSize: CGFloat = 18

    #if os(macOS)
    static let questionFont = PlainpostTokens.Typography.panelTitle
    #else
    static let questionFont = PlainpostTokens.Typography.panelTitle
    #endif
}

/// A header button: compose's glass circle, the same size and icon weight for each.
struct AgentChatHeaderButton: View {
    let systemImage: String
    let label: String
    let action: () -> Void

    static let size = PlainpostTokens.Metrics.headerButton
    static let topPadding = PlainpostTokens.Metrics.headerTopPadding
    static let titleFont = PlainpostTokens.Typography.panelTitle

    var body: some View {
        Button(action: action) {
            Image(systemName: systemImage)
        }
        .buttonStyle(.plainpostIcon(.glass, diameter: Self.size))
        .accessibilityLabel(Text(label))
        .help(label)
    }
}

extension ParleyComposerSurface {
    /// The kit's raised face (`RaisedFaceLook`) for the agent chat's composer.
    init(_ look: RaisedFaceLook) {
        self.init(fill: look.fill, edge: look.edge, edgeWidth: look.edgeWidth, shadow: look.shadow,
                  shadowRadius: look.shadowRadius, shadowY: look.shadowY)
    }
}
