import ParleyCore
import PlainpostCore
import SwiftUI
#if canImport(AppKit)
import AppKit
#elseif canImport(UIKit)
import UIKit
#endif

/// What the Mac's right panel shows: the open conversation's sender, or Ask Mail.
enum MailRightPanelSlot: String, CaseIterable {
    case contact, ask

    var title: String {
        switch self {
        case .contact: "Contact"
        case .ask: "Ask Mail"
        }
    }
}

/// The right panel's open and slot transitions.
enum MailRightPanelModel {
    /// Where each window keeps whether the panel is open, and which slot it shows.
    static let openStorageKey = "Mail.rightPanel.open"
    static let slotStorageKey = "Mail.rightPanel.slot"

    /// The open state after ⌘⌥0.
    static func toggled(isOpen: Bool) -> Bool { !isOpen }

    /// ⌥⌘A and the rail's Ask AI: always open on Ask.
    static func openAsk() -> (isOpen: Bool, slot: MailRightPanelSlot) { (true, .ask) }

    /// The slots the panel's switch offers: Contact only while a sender can be in focus (a
    /// message open in Mail). With one slot there is no switch: the panel is Ask Mail.
    static func slots(hasContact: Bool) -> [MailRightPanelSlot] {
        hasContact ? MailRightPanelSlot.allCases : [.ask]
    }

    /// The slot the panel shows: the chosen one while it is offered, else Ask. The choice is
    /// kept, so Contact comes back with the next open message.
    static func shown(_ slot: MailRightPanelSlot, hasContact: Bool) -> MailRightPanelSlot {
        slots(hasContact: hasContact).contains(slot) ? slot : .ask
    }

    /// What the panel shows. Opened by hand (⌘⌥0, Ask, a tab) it shows its slot, so Ask wins
    /// over the context column; otherwise an open conversation in a wide window shows the
    /// mail's context column (`MailContextColumn`), the Contact slot.
    static func presentation(
        _ state: MailRightPanelState, hasContact: Bool, contextColumn: Bool
    ) -> MailRightPanelPresentation {
        if state.isOpen {
            return MailRightPanelPresentation(
                isPresented: true, slot: shown(state.slot, hasContact: hasContact), isContextColumn: false
            )
        }
        if contextColumn {
            return MailRightPanelPresentation(isPresented: true, slot: .contact, isContextColumn: true)
        }
        return MailRightPanelPresentation(
            isPresented: false, slot: shown(state.slot, hasContact: hasContact), isContextColumn: false
        )
    }

    /// The panel's ✕ on the slot it shows. Closing Ask only closes Ask, so an open conversation's
    /// context column comes back; closing Contact hides the context column and remembers that.
    static func closing(_ state: MailRightPanelState, shown: MailRightPanelSlot) -> MailRightPanelState {
        var next = state
        next.isOpen = false
        if shown == .contact { next.prefersContextColumn = false }
        return next
    }

    /// ⌘⌥0 (Show/Hide Right Panel). Hiding hides everything, the context column included where
    /// it would show; showing beside an open conversation in a wide window brings the context
    /// column back, and elsewhere opens the panel on its slot.
    /// - Parameter contextColumnFits: a conversation is open in a window wide enough for the
    ///   column (`MailContextColumn.fits`), whatever the preference.
    static func toggling(
        _ state: MailRightPanelState, presentation: MailRightPanelPresentation, contextColumnFits: Bool
    ) -> MailRightPanelState {
        var next = state
        if presentation.isPresented {
            next.isOpen = false
            if presentation.slot == .contact || contextColumnFits { next.prefersContextColumn = false }
        } else if contextColumnFits {
            next.prefersContextColumn = true
        } else {
            next.isOpen = true
        }
        return next
    }

    /// A tab in the panel's header. Ask opens the panel on Ask (it wins over the column);
    /// Contact, where the context column fits, hands the panel back to the column, so leaving
    /// the conversation hides it again.
    static func selecting(
        _ slot: MailRightPanelSlot, state: MailRightPanelState, contextColumnFits: Bool
    ) -> MailRightPanelState {
        var next = state
        next.slot = slot
        if slot == .contact && contextColumnFits {
            next.isOpen = false
            next.prefersContextColumn = true
        } else {
            next.isOpen = true
        }
        return next
    }
}

/// The right panel's kept state: open by hand and on which slot (per window), and whether the
/// reader's context column is wanted (app-wide).
struct MailRightPanelState: Equatable {
    var isOpen: Bool
    var slot: MailRightPanelSlot
    var prefersContextColumn: Bool
}

/// What the right panel shows now (`MailRightPanelModel.presentation`).
struct MailRightPanelPresentation: Equatable {
    var isPresented: Bool
    var slot: MailRightPanelSlot
    /// Shown as the reader's context column rather than opened by hand.
    var isContextColumn: Bool
}

/// The mail's context column: the focused conversation's sender (the Contact slot) beside the
/// inbox list and the reader, shown by default where the window is wide enough, as Superhuman's
/// inbox and reader always have one. Beside the list it follows the selection (an empty state
/// with none); the list's rows fill up to it. Closing it is remembered; below the width it
/// doesn't show on its own and the list's rows fill the width up to their cap.
enum MailContextColumn {
    /// The work area (the window less the rail and a pinned drawer) from which it shows: about
    /// a 1295 pt window, where the list beside a 320 pt column keeps its one-line wide rows
    /// (`MailboxListWidthClass.boundary`).
    static let minimumWorkAreaWidth: CGFloat = 1240
    /// Whether the column is wanted: on until the user closes it, back on when they show it.
    static let preferenceStorageKey = "Mail.readerContextColumn.shown"

    /// The mail list, a conversation or search's results show (not Calendar or Settings) in a work area
    /// wide enough for the column. An unmeasured width (infinite) doesn't count, so a narrow
    /// window never flashes it at launch.
    static func fits(mailShown: Bool, workAreaWidth: CGFloat) -> Bool {
        mailShown && workAreaWidth.isFinite && workAreaWidth >= minimumWorkAreaWidth
    }

    static func shows(mailShown: Bool, workAreaWidth: CGFloat, preferred: Bool) -> Bool {
        preferred && fits(mailShown: mailShown, workAreaWidth: workAreaWidth)
    }

    /// How far the open floating drawer pushes the mail right: its width past the rail and the
    /// rail's 1 pt line, since it lies over the rail (`MailDrawerOverlay`).
    static var floatingDrawerPush: CGFloat {
        PlainpostTokens.Shell.drawerWidth - PlainpostTokens.Shell.railWidth - 1
    }

    /// The mail's work area: the window less the sidebar column and the 1 pt line after it, and
    /// less the push while the floating drawer is open. So the column folds away while the
    /// drawer pushes the mail (r9: pushed whole, the column ran off the window's edge) and comes
    /// back when it closes; the stored preference never changes.
    static func workAreaWidth(windowWidth: CGFloat, sidebarWidth: CGFloat, floatingDrawerOpen: Bool) -> CGFloat {
        windowWidth - sidebarWidth - 1 - (floatingDrawerOpen ? floatingDrawerPush : 0)
    }

    /// Search counts as mail for the column while it lists results (or keeps them on screen
    /// while the next search runs), so its rows end at the column as the inbox's do and the
    /// selected result's sender fills it. Its tips, empty and error states keep the width.
    static func searchShowsResults(_ state: MailSearchViewState) -> Bool {
        switch state {
        case .results: true
        case .searching(let retainingResults): retainingResults
        case .initial, .suggesting, .rebuilding, .empty, .invalid, .unavailable: false
        }
    }
}

/// What the Contact pane's taps do; the root view connects them. A nil action's button isn't
/// shown.
struct ContactPaneActions {
    var openConversation: (MessageRowModel) -> Void = { _ in }
    /// Opens the attachment with Quick Look.
    var openAttachment: (MailAttachment) -> Void = { _ in }
    /// Mute sender, or Unmute sender; nil for one of the user's own addresses.
    var toggleMuteSender: (() -> Void)?
    var unsubscribe: () -> Void = {}
    /// Pins the sender to Important or a split; nil clears the pin. Nil hides "Always
    /// Important" and "Move to split…" (one of the user's own addresses, or no splits).
    var setSenderSplit: ((SenderSplitTarget?) -> Void)?
    /// The card's Contacts access offer (`ContactPaneModel.contactsAccessPrompt`) and what it
    /// does: ask for access, or open System Settings. Nil when not offered.
    var contactsAccess: (prompt: ContactPaneModel.ContactsAccessPrompt, perform: () -> Void)?
}

/// The Contact slot: the open conversation's sender (or whoever was picked in its header), as a flat Mac column on the canvas (after
/// Superhuman's contact column): a 40 pt muted-tint avatar beside the name, their role and
/// addresses, "Show details from Contacts" as a plain text link, then sections split by
/// hairlines, each a small header over plain rows (recent conversations, links and files, what
/// to do with this sender). No grouped cards on a grey slab: the r6 panel read those as an iOS
/// Settings sheet.
struct ContactPanelCard: View {
    static let emptyText = "No conversation selected"
    /// The card's avatar: 40 pt, in the sender's muted tint, so it anchors the column without
    /// outweighing the reader's subject.
    static let avatarSize: CGFloat = 40
    /// The column's side inset: the rows' text edge, and the header's.
    static let horizontalPadding: CGFloat = 16
    /// Above and below each section's hairline.
    static let blockSpacing: CGFloat = 14
    /// The "For this sender" section's title.
    static let senderGroupTitle = "For this sender"
    let pane: ContactPaneModel?
    let actions: ContactPaneActions

    init(pane: ContactPaneModel?, actions: ContactPaneActions = ContactPaneActions()) {
        self.pane = pane
        self.actions = actions
    }

    /// The sender actions the pane shows, in order.
    static func actionTitles(for pane: ContactPaneModel, canMuteSender: Bool) -> [String] {
        (canMuteSender ? [pane.muteSenderTitle] : []) + (pane.canUnsubscribe ? ["Unsubscribe"] : [])
    }

    var body: some View {
        if let pane {
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    header(pane)
                    if !pane.recentConversations.isEmpty { section { conversations(pane.recentConversations) } }
                    if pane.websiteDomain != nil || !pane.recentAttachments.isEmpty { section { links(pane) } }
                    if hasSenderActions(pane) { section { senderActions(pane) } }
                }
                .padding(.top, 8)
                .padding(.horizontal, Self.horizontalPadding)
                .padding(.bottom, 20)
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
            .accessibilityIdentifier("rightPanel.contact")
        } else {
            Text(Self.emptyText)
                .foregroundStyle(.secondary)
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .accessibilityIdentifier("rightPanel.contact.empty")
        }
    }

    /// A section of the column: a hairline across it, then the section.
    private func section(@ViewBuilder _ content: () -> some View) -> some View {
        VStack(alignment: .leading, spacing: 0) {
            Rectangle()
                .fill(ContactGroupMetrics.divider)
                .frame(height: 1)
                .padding(.vertical, Self.blockSpacing)
                .accessibilityHidden(true)
            content()
        }
    }

    /// The avatar beside the name, their role and every address and phone; the Contacts offer
    /// under them as a plain accent text link on the name's edge.
    private func header(_ pane: ContactPaneModel) -> some View {
        HStack(alignment: .top, spacing: 12) {
            MailSenderAvatar(sender: pane.address, displayName: pane.card.name, size: Self.avatarSize, style: .tinted)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                Text(pane.card.title)
                    .font(PlainpostTokens.Typography.panelTitle)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .lineLimit(2)
                    .textSelection(.enabled)
                    .accessibilityAddTraits(.isHeader)
                    .accessibilityIdentifier("contact.name")
                if let role = pane.card.role {
                    Text(role)
                        .font(PlainpostTokens.Typography.footnote)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .lineLimit(2)
                }
                details(pane.card)
                if let access = actions.contactsAccess {
                    Button(action: access.perform) {
                        Text(access.prompt.title)
                            .lineLimit(1)
                            .truncationMode(.tail)
                    }
                        // A plain text link in the accent, underlined under the pointer: no pill, the r6
                        // panel read the capsule as a tag.
                        .buttonStyle(.plainpost(.link, size: .small))
                        .padding(.top, 4)
                        .help(access.prompt.help)
                        .accessibilityLabel(access.prompt.title)
                        .accessibilityHint(access.prompt.help)
                        .accessibilityIdentifier(
                            access.prompt == .ask ? "contact.showContactsDetails" : "contact.openContactsSettings"
                        )
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            // The name's first line centred on the avatar.
            .padding(.top, (Self.avatarSize - 20) / 2)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    /// Every address and phone, each copyable: the first address bare under the name, the rest
    /// with their glyph.
    private func details(_ card: MailContactCard) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            ForEach(Array(card.addresses.enumerated()), id: \.element) { index, address in
                copyableRow(address, systemImage: index == 0 ? nil : "envelope")
            }
            ForEach(card.phoneNumbers, id: \.self) { copyableRow($0, systemImage: "phone") }
        }
    }

    private func copyableRow(_ value: String, systemImage: String?) -> some View {
        HStack(spacing: 6) {
            if let systemImage {
                Image(systemName: systemImage)
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryIcon)
                    .accessibilityHidden(true)
            }
            // Whole, wrapping where it must: the user checks here which of their addresses a mail went
            // to, so none is cut in the middle. Plain text, so a selection copies the address as it is.
            Text(verbatim: value)
                .font(PlainpostTokens.Typography.footnote)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .fixedSize(horizontal: false, vertical: true)
                .textSelection(.enabled)
        }
        .contextMenu {
            Button("Copy") { Self.copy(value) }
        }
    }

    private func conversations(_ rows: [MessageRowModel]) -> some View {
        ContactGroup(title: "Recent conversations") {
            ForEach(rows, id: \.id) { row in
                ContactGroupButtonRow(action: { actions.openConversation(row) }) {
                    HStack(alignment: .firstTextBaseline, spacing: 8) {
                        Text(row.subject.isEmpty ? "(No subject)" : row.subject)
                            .font(PlainpostTokens.Typography.body)
                            .foregroundStyle(PlainpostTokens.Palette.primaryText)
                            .lineLimit(1)
                            .frame(maxWidth: .infinity, alignment: .leading)
                        Text(row.dateLabel)
                            .font(PlainpostTokens.Typography.footnote)
                            .monospacedDigit()
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .lineLimit(1)
                            .fixedSize()
                    }
                }
                .accessibilityIdentifier("contact.conversation.\(row.id)")
            }
        }
        .accessibilityIdentifier("contact.conversations")
    }

    /// The sender's organisation's site and the files they sent lately, in one section of rows
    /// that share one glyph column.
    private func links(_ pane: ContactPaneModel) -> some View {
        ContactGroup(title: pane.recentAttachments.isEmpty ? "Links" : "Links and files") {
            if let domain = pane.websiteDomain, let url = pane.websiteURL {
                website(domain, url: url)
            }
            ForEach(pane.recentAttachments, id: \.id) { file in
                ContactGroupButtonRow(action: { actions.openAttachment(file) }) {
                    glyphLabel(file.filename, systemImage: file.rowSymbol)
                }
                .accessibilityLabel(file.filename)
                .accessibilityHint(file.accessibilityHint)
                .accessibilityIdentifier("contact.attachment.\(file.id)")
            }
        }
        .accessibilityIdentifier(pane.recentAttachments.isEmpty ? "contact.links" : "contact.attachments")
    }

    /// The sender's organisation's site: a link glyph and the domain, opened in the browser.
    private func website(_ domain: String, url: URL) -> some View {
        Link(destination: url) {
            glyphLabel(domain, systemImage: "link")
                .modifier(ContactGroupRowFrame())
        }
        .buttonStyle(.plain)
        .hoverTile(radius: ContactGroupMetrics.hoverRadius)
        .help(url.absoluteString)
        .accessibilityIdentifier("contact.website")
    }

    private func glyphLabel(_ title: String, systemImage: String) -> some View {
        HStack(spacing: ContactGroupMetrics.glyphSpacing) {
            Image(systemName: systemImage)
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s))
                .frame(width: ContactGroupMetrics.glyphWidth)
                .foregroundStyle(PlainpostTokens.Palette.secondaryIcon)
                .accessibilityHidden(true)
            Text(title)
                .font(PlainpostTokens.Typography.body)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .lineLimit(1)
                .truncationMode(.middle)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    private func hasSenderActions(_ pane: ContactPaneModel) -> Bool {
        actions.toggleMuteSender != nil || pane.canUnsubscribe || (!pane.splitChoices.isEmpty && actions.setSenderSplit != nil)
    }

    /// The sender's pin, split, mute and unsubscribe: plain rows, each with its glyph (the
    /// iPhone contact sheet's), the label after it and the control on the trailing edge. Mute
    /// and Unsubscribe are actions, so they read as such: a glyph and the hover fill.
    @ViewBuilder
    private func senderActions(_ pane: ContactPaneModel) -> some View {
        let setSplit = pane.splitChoices.isEmpty ? nil : actions.setSenderSplit
        ContactGroup(title: Self.senderGroupTitle) {
            if let setSplit {
                HStack(spacing: 8) {
                    glyphLabel("Always Important", systemImage: "star")
                        .accessibilityHidden(true)
                    Toggle("Always Important", isOn: Binding(
                        get: { pane.isAlwaysImportant },
                        set: { setSplit(pane.target(alwaysImportant: $0)) }
                    ))
                    .toggleStyle(PlainpostSwitchToggleStyle())
                    .controlSize(.mini)
                    .labelsHidden()
                    .accessibilityLabel("Always Important")
                    .accessibilityIdentifier("contact.alwaysImportant")
                }
                .modifier(ContactGroupRowFrame())
                // The button names where the sender goes now; the menu checks it.
                HStack(spacing: 8) {
                    glyphLabel("Split", systemImage: "rectangle.split.3x1")
                    ContactSplitMenu(
                        currentSplitTitle: pane.currentSplitTitle,
                        choices: pane.moveToSplitChoices,
                        setSplit: setSplit
                    )
                    .equatable()
                }
                .modifier(ContactGroupRowFrame())
            }
            if let toggleMuteSender = actions.toggleMuteSender {
                actionRow(pane.muteSenderTitle, systemImage: pane.muteSenderSymbol, action: toggleMuteSender)
                    .accessibilityIdentifier("contact.muteSender")
            }
            if pane.canUnsubscribe {
                actionRow("Unsubscribe", systemImage: "envelope.badge.minus", action: actions.unsubscribe)
                    .accessibilityIdentifier("contact.unsubscribe")
            }
        }
    }

    /// An action row of the sender section: its glyph, then its title.
    private func actionRow(_ title: String, systemImage: String, action: @escaping () -> Void) -> some View {
        ContactGroupButtonRow(action: action) {
            glyphLabel(title, systemImage: systemImage)
        }
        .accessibilityLabel(title)
    }

    private static func copy(_ value: String) {
        #if canImport(AppKit)
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(value, forType: .string)
        #elseif canImport(UIKit)
        UIPasteboard.general.string = value
        #endif
    }
}

/// A section of the Contact column: a small header over plain rows on the canvas. A row lights
/// with a rounded hover fill that reaches a little past the text edge, as the drawer's rows do.
enum ContactGroupMetrics {
    static let rowHeight: CGFloat = 30
    /// How far a row's hover fill reaches past the column's text edge on either side.
    static let rowPadding: CGFloat = 8
    static let hoverRadius: CGFloat = PlainpostTokens.Radius.control
    static let glyphWidth: CGFloat = 16
    static let glyphSpacing: CGFloat = 8
    /// The hairline between sections: black 8% light, white 8% dark (the pane hairline).
    static let divider = PlainpostTokens.Palette.hairline
}

private struct ContactGroup<Content: View>: View {
    let title: String
    @ViewBuilder let content: () -> Content

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            SectionHeader(title)
            // The rows' text on the title's edge; their hover fill reaches past it: each row
            // insets its content by `rowPadding` and the rows sit that far out, so the fill is
            // laid out (not drawn past its frame) and its text keeps a margin inside it.
            VStack(alignment: .leading, spacing: 0) {
                content()
            }
            .padding(.horizontal, -ContactGroupMetrics.rowPadding)
        }
        .accessibilityElement(children: .contain)
    }
}

/// A row's frame: 30 pt tall, its content inset `rowPadding` inside the hover fill, so the
/// text lands on the column's text edge.
private struct ContactGroupRowFrame: ViewModifier {
    func body(content: Content) -> some View {
        content
            .padding(.horizontal, ContactGroupMetrics.rowPadding)
            .frame(maxWidth: .infinity, minHeight: ContactGroupMetrics.rowHeight, alignment: .leading)
            .contentShape(Rectangle())
    }
}

private struct ContactGroupButtonRow<Label: View>: View {
    let action: () -> Void
    @ViewBuilder let label: () -> Label

    var body: some View {
        Button(action: action) {
            label().modifier(ContactGroupRowFrame())
        }
        .buttonStyle(.plain)
        // The whole row lights with the rounded hover fill.
        .hoverTile(radius: ContactGroupMetrics.hoverRadius)
    }
}

/// Isolated split picker menu for the contact column: equatable on title + choices so
/// unrelated right-panel redraws don't rebuild an open Move to Split menu.
private struct ContactSplitMenu: View, Equatable {
    let currentSplitTitle: String
    let choices: [ContactPaneModel.SplitChoice]
    let setSplit: (SenderSplitTarget?) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.currentSplitTitle == rhs.currentSplitTitle && lhs.choices == rhs.choices
    }

    var body: some View {
        Menu(currentSplitTitle) {
            ForEach(choices) { choice in
                Toggle(choice.title, isOn: Binding(
                    get: { choice.isChecked },
                    set: { _ in setSplit(choice.target) }
                ))
                .accessibilityIdentifier("contact.moveToSplit.\(choice.id)")
            }
        }
        .menuStyle(.button)
        .buttonStyle(.borderless)
        // A value, not a link: secondary grey, as the rest of the column's chrome.
        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
        .tint(PlainpostTokens.Palette.secondaryText)
        .fixedSize()
        .help("Move to split")
        .accessibilityLabel("Move to split")
        .accessibilityValue(currentSplitTitle)
        .accessibilityIdentifier("contact.moveToSplit")
    }
}

#if os(macOS)
/// The right panel: a header with the Contact and Ask tabs (and, at its trailing edge, New chat
/// and Close) over the slot it picks. Where no sender can be in focus (Calendar, Settings) the
/// header names Ask Mail alone as a plain 13 pt semibold title (no underline, r10): one header for the panel
/// on every screen (all three r6 reviewers: a 20 pt "Ask Mail" in Calendar and a segmented
/// switch in the reader read as two different panels). The header sits in the title bar band
/// with the list header, so the two read as one band across the window. The panel is a flat
/// column (`panelSurface`: the canvas in the light, a step up in the dark); `askMailSidePanel`
/// draws its hairline edge.
struct MailRightPanel<Ask: View>: View {
    @Environment(\.mailTitleBarInset) private var titleBarInset
    @Binding var slot: MailRightPanelSlot
    /// Whether the Contact slot is offered; false in Calendar, Settings and the like.
    var offersContact = true
    /// The slot shown when the caller decides it (the reader's context column shows Contact
    /// whatever slot was chosen last); nil shows `slot`.
    var shownSlot: MailRightPanelSlot? = nil
    /// A tab's press, when the caller routes it (`MailRightPanelModel.selecting`); nil sets `slot`.
    var selectSlot: ((MailRightPanelSlot) -> Void)? = nil
    let contact: ContactPaneModel?
    var contactActions = ContactPaneActions()
    /// Ask Mail's chat, for the header's New chat and privacy note; nil shows neither.
    var chat: AgentChatModel? = nil
    /// Close; hidden while nil.
    var close: (() -> Void)? = nil
    @ViewBuilder let ask: () -> Ask

    var body: some View {
        let shown = shownSlot ?? MailRightPanelModel.shown(slot, hasContact: offersContact)
        VStack(spacing: 0) {
            header(shown: shown)
            switch shown {
            case .contact: ContactPanelCard(pane: contact, actions: contactActions)
            case .ask: ask()
            }
        }
        .background(PlainpostTokens.Palette.panelSurface)
    }

    private func header(shown: MailRightPanelSlot) -> some View {
        let slots = MailRightPanelModel.slots(hasContact: offersContact)
        return HStack(spacing: MailHeaderMetrics.iconSpacing) {
            if slots.count > 1 {
                // Plain text tabs, the chosen one primary, the other secondary: the column's
                // header, not a control slab.
                HStack(spacing: Self.tabSpacing) {
                    ForEach(slots, id: \.self) { item in
                        tab(item, isSelected: shown == item)
                    }
                }
            } else {
                askTitle
            }
            Spacer(minLength: 8)
            if shown == .ask, let chat {
                MailRightPanelNewChat(chat: chat)
            }
            if let close {
                Button(action: close) {
                    PlainpostIconGlyph(systemImage: "xmark")
                }
                .buttonStyle(.plainpostIcon(.tile))
                .help("Close")
                .accessibilityLabel("Close")
                // Ask Mail's close keeps its id; the Contact column's is its own, so closing Ask
                // (scripts, VoiceOver users) never hides the context column by mistake.
                .accessibilityIdentifier(shown == .ask ? "ask-mail.close" : "rightPanel.contact.close")
            }
        }
        // The tabs' own padding taken back, so their text starts on the card's edge.
        .padding(.leading, ContactPanelCard.horizontalPadding - MailHeaderMetrics.tabHorizontalPadding)
        .padding(.trailing, 12)
        .padding(.top, MailHeaderMetrics.topPadding(titleBarInset: titleBarInset))
        .padding(.bottom, MailHeaderMetrics.bottomPadding)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("rightPanel.switch")
    }

    /// The header's title when Ask Mail is all the panel offers: a plain panel title (13 pt
    /// semibold, primary, no underline). r10 (two reviewers): a lone underlined tab reads as a
    /// tab bar with one tab. It keeps a tab's height and padding, so it sits on the tabs' line
    /// (the r8 panel saw it ~4 pt lower when it followed the month's baseline) and its text
    /// starts on the card's edge. Where asked-about mail goes is its tooltip.
    private var askTitle: some View {
        MailHeaderTabLabel(title: Self.askOnlyTitle, isSelected: true, titleFont: Self.panelTitleFont)
            .foregroundStyle(PlainpostTokens.Palette.primaryText)
            .modifier(MailRightPanelPrivacyNote(chat: chat))
            .accessibilityAddTraits(.isHeader)
            .accessibilityIdentifier("rightPanel.askTitle")
    }

    /// The header's one type, the list header's tabs' (`MailHeaderMetrics.tabTitleFont`): the
    /// chosen tab only in colour, never in weight.
    static var titleSize: CGFloat { MailHeaderMetrics.tabTitleSize }
    static var titleFont: Font { MailHeaderMetrics.tabTitleFont }
    /// The lone panel title's font (Ask Mail on Calendar and Settings): the window-title size.
    static var panelTitleFont: Font { PlainpostTokens.Typography.headline }
    /// Between the two tabs: the list header's spacing (each tab carries its own padding).
    static var tabSpacing: CGFloat { 2 }

    /// The tab's name, so the panel has one name with or without the Contact tab.
    static var askOnlyTitle: String { MailRightPanelSlot.ask.title }

    private func tab(_ item: MailRightPanelSlot, isSelected: Bool) -> some View {
        Button {
            if let selectSlot { selectSlot(item) } else { slot = item }
        } label: {
            MailHeaderTabLabel(title: item.title, isSelected: isSelected,
                               titleFont: MailHeaderMetrics.tabTitleFont)
                .modifier(MailRightPanelPrivacyNote(chat: item == .ask ? chat : nil))
        }
        // The list header's tab: primary over the accent underline when chosen.
        .buttonStyle(.plainpostTab(isSelected: isSelected))
        .accessibilityLabel(item.title)
        .accessibilityAddTraits(isSelected ? .isSelected : [])
        .accessibilityIdentifier("rightPanel.slot.\(item.rawValue)")
    }
}

/// The Ask Mail title's tooltip and VoiceOver hint: where asked-about mail goes while AI is on.
private struct MailRightPanelPrivacyNote: ViewModifier {
    let chat: AgentChatModel?

    func body(content: Content) -> some View {
        if let chat {
            content.modifier(Note(chat: chat))
        } else {
            content
        }
    }

    private struct Note: ViewModifier {
        @ObservedObject var chat: AgentChatModel

        func body(content: Content) -> some View {
            content
                .help(chat.isAIOff ? "" : AgentChatView.privacyNote)
                .accessibilityHint(chat.isAIOff ? "" : AgentChatView.privacyNote)
        }
    }
}

/// New chat, once there is a chat to leave.
private struct MailRightPanelNewChat: View {
    @ObservedObject var chat: AgentChatModel

    var body: some View {
        if !chat.transcript.items.isEmpty, !chat.isAIOff {
            Button { chat.newChat() } label: {
                PlainpostIconGlyph(systemImage: "square.and.pencil")
            }
            .buttonStyle(.plainpostIcon(.tile))
            .help("New chat")
            .accessibilityLabel("New chat")
            .accessibilityIdentifier("ask-mail.newChat")
            .transition(.opacity)
        }
    }
}
#endif
