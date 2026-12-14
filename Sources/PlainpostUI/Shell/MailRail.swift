import SwiftUI

/// The rail's destinations, top to bottom.
enum MailRailItem: String, CaseIterable {
    case ask, mail, calendar, approvals, settings

    var title: String {
        switch self {
        case .ask: "Ask Mail"
        case .mail: "Mail"
        case .calendar: "Calendar"
        case .approvals: ApprovalsCopy.title
        case .settings: "Settings"
        }
    }

    var systemImage: String {
        switch self {
        case .ask: "sparkles"
        case .mail: "envelope"
        case .calendar: "calendar"
        case .approvals: ApprovalsCopy.systemImage
        case .settings: "gearshape"
        }
    }

    var accessibilityIdentifier: String { "shell.rail.\(rawValue)" }

    /// The tooltip: the title, with the shortcut where there is one.
    var help: String {
        switch self {
        case .ask: "Ask Mail about the open conversation, or all your mail (⌥⌘A)"
        case .settings: "Settings (⌘,)"
        case .mail, .calendar, .approvals: title
        }
    }

    /// Whether Mail on the rail goes back to the mail from `destination`: from anything but the
    /// mail itself (Agent Approvals, AI Index Status, Calendar, Settings, the scheduled lists).
    static func mailReturns(from destination: PlainpostDestination) -> Bool {
        destination.workAreaKind != .mailbox
    }
}

#if os(macOS)
/// The Mac window's leading rail: Ask Mail, Mail, Calendar and Agent Approvals at the top,
/// Settings at the bottom.
/// Exactly one item is selected, the work area's destination: an accent glyph on a quiet grey
/// tile. Ask, while its panel is open beside the work area, is merely "on": a primary glyph with
/// a small accent dot under it, no tile and no accent glyph (r7: two filled tiles read as two
/// selections; r10, two reviewers: an accent glyph beside the selected tile still did).
struct MailRail: View {
    let selection: MailRailItem
    /// Whether the Ask panel is open beside the work area: Ask then shows a small dot (no tile,
    /// no accent glyph), so the rail says what the panel is without a second selection.
    var askOpen = false
    /// Agent Approvals' pending requests, badged on its item (nil or 0: none).
    var approvalCount: Int? = nil
    let select: (MailRailItem) -> Void

    /// Space above the first item, below the window's title bar band (the traffic lights' row,
    /// which `MailShellSidebar` keeps the rail under).
    static let topInset: CGFloat = 8

    init(selection: MailRailItem, askOpen: Bool = false, approvalCount: Int? = nil,
         select: @escaping (MailRailItem) -> Void) {
        self.selection = selection
        self.askOpen = askOpen
        self.approvalCount = approvalCount
        self.select = select
    }

    /// Whether `item` is the selection, the one tile: the work area's destination.
    func isSelected(_ item: MailRailItem) -> Bool { item == selection }

    /// Whether `item` is on without being the selection: Ask while its panel is open.
    func isOn(_ item: MailRailItem) -> Bool { item == .ask && askOpen && !isSelected(item) }

    /// Whether `item`'s glyph takes the accent: the selection only. An item that is on shows a dot.
    func isActive(_ item: MailRailItem) -> Bool { isSelected(item) }

    /// The "on" dot's diameter.
    static let onDotSize: CGFloat = 4

    /// The items above the spacer. Calendar is always one: without Plainpost Sync it says so.
    /// Agent Approvals sits under Calendar, not in the drawer's foot.
    let topItems: [MailRailItem] = [.ask, .mail, .calendar, .approvals]

    /// The badge on `item`: Agent Approvals' pending count, else none.
    func badge(_ item: MailRailItem) -> Int? {
        guard item == .approvals, let approvalCount, approvalCount > 0 else { return nil }
        return approvalCount
    }

    var body: some View {
        VStack(spacing: 6) {
            ForEach(topItems, id: \.self) { item in
                let button = Button { select(item) } label: { label(item).contentShape(Rectangle()) }
                    .buttonStyle(.plain)
                    .help(item.help)
                    .accessibilityLabel(item.title)
                    .accessibilityAddTraits(isSelected(item) ? .isSelected : [])
                    .accessibilityValue(isOn(item) ? "Open" : badge(item).map { "\($0) pending" } ?? "")
                    .accessibilityIdentifier(item.accessibilityIdentifier)
                if item == .ask {
                    // The window's one Ask button (the list header has none), so ⌥⌘A is here.
                    button.keyboardShortcut("a", modifiers: [.command, .option])
                } else {
                    button
                }
            }
            Spacer(minLength: 0)
            #if os(macOS)
            SettingsLink { label(.settings) }
                .buttonStyle(.plain)
                .help("Settings (⌘,)")
                .accessibilityLabel(MailRailItem.settings.title)
                .accessibilityIdentifier(MailRailItem.settings.accessibilityIdentifier)
            #endif
        }
        .padding(.top, Self.topInset)
        .padding(.bottom, PlainpostTokens.Spacing.m)
        .frame(width: PlainpostTokens.Shell.railWidth)
        .frame(maxHeight: .infinity)
    }

    private func label(_ item: MailRailItem) -> some View {
        let selected = isSelected(item)
        // Icons only, as Superhuman's rail: the title is the tooltip and the accessibility label.
        // One weight, 17 pt so the rail holds its own beside the list; grey at rest, the accent
        // on the quiet tile while selected, primary with a small accent dot while merely on.
        let on = isOn(item)
        return Image(systemName: item.systemImage)
            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.l))
            .frame(width: 36, height: 36)
            .foregroundStyle(isActive(item) ? PlainpostTokens.Palette.accent
                             : on ? Color.primary : Color.secondary)
            .overlay(alignment: .bottom) {
                if on {
                    Circle()
                        .fill(PlainpostTokens.Palette.accent)
                        .frame(width: Self.onDotSize, height: Self.onDotSize)
                        .padding(.bottom, PlainpostTokens.Spacing.xxs)
                }
            }
            .overlay(alignment: .topTrailing) {
                if let count = badge(item) {
                    // The kit's count chip on the accent (4 pt corners, as every chip).
                    PlainpostChip(text: count > 99 ? "99+" : "\(count)", style: .count, prominent: true)
                        .offset(x: 2, y: -1)
                        .accessibilityHidden(true)
                }
            }
            // The neutral selected tile (`RowSelection.selected`).
            .background {
                HoverTileFill(shape: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous),
                              state: selected ? .selected : .rest)
            }
            .frame(width: PlainpostTokens.Shell.railWidth)
            .contentShape(Rectangle())
    }
}
#endif
