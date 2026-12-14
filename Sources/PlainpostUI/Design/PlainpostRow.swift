import SwiftUI

/// Where a row sits, which sets its density, type and fills:
/// - `sidebar`: the Mac drawer's 26 pt navigation rows: a grey 15 pt glyph (the accent while
///   selected), 13 pt title, a quiet count; the hover tile, the keyboard cursor and the accent
///   selection (`hoverTile(selection: .accent)`).
/// - `palette`: a keyboard palette's flat 36 pt row (⌘K, Move, Labels, compose's ⌘K): the
///   glyph column, the title, a same-line subtitle and a trailing accessory column; only the
///   highlighted row has a fill, the overlay's neutral selection.
/// - `list`: a row in an iPhone `List` (the drawer, a sheet's choices): the list sizes it
///   (44 pt and up) and draws its own press; an accent glyph, the body title, a grey count.
/// - `command`: the iPhone Command's large touch row: the glyph in a 40 pt soft circle and a
///   title3 title, at least 60 pt tall.
public enum PlainpostRowStyle: Equatable, Sendable, CaseIterable {
    case sidebar, palette, list, command
}

/// How loud a row is: `quiet` (Agent's tooling at the drawer's foot) has a grey title until
/// it is selected; `alert` (Not Sent, an account that can't sync) puts its glyph and count in
/// the error red and keeps its title primary, so it flags without outshouting the selection.
public enum PlainpostRowTone: Equatable, Sendable {
    case standard, quiet, alert
}

/// What leads a row: an SF Symbol in the glyph column, or a hue dot (an Auto Label's).
public enum PlainpostRowIcon: Equatable {
    case symbol(String)
    case dot(Color)
}

/// One row's metrics, type and colours. Pure, so one test covers both apps.
public struct PlainpostRowLook: Equatable {
    /// The row's height: a floor, or exact for a palette (its list is sized to whole rows);
    /// nil where the list sizes its rows (`list`).
    public let height: CGFloat?
    public let fixedHeight: Bool
    public let horizontalPadding: CGFloat
    public let spacing: CGFloat
    /// The glyph column's width (the circle's diameter for `command`).
    public let iconColumnWidth: CGFloat
    public let iconSize: CGFloat
    /// The soft circle behind the glyph (`command`).
    public let iconBackdrop: Bool
    public let titleFont: Font
    public let subtitleFont: Font
    public let countFont: Font
    /// A trailing accessory column every row keeps (a palette's keycap), so titles share one width.
    public let accessoryMinWidth: CGFloat?
    /// The fill's corners.
    public let radius: CGFloat
    /// Whether the row answers the pointer with the hover tile.
    public let hovers: Bool

    public static func look(_ style: PlainpostRowStyle) -> PlainpostRowLook {
        let type = PlainpostTokens.Typography.self
        let glyph = PlainpostTokens.Metrics.Glyph.self
        switch style {
        case .sidebar:
            return .init(
                height: 26, fixedHeight: false, horizontalPadding: PlainpostTokens.Spacing.s, spacing: PlainpostTokens.Spacing.s,
                iconColumnWidth: 20, iconSize: glyph.m, iconBackdrop: false,
                titleFont: type.body, subtitleFont: type.footnote, countFont: type.footnote.monospacedDigit(),
                accessoryMinWidth: nil, radius: PlainpostTokens.Radius.control, hovers: true)
        case .palette:
            return .init(
                height: 36, fixedHeight: true, horizontalPadding: 10, spacing: 10,
                iconColumnWidth: 20, iconSize: glyph.m, iconBackdrop: false,
                titleFont: type.body, subtitleFont: type.footnote, countFont: type.footnote.monospacedDigit(),
                accessoryMinWidth: 44, radius: PlainpostTokens.Radius.control, hovers: false)
        case .list:
            return .init(
                height: nil, fixedHeight: false, horizontalPadding: 0, spacing: PlainpostTokens.Spacing.m,
                iconColumnWidth: 24, iconSize: glyph.l, iconBackdrop: false,
                titleFont: type.body, subtitleFont: type.footnote, countFont: type.body.monospacedDigit(),
                accessoryMinWidth: nil, radius: PlainpostTokens.Radius.control, hovers: false)
        case .command:
            return .init(
                height: 60, fixedHeight: false, horizontalPadding: 0, spacing: PlainpostTokens.Spacing.l,
                iconColumnWidth: 40, iconSize: glyph.l, iconBackdrop: true,
                titleFont: .title3, subtitleFont: type.footnote, countFont: type.body.monospacedDigit(),
                accessoryMinWidth: nil, radius: PlainpostTokens.Radius.control, hovers: false)
        }
    }

    /// The glyph's colour: the error red on an alert; the accent on a selected sidebar row and
    /// on every iPhone list row (the system's tinted list icons); else grey, primary on a
    /// palette's highlighted row and on a command.
    public static func iconColor(_ style: PlainpostRowStyle, tone: PlainpostRowTone = .standard, isSelected: Bool = false) -> Color {
        let palette = PlainpostTokens.Palette.self
        if tone == .alert { return palette.statusError }
        switch style {
        case .sidebar: return isSelected ? palette.accent : palette.secondaryText
        case .palette: return isSelected ? palette.primaryText : palette.secondaryText
        case .list: return palette.accent
        case .command: return palette.primaryText
        }
    }

    /// The title's colour: primary, grey for a quiet row that isn't selected.
    public static func titleColor(tone: PlainpostRowTone = .standard, isSelected: Bool = false) -> Color {
        tone == .quiet && !isSelected ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.primaryText
    }

    /// A count's colour: grey, the error red on an alert.
    public static func countColor(tone: PlainpostRowTone = .standard) -> Color {
        tone == .alert ? PlainpostTokens.Palette.statusError : PlainpostTokens.Palette.secondaryText
    }

    /// The row's fill for its state, or nil. A sidebar row is a hover tile with the accent
    /// selection; a palette row fills only while highlighted, in the overlay's neutral
    /// selection; an iPhone row leaves its fill to the list.
    public static func fill(_ style: PlainpostRowStyle, state: HoverTileState, colorScheme: ColorScheme) -> Color? {
        switch style {
        case .sidebar: HoverTileLook.fill(state, selection: .accent)
        case .palette: state == .selected ? PlainpostTokens.Elevation.overlaySelection(colorScheme) : nil
        case .list, .command: nil
        }
    }
}

/// The one generic row: a leading glyph (or a hue dot, or a view of the caller's: an avatar),
/// the title, an optional subtitle, then a trailing accessory (a count, a checkmark, a keycap,
/// a spinner). Drawer and sidebar rows, palette results, a sheet's choices and the iPhone
/// Command all draw it; `style` sets the density and fills (`PlainpostRowLook`).
struct PlainpostRow<Leading: View, Accessory: View>: View {
    let title: String
    var subtitle: String?
    var style: PlainpostRowStyle
    var tone: PlainpostRowTone
    var isSelected: Bool
    /// Under the keyboard's cursor (↑↓ before ↩) without being selected: a sidebar's.
    var keyboardCursor: Bool
    private let leading: Leading
    private let accessory: Accessory
    @Environment(\.colorScheme) private var colorScheme
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    init(
        title: String, subtitle: String? = nil, style: PlainpostRowStyle, tone: PlainpostRowTone = .standard,
        isSelected: Bool = false, keyboardCursor: Bool = false,
        @ViewBuilder leading: () -> Leading, @ViewBuilder accessory: () -> Accessory
    ) {
        self.title = title
        self.subtitle = subtitle
        self.style = style
        self.tone = tone
        self.isSelected = isSelected
        self.keyboardCursor = keyboardCursor
        self.leading = leading()
        self.accessory = accessory()
    }

    private var look: PlainpostRowLook { .look(style) }

    /// An iPhone list row grows with its title, so an address or a long name wraps whole there
    /// (the drawer's accounts, the Accounts sheet) rather than losing its middle; the Command's
    /// large rows wrap at the accessibility sizes.
    private var wrapsTitle: Bool {
        style == .list || (style == .command && dynamicTypeSize.isAccessibilitySize)
    }

    var body: some View {
        let look = look
        HStack(spacing: look.spacing) {
            leading
            // An address breaks at its parts when it wraps, never hyphenated mid-word.
            (title.contains("@") ? Text(identifier: title) : Text(title))
                .font(look.titleFont)
                .foregroundStyle(PlainpostRowLook.titleColor(tone: tone, isSelected: isSelected))
                // One line where the row's height is set; a list row wraps in full, as the list
                // grows its row, rather than cutting the name short.
                .lineLimit(wrapsTitle ? nil : 1)
                // An address or a long name is cut in its middle, never hyphenated.
                .truncationMode(style == .palette ? .tail : .middle)
                .layoutPriority(1)
            if let subtitle, !subtitle.isEmpty {
                Text(subtitle)
                    .font(look.subtitleFont)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .lineLimit(1)
            }
            Spacer(minLength: style == .sidebar ? PlainpostTokens.Spacing.xs : PlainpostTokens.Spacing.s)
            accessory
                .frame(minWidth: look.accessoryMinWidth, alignment: .trailing)
        }
        .padding(.horizontal, look.horizontalPadding)
        .frame(minHeight: look.fixedHeight ? nil : look.height)
        .frame(height: look.fixedHeight ? look.height : nil)
        .contentShape(Rectangle())
        .modifier(PlainpostRowFill(style: style, isSelected: isSelected, keyboardCursor: keyboardCursor, colorScheme: colorScheme))
    }
}

/// A row's fill: the hover tile on a sidebar row, the palette's highlight, nothing in a list.
private struct PlainpostRowFill: ViewModifier {
    let style: PlainpostRowStyle
    let isSelected: Bool
    let keyboardCursor: Bool
    let colorScheme: ColorScheme

    func body(content: Content) -> some View {
        let look = PlainpostRowLook.look(style)
        if look.hovers {
            content.hoverTile(selected: isSelected, keyboardCursor: keyboardCursor, radius: look.radius, selection: .accent)
        } else if let fill = PlainpostRowLook.fill(style, state: isSelected ? .selected : .rest, colorScheme: colorScheme) {
            content.background(fill, in: RoundedRectangle(cornerRadius: look.radius, style: .continuous))
        } else {
            content
        }
    }
}

/// A row's leading glyph or dot, in its glyph column.
struct PlainpostRowIconView: View {
    let icon: PlainpostRowIcon?
    let style: PlainpostRowStyle
    var tone: PlainpostRowTone = .standard
    var isSelected = false

    var body: some View {
        let look = PlainpostRowLook.look(style)
        switch icon {
        case .symbol(let name):
            Image(systemName: name)
                .symbolRenderingMode(.monochrome)
                .font(PlainpostTokens.Typography.glyph(look.iconSize))
                .foregroundStyle(PlainpostRowLook.iconColor(style, tone: tone, isSelected: isSelected))
                .frame(width: look.iconColumnWidth, height: look.iconBackdrop ? look.iconColumnWidth : nil)
                .background {
                    if look.iconBackdrop { Circle().fill(PlainpostTokens.Palette.softFill) }
                }
                // Decorative: the title names the row. A checkmark (Done's) would otherwise read
                // as the row being selected.
                .accessibilityHidden(true)
        case .dot(let color):
            Circle()
                .fill(color)
                .frame(width: PlainpostChip.dotSize, height: PlainpostChip.dotSize)
                .frame(width: look.iconColumnWidth)
                .accessibilityHidden(true)
        case nil:
            EmptyView()
        }
    }
}

extension PlainpostRow where Leading == PlainpostRowIconView {
    init(
        icon: PlainpostRowIcon?, title: String, subtitle: String? = nil, style: PlainpostRowStyle,
        tone: PlainpostRowTone = .standard, isSelected: Bool = false, keyboardCursor: Bool = false,
        @ViewBuilder accessory: () -> Accessory
    ) {
        self.init(
            title: title, subtitle: subtitle, style: style, tone: tone, isSelected: isSelected,
            keyboardCursor: keyboardCursor,
            leading: { PlainpostRowIconView(icon: icon, style: style, tone: tone, isSelected: isSelected) },
            accessory: accessory)
    }

    /// A row led by an optional SF Symbol (a palette's command, a folder).
    init(
        systemImage: String?, title: String, subtitle: String? = nil, style: PlainpostRowStyle,
        tone: PlainpostRowTone = .standard, isSelected: Bool = false, keyboardCursor: Bool = false,
        @ViewBuilder accessory: () -> Accessory
    ) {
        self.init(
            icon: systemImage.map(PlainpostRowIcon.symbol), title: title, subtitle: subtitle, style: style, tone: tone,
            isSelected: isSelected, keyboardCursor: keyboardCursor, accessory: accessory)
    }
}

extension PlainpostRow where Leading == PlainpostRowIconView, Accessory == EmptyView {
    init(
        icon: PlainpostRowIcon?, title: String, subtitle: String? = nil, style: PlainpostRowStyle,
        tone: PlainpostRowTone = .standard, isSelected: Bool = false, keyboardCursor: Bool = false
    ) {
        self.init(
            icon: icon, title: title, subtitle: subtitle, style: style, tone: tone, isSelected: isSelected,
            keyboardCursor: keyboardCursor) { EmptyView() }
    }

    init(
        systemImage: String?, title: String, subtitle: String? = nil, style: PlainpostRowStyle,
        tone: PlainpostRowTone = .standard, isSelected: Bool = false, keyboardCursor: Bool = false
    ) {
        self.init(
            systemImage: systemImage, title: title, subtitle: subtitle, style: style, tone: tone, isSelected: isSelected,
            keyboardCursor: keyboardCursor) { EmptyView() }
    }
}

/// A row's trailing count, in the row's count type: grey, red on an alert. Nothing for nil or
/// zero: a zero never shows.
struct PlainpostRowCount: View {
    let count: Int?
    var style: PlainpostRowStyle
    var tone: PlainpostRowTone = .standard

    var body: some View {
        if let count, count > 0 {
            Text(count, format: .number)
                .font(PlainpostRowLook.look(style).countFont)
                .foregroundStyle(PlainpostRowLook.countColor(tone: tone))
        }
    }
}

/// A chosen row's trailing checkmark, in the accent (a scope, a label that's on).
struct PlainpostRowCheckmark: View {
    let isOn: Bool

    var body: some View {
        if isOn {
            Image(systemName: "checkmark")
                .foregroundStyle(PlainpostTokens.Palette.accent)
                .accessibilityHidden(true)
        }
    }
}
