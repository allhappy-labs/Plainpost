import SwiftUI
import PlainpostCore

/// One tab in the list header.
struct MailListHeaderTab: Identifiable, Equatable {
    let id: String
    let title: String
    let count: Int?
}

enum MailListHeaderModel {
    /// One tab naming the open mailbox, for every list but the split Inbox.
    static func tabs(title: String, conversationCount: Int?) -> [MailListHeaderTab] {
        [MailListHeaderTab(id: title, title: title, count: conversationCount)]
    }

    /// The Inbox's split tabs, Important first: "Important 162 · Newsletters 149", each count
    /// only when it is above 0. A tab's id is its split's.
    static func splitTabs(_ tabs: [InboxSplitTab]) -> [MailListHeaderTab] {
        tabs.map { MailListHeaderTab(id: $0.id.rawValue, title: $0.title, count: $0.displayCount) }
    }
}

/// Which list header tabs show and how wide (the header never scrolls): tabs keep their full
/// titles, in order, as many as fit; the rest go to a trailing More menu. The selected tab
/// always shows, swapped in for the last ones that would. A title truncates only when the
/// selected tab alone beside More doesn't fit.
enum MailListHeaderTabFit {
    struct Item: Equatable {
        /// The tab at its full title.
        let natural: CGFloat
    }

    struct Placed: Equatable {
        let index: Int
        let width: CGFloat
    }

    struct Plan: Equatable {
        let visible: [Placed]
        /// Indexes listed in More, in tab order; More shows only when this isn't empty.
        let overflow: [Int]
    }

    /// `available` 0 means not measured yet: every tab shows at its full width.
    static func plan(items: [Item], selected: Int?, available: CGFloat, spacing: CGFloat, moreWidth: CGFloat) -> Plan {
        let all = Array(items.indices)
        func total(_ indexes: [Int]) -> CGFloat {
            indexes.reduce(0) { $0 + items[$1].natural } + spacing * CGFloat(max(indexes.count - 1, 0))
        }
        guard available > 0, total(all) > available else {
            return Plan(visible: all.map { Placed(index: $0, width: items[$0].natural) }, overflow: [])
        }
        // More takes its place and a gap; the visible tabs share the rest.
        let room = available - moreWidth - spacing
        var shown: [Int] = []
        for index in all {
            guard total(shown + [index]) <= room else { break }
            shown.append(index)
        }
        if let selected, items.indices.contains(selected), !shown.contains(selected) {
            while !shown.isEmpty, total(shown + [selected]) > room { shown.removeLast() }
            shown.append(selected)
        }
        let overflow = all.filter { !shown.contains($0) }
        let visible = shown.map { index in
            // Only the selected tab is left, and even it doesn't fit: it gets what is left.
            Placed(index: index, width: total(shown) > room ? max(room, 0) : items[index].natural)
        }
        return Plan(visible: visible, overflow: overflow)
    }
}

#if os(macOS)
/// The header at the top of the mail list: the drawer button (in the gutter before the
/// senders) when the drawer is not showing pinned, the mailbox's tabs (the first one's text on
/// the senders' x) (the Inbox's split tabs, else one naming the mailbox) followed by
/// `+` (New Split) and ⚙ (Split Settings; its menu also holds Get Me To Zero), and the window's
/// actions at the trailing edge. Every control has `MailHeaderControls`' look. The Sync Node
/// status line sits under the tabs. The trailing buttons keep clear of the right panel when it
/// covers the list.
struct MailListHeader: View {
    @Environment(\.mailboxTrailingOverlayInset) private var overlayInset
    /// The title bar band the header sits in (`mailTitleBarBand()`): its controls centre on
    /// the traffic lights, clear of them beside the rail.
    @Environment(\.mailTitleBarInset) private var titleBarInset
    /// While the floating drawer is open the drawer button steps aside (the drawer is open);
    /// the tabs stay, since the list slides out from under the drawer whole.
    @Environment(\.mailDrawerOverlayShown) private var drawerOverlayShown
    let tabs: [MailListHeaderTab]
    let selectedTabID: String?
    let showsDrawerButton: Bool
    var statusLine: String?
    var statusAction: NodeMailModeStatusAction?
    let toggleDrawer: () -> Void
    /// Nil where the tabs can't be chosen (one tab naming the mailbox).
    let selectTab: ((String) -> Void)?
    /// `+`; hidden while nil.
    let onNewSplit: (() -> Void)?
    /// ⚙'s primary action; ⚙ is hidden while nil.
    let onSplitSettings: (() -> Void)?
    /// ⚙'s menu item, when it has one.
    let onGetMeToZero: (() -> Void)?
    /// The window's own actions, at the header's trailing edge as in Superhuman: the Mac
    /// mailbox window has no toolbar. Each is hidden while nil.
    var onCompose: (() -> Void)?
    var onSearch: (() -> Void)?
    var onAsk: (() -> Void)?
    var onCommand: (() -> Void)?
    /// The sync indicator right after the tabs (a mail list's header); none while nil.
    var syncIndicator: MailSyncIndicatorView?

    init(
        tabs: [MailListHeaderTab], selectedTabID: String?, showsDrawerButton: Bool, statusLine: String? = nil,
        statusAction: NodeMailModeStatusAction? = nil, toggleDrawer: @escaping () -> Void, selectTab: ((String) -> Void)? = nil,
        onNewSplit: (() -> Void)? = nil, onSplitSettings: (() -> Void)? = nil, onGetMeToZero: (() -> Void)? = nil,
        onCompose: (() -> Void)? = nil, onSearch: (() -> Void)? = nil,
        onAsk: (() -> Void)? = nil, onCommand: (() -> Void)? = nil, syncIndicator: MailSyncIndicatorView? = nil
    ) {
        self.syncIndicator = syncIndicator
        self.onCompose = onCompose
        self.onSearch = onSearch
        self.onAsk = onAsk
        self.onCommand = onCommand
        self.tabs = tabs
        self.selectedTabID = selectedTabID
        self.showsDrawerButton = showsDrawerButton
        self.statusLine = statusLine
        self.statusAction = statusAction
        self.toggleDrawer = toggleDrawer
        self.selectTab = selectTab
        self.onNewSplit = onNewSplit
        self.onSplitSettings = onSplitSettings
        self.onGetMeToZero = onGetMeToZero
    }

    private static let tabSpacing: CGFloat = 2
    /// The width the tabs may take, and More's measured width.
    @State private var tabArea: CGFloat = 0
    @State private var moreWidth: CGFloat = 0
    /// + and ⚙ show only while the pointer is over the tabs or them; they keep their room
    /// meanwhile, so the tabs never shift.
    @State private var isTabAreaHovered = false
    /// The sync indicator, + and ⚙ after the tabs, which the tabs leave room for.
    @State private var splitControlsWidth: CGFloat = 0

    /// A split tab's segment title: "Important 162", as the iPhone's pill says it.
    static func segmentTitle(_ tab: MailListHeaderTab) -> String {
        MobileSplitPillItem.segmentTitle(tab.title, count: tab.count)
    }

    /// The tabs as names in one split pill: each tab's width is the pill's with that name alone,
    /// and the gap between two (negative) what sharing one capsule saves, so the plan adds them up
    /// to the pill's own width.
    private var fitPlan: MailListHeaderTabFit.Plan {
        let items = tabs.map { MailListHeaderTabFit.Item(natural: MacSplitPill.width(of: [($0.title, $0.count)])) }
        let shared = -2 * MacSplitPill.inset
        let available = tabArea - splitControlsWidth - (splitControlsWidth > 0 ? Self.tabSpacing : 0)
        return MailListHeaderTabFit.plan(
            items: items, selected: tabs.firstIndex { $0.id == selectedTabID },
            available: tabArea > 0 && moreWidth > 0 ? max(1, available) : 0, spacing: shared,
            // The plan keeps one gap before More; the gap there is the header's own.
            moreWidth: moreWidth + Self.tabSpacing - shared
        )
    }

    @ViewBuilder
    private var tabStrip: some View {
        if let selectTab {
            let plan = fitPlan
            let visible = plan.visible.map { tabs[$0.index] }
            let room = plan.visible.reduce(0) { $0 + $1.width }
            HStack(spacing: Self.tabSpacing) {
                MacSplitPill(
                    segments: plan.visible.map { placed in
                        let tab = tabs[placed.index]
                        return .init(id: tab.id, title: tab.title, count: tab.count, identifier: "mail.listHeader.tab.\(placed.index)")
                    },
                    selected: visible.contains { $0.id == selectedTabID } ? selectedTabID : nil,
                    choose: selectTab
                )
                // Only the selected tab beside More, and even it doesn't fit: it truncates.
                .frame(maxWidth: plan.overflow.isEmpty || visible.count > 1 ? nil : room)
                .fixedSize(horizontal: plan.overflow.isEmpty || visible.count > 1, vertical: true)
                .accessibilityIdentifier("mail.listHeader.tabs")
                if !plan.overflow.isEmpty {
                    moreMenu(plan.overflow.map { tabs[$0] })
                }
            }
        } else if let tab = tabs.first {
            // One tab naming the mailbox: a title, not a control, drawn as a chosen tab.
            tabLabel(tab, isSelected: true)
                .foregroundStyle(Color.primary)
                .overlay(alignment: Alignment(horizontal: .center, vertical: .firstTextBaseline)) {
                    PlainpostTabUnderline()
                }
                .accessibilityIdentifier("mail.listHeader.tab.0")
        }
    }

    /// More, hidden at its full width, measured for `fitPlan`.
    private var measurements: some View {
        moreLabel.fixedSize()
            .onGeometryChange(for: CGFloat.self, of: { $0.size.width }) { moreWidth = $0 }
            .hidden()
            .accessibilityHidden(true)
    }

    /// "More ⌄" as a tab: one text, so a menu style can't move the chevron first.
    private var moreLabel: some View {
        (Text("More ").font(Self.tabFont) + Text(Image(systemName: "chevron.down")).font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold)))
            .lineLimit(1)
            .padding(.horizontal, MailHeaderMetrics.tabHorizontalPadding)
            .frame(height: MailHeaderMetrics.controlSize)
    }

    /// The tabs that don't fit, with their counts; choosing one shows it (and swaps it in).
    private func moreMenu(_ overflow: [MailListHeaderTab]) -> some View {
        MailListHeaderMoreMenu(overflow: overflow, selectTab: selectTab)
            .equatable()
    }

    /// Where the first tab's text starts, from the header's (the list column's) leading edge:
    /// on the senders' x.
    @MainActor static var tabsLeadingPadding: CGFloat {
        MailHeaderMetrics.listTextInset - MailHeaderMetrics.tabHorizontalPadding
    }

    /// The tabs' leading padding with ☰ in front of them: on the senders' x when that clears
    /// ☰, else just past it. The rows' gutter is too narrow to hold ☰.
    @MainActor static func tabsLeadingPadding(drawerButtonLeadingPadding: CGFloat?) -> CGFloat {
        guard let drawerButtonLeadingPadding else { return tabsLeadingPadding }
        return max(tabsLeadingPadding, drawerButtonLeadingPadding + MacSplitPill.height + 6)
    }

    /// The ☰ button's leading inset: in the gutter left of the senders, past the traffic lights
    /// at `firstControlX` beside the rail (where the reader's and search's back arrows sit).
    private var drawerButtonLeadingPadding: CGFloat {
        MailHeaderMetrics.leadingPadding(titleBarInset: titleBarInset, besideRail: true, standard: 14)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            HStack(spacing: 6) {
                // The tabs give way before anything else does: they take what is left beside
                // + and ⚙, moving to More, truncating only as a last resort (`MailListHeaderTabFit`).
                HStack(spacing: Self.tabSpacing) {
                    tabStrip
                        .background(alignment: .leading) { measurements }
                    HStack(spacing: Self.tabSpacing) {
                        // Its slot keeps its room while idle, so the tabs never shift.
                        if let syncIndicator {
                            syncIndicator.padding(.horizontal, 4)
                        }
                        splitControls
                            // Hidden in drawing only: `.opacity(0)` would take + and ⚙ out of the
                            // accessibility tree, and VoiceOver still needs New Split and Split Settings.
                            .visualEffect { [revealed = isTabAreaHovered] content, _ in content.opacity(revealed ? 1 : 0) }
                            .animation(.easeOut(duration: 0.12), value: isTabAreaHovered)
                    }
                    .onGeometryChange(for: CGFloat.self, of: { $0.size.width }) { splitControlsWidth = $0 }
                }
                .onHover { isTabAreaHovered = $0 }
                .frame(maxWidth: .infinity, alignment: .leading)
                .onGeometryChange(for: CGFloat.self, of: { $0.size.width }) { tabArea = $0 }
                .layoutPriority(-1)
                windowActions
            }
            .padding(.leading, Self.tabsLeadingPadding(drawerButtonLeadingPadding: showsDrawerButton && !drawerOverlayShown ? drawerButtonLeadingPadding : nil))
            // ☰ sits before the tabs; they start on the senders' x when that clears it.
            .overlay(alignment: .leading) {
                if showsDrawerButton {
                    Button(action: toggleDrawer) {
                        PlainpostIconGlyph(systemImage: "sidebar.left")
                    }
                    .buttonStyle(.plainpostIcon(.liquidGlass, diameter: MacSplitPill.height))
                    .accessibilityLabel("Show Mailboxes")
                    .accessibilityIdentifier("mail.listHeader.drawer")
                    .plainpostTooltip("Show Mailboxes", keys: "⌥⌘S", edge: .leading)
                    .opacity(drawerOverlayShown ? 0 : 1)
                    .allowsHitTesting(!drawerOverlayShown)
                    .padding(.leading, drawerButtonLeadingPadding)
                }
            }
            if let statusLine {
                NodeMailModeStatusLineView(text: statusLine, action: statusAction)
                    .padding(.leading, MailHeaderMetrics.listTextInset)
            }
        }
        .padding(.trailing, 12)
        .padding(.trailing, overlayInset)
        .padding(.top, MailHeaderMetrics.topPadding(titleBarInset: titleBarInset))
        .padding(.bottom, MailHeaderMetrics.bottomPadding)
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("mail.listHeader")
        // Over the list under it, so a control's tooltip hangs over the first rows.
        .zIndex(1)
    }

    /// + (New Split) and ⚙ (Split Settings), right after the tabs they act on: Liquid Glass
    /// circles as tall as the pill, as macOS 26's toolbar buttons.
    @ViewBuilder
    private var splitControls: some View {
        if onNewSplit != nil || onSplitSettings != nil {
            HStack(spacing: 6) {
                if let onNewSplit {
                    Button(action: onNewSplit) {
                        PlainpostIconGlyph(systemImage: "plus")
                    }
                    .buttonStyle(.plainpostIcon(.liquidGlass, diameter: MacSplitPill.height))
                    .accessibilityLabel("New Split")
                    .accessibilityIdentifier("mail.listHeader.newSplit")
                    .plainpostTooltip("New Split")
                }
                if let onSplitSettings {
                    settingsMenu(primary: onSplitSettings)
                }
            }
            .padding(.leading, 4)
        }
    }

    /// Compose, Search, Ask Mail and Command, in that order, at the trailing edge: Liquid Glass
    /// circles, as + and ⚙.
    @ViewBuilder
    private var windowActions: some View {
        if onCompose != nil || onSearch != nil || onAsk != nil || onCommand != nil {
            HStack(spacing: 6) {
                if let onCompose {
                    headerIcon("square.and.pencil", keys: "C", label: "Compose", id: "mailbox.toolbar.compose", action: onCompose)
                }
                if let onSearch {
                    headerIcon("magnifyingglass", keys: "/", label: "Search", id: "mailbox.toolbar.search", action: onSearch)
                }
                if let onAsk {
                    headerIcon("sparkles", keys: "⌥⌘A", label: "Ask Mail", id: "mailbox.toolbar.ask-mail", action: onAsk)
                        .keyboardShortcut("a", modifiers: [.command, .option])
                }
                if let onCommand {
                    headerIcon("command", keys: "⌘K", label: "Command Center", id: "mailbox.toolbar.command-center",
                               edge: .trailing, action: onCommand)
                }
            }
        }
    }

    private func headerIcon(
        _ systemImage: String, keys: String, label: String, id: String,
        edge: PlainpostTooltipEdge = .center, action: @escaping () -> Void
    ) -> some View {
        Button(action: action) {
            PlainpostIconGlyph(systemImage: systemImage)
        }
        .buttonStyle(.plainpostIcon(.liquidGlass, diameter: MacSplitPill.height))
        .accessibilityLabel(label)
        .accessibilityIdentifier(id)
        .plainpostTooltip(label, keys: keys, edge: edge)
    }

    /// The tabs are the view's title (Superhuman's "Important 162+ · Other"), in the header's
    /// one tab type (`MailHeaderMetrics.tabTitleFont`), the right panel's tabs' too.
    static var tabFont: Font { MailHeaderMetrics.tabTitleFont }

    private func tabLabel(_ tab: MailListHeaderTab, isSelected: Bool) -> some View {
        MailHeaderTabLabel(title: tab.title, count: tab.count, isSelected: isSelected,
                           titleFont: Self.tabFont)
            .accessibilityElement(children: .combine)
            .accessibilityAddTraits(isSelected ? .isSelected : [])
    }

    /// ⚙: a click opens Split Settings; its menu also lists Get Me To Zero when offered.
    private func settingsMenu(primary: @escaping () -> Void) -> some View {
        MailListHeaderSettingsMenu(
            hasGetMeToZero: onGetMeToZero != nil,
            openSettings: primary,
            openGetMeToZero: onGetMeToZero
        )
        .equatable()
    }
}

/// Isolated overflow split menu: equatable on the overflow tabs so unrelated header redraws
/// don't rebuild an open `More` menu.
private struct MailListHeaderMoreMenu: View, Equatable {
    let overflow: [MailListHeaderTab]
    let selectTab: ((String) -> Void)?

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.overflow == rhs.overflow
    }

    var body: some View {
        MailHeaderMenu {
            ForEach(overflow) { tab in
                Button(tab.count.map { "\(tab.title)  \($0)" } ?? tab.title) { selectTab?(tab.id) }
            }
        } label: {
            (Text("More ").font(MailListHeader.tabFont)
             + Text(Image(systemName: "chevron.down"))
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold)))
                .lineLimit(1)
                .padding(.horizontal, MailHeaderMetrics.tabHorizontalPadding)
                .frame(height: MailHeaderMetrics.controlSize)
        }
        .help("More splits")
        .accessibilityLabel("More")
        .accessibilityIdentifier("mail.listHeader.more")
    }
}

/// Isolated liquid-glass settings menu: equatable on whether Get Me To Zero is offered so
/// background refreshes don't rebuild the glass `Menu` while it is open.
private struct MailListHeaderSettingsMenu: View, Equatable {
    let hasGetMeToZero: Bool
    let openSettings: () -> Void
    let openGetMeToZero: (() -> Void)?

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.hasGetMeToZero == rhs.hasGetMeToZero
    }

    var body: some View {
        MailHeaderMenu(primaryAction: openSettings, background: .liquidGlass, diameter: MacSplitPill.height) {
            Button("Split Settings…", action: openSettings)
            if hasGetMeToZero, let openGetMeToZero {
                Button("Get Me To Zero…", action: openGetMeToZero)
            }
        } label: {
            PlainpostIconGlyph(systemImage: "slider.horizontal.3")
        }
        .accessibilityLabel("Split Settings")
        .accessibilityIdentifier("mail.listHeader.settings")
        .plainpostTooltip("Split Settings")
    }
}
#endif
