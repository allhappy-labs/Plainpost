import SwiftUI

/// The surfaces a view can sit on, each a fill, a continuous radius, a hairline and an
/// elevation from the tokens:
/// - `card`: content on the canvas (the reader's message stack): `cardSurface`, a 1 pt
///   `cardStroke` and, in light, the soft `cardShadow`. `Radius.card`.
/// - `panel`: an opaque block on a window (a notice, a composer, a setup block): `cardFill` with
///   the hairline. `Radius.card`.
/// - `inset`: a quiet well inside a card or row (a code field, a banner's ground): `softFill`
///   with the hairline. `Radius.control`.
/// - `overlay`: anything floating over the window (palettes, popovers): `overlaySurface`, its
///   0.5 pt stroke and the two shadows (`overlayElevation`). `Radius.card`.
/// - `glass`: a floating glass panel (the Mac's Liquid Glass; material on the iPhone). `Radius.sheet`.
/// - `raised`: a floating control's raised face (`RaisedFaceLook`): the input bar, the iPhone
///   compose page's tools. A capsule unless given a radius.
public enum PlainpostSurfaceStyle: Equatable, Sendable, CaseIterable {
    case card, panel, inset, overlay, glass, raised

    public var defaultRadius: CGFloat {
        switch self {
        case .card, .panel, .overlay: PlainpostTokens.Radius.card
        case .inset: PlainpostTokens.Radius.control
        case .glass: PlainpostTokens.Radius.sheet
        case .raised: .infinity
        }
    }

    /// The fill and its stroke, for the styles drawn from colour tokens (overlay and glass
    /// resolve their own for the view's appearance).
    public var fill: Color? {
        switch self {
        case .card: PlainpostTokens.Palette.cardSurface
        case .panel: PlainpostTokens.Palette.cardFill
        case .inset: PlainpostTokens.Palette.softFill
        case .overlay, .glass, .raised: nil
        }
    }

    public var stroke: Color? {
        switch self {
        case .card: PlainpostTokens.Palette.cardStroke
        case .panel, .inset: PlainpostTokens.Palette.hairline
        case .overlay, .glass, .raised: nil
        }
    }
}

private struct PlainpostSurfaceModifier: ViewModifier {
    let style: PlainpostSurfaceStyle
    let radius: CGFloat

    func body(content: Content) -> some View {
        let shape = RoundedRectangle(cornerRadius: radius, style: .continuous)
        switch style {
        case .card:
            content
                .background {
                    // The shadow sits on the card's shape only, never on what's inside it.
                    shape.fill(PlainpostTokens.Palette.cardSurface)
                        .shadow(color: PlainpostTokens.Palette.cardShadow, radius: 4, x: 0, y: 1)
                }
                .overlay {
                    shape.strokeBorder(PlainpostTokens.Palette.cardStroke, lineWidth: 1)
                        .allowsHitTesting(false)
                        .accessibilityHidden(true)
                }
        case .panel, .inset:
            content
                .background(style.fill ?? .clear, in: shape)
                .overlay {
                    shape.strokeBorder(style.stroke ?? .clear, lineWidth: 1)
                        .allowsHitTesting(false)
                        .accessibilityHidden(true)
                }
        case .overlay:
            content.overlayElevation(cornerRadius: radius)
        case .glass:
            content.liquidGlassPanel(cornerRadius: radius)
        case .raised:
            if radius.isInfinite {
                content.background(RaisedFace(shape: Capsule()))
            } else {
                content.background(RaisedFace(shape: shape))
            }
        }
    }
}

extension View {
    /// Puts this view on one of the kit's surfaces (`PlainpostSurfaceStyle`), at its radius or
    /// `radius`.
    func plainpostSurface(_ style: PlainpostSurfaceStyle, radius: CGFloat? = nil) -> some View {
        modifier(PlainpostSurfaceModifier(style: style, radius: radius ?? style.defaultRadius))
    }
}

// MARK: Selectable card

/// A card that can be picked (a setup provider, the Sync Node's ways in, onboarding's choices):
/// `cardFill` on the hairline at rest, a firmer edge and the hover tile under the pointer, the
/// accent's tint and a 1.5 pt accent edge once chosen. Pure, so one test covers both apps.
public struct SelectableCardLook: Equatable {
    public let fill: Color
    public let overlay: Color?
    public let stroke: Color
    public let strokeWidth: CGFloat
    public let opacity: Double

    public static func look(
        isSelected: Bool, isEnabled: Bool = true, isHovered: Bool = false, isPressed: Bool = false
    ) -> SelectableCardLook {
        let palette = PlainpostTokens.Palette.self
        let hovered = isHovered && isEnabled
        return .init(
            fill: isSelected ? palette.selectionFill : palette.cardFill,
            overlay: HoverTileLook.fill(.resolve(pressed: isPressed && isEnabled, hovered: hovered)),
            stroke: isSelected ? palette.accent : hovered ? palette.strongHairline : palette.hairline,
            strokeWidth: isSelected ? 1.5 : 1,
            opacity: isEnabled ? 1 : 0.5)
    }
}

private struct SelectableCardFace: ViewModifier {
    let look: SelectableCardLook
    var isPressed = false

    func body(content: Content) -> some View {
        let shape = RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous)
        content
            .background {
                ZStack {
                    shape.fill(look.fill)
                    if let overlay = look.overlay { shape.fill(overlay) }
                }
            }
            .overlay(shape.strokeBorder(look.stroke, lineWidth: look.strokeWidth).allowsHitTesting(false))
            .contentShape(shape)
            .scaleEffect(isPressed ? 0.99 : 1)
            .opacity(look.opacity)
    }
}

/// A selectable card as a button's whole face.
public struct SelectableCardButtonStyle: ButtonStyle {
    public var isSelected: Bool

    public init(isSelected: Bool = false) { self.isSelected = isSelected }

    public func makeBody(configuration: Configuration) -> some View {
        Face(configuration: configuration, isSelected: isSelected)
    }

    private struct Face: View {
        let configuration: Configuration
        let isSelected: Bool
        @Environment(\.isEnabled) private var isEnabled
        @State private var isHovered = false

        var body: some View {
            configuration.label
                .modifier(SelectableCardFace(
                    look: .look(isSelected: isSelected, isEnabled: isEnabled, isHovered: isHovered,
                                isPressed: configuration.isPressed),
                    isPressed: configuration.isPressed))
                .onHover { isHovered = $0 }
                .animation(.easeOut(duration: 0.12), value: isHovered)
                .animation(.easeOut(duration: 0.08), value: configuration.isPressed)
        }
    }
}

extension ButtonStyle where Self == SelectableCardButtonStyle {
    public static func selectableCard(isSelected: Bool = false) -> SelectableCardButtonStyle {
        SelectableCardButtonStyle(isSelected: isSelected)
    }
}

private struct SelectableCardModifier: ViewModifier {
    let isSelected: Bool
    let isEnabled: Bool
    @State private var isHovered = false

    func body(content: Content) -> some View {
        content
            .modifier(SelectableCardFace(look: .look(isSelected: isSelected, isEnabled: isEnabled, isHovered: isHovered)))
            .onHover { isHovered = $0 }
            .animation(.easeOut(duration: 0.12), value: isHovered)
    }
}

extension View {
    /// A selectable card around a container that holds its own controls (onboarding's AI
    /// choices, with a key field inside the chosen one).
    func selectableCard(isSelected: Bool, isEnabled: Bool = true) -> some View {
        modifier(SelectableCardModifier(isSelected: isSelected, isEnabled: isEnabled))
    }
}
