import SwiftUI

extension PlainpostTokens {
    /// The fills behind a control or row by its state, one set for both apps: under the pointer,
    /// while pressed, under the keyboard's cursor, and chosen. Selected is neutral by default (a
    /// chosen header toggle, a palette's row); the list's selected row and the drawer's wear the
    /// accent-tinted `selectedAccent` under their accent bar.
    public enum RowSelection {
        /// Under the pointer: black 6% light, white 8% dark.
        public static let hover = Palette.iconHoverFill
        /// While pressed, and a chosen toggle's kept tile: black 7% light, white 10% dark.
        public static let pressed = Palette.railSelection
        /// The keyboard's cursor (↑↓ before ↩): a step under the hover.
        public static let keyboardCursor = Palette.keyCursorFill
        /// Chosen, neutral (a header toggle that's on, the rail's item).
        public static let selected = Palette.railSelection
        /// Chosen, in the accent (the list's and the drawer's selected row, under the bar).
        public static let selectedAccent = Palette.selectionFill
        /// The reader's N/P focus: quieter than any of the above.
        public static let focus = Palette.stackFocusFill
    }
}

/// What a hover tile shows: one state, the strongest that applies.
public enum HoverTileState: Equatable, Sendable {
    case rest, focused, hovered, pressed, keyboardCursor, selected

    /// Selected wins, then pressed, then hovered, then the keyboard's cursor, then the reader's
    /// N/P focus.
    public static func resolve(
        selected: Bool = false, pressed: Bool = false, hovered: Bool = false, keyboardCursor: Bool = false,
        focused: Bool = false
    ) -> HoverTileState {
        if selected { return .selected }
        if pressed { return .pressed }
        if hovered { return .hovered }
        if keyboardCursor { return .keyboardCursor }
        if focused { return .focused }
        return .rest
    }
}

/// How a selected tile is filled: neutral (the default) or the accent's tint.
public enum HoverTileSelection: Equatable, Sendable {
    case neutral, accent
}

/// The tile's fill for a state, or nil for none.
public enum HoverTileLook {
    public static func fill(_ state: HoverTileState, selection: HoverTileSelection = .neutral) -> Color? {
        switch state {
        case .rest: nil
        case .focused: PlainpostTokens.RowSelection.focus
        case .hovered: PlainpostTokens.RowSelection.hover
        case .pressed: PlainpostTokens.RowSelection.pressed
        case .keyboardCursor: PlainpostTokens.RowSelection.keyboardCursor
        case .selected: selection == .accent ? PlainpostTokens.RowSelection.selectedAccent : PlainpostTokens.RowSelection.selected
        }
    }
}

/// The one hover fill: a rounded tile under the view that follows the pointer, kept while the
/// view is selected or under the keyboard's cursor. `outset` draws the tile past the view's
/// frame without moving its layout (the meta line's controls keep their text in line).
private struct HoverTileModifier<S: Shape>: ViewModifier {
    let shape: S
    var selected = false
    var keyboardCursor = false
    var focused = false
    var selection: HoverTileSelection = .neutral
    var outset: CGSize = .zero
    @State private var isHovered = false
    @Environment(\.isEnabled) private var isEnabled

    func body(content: Content) -> some View {
        let state = HoverTileState.resolve(
            selected: selected, hovered: isHovered && isEnabled, keyboardCursor: keyboardCursor, focused: focused)
        content
            .environment(\.hoverTileIsHovered, isHovered && isEnabled)
            .background {
                if let fill = HoverTileLook.fill(state, selection: selection) {
                    shape.fill(fill)
                        .padding(.horizontal, -outset.width)
                        .padding(.vertical, -outset.height)
                }
            }
            .onHover { isHovered = $0 }
            .animation(.easeOut(duration: 0.12), value: isHovered)
    }
}

/// The tile a button style draws for its own pressed and hovered states.
struct HoverTileFill<S: Shape>: View {
    let shape: S
    let state: HoverTileState
    var selection: HoverTileSelection = .neutral
    var outset: CGSize = .zero

    var body: some View {
        if let fill = HoverTileLook.fill(state, selection: selection) {
            shape.fill(fill)
                .padding(.horizontal, -outset.width)
                .padding(.vertical, -outset.height)
        }
    }
}

extension View {
    /// The one hover, keyboard-cursor and selected fill (`PlainpostTokens.RowSelection`) on a
    /// rounded tile of `radius`.
    func hoverTile(
        selected: Bool = false, keyboardCursor: Bool = false, radius: CGFloat = PlainpostTokens.Radius.control,
        selection: HoverTileSelection = .neutral, outset: CGSize = .zero
    ) -> some View {
        modifier(HoverTileModifier(
            shape: RoundedRectangle(cornerRadius: radius, style: .continuous),
            selected: selected, keyboardCursor: keyboardCursor, selection: selection, outset: outset))
    }

    /// The same fill in a shape of the caller's (a card's section with its own corners).
    func hoverTile<S: Shape>(
        in shape: S, selected: Bool = false, keyboardCursor: Bool = false, focused: Bool = false,
        selection: HoverTileSelection = .neutral
    ) -> some View {
        modifier(HoverTileModifier(
            shape: shape, selected: selected, keyboardCursor: keyboardCursor, focused: focused, selection: selection))
    }

    /// Secondary text that brightens to primary while the enclosing `hoverTile` is under the
    /// pointer (a quiet line that reads as a control on hover).
    func hoverEmphasizedText() -> some View {
        modifier(HoverEmphasizedText())
    }
}

private struct HoverTileIsHoveredKey: EnvironmentKey {
    static let defaultValue = false
}

extension EnvironmentValues {
    /// Whether the nearest enclosing `hoverTile` is under the pointer.
    var hoverTileIsHovered: Bool {
        get { self[HoverTileIsHoveredKey.self] }
        set { self[HoverTileIsHoveredKey.self] = newValue }
    }
}

private struct HoverEmphasizedText: ViewModifier {
    @Environment(\.hoverTileIsHovered) private var isHovered

    func body(content: Content) -> some View {
        content.foregroundStyle(
            isHovered ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.secondaryText)
    }
}
