import SwiftUI

/// A text button's role: what it means, which sets how loud it is.
/// - `primary`: the one action of a screen or bar (Send, Continue, Approve): the full
///   `accentFill` with its white label; neutral grey while it can't act (`PrimaryActionLook`).
/// - `secondary`: an alternative beside the primary (Decline, Not Now): a soft neutral fill.
/// - `quiet`: a low-key choice in text (Keep, Cc, a footer's Send later): secondary text,
///   primary on a hover tile under the pointer.
/// - `destructive`: an action that removes something for good: the red fill.
/// - `link`: an inline text link in the accent, underlined under the pointer.
public enum PlainpostButtonRole: Equatable, Sendable, CaseIterable {
    case primary, secondary, quiet, destructive, link
}

/// A text button's size: its font, height and side padding (`PlainpostButtonMetrics`).
/// `inline` keeps the label's own font and frame (an icon or a word inside a line of text).
public enum PlainpostButtonSize: Equatable, Sendable, CaseIterable {
    case inline, small, regular, large
}

/// A filled or tiled button's shape: a pill, or a rounded rectangle (`Radius.control`; a small
/// one `Radius.tag`).
public enum PlainpostButtonShape: Equatable, Sendable, CaseIterable {
    case capsule, rounded
}

/// One button's colours in one state, from its role. Pure, so one test covers both apps.
public struct PlainpostButtonLook: Equatable {
    /// The fill under the label (a quiet button's hover tile too); nil for none.
    public let fill: Color?
    /// Laid over the fill under the pointer or while pressed (a filled role's hover); nil for none.
    public let overlay: Color?
    public let label: Color
    /// A link's underline under the pointer.
    public let underline: Bool
    /// A link dims while pressed.
    public let opacity: Double

    public static func look(
        role: PlainpostButtonRole, isEnabled: Bool, isHovered: Bool = false, isPressed: Bool = false
    ) -> PlainpostButtonLook {
        let palette = PlainpostTokens.Palette.self
        let lit = isEnabled && (isHovered || isPressed)
        switch role {
        case .primary, .destructive:
            guard isEnabled else {
                let disabled = PrimaryActionLook.disabled
                return .init(fill: disabled.fill, overlay: nil, label: disabled.label, underline: false, opacity: 1)
            }
            return .init(
                fill: role == .primary ? PrimaryActionLook.enabled.fill : palette.destructiveFill,
                overlay: isPressed ? palette.filledPressedOverlay : isHovered ? palette.filledHoverOverlay : nil,
                label: palette.onAccent, underline: false, opacity: 1)
        case .secondary:
            guard isEnabled else {
                return .init(fill: palette.disabledFill, overlay: nil, label: palette.disabledLabel, underline: false, opacity: 1)
            }
            return .init(
                fill: palette.softFill,
                overlay: HoverTileLook.fill(.resolve(pressed: isPressed, hovered: isHovered)),
                label: palette.primaryText, underline: false, opacity: 1)
        case .quiet:
            guard isEnabled else {
                return .init(fill: nil, overlay: nil, label: palette.disabledLabel, underline: false, opacity: 1)
            }
            return .init(
                fill: HoverTileLook.fill(.resolve(pressed: isPressed, hovered: isHovered)), overlay: nil,
                label: lit ? palette.primaryText : palette.secondaryAction, underline: false, opacity: 1)
        case .link:
            guard isEnabled else {
                return .init(fill: nil, overlay: nil, label: palette.disabledLabel, underline: false, opacity: 1)
            }
            return .init(fill: nil, overlay: nil, label: palette.accent, underline: isHovered, opacity: isPressed ? 0.7 : 1)
        }
    }
}

/// The sizes' measures, forked per platform here and nowhere else.
public enum PlainpostButtonMetrics {
    public static func font(_ size: PlainpostButtonSize, role: PlainpostButtonRole) -> Font? {
        let weight: Font.Weight = switch role {
        case .primary, .secondary, .destructive: .semibold
        case .quiet, .link: .regular
        }
        return switch size {
        case .inline: nil
        case .small: PlainpostTokens.Typography.footnote.weight(weight)
        case .regular: PlainpostTokens.Typography.callout.weight(weight)
        case .large: PlainpostTokens.Typography.body.weight(weight)
        }
    }

    /// A filled button's height: Mac 24 · 28 · 44, iPhone 32 · 44 · 50.
    public static func height(_ size: PlainpostButtonSize) -> CGFloat? {
        switch size {
        case .inline: nil
#if os(macOS)
        case .small: 24
        case .regular: 28
        case .large: 44
#else
        case .small: 32
        case .regular: 44
        case .large: 50
#endif
        }
    }

    /// The label's side padding inside a fill: 14 · 16 · 20 (a quiet tile: 6 · 8 · 12).
    public static func horizontalPadding(_ size: PlainpostButtonSize, role: PlainpostButtonRole) -> CGFloat {
        switch (size, role) {
        case (.inline, _), (_, .link): 0
        case (.small, .quiet): 6
        case (.regular, .quiet): 8
        case (.large, .quiet): 12
        case (.small, _): 14
        case (.regular, _): 16
        case (.large, _): 20
        }
    }

    public static func radius(_ size: PlainpostButtonSize) -> CGFloat {
        size == .small || size == .inline ? PlainpostTokens.Radius.tag : PlainpostTokens.Radius.control
    }

    /// An inline quiet button's tile reaches this far past its label, without moving it.
    public static let inlineTileOutset = CGSize(width: 4, height: 2)

    /// How far above and below its face a `reachesHitTarget` button's target reaches, so a face
    /// shorter than `PlainpostTokens.Metrics.hitTarget` (an iPhone small button is 32 pt) still
    /// takes a full-size tap. The caller can give it back with `.padding(.vertical, -reach)`.
    public static func hitTargetReach(_ size: PlainpostButtonSize) -> CGFloat {
        guard let height = height(size) else { return 0 }
        return max(0, (PlainpostTokens.Metrics.hitTarget - height) / 2)
    }
}

/// The one text button style for both apps: `.buttonStyle(.plainpost(.primary))`. See
/// `PlainpostButtonRole` for the roles; hover and pressed states show on the Mac's pointer, the
/// iPhone's touch shows pressed.
public struct PlainpostButtonStyle: ButtonStyle {
    public var role: PlainpostButtonRole
    public var size: PlainpostButtonSize
    public var shape: PlainpostButtonShape
    /// Stretches the button to its container's width (setup's Continue).
    public var fillsWidth: Bool
    /// The tap target (and accessibility frame) reaches `hitTargetReach(size)` above and below
    /// the face, so a small face is still a full-size target.
    public var reachesHitTarget: Bool

    public init(
        role: PlainpostButtonRole = .secondary, size: PlainpostButtonSize = .regular,
        shape: PlainpostButtonShape = .rounded, fillsWidth: Bool = false, reachesHitTarget: Bool = false
    ) {
        self.role = role
        self.size = size
        self.shape = shape
        self.fillsWidth = fillsWidth
        self.reachesHitTarget = reachesHitTarget
    }

    public func makeBody(configuration: Configuration) -> some View {
        Face(configuration: configuration, style: self)
    }

    private struct Face: View {
        let configuration: Configuration
        let style: PlainpostButtonStyle
        @Environment(\.isEnabled) private var isEnabled
        @Environment(\.plainpostButtonsFillProposedWidth) private var fillsProposedWidth
        @State private var isHovered = false

        var body: some View {
            let look = PlainpostButtonLook.look(
                role: style.role, isEnabled: isEnabled, isHovered: isHovered, isPressed: configuration.isPressed)
            let shape = style.shape == .capsule
                ? AnyShape(Capsule())
                : AnyShape(RoundedRectangle(cornerRadius: PlainpostButtonMetrics.radius(style.size), style: .continuous))
            let outset = style.size == .inline && style.role == .quiet ? PlainpostButtonMetrics.inlineTileOutset : .zero
            configuration.label
                .font(PlainpostButtonMetrics.font(style.size, role: style.role))
                .underline(look.underline)
                .foregroundStyle(look.label)
                .tint(look.label)
                .padding(.horizontal, PlainpostButtonMetrics.horizontalPadding(style.size, role: style.role))
                .frame(maxWidth: style.fillsWidth || fillsProposedWidth ? .infinity : nil)
                // A stacked group's buttons keep some air above and below their label at large text,
                // where the label outgrows the face's least height.
                .padding(.vertical, fillsProposedWidth && style.role != .link ? PlainpostTokens.Spacing.xs : 0)
                .frame(minHeight: style.role == .link ? nil : PlainpostButtonMetrics.height(style.size))
                .background {
                    ZStack {
                        if let fill = look.fill { shape.fill(fill) }
                        if let overlay = look.overlay { shape.fill(overlay) }
                    }
                    .padding(.horizontal, -outset.width)
                    .padding(.vertical, -outset.height)
                }
                .contentShape(shape)
                .modifier(HitTargetReach(reach: style.reachesHitTarget ? PlainpostButtonMetrics.hitTargetReach(style.size) : 0))
                .opacity(look.opacity)
                .onHover { isHovered = $0 }
                .animation(.easeOut(duration: 0.12), value: isHovered)
                .animation(.easeOut(duration: 0.08), value: configuration.isPressed)
        }
    }
}

/// Pads the face's tap target out by `reach` above and below; no padding when it's zero.
private struct HitTargetReach: ViewModifier {
    let reach: CGFloat

    func body(content: Content) -> some View {
        if reach > 0 {
            content.padding(.vertical, reach).contentShape(Rectangle())
        } else {
            content
        }
    }
}

extension ButtonStyle where Self == PlainpostButtonStyle {
    /// `.buttonStyle(.plainpost(.primary, size: .large, fillsWidth: true))`.
    public static func plainpost(
        _ role: PlainpostButtonRole, size: PlainpostButtonSize = .regular,
        shape: PlainpostButtonShape = .rounded, fillsWidth: Bool = false, reachesHitTarget: Bool = false
    ) -> PlainpostButtonStyle {
        PlainpostButtonStyle(role: role, size: size, shape: shape, fillsWidth: fillsWidth, reachesHitTarget: reachesHitTarget)
    }
}

/// The quiet role's face on a control that takes no button style (a `Menu`'s label): secondary
/// text, primary on the inline hover tile under the pointer, the label's layout unmoved.
private struct QuietControlModifier: ViewModifier {
    @State private var isHovered = false
    @Environment(\.isEnabled) private var isEnabled

    func body(content: Content) -> some View {
        let look = PlainpostButtonLook.look(role: .quiet, isEnabled: isEnabled, isHovered: isHovered)
        let outset = PlainpostButtonMetrics.inlineTileOutset
        content
            .foregroundStyle(look.label)
            .tint(look.label)
            .background {
                if let fill = look.fill {
                    RoundedRectangle(cornerRadius: PlainpostTokens.Radius.tag, style: .continuous)
                        .fill(fill)
                        .padding(.horizontal, -outset.width)
                        .padding(.vertical, -outset.height)
                }
            }
            .contentShape(Rectangle())
            .onHover { isHovered = $0 }
            .animation(.easeOut(duration: 0.12), value: isHovered)
    }
}

extension View {
    /// `.plainpost(.quiet, size: .inline)`'s face on a menu.
    func plainpostQuietControl() -> some View {
        modifier(QuietControlModifier())
    }
}
