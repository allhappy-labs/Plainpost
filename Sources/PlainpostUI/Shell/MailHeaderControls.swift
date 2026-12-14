#if os(macOS)
import SwiftUI

/// The Mac window's header controls, one look for all of them: the list header's tabs and
/// buttons and the right panel's. A control is a quiet grey glyph or title on the window;
/// the pointer brings up a soft tile under it. The list's chosen split tab is primary over a
/// 2 pt accent underline (`PlainpostTabButtonStyle`); a chosen toggle button keeps the tile, the same quiet
/// tile the rail marks its selection with. Nothing else in a header is accent-tinted.
enum MailHeaderMetrics {
    /// Every header control's height, and an icon button's width.
    static let controlSize: CGFloat = 28
    static let cornerRadius: CGFloat = PlainpostTokens.Radius.control
    static let iconFont = PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.iconGlyph)
    /// A tab's title: the list's own 13 pt, medium, so the tabs never outweigh the rows.
    static let tabFont = PlainpostTokens.Typography.body.weight(.medium)
    static let tabCountFont = PlainpostTokens.Typography.caption
    /// The one header tab type, the list's split tabs and the right panel's Contact and Ask
    /// Mail alike (r9 panel: 16 pt underlined splits beside 13 pt bold panel tabs on one title
    /// bar line read as two systems): 14 pt regular, the chosen tab in primary over the accent
    /// underline, the others in secondary; counts 11 pt tertiary. Choosing a tab changes only its
    /// colour, never its weight, so the titles never shift.
    static let tabTitleSize = PlainpostTokens.Typography.headerTabSize
    static let tabTitleFont = PlainpostTokens.Typography.headerTab
    static let tabHorizontalPadding: CGFloat = PlainpostTabMetrics.horizontalPadding
    /// An unchosen tab's count: 45% of primary, a step under its secondary title.
    static let tabInactiveCount = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.45, darkAlpha: 0.45
    )
    /// Between a header's icon buttons.
    static let iconSpacing: CGFloat = 2
    /// Above and below a header's row of controls; the list header and the right panel's
    /// share them, so their controls line up across the window.
    static let topPadding: CGFloat = 12
    static let bottomPadding: CGFloat = 8
    /// The mailbox window's title bar band: the traffic lights' row (`MailWindowTrafficLights`
    /// centres them in it) and every header's controls row. Taller than the system's ~32 pt
    /// band so the top of the window breathes, as Superhuman's does.
    static let titleBarHeight: CGFloat = 44
    /// Where the traffic lights start, from the window's leading edge.
    static let trafficLightsLeadingInset: CGFloat = 12
    /// The one leading inset after the traffic lights (which end near 74 pt): where the first
    /// control of every header in the title bar band starts, in window points, on every screen
    /// (list, reader, calendar, search). An icon button's 28 pt tile starts here.
    static let firstControlX: CGFloat = 80
    /// Where a header that opens with text rather than an icon button (Calendar's month, a
    /// search field's text) starts it: where the first icon button's glyph starts in its tile,
    /// so the two line up from screen to screen.
    static let firstTextX: CGFloat = firstControlX + (controlSize - 14) / 2
    /// The same as `firstControlX`, under its older name.
    static let trafficLightClearance: CGFloat = firstControlX

    /// The leading padding that puts a header's first control at `firstControlX` (or its text
    /// at `firstTextX`, passing that), for a header whose own leading edge is `minX` in the
    /// window; at least `minimum` (a header far from the traffic lights).
    static func leadingInset(headerMinX minX: CGFloat, target: CGFloat = firstControlX, minimum: CGFloat = 14) -> CGFloat {
        max(minimum, target - minX)
    }

    /// The top padding that centres a header's controls on the traffic lights in a title bar
    /// band `titleBarInset` tall; the usual padding outside the band (inset 0).
    static func topPadding(titleBarInset: CGFloat) -> CGFloat {
        titleBarInset > 0 ? max(0, ((titleBarInset - controlSize) / 2).rounded(.down)) : topPadding
    }

    /// The leading padding that keeps a header next to the rail clear of the traffic lights
    /// while it sits in the title bar band.
    static func leadingPadding(titleBarInset: CGFloat, besideRail: Bool, standard: CGFloat) -> CGFloat {
        guard titleBarInset > 0, besideRail else { return standard }
        return leadingInset(headerMinX: besideRailMinX, minimum: standard)
    }

    /// Where the list's text column starts, from the list column's leading edge: the table's
    /// margin, the row's padding and its read-dot gutter. The senders, the date headers
    /// ("Today"), search's "Refine" and count, and the list header's first tab text all start here.
    @MainActor static var listTextInset: CGFloat {
        MacMailRowNativePainter.rowInset + MailListDateHeaderMetrics.leadingInset
    }

    /// A header beside the rail starts after it and its 1 pt rule.
    static let besideRailMinX: CGFloat = PlainpostTokens.Shell.railWidth + 1
}

extension EnvironmentValues {
    /// How tall the window's title bar band is over a view laid into it (`mailTitleBarBand()`),
    /// 0 for a view under it.
    @Entry var mailTitleBarInset: CGFloat = 0
}

/// Lays a column's top (the mail list's header) into the window's title bar band, on the
/// traffic lights' row, as a unified compact title bar: the column's surface runs up to the
/// window's top edge and its header centres on the traffic lights. A column that doesn't reach
/// the band (a banner above it) stays as it is.
struct MailTitleBarBand: ViewModifier {
    @State private var inset: CGFloat = 0

    func body(content: Content) -> some View {
        ZStack(alignment: .top) {
            // Under the band, so it measures the band's height.
            Color.clear
                // The window's band is `titleBarHeight` wherever there is one (not in full screen),
                // whatever the system's own title bar measures.
                .onGeometryChange(for: CGFloat.self, of: { $0.safeAreaInsets.top }) {
                    inset = $0 > 0 ? MailHeaderMetrics.titleBarHeight : 0
                }
                .accessibilityHidden(true)
            content
                .environment(\.mailTitleBarInset, inset)
                .ignoresSafeArea(.container, edges: inset > 0 ? .top : [])
        }
    }
}

/// A column's top under the window's title bar band (`MailHeaderMetrics.titleBarHeight`)
/// rather than under the system's shorter title bar: the drawer's rows, floating or pinned.
/// With `showsWordmark`, the band above them carries the app's wordmark after the traffic lights.
private struct MailUnderTitleBarBand<Content: View>: View {
    let content: Content
    var showsWordmark = false
    @Environment(\.mailTitleBarInset) private var titleBarInset

    var body: some View {
        content
            .padding(.top, titleBarInset)
            .overlay(alignment: .topLeading) {
                if showsWordmark { MailTitleBarWordmark() }
            }
    }
}

/// "Plainpost" in the title bar band over the folder drawer, pinned or floating: the window's
/// logo, on the traffic lights' row, its text starting where every header's first text does
/// (`MailHeaderMetrics.firstTextX`) whatever column it sits in. Laid in the band's top-leading
/// corner of a view whose top is the window's; nothing outside the band (full screen).
struct MailTitleBarWordmark: View {
    @Environment(\.mailTitleBarInset) private var titleBarInset
    @State private var minX: CGFloat = 0

    static let font = PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m, weight: .semibold, design: .rounded)

    var body: some View {
        if titleBarInset > 0 {
            Text(OnboardingCopy.wordmark)
                .font(Self.font)
                .tracking(-0.2)
                .foregroundStyle(.primary)
                .lineLimit(1)
                .fixedSize()
                .padding(.leading, MailHeaderMetrics.leadingInset(
                    headerMinX: minX, target: MailHeaderMetrics.firstTextX, minimum: 14
                ))
                .frame(height: titleBarInset)
                .onGeometryChange(for: CGFloat.self, of: { $0.frame(in: .global).minX }) { minX = $0 }
                // The band stays the window's drag area.
                .allowsHitTesting(false)
                .accessibilityAddTraits(.isHeader)
                .accessibilityIdentifier("shell.wordmark")
        }
    }
}

extension View {
    /// See `MailTitleBarBand`.
    func mailTitleBarBand() -> some View {
        modifier(MailTitleBarBand())
    }

    /// See `MailUnderTitleBarBand`.
    func mailUnderTitleBarBand(showsWordmark: Bool = false) -> some View {
        MailUnderTitleBarBand(content: self, showsWordmark: showsWordmark).mailTitleBarBand()
    }
}

/// A header control that opens a menu, as `.plainpostIcon(.tile)` draws a button: a menu's
/// label takes no button style, so its face follows the pointer here (`plainpostIconControl`). A click runs
/// `primaryAction` when there is one; the menu then opens on a long press.
struct MailHeaderMenu<Label: View, Content: View>: View {
    var primaryAction: (() -> Void)?
    /// The face behind the label: the header's tile, or Liquid Glass beside the split pill.
    var background: PlainpostIconBackground = .tile
    var diameter: CGFloat = 44
    @ViewBuilder let content: () -> Content
    @ViewBuilder let label: () -> Label

    var body: some View {
        Group {
            if let primaryAction {
                Menu(content: content, label: label, primaryAction: primaryAction)
            } else {
                Menu(content: content, label: label)
            }
        }
        .menuStyle(.button)
        .buttonStyle(.plain)
        .menuIndicator(.hidden)
        .fixedSize()
        .plainpostIconControl(background, diameter: diameter)
    }
}

/// A tab's title and count, on one baseline; the chosen tab is primary, every count tertiary.
struct MailHeaderTabLabel: View {
    let title: String
    var count: Int?
    let isSelected: Bool
    /// A small glyph after the title (the Ask tab's privacy lock).
    var trailingSymbol: String?
    /// The title's font; the mail list's tabs set theirs larger, as the view's title.
    var titleFont: Font = MailHeaderMetrics.tabFont

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: 5) {
            Text(title)
                .font(titleFont)
                .truncationMode(.tail)
            if let count {
                Text("\(count)")
                    .font(MailHeaderMetrics.tabCountFont)
                    .monospacedDigit()
                    .foregroundStyle(MailHeaderMetrics.tabInactiveCount)
                    .fixedSize()
            }
            if let trailingSymbol {
                Image(systemName: trailingSymbol)
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText.opacity(0.75))
            }
        }
        .lineLimit(1)
        .padding(.horizontal, MailHeaderMetrics.tabHorizontalPadding)
        .frame(height: MailHeaderMetrics.controlSize)
        .contentShape(Rectangle())
    }
}

/// A thin upright rule between groups of header buttons.
struct MailHeaderSeparator: View {
    var body: some View {
        Rectangle()
            .fill(PlainpostTokens.Palette.railStroke)
            .frame(width: 1, height: 16)
            .padding(.horizontal, 6)
    }
}
#endif
