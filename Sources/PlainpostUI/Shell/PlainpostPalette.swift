import SwiftUI

/// The one palette look every keyboard palette shares (⌘K, Move, Labels, compose's ⌘K, Remind
/// Me): the field first, then flat 36 pt rows with monochrome glyphs, and one selected fill.
/// No header block, no counts, no coloured tiles.
enum PlainpostPaletteMetrics {
    static let cornerRadius: CGFloat = PlainpostTokens.Radius.card
    /// The field (`SearchField(.palette)`) and the rows (`PlainpostRow(.palette)`) draw from
    /// their own looks; these follow them for sizing a list.
    static let fieldHeight: CGFloat = SearchFieldLook.look(.palette).height
    static let rowHeight: CGFloat = PlainpostRowLook.look(.palette).height ?? 36
    static let rowHorizontalPadding: CGFloat = PlainpostRowLook.look(.palette).horizontalPadding
    static let glyphColumnWidth: CGFloat = PlainpostRowLook.look(.palette).iconColumnWidth
    /// Between the panel edge and the rows' selected fill.
    static let listInset: CGFloat = 6
    /// Under the list's last row, before the panel's edge or caption.
    static let listBottomPadding: CGFloat = 8
    static let horizontalInset: CGFloat = PlainpostTokens.Spacing.l
    /// A group title's spacing: 12 pt above it (from the field's hairline or the row before)
    /// and 4 pt below, the same for every group.
    static let sectionHeaderTopSpacing: CGFloat = 12
    static let sectionHeaderBottomSpacing: CGFloat = 4
    /// The 11 pt title's line.
    static let sectionHeaderLineHeight: CGFloat = 13
    /// A group title's leading inset: where a row's title starts, past its glyph column.
    static let sectionHeaderLeadingInset: CGFloat = rowHorizontalPadding + glyphColumnWidth + PlainpostRowLook.look(.palette).spacing
    /// A row's trailing keycap column: single and double keycaps share one right edge, and a
    /// row without one keeps the same width for its title.
    static let accessoryColumnWidth: CGFloat = 44
    /// Where a palette's top edge sits: 18% down the window, so its list grows into the space
    /// under it rather than off-centre.
    static let topFraction: CGFloat = 0.18
    /// A group title's height (`PlainpostPaletteSectionHeader`), fixed so a list can be sized
    /// to whole rows.
    static let sectionHeaderHeight: CGFloat = sectionHeaderTopSpacing + sectionHeaderLineHeight + sectionHeaderBottomSpacing

    /// What a palette list stacks, for sizing it.
    enum ListItem: Equatable {
        case header, row
    }

    /// The height of a list of `items` that shows only whole rows: every item while they fit
    /// in `maxHeight`, else as many as fit (a group title isn't left last on its own), with the
    /// list's top inset and its 8 pt bottom padding. The list then never ends on a cut row.
    static func listHeight(for items: [ListItem], maxHeight: CGFloat) -> CGFloat {
        let chrome = listPadding(startsWithHeader: items.first == .header).top + listBottomPadding
        var height = chrome
        var lastRowEnd = chrome
        for item in items {
            let next = height + (item == .header ? sectionHeaderHeight : rowHeight)
            if next > maxHeight { break }
            height = next
            if item == .row { lastRowEnd = height }
        }
        return lastRowEnd
    }

    /// The list's padding: the inset at the top and sides, 8 pt under the last row.
    static let listPadding = EdgeInsets(
        top: listInset, leading: listInset, bottom: listBottomPadding, trailing: listInset
    )

    /// A list that opens with a group title has no top inset: the title's own 12 pt is the
    /// space under the field, as it is above every later group.
    static func listPadding(startsWithHeader: Bool) -> EdgeInsets {
        var padding = listPadding
        if startsWithHeader { padding.top = 0 }
        return padding
    }
}

/// A palette's panel at the overlay level: the surface, a 1 pt stroke, a 12 pt radius and the
/// overlay's large soft shadow.
struct PlainpostPaletteSurface<Content: View>: View {
    private let width: CGFloat
    private let content: Content

    init(width: CGFloat, @ViewBuilder content: () -> Content) {
        self.width = width
        self.content = content()
    }

    var body: some View {
        content
            #if os(iOS)
            .frame(maxWidth: width)
            #else
            .frame(width: width)
            #endif
            .plainpostSurface(.overlay, radius: PlainpostPaletteMetrics.cornerRadius)
            .foregroundStyle(.primary)
    }
}

/// Places a palette with its top edge `topFraction` down its container, centred across it.
struct PlainpostPalettePlacement: ViewModifier {
    @State private var height: CGFloat = 0

    func body(content: Content) -> some View {
        content
            .padding(.top, (height * PlainpostPaletteMetrics.topFraction).rounded())
            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
            .background {
                Color.clear
                    .onGeometryChange(for: CGFloat.self, of: { $0.size.height }) { height = $0 }
                    .accessibilityHidden(true)
            }
    }
}

extension View {
    /// See `PlainpostPalettePlacement`.
    func plainpostPalettePlacement() -> some View {
        modifier(PlainpostPalettePlacement())
    }
}

/// The lightly dimmed window behind an overlay; a click on it closes the overlay. Any overlay
/// with a scrim uses this one (`Elevation.scrimOpacity`). No blur: the window stays legible
/// as the app, and the overlay's hairline and shadow are what lift it off the page.
struct PlainpostPaletteScrim: View {
    /// The black's opacity for the view's appearance.
    var opacity: (ColorScheme) -> Double = PlainpostTokens.Elevation.scrimOpacity
    let close: () -> Void
    @Environment(\.colorScheme) private var colorScheme

    var body: some View {
        Color.black.opacity(opacity(colorScheme))
            .ignoresSafeArea()
            .contentShape(Rectangle())
            .onTapGesture(perform: close)
            .accessibilityHidden(true)
    }
}

/// A small group title above a run of rows: 11 pt semibold secondary, no dot, no count, 12 pt
/// above and 4 pt below. Its height is fixed (`sectionHeaderHeight`), so a list can be sized to
/// whole rows.
struct PlainpostPaletteSectionHeader: View {
    let title: String

    var body: some View {
        SectionHeader(title)
            // On the rows' text, not their glyphs: the glyph column and its 10 pt gap in.
            .padding(.leading, PlainpostPaletteMetrics.sectionHeaderLeadingInset)
            .padding(.trailing, PlainpostPaletteMetrics.rowHorizontalPadding)
            .frame(height: PlainpostPaletteMetrics.sectionHeaderLineHeight)
            .padding(.bottom, PlainpostPaletteMetrics.sectionHeaderBottomSpacing)
            .frame(maxWidth: .infinity, minHeight: PlainpostPaletteMetrics.sectionHeaderHeight,
                   maxHeight: PlainpostPaletteMetrics.sectionHeaderHeight, alignment: .bottomLeading)
    }
}

/// One key hint in a palette's footer: a small keycap and what it does ("↵ Run").
struct PlainpostPaletteHint: Hashable {
    let key: String
    let title: String

    static let close = PlainpostPaletteHint(key: "esc", title: "Close")
    static let select = PlainpostPaletteHint(key: "↑↓", title: "Select")
}

/// What a palette shows when nothing matches: one quiet line, centred in the list's space.
struct PlainpostPaletteEmpty: View {
    let title: String

    var body: some View {
        Text(title)
            .font(PlainpostTokens.Typography.body)
            .foregroundStyle(.secondary)
            .multilineTextAlignment(.center)
            .padding(PlainpostTokens.Spacing.l)
            .frame(maxWidth: .infinity, maxHeight: .infinity)
    }
}

/// The palette's 28 pt footer under a hairline (`hintStripChrome(.overlay)`): a one-line secondary caption for context a
/// palette keeps (Labels' count, Move's selection) on the left, and on the Mac its key hints
/// ("↩ Run · ↑↓ Select · esc Close") on the right, as the window's hint strip shows them.
struct PlainpostPaletteCaption: View {
    static let height: CGFloat = 28
    let text: String
    var hints: [PlainpostPaletteHint] = []

    var body: some View {
        HStack(spacing: PlainpostTokens.Spacing.m) {
            Text(text)
                .font(PlainpostTokens.Typography.caption)
                .foregroundStyle(.secondary)
                .lineLimit(1)
            Spacer(minLength: 8)
            #if os(macOS)
            ForEach(hints, id: \.self) { hint in
                HStack(spacing: 5) {
                    Keycap(hint.key, on: .overlay)
                    Text(hint.title)
                        .font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(.secondary)
                }
                .fixedSize()
                .accessibilityElement(children: .combine)
            }
            #endif
        }
        .hintStripChrome(.overlay, horizontalPadding: PlainpostPaletteMetrics.horizontalInset)
    }
}

extension MailAccessibilityPreviewOverrides {
    /// No list row reads as hovered while a palette covers the list: the row the pointer was on
    /// when it opened keeps its hover state otherwise, since the scrim never ends it.
    func suppressingRowHover() -> Self {
        Self(
            increasedContrast: increasedContrast,
            reduceTransparency: reduceTransparency,
            reduceMotion: reduceMotion,
            hoveredMailboxRowID: Self.noHoveredRowID,
            hoveredReadStateMessageID: hoveredReadStateMessageID
        )
    }

    /// Matches no row id.
    static let noHoveredRowID = "\u{0}palette-open"
}
