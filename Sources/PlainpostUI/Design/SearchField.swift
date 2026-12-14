import SwiftUI

/// Where a search field sits:
/// - `inline`: the mail search's field in the header: a magnifying glass, a soft rounded fill
///   (`Radius.control`), a 1 pt hairline and a soft accent glow while focused, ✕ to clear.
/// - `palette`: a keyboard palette's field (⌘K, Move, Labels): the glass in the glyph column,
///   the query in the panel title's size, a hairline under it; 48 pt.
/// - `glass`: the iPhone Command's field at the bottom: the query alone in a glass capsule, 54 pt.
public enum SearchFieldStyle: Equatable, Sendable, CaseIterable {
    case inline, palette, glass
}

/// One search field's metrics and colours. Pure, so one test covers both apps.
public struct SearchFieldLook: Equatable {
    public let height: CGFloat
    public let leadingPadding: CGFloat
    public let trailingPadding: CGFloat
    public let spacing: CGFloat
    /// The magnifying glass's size, nil for none.
    public let glyphSize: CGFloat?
    /// The glass's column (a palette's glyph column, so the query starts on its rows' titles).
    public let glyphColumnWidth: CGFloat?
    public let fieldFont: Font
    /// The fill under the field, nil for none (a palette's field sits on its panel).
    public let fill: Color?
    public let radius: CGFloat
    /// A hairline under the field (a palette's).
    public let showsDivider: Bool
    /// The focused field's outline and glow.
    public let focusStroke: Color?
    public let focusGlow: Color?

    public static let focusGlowRadius: CGFloat = 3
    /// The inline field's widest.
    public static let inlineMaxWidth: CGFloat = 560
    /// The clear button's tap box.
    public static let clearButtonSide: CGFloat = 22

    public static func look(_ style: SearchFieldStyle, isFocused: Bool = false) -> SearchFieldLook {
        switch style {
        case .inline:
            return .init(
                height: inlineHeight, leadingPadding: 10, trailingPadding: PlainpostTokens.Spacing.xs,
                spacing: PlainpostTokens.Spacing.s, glyphSize: PlainpostTokens.Metrics.Glyph.s, glyphColumnWidth: nil,
                fieldFont: PlainpostTokens.Typography.sheetTitle.weight(.medium),
                fill: PlainpostTokens.Palette.primaryText.opacity(0.06), radius: PlainpostTokens.Radius.control,
                showsDivider: false,
                focusStroke: isFocused ? focusHairline : nil,
                focusGlow: isFocused ? PlainpostTokens.Palette.accent.opacity(0.4) : nil)
        case .palette:
            return .init(
                height: 48, leadingPadding: PlainpostTokens.Spacing.l, trailingPadding: PlainpostTokens.Spacing.l,
                spacing: 10, glyphSize: PlainpostTokens.Metrics.Glyph.m, glyphColumnWidth: 20,
                fieldFont: PlainpostTokens.Typography.panelTitle.weight(.regular),
                fill: nil, radius: 0, showsDivider: true, focusStroke: nil, focusGlow: nil)
        case .glass:
            return .init(
                height: 54, leadingPadding: 22, trailingPadding: 22, spacing: PlainpostTokens.Spacing.s,
                glyphSize: nil, glyphColumnWidth: nil, fieldFont: .title3,
                fill: nil, radius: 27, showsDivider: false, focusStroke: nil, focusGlow: nil)
        }
    }

    /// The inline field's height: a regular control in the Mac's title bar band, a touch more
    /// on the iPhone.
    public static let inlineHeight: CGFloat = {
        #if os(macOS)
        26
        #else
        32
        #endif
    }()

    /// The focused inline field's 1 pt outline.
    static let focusHairline = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.12, darkAlpha: 0.12)

    /// The page's own surface, under the inline field's translucent fill, so the glow has a
    /// shape to cast from.
    static var inlineBase: Color {
        #if os(macOS)
        PlainpostTokens.Palette.canvas
        #else
        PlainpostTokens.Palette.windowBackground
        #endif
    }
}

/// The one search field chrome for both apps: the glass, the field, ✕ while there's a query,
/// and trailing controls of the caller's, in a style's chrome (`SearchFieldLook`). The field is
/// the caller's (the Mac mail search's AppKit field) or, with the prompt initialiser, a plain
/// `TextField` that takes ↑↓ and Esc for a palette's list.
struct SearchField<Field: View, Trailing: View>: View {
    var style: SearchFieldStyle
    var isFocused: Bool
    /// Shows ✕ and runs it; nil for no clear button.
    var clear: (() -> Void)?
    private let field: Field
    private let trailing: Trailing
    @Environment(\.colorScheme) private var colorScheme

    init(
        style: SearchFieldStyle, isFocused: Bool = false, clear: (() -> Void)? = nil,
        @ViewBuilder field: () -> Field, @ViewBuilder trailing: () -> Trailing
    ) {
        self.style = style
        self.isFocused = isFocused
        self.clear = clear
        self.field = field()
        self.trailing = trailing()
    }

    var body: some View {
        let look = SearchFieldLook.look(style, isFocused: isFocused)
        let shape = RoundedRectangle(cornerRadius: look.radius, style: .continuous)
        HStack(spacing: look.spacing) {
            if let glyphSize = look.glyphSize {
                Image(systemName: "magnifyingglass")
                    .font(PlainpostTokens.Typography.glyph(glyphSize))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .frame(width: look.glyphColumnWidth)
                    .accessibilityHidden(true)
            }
            field
                .font(look.fieldFont)
            if let clear {
                Button(action: clear) {
                    Image(systemName: "xmark.circle.fill")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s))
                        .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                        .frame(width: SearchFieldLook.clearButtonSide, height: SearchFieldLook.clearButtonSide)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .help("Clear search")
                .accessibilityLabel("Clear search")
            }
            trailing
        }
        .padding(.leading, look.leadingPadding)
        .padding(.trailing, look.trailingPadding)
        // The glass field grows with Dynamic Type; the inline and palette fields keep their
        // height (a header's row, a palette sized to whole rows).
        .frame(height: style == .glass ? nil : look.height)
        .frame(minHeight: style == .glass ? look.height : nil)
        .background {
            if let fill = look.fill { shape.fill(fill) }
        }
        .overlay {
            if let stroke = look.focusStroke { shape.strokeBorder(stroke, lineWidth: 1) }
        }
        .background {
            if style == .inline {
                shape.fill(SearchFieldLook.inlineBase)
                    .shadow(color: look.focusGlow ?? .clear, radius: SearchFieldLook.focusGlowRadius)
            }
        }
        .modifier(SearchFieldGlass(isOn: style == .glass))
        .overlay(alignment: .bottom) {
            if look.showsDivider {
                Rectangle()
                    .fill(PlainpostTokens.Elevation.overlayDivider(colorScheme))
                    .frame(height: 1)
            }
        }
    }
}

/// The glass style's capsule.
private struct SearchFieldGlass: ViewModifier {
    let isOn: Bool

    func body(content: Content) -> some View {
        #if os(iOS)
        if isOn {
            content.glassEffect(.regular.interactive(), in: Capsule())
        } else {
            content
        }
        #else
        content
        #endif
    }
}

extension SearchField where Trailing == EmptyView {
    init(style: SearchFieldStyle, isFocused: Bool = false, clear: (() -> Void)? = nil, @ViewBuilder field: () -> Field) {
        self.init(style: style, isFocused: isFocused, clear: clear, field: field) { EmptyView() }
    }
}

/// A search field's own `TextField`: plain, focused by the caller, with ↑ (-1) and ↓ (+1)
/// and Esc handed to a palette that doesn't take the window's move command.
struct SearchTextField: View {
    let prompt: String
    @Binding var text: String
    let isFocused: FocusState<Bool>.Binding
    var isDisabled = false
    var accessibilityIdentifier: String?
    var onSubmit: () -> Void = {}
    var onMove: ((Int) -> Void)?
    var onEscape: (() -> Void)?

    var body: some View {
        TextField(prompt, text: $text)
            .textFieldStyle(.plain)
            .focused(isFocused)
            .disabled(isDisabled)
            .onSubmit(onSubmit)
            .onKeyPress(.upArrow) {
                guard let onMove else { return .ignored }
                onMove(-1)
                return .handled
            }
            .onKeyPress(.downArrow) {
                guard let onMove else { return .ignored }
                onMove(1)
                return .handled
            }
            .onKeyPress(.escape) {
                guard let onEscape else { return .ignored }
                onEscape()
                return .handled
            }
            .accessibilityIdentifier(accessibilityIdentifier ?? "palette.search")
    }
}

extension SearchField where Field == SearchTextField, Trailing == EmptyView {
    /// A palette's field: the prompt, the query, ↑↓ and Esc (`SearchTextField`).
    init(
        _ prompt: String, text: Binding<String>, style: SearchFieldStyle = .palette, isFocused: FocusState<Bool>.Binding,
        isDisabled: Bool = false, accessibilityIdentifier: String? = nil, onSubmit: @escaping () -> Void = {},
        onMove: ((Int) -> Void)? = nil, onEscape: (() -> Void)? = nil
    ) {
        self.init(style: style) {
            SearchTextField(
                prompt: prompt, text: text, isFocused: isFocused, isDisabled: isDisabled,
                accessibilityIdentifier: accessibilityIdentifier, onSubmit: onSubmit, onMove: onMove, onEscape: onEscape)
        }
    }
}
