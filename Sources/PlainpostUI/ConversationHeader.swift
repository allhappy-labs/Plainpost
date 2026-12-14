import PlainpostCore
import SwiftUI

/// The header's ↑ and ↓: the previous and next conversation in the list, as K and J (and
/// Superhuman's arrows) open them. Nil leaves the arrow there but off, at the list's end.
struct ConversationStepper {
    enum Direction: CaseIterable {
        case previous, next

        var systemImage: String { self == .previous ? "chevron.up" : "chevron.down" }
        var title: String { self == .previous ? "Previous conversation" : "Next conversation" }
        var help: String { "\(title) (\(key))" }
        /// The key J/K steps with, as the tooltip and the keys ⌘ shows give it.
        var key: String { self == .previous ? "K" : "J" }
        var accessibilityIdentifier: String { self == .previous ? "conversation.previous" : "conversation.next" }
    }

    var previous: (() -> Void)?
    var next: (() -> Void)?
    /// "12 / 48" between the arrows; nil hides it.
    var position: ConversationPosition?

    func action(_ direction: Direction) -> (() -> Void)? {
        direction == .previous ? previous : next
    }
}

/// The reader header's second line, under the subject: who wrote in the conversation and how
/// many messages it has ("Priya Shah, Sam Rivera · 3 messages"). Names are the senders' in the
/// order they first wrote, each once; the account owner reads "you" ("You" first), and past
/// three names the rest are counted ("+2").
enum ConversationParticipantsLine {
    static let maximumNames = 3
    static let accessibilityIdentifier = "mailbox.reader.participants"

    static func text(messages: [ThreadMessageModel], ownAddresses: Set<String>) -> String? {
        guard !messages.isEmpty else { return nil }
        let own = Set(ownAddresses.map { $0.lowercased() })
        var seen = Set<String>()
        var names: [String] = []
        for message in messages {
            let identity = MailSenderIdentity(sender: message.sender, displayName: message.senderDisplayName)
            let isOwn = own.contains(identity.address.lowercased())
            let name = isOwn ? "you" : identity.displayName
            // One person once: by address, and by name for one person on two addresses.
            let addressKey = isOwn ? "\u{0}you" : identity.address.lowercased()
            let nameKey = isOwn ? "\u{0}you" : name.lowercased()
            guard !seen.contains(addressKey), !seen.contains(nameKey) else { continue }
            seen.formUnion([addressKey, nameKey])
            names.append(name)
        }
        var shown = names.prefix(maximumNames).joined(separator: ", ")
        if names.count > maximumNames { shown += " +\(names.count - maximumNames)" }
        if shown.hasPrefix("you") { shown = "Y" + shown.dropFirst() }
        let count = messages.count == 1 ? "1 message" : "\(messages.count) messages"
        return "\(shown) · \(count)"
    }
}

/// Where a sender can be pinned from "…" and ⌘K: Move to Important, unless they are pinned
/// there, and Move to Split with every split but the one they are pinned to.
struct SenderSplitMoves: Equatable {
    static let moveToImportantTitle = "Move to Important"
    /// Its glyph: not the star, which means Starred in the list and drawer.
    static let moveToImportantSymbol = "exclamationmark.circle"
    static let moveToSplitTitle = "Move to Split"

    let offersMoveToImportant: Bool
    /// The splits (never Important or All), in tab order.
    let splits: [InboxSplitTab]

    init(tabs: [InboxSplitTab], current: SenderSplitTarget?) {
        offersMoveToImportant = current != .important
        splits = tabs.filter { !$0.id.isBuiltIn && current != .split($0.id) }
    }

    /// The status toast after a move: "Always Important: <address>" / "<address> → <Split>",
    /// or "<address>: Automatic" once the pin is cleared. Its Undo puts the previous pin back
    /// (`InboxSplitsModel.undoMove`).
    static func toast(address: String, target: SenderSplitTarget?, title: String?) -> String {
        switch target {
        case .important: "Always Important: \(address)"
        case .split(let id): "\(address) → \(title ?? id.rawValue)"
        case nil: "\(address): Automatic"
        }
    }
}

#if os(macOS)
/// The Mac reader's header: the subject in the conversation type, with the action bar at its
/// trailing edge: the saved layout's actions (`MailActionLayout.bar`) in capsules by group, Done
/// the accent circle, then ⋯ (the rest, which the caller fills), then ↑ "12 / 48" ↓. Holding ⌘ (or ⌥)
/// shows each control's key under it. The actions keep clear of the right panel over the
/// reader's trailing side; the subject truncates first.
struct ConversationHeader<MoreMenu: View, StateLine: View>: View {
    @Environment(\.mailboxTrailingOverlayInset) private var overlayInset
    /// The title bar band the header sits in (`mailTitleBarBand()`), 0 under it.
    @Environment(\.mailTitleBarInset) private var titleBarInset
    let subject: String
    let categoryBadge: MailCategoryBadge?
    /// "Priya Shah, Sam Rivera · 3 messages" (`ConversationParticipantsLine`); nil hides it.
    var participants: String?
    @Environment(\.mailSnoozeActions) private var snoozeActions
    /// The bar's controls (`ConversationActionBar.items`); empty hides the bar.
    let bar: [ConversationActionBarItem]
    /// ⋯, ending the last capsule (its own with an empty bar): Reply, the rest of the actions,
    /// Customize Actions. Off only without a conversation to act on.
    var showsMore = true
    /// A change to the conversation is still pending: every action waits.
    var actionsDisabled = false
    /// The AI lines under the subject, the iPhone's: the summary's (nil hides it) and the
    /// translation's (nil hides it).
    var summaries: ThreadSummaryModel?
    var conversationAI: ConversationAIPaneModel?
    var openSummary: () -> Void = {}
    let moreMenuState: MacConversationMoreMenuState?
    let moreMenu: MoreMenu
    /// The conversation's state under the subject (`ConversationStateChips`).
    let stateLine: StateLine
    let perform: (MailTriageAction) -> Void
    /// ← back to the list (⌘[): in the title bar band on the cards' leading edge, else at the
    /// work area's leading edge; nil hides it.
    var back: (() -> Void)?
    /// ↑ and ↓ after the actions; nil hides them.
    var stepper: ConversationStepper?
    /// ⌘ (or ⌥) is held: each control shows its key.
    @State private var revealsKeys = false
    @State private var revealTask: Task<Void, Never>?
    static var revealDelay: Duration { .milliseconds(300) }

    init(
        subject: String,
        categoryBadge: MailCategoryBadge?,
        participants: String? = nil,
        bar: [ConversationActionBarItem],
        showsMore: Bool = true,
        actionsDisabled: Bool = false,
        summaries: ThreadSummaryModel? = nil,
        conversationAI: ConversationAIPaneModel? = nil,
        openSummary: @escaping () -> Void = {},
        back: (() -> Void)? = nil,
        stepper: ConversationStepper? = nil,
        moreMenuState: MacConversationMoreMenuState? = nil,
        @ViewBuilder moreMenu: () -> MoreMenu,
        @ViewBuilder stateLine: () -> StateLine = { EmptyView() },
        perform: @escaping (MailTriageAction) -> Void
    ) {
        self.subject = subject
        self.categoryBadge = categoryBadge
        self.participants = participants
        self.bar = bar
        self.showsMore = showsMore
        self.actionsDisabled = actionsDisabled
        self.summaries = summaries
        self.conversationAI = conversationAI
        self.openSummary = openSummary
        self.back = back
        self.stepper = stepper
        self.moreMenuState = moreMenuState
        self.moreMenu = moreMenu()
        self.stateLine = stateLine()
        self.perform = perform
    }

    /// The gap between two capsules; 2 pt between the controls inside one.
    static var groupSpacing: CGFloat { 8 }
    static var actionSpacing: CGFloat { 2 }

    /// Back's leading inset outside the title bar band. In the band Back sits on the cards'
    /// leading edge, which beside the rail (53 pt) plus the column's 28 pt is already past the
    /// traffic lights (`MailHeaderMetrics.firstControlX`).
    static var backLeadingInset: CGFloat { 14 }

    var body: some View {
        if titleBarInset > 0 {
            titleBarBody
        } else {
            classicBody
        }
    }

    /// In the window's title bar band (`mailTitleBarBand()`), as the list's header is: one row on
    /// the traffic lights' line inside the reading column, Back on the cards' leading edge and
    /// the actions ending on their trailing edge; the subject under it on the cards' text. All on
    /// the work area's surface, so list ↔ reader keeps one band at the top.
    private var titleBarBody: some View {
        VStack(alignment: .leading, spacing: 0) {
            HStack(spacing: 0) {
                if let back { backButton(back) }
                Spacer(minLength: 12)
                actionButtons
            }
            .modifier(ConversationHeaderReadingColumn(overlayInset: overlayInset, onCardText: false))
            .modifier(TrafficLightRow(titleBarInset: titleBarInset))
            // The keys ⌘ shows and the tooltips hang under the row, over the subject.
            .zIndex(1)
            subjectBlock
                .modifier(ConversationHeaderReadingColumn(overlayInset: overlayInset))
                .padding(.top, 10)
                .padding(.bottom, 14)
        }
    }

    private var classicBody: some View {
        HStack(alignment: .firstTextBaseline, spacing: 12) {
            subjectBlock
            actionButtons.zIndex(1)
        }
        // Over the reader's column, so the subject lines up with the messages' text.
        .modifier(ConversationHeaderReadingColumn(overlayInset: overlayInset))
        .padding(.top, 18)
        .padding(.bottom, 12)
        .overlay(alignment: .topLeading) {
            if let back {
                backButton(back)
                    .padding(.leading, Self.backLeadingInset)
                    .padding(.top, 18)
            }
        }
    }

    /// The subject, then 6 pt under it one line of who wrote and how many messages with the
    /// category's quiet tag after it (not a chip among the actions), then the AI lines.
    private var subjectBlock: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(subject)
                .font(PlainpostTokens.Typography.readerSubject)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .lineLimit(2)
                .accessibilityIdentifier("mailbox.reader.subject")
            if participants != nil || categoryBadge != nil {
                HStack(alignment: .center, spacing: 8) {
                    if let participants {
                        Text(participants)
                            .font(PlainpostTokens.Typography.footnote)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .lineLimit(1)
                            .truncationMode(.tail)
                            .accessibilityIdentifier(ConversationParticipantsLine.accessibilityIdentifier)
                    }
                    if let categoryBadge {
                        categoryBadge.fixedSize()
                    }
                }
            }
            // Reminder, folder, labels and Muted, as chips; EmptyView takes no room.
            stateLine
            // One stack, one style and one motion, as on the iPhone. None at all without them:
            // an empty stack would still take the block's 6 pt.
            if summaries != nil || conversationAI != nil {
                VStack(alignment: .leading, spacing: 0) {
                    if let summaries {
                        ThreadSummaryStatusLine(summaries: summaries, openSummary: openSummary)
                    }
                    if let conversationAI {
                        ConversationTranslationStatusLine(conversationAI: conversationAI)
                    }
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    /// The bar's capsules (a run of triage, a run of organise, ⋯ ending the last), then ↑ "12 / 48" ↓.
    private var actionButtons: some View {
        HStack(spacing: Self.groupSpacing) {
            let groups = ConversationActionBar.groups(bar)
            ForEach(Array(groups.enumerated()), id: \.offset) { index, group in
                ActionCapsule {
                    ForEach(group) { item in control(for: item) }
                    if showsMore, index == groups.count - 1 { moreControl }
                }
                .disabled(actionsDisabled)
            }
            // The user took every action off the bar: ⋯ still holds them.
            if showsMore, groups.isEmpty {
                ActionCapsule { moreControl }.disabled(actionsDisabled)
            }
            if let stepper {
                ActionCapsule {
                    stepperButton(.previous, stepper)
                    if let position = stepper.position {
                        Text(position.text)
                            .font(PlainpostTokens.Typography.footnote.monospacedDigit())
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .padding(.horizontal, 4)
                            .fixedSize()
                            .accessibilityLabel(position.accessibilityLabel)
                            .accessibilityIdentifier("conversation.position")
                    }
                    stepperButton(.next, stepper)
                }
            }
        }
        .fixedSize()
        .layoutPriority(1)
        // ⌘ (or ⌥) alone, held a moment: a quick chord (⌘C, ⌥⌘…) doesn't flash the keys.
        .onModifierKeysChanged(mask: .all, initial: false) { _, keys in
            revealTask?.cancel()
            // Caps Lock (and the keypad's flag) doesn't count as holding another key.
            guard ConversationKeyReveal.reveals(keys.subtracting([.capsLock, .numericPad])) else {
                revealsKeys = false
                return
            }
            revealTask = Task {
                try? await Task.sleep(for: Self.revealDelay)
                if !Task.isCancelled { revealsKeys = true }
            }
        }
        .onDisappear { revealTask?.cancel() }
        .animation(.easeOut(duration: 0.12), value: revealsKeys)
    }

    private func stepperButton(_ direction: ConversationStepper.Direction, _ stepper: ConversationStepper) -> some View {
        Button { stepper.action(direction)?() } label: {
            PlainpostIconGlyph(systemImage: direction.systemImage)
        }
        .buttonStyle(.borderless)
        .plainpostIconControl(.tile)
        .disabled(stepper.action(direction) == nil)
        .accessibilityLabel(direction.title)
        .accessibilityIdentifier(direction.accessibilityIdentifier)
        .modifier(KeyReveal(keys: direction.key, isShown: revealsKeys))
        // Outermost: the bubble hangs outside the control's accessibility element.
        .plainpostTooltip(direction.title, keys: direction.key,
                          edge: direction == .next ? .trailing : .center, isSuppressed: revealsKeys)
    }

    private var moreControl: some View {
        ConversationHeaderMoreControl(state: moreMenuState, moreMenu: moreMenu, isTooltipSuppressed: revealsKeys)
            .equatable()
    }

    private func backButton(_ back: @escaping () -> Void) -> some View {
        Button(action: back) {
            PlainpostIconGlyph(systemImage: "arrow.left")
        }
        .buttonStyle(.plain)
        .plainpostIconControl(.tile)
        .keyboardShortcut("[", modifiers: .command)
        .accessibilityLabel("Back")
        .accessibilityIdentifier("mailbox.reader.back-to-list")
        .modifier(KeyReveal(keys: "⌘[", isShown: revealsKeys))
        .plainpostTooltip("Back to message list", keys: "⌘[", edge: .leading, isSuppressed: revealsKeys)
    }

    /// One action: Done as the accent circle, the rest on the hover tile (the starred star in
    /// yellow). Remind Me anchors its popover here.
    @ViewBuilder
    private func control(for item: ConversationActionBarItem) -> some View {
        let button = Button { perform(item.action) } label: {
            // The starred star in the star's yellow, as the list and the iPhone's bar show it.
            if item.isActive {
                PlainpostIconGlyph(systemImage: item.systemImage)
                    .foregroundStyle(PlainpostTokens.Palette.star)
                    .tint(PlainpostTokens.Palette.star)
            } else {
                PlainpostIconGlyph(systemImage: item.systemImage)
            }
        }
        Group {
            if item.isPrimary {
                button.buttonStyle(.plainpostIcon(.accent, diameter: PlainpostTokens.Metrics.iconButton))
            } else {
                button
                    .buttonStyle(.borderless)
                    .plainpostIconControl(.tile)
            }
        }
        .background {
            if item.action == .remindMe {
                RemindMeAnchorMarker(anchor: .conversationHeader, anchors: snoozeActions?.anchors)
            }
        }
        .disabled(!item.isEnabled)
        .accessibilityLabel(item.title)
        .accessibilityIdentifier(item.accessibilityIdentifier)
        .modifier(KeyReveal(keys: item.keys, isShown: revealsKeys))
        .plainpostTooltip(item.title, keys: item.keys, isSuppressed: revealsKeys)
    }
}

/// Which modifiers, held alone, show each control's key under it: ⌘, where people look for a
/// shortcut, or ⌥. Any other key with it (⇧⌘, ⌥⌘) is a chord on its way, not a look.
enum ConversationKeyReveal {
    static func reveals(_ keys: EventModifiers) -> Bool {
        keys == .command || keys == .option
    }
}

/// A run of the header's controls on one quiet capsule, as the iPhone's bar sits on its glass one.
private struct ActionCapsule<Content: View>: View {
    @ViewBuilder let content: Content

    var body: some View {
        HStack(spacing: ConversationHeader<EmptyView, EmptyView>.actionSpacing) { content }
            .padding(2)
            .background(Capsule().fill(PlainpostTokens.Palette.quietTagFill))
    }
}

/// While ⌘ (or ⌥) is held, a control's key in a keycap just under it, over whatever is there; nothing
/// moves. VoiceOver already reads the key in the control's hint (`plainpostTooltip`).
private struct KeyReveal: ViewModifier {
    let keys: String?
    let isShown: Bool

    func body(content: Content) -> some View {
        content.overlay(alignment: .bottom) {
            if isShown, let keys {
                Keycap(keys, on: .overlay)
                    .fixedSize()
                    .offset(y: Keycap.height + 6)
                    .transition(.opacity)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
        }
    }
}

/// A header row on the traffic lights' row, placed as the list header places its controls
/// (`MailHeaderMetrics.topPadding(titleBarInset:)`), so both headers' controls share one line.
private struct TrafficLightRow: ViewModifier {
    let titleBarInset: CGFloat

    func body(content: Content) -> some View {
        content
            .padding(.top, MailHeaderMetrics.topPadding(titleBarInset: titleBarInset))
            .frame(height: titleBarInset, alignment: .top)
    }
}

/// The reader's column: the subject starts on the cards' text (their inner padding in), Back on
/// the cards' leading edge, the actions end on the cards' trailing edge, and all keep clear of
/// the right panel over the reader's trailing side.
private struct ConversationHeaderReadingColumn: ViewModifier {
    let overlayInset: CGFloat
    /// The subject starts on the cards' text; the top row (Back) on the cards' edge.
    var onCardText = true

    /// How far an icon button's glyph sits inside its tile: the top row's leading edge moves out
    /// by it, so the back arrow's glyph starts on the card's left edge (r6 panel: it sat 6 pt
    /// inside). The trailing capsules end on the card's right edge themselves.
    static var glyphInset: CGFloat {
        ((PlainpostTokens.Metrics.iconButton - PlainpostTokens.Metrics.iconGlyph) / 2).rounded(.down)
    }

    func body(content: Content) -> some View {
        let outset = onCardText ? 0 : Self.glyphInset
        content
            .padding(EdgeInsets(
                top: 0,
                leading: PlainpostTokens.Shell.readerColumnPadding - outset
                    + (onCardText ? PlainpostTokens.Shell.readerCardPadding : 0),
                bottom: 0,
                // The actions' capsules end on the cards' edge, not their glyphs.
                trailing: PlainpostTokens.Shell.readerColumnPadding
            ))
            .frame(maxWidth: PlainpostTokens.Shell.readerColumnWidth)
            .frame(maxWidth: .infinity)
            .padding(.trailing, overlayInset)
    }
}

/// Isolates the Mac conversation header's `More` `Menu` behind `Equatable` so background
/// refreshes and unrelated parent redraws don't rebuild an open menu.
private struct ConversationHeaderMoreControl<MoreMenu: View>: View, Equatable {
    let state: MacConversationMoreMenuState?
    let moreMenu: MoreMenu
    let isTooltipSuppressed: Bool

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        guard let lhsState = lhs.state, let rhsState = rhs.state else { return false }
        return lhsState == rhsState && lhs.isTooltipSuppressed == rhs.isTooltipSuppressed
    }

    var body: some View {
        Menu { moreMenu } label: { PlainpostIconGlyph(systemImage: "ellipsis") }
            .menuStyle(.button)
            .buttonStyle(.borderless)
            .menuIndicator(.hidden)
            .fixedSize()
            .plainpostIconControl(.tile)
            .accessibilityLabel("More")
            .accessibilityIdentifier(ConversationActionBar.moreIdentifier)
            .plainpostTooltip("More", isSuppressed: isTooltipSuppressed)
    }
}

/// Visible value state for the Mac conversation reader's `More` menu.
struct MacConversationMoreMenuState: Equatable {
    let messageID: String
    let canReply: Bool
    let offersReplyAll: Bool
    let showsDraftReplyWithAI: Bool
    let allowsDraftReplyWithAI: Bool
    let overflow: [ConversationActionBarItem]
    /// `nil` hides Mute/Unmute sender; otherwise indicates whether the sender is currently muted.
    let senderIsMuted: Bool?
    let offersUnsubscribe: Bool
    let senderSplitMoves: SenderSplitMoves?
}

/// Value-equatable content for the Mac conversation reader's `More` menu so `ConversationHeaderMoreControl`
/// skips rebuilding the `Menu` when nothing in `state` changed.
struct MacConversationMoreMenuContent: View, Equatable {
    let state: MacConversationMoreMenuState?
    let reply: (String) -> Void
    let replyAll: (String) -> Void
    let forward: (String) -> Void
    let newEvent: (String) -> Void
    let draftReplyWithAI: (String) -> Void
    let performAction: (MailTriageAction, String) -> Void
    let toggleMuteSender: (String) -> Void
    let beginUnsubscribe: (String) -> Void
    let moveSenderToSplit: (String, SenderSplitTarget) -> Void
    let customizeActions: () -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.state == rhs.state
    }

    var body: some View {
        if let state {
            Button("Reply", systemImage: "arrowshape.turn.up.left") {
                reply(state.messageID)
            }
            .disabled(!state.canReply)
            if state.offersReplyAll {
                Button("Reply All", systemImage: "arrowshape.turn.up.left.2") {
                    replyAll(state.messageID)
                }
                .disabled(!state.canReply)
                .accessibilityIdentifier("mailbox.reader.reply-all")
            }
            Button("Forward", systemImage: "arrowshape.turn.up.right") {
                forward(state.messageID)
            }
            .accessibilityIdentifier("mailbox.reader.forward")
            Button("New Event from Conversation", systemImage: "calendar.badge.plus") {
                newEvent(state.messageID)
            }
            .help("New event (B)")
            .accessibilityIdentifier("mailbox.reader.new-event")
            if state.showsDraftReplyWithAI {
                Button("Draft Reply with AI", systemImage: "wand.and.sparkles") {
                    draftReplyWithAI(state.messageID)
                }
                .disabled(!state.allowsDraftReplyWithAI)
                .accessibilityIdentifier("mailbox.reader.draft-reply-ai")
            }
            if !state.overflow.isEmpty {
                Divider()
                ForEach(state.overflow) { item in
                    Button(item.title, systemImage: item.systemImage, role: item.isDestructive ? .destructive : nil) {
                        performAction(item.action, state.messageID)
                    }
                    .disabled(!item.isEnabled)
                    .help(item.help)
                    .accessibilityIdentifier("mailbox.reader.\(item.action.rawValue)")
                }
            }
            if state.senderIsMuted != nil || state.offersUnsubscribe || state.senderSplitMoves != nil {
                Divider()
            }
            if let senderIsMuted = state.senderIsMuted {
                Button(
                    senderIsMuted ? "Unmute sender" : "Mute sender",
                    systemImage: senderIsMuted
                        ? "person.crop.circle.badge.checkmark" : "person.crop.circle.badge.minus"
                ) {
                    toggleMuteSender(state.messageID)
                }
                .accessibilityIdentifier("mailbox.reader.mute-sender")
            }
            if state.offersUnsubscribe {
                Button("Unsubscribe", systemImage: "minus.circle") {
                    beginUnsubscribe(state.messageID)
                }
                .help("Unsubscribe (⌘U)")
                .accessibilityIdentifier("mailbox.reader.unsubscribe")
            }
            if let moves = state.senderSplitMoves {
                Divider()
                if moves.offersMoveToImportant {
                    Button(SenderSplitMoves.moveToImportantTitle, systemImage: SenderSplitMoves.moveToImportantSymbol) {
                        moveSenderToSplit(state.messageID, .important)
                    }
                    .accessibilityIdentifier("mailbox.reader.moveToImportant")
                }
                if !moves.splits.isEmpty {
                    Menu(SenderSplitMoves.moveToSplitTitle, systemImage: "rectangle.split.3x1") {
                        ForEach(moves.splits) { split in
                            Button(split.title) { moveSenderToSplit(state.messageID, .split(split.id)) }
                                .accessibilityIdentifier("mailbox.reader.moveToSplit.\(split.id.rawValue)")
                        }
                    }
                    .accessibilityIdentifier("mailbox.reader.moveToSplit")
                }
            }
            Divider()
            Button("Customize Actions…", systemImage: "slider.horizontal.3", action: customizeActions)
                .accessibilityIdentifier("mailbox.reader.customize-actions")
        }
    }
}
#endif
