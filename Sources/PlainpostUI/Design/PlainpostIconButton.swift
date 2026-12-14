import SwiftUI

/// What sits behind an icon button's glyph.
/// - `none`: the glyph alone, grey, primary under the pointer (compose's footer and toolbar).
/// - `tile`: the same, on the hover tile (`hoverTile`): the reader's and the headers' controls.
/// - `circle`: the hover tile as a circle of `diameter`.
/// - `glass`: a raised round face (white with a soft shadow in light, a raised grey in dark): the
///   iPhone's floating controls and the agent chat's header.
/// - `liquidGlass`: the system's Liquid Glass as a circle, as macOS 26's toolbar buttons: the
///   Mac list header's + and ⚙ beside the split pill.
/// - `accent`: the primary action as a filled circle (Send): `PrimaryActionLook`.
public enum PlainpostIconBackground: Equatable, Sendable, CaseIterable {
    case none, tile, circle, glass, liquidGlass, accent

    /// Whether the face is a circle the style sizes to its diameter.
    var isCircular: Bool { self == .circle || self == .glass || self == .liquidGlass || self == .accent }
}

/// One icon button's look in one state. Pure, so one test covers both apps.
public struct PlainpostIconButtonLook: Equatable {
    public let glyph: Color
    /// The tile, circle or face under the glyph; nil for none.
    public let fill: Color?
    /// The accent circle's soft shadow while it can act.
    public let castsShadow: Bool

    /// `isActive`: a state that's on (a starred star): the accent glyph. `isSelected`: a chosen
    /// toggle (an open panel): primary on the kept tile. `isBusy` keeps the accent circle lit
    /// while it's disabled for work under way.
    public static func look(
        background: PlainpostIconBackground, isEnabled: Bool, isHovered: Bool = false, isPressed: Bool = false,
        isActive: Bool = false, isSelected: Bool = false, isBusy: Bool = false
    ) -> PlainpostIconButtonLook {
        let palette = PlainpostTokens.Palette.self
        switch background {
        case .accent:
            let primary = PrimaryActionLook.look(canAct: isEnabled || isBusy)
            return .init(glyph: primary.label, fill: primary.fill, castsShadow: primary.castsShadow)
        case .glass, .liquidGlass:
            let glyph = !isEnabled ? palette.disabledLabel : isActive ? palette.accent : palette.primaryText
            return .init(glyph: glyph, fill: nil, castsShadow: false)
        case .none, .tile, .circle:
            let lit = isEnabled && (isHovered || isPressed || isSelected)
            let glyph = !isEnabled ? palette.disabledLabel
                : isActive ? palette.accent
                : lit ? palette.primaryText : palette.secondaryIcon
            let state = HoverTileState.resolve(
                selected: isSelected, pressed: isPressed && isEnabled, hovered: isHovered && isEnabled)
            return .init(glyph: glyph, fill: background == .none ? nil : HoverTileLook.fill(state), castsShadow: false)
        }
    }
}

/// An icon button's glyph: one size, a 28 pt square face (`Metrics.iconButton`), the header's,
/// the reader's and the toolbar's alike.
struct PlainpostIconGlyph: View {
    let systemImage: String
    var size: CGFloat = PlainpostTokens.Metrics.iconButton

    var body: some View {
        Image(systemName: systemImage)
            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.iconGlyph, weight: .regular))
            .frame(width: size, height: size)
            #if os(iOS)
            .frame(minWidth: PlainpostTokens.Metrics.hitTarget, minHeight: PlainpostTokens.Metrics.hitTarget)
            #endif
            .contentShape(Rectangle())
    }
}

/// The face of an icon control in one state: its glyph colour, its tile or circle, a circle's
/// size and glyph font. Shared by `PlainpostIconButtonStyle` and the menus that take no button
/// style (`plainpostIconControl`).
private struct IconFace: ViewModifier {
    let background: PlainpostIconBackground
    let diameter: CGFloat
    let look: PlainpostIconButtonLook
    var isPressed = false

    func body(content: Content) -> some View {
        content
            .font(background.isCircular
                ? PlainpostTokens.Typography.glyph(diameter * (background == .accent ? 0.4 : 0.36),
                                                    weight: background == .accent ? .semibold : .medium)
                : nil)
            .foregroundStyle(look.glyph)
            .tint(look.glyph)
            .frame(width: background.isCircular ? diameter : nil, height: background.isCircular ? diameter : nil)
            .background {
                switch background {
                case .none: EmptyView()
                case .tile:
                    if let fill = look.fill {
                        RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous).fill(fill)
                    }
                case .circle:
                    if let fill = look.fill { Circle().fill(fill) }
                case .glass: RaisedFace(shape: Circle())
                case .liquidGlass: Circle().fill(.clear).glassEffect(.regular.interactive(), in: Circle())
                case .accent:
                    Circle().fill(look.fill ?? .clear)
                        .shadow(color: look.castsShadow ? PlainpostTokens.Palette.accentFill.opacity(0.35) : .clear, radius: 10, y: 4)
                }
            }
            .scaleEffect(isPressed && background.isCircular ? 0.94 : 1)
            #if os(iOS)
            // The face keeps its size; the touch target grows to the iPhone's 44 pt.
            .frame(minWidth: PlainpostTokens.Metrics.hitTarget, minHeight: PlainpostTokens.Metrics.hitTarget)
            .contentShape(Rectangle())
            #else
            .contentShape(background.isCircular ? AnyShape(Circle()) : AnyShape(Rectangle()))
            #endif
    }
}

/// The one icon button style for both apps: `.buttonStyle(.plainpostIcon(.tile))`.
public struct PlainpostIconButtonStyle: ButtonStyle {
    public var background: PlainpostIconBackground
    /// A circle's diameter (`glass` and `accent` default to the hit target).
    public var diameter: CGFloat
    public var isActive: Bool
    public var isSelected: Bool
    public var isBusy: Bool

    public init(
        _ background: PlainpostIconBackground = .tile, diameter: CGFloat? = nil,
        isActive: Bool = false, isSelected: Bool = false, isBusy: Bool = false
    ) {
        self.background = background
        self.diameter = diameter ?? (background == .circle ? PlainpostTokens.Metrics.iconButton : 44)
        self.isActive = isActive
        self.isSelected = isSelected
        self.isBusy = isBusy
    }

    public func makeBody(configuration: Configuration) -> some View {
        Face(configuration: configuration, style: self)
    }

    private struct Face: View {
        let configuration: Configuration
        let style: PlainpostIconButtonStyle
        @Environment(\.isEnabled) private var isEnabled
        @State private var isHovered = false

        var body: some View {
            let look = PlainpostIconButtonLook.look(
                background: style.background, isEnabled: isEnabled, isHovered: isHovered,
                isPressed: configuration.isPressed, isActive: style.isActive, isSelected: style.isSelected,
                isBusy: style.isBusy)
            configuration.label
                .modifier(IconFace(background: style.background, diameter: style.diameter, look: look,
                                   isPressed: configuration.isPressed))
                .opacity((style.background == .glass || style.background == .liquidGlass) && configuration.isPressed ? 0.8 : 1)
                .onHover { isHovered = $0 }
                .animation(.easeOut(duration: 0.12), value: isHovered)
                .animation(.easeOut(duration: 0.12), value: configuration.isPressed)
        }
    }
}

extension ButtonStyle where Self == PlainpostIconButtonStyle {
    /// `.buttonStyle(.plainpostIcon(.tile, isActive: isStarred))`.
    public static func plainpostIcon(
        _ background: PlainpostIconBackground = .tile, diameter: CGFloat? = nil,
        isActive: Bool = false, isSelected: Bool = false, isBusy: Bool = false
    ) -> PlainpostIconButtonStyle {
        PlainpostIconButtonStyle(background, diameter: diameter, isActive: isActive, isSelected: isSelected, isBusy: isBusy)
    }
}

/// An icon control that isn't a button style's (a `Menu`'s label, a borderless control): the
/// same face, following the pointer itself. On the Mac a borderless control draws its glyph in
/// the tint, so the colour is set as both.
private struct IconControlModifier: ViewModifier {
    let background: PlainpostIconBackground
    let diameter: CGFloat
    var isActive = false
    var isSelected = false
    @State private var isHovered = false
    @Environment(\.isEnabled) private var isEnabled

    func body(content: Content) -> some View {
        let look = PlainpostIconButtonLook.look(
            background: background, isEnabled: isEnabled, isHovered: isHovered, isActive: isActive, isSelected: isSelected)
        content
            .modifier(IconFace(background: background, diameter: diameter, look: look))
            .onHover { isHovered = $0 }
            .animation(.easeOut(duration: 0.12), value: isHovered)
    }
}

extension View {
    /// The icon button's face on a control that takes no button style (a `Menu`).
    func plainpostIconControl(
        _ background: PlainpostIconBackground = .tile, diameter: CGFloat = 44,
        isActive: Bool = false, isSelected: Bool = false
    ) -> some View {
        modifier(IconControlModifier(background: background, diameter: diameter, isActive: isActive, isSelected: isSelected))
    }
}
