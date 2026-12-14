import SwiftUI

/// What a keycap sits on, which picks its fill and edge:
/// - `chrome`: the hint strip and the selection bar: white with a hairline in light, a faint
///   step up in dark.
/// - `overlay`: a palette over the window: a 1 pt edge, so it keeps its shape on a selected row.
/// - `card`: a card's own line (the reader's Reply line): the quiet tag's grey, no edge.
/// - `popover`: the dark command popover (Remind Me), dark in both appearances.
public enum KeycapSurface: Equatable, Sendable, CaseIterable {
    case chrome, overlay, card, popover
}

/// One keycap's colours for its surface and the view's appearance. Pure, so one test covers
/// both apps.
public struct KeycapLook: Equatable {
    public let fill: Color
    public let stroke: Color?
    public let strokeWidth: CGFloat
    public let label: Color

    public static func look(_ surface: KeycapSurface, scheme: ColorScheme) -> KeycapLook {
        let palette = PlainpostTokens.Palette.self
        let elevation = PlainpostTokens.Elevation.self
        switch surface {
        case .chrome:
            return .init(fill: palette.chromeKeycapFill, stroke: palette.chromeKeycapStroke, strokeWidth: 0.5,
                         label: palette.secondaryText)
        case .overlay:
            return .init(fill: elevation.overlayKeycapFill(scheme), stroke: elevation.overlayKeycapStroke(scheme),
                         strokeWidth: 1, label: palette.secondaryText)
        case .card:
            return .init(fill: palette.quietTagFill, stroke: nil, strokeWidth: 0, label: palette.secondaryText)
        case .popover:
            return .init(fill: PlainpostTokens.CommandPopover.keycapFill, stroke: nil, strokeWidth: 0,
                         label: PlainpostTokens.CommandPopover.secondaryText)
        }
    }
}

/// The one keycap: a key or chord ("↩", "⌘K", "Esc") in `Typography.keycap`, 18 pt tall and at
/// least as wide, `Radius.keycap` corners. Hidden from VoiceOver: the control it explains says
/// its key in its label or help.
struct Keycap: View {
    static let height: CGFloat = 18
    let keys: String
    var surface: KeycapSurface = .chrome
    @Environment(\.colorScheme) private var colorScheme

    init(_ keys: String, on surface: KeycapSurface = .chrome) {
        self.keys = keys
        self.surface = surface
    }

    var body: some View {
        let look = KeycapLook.look(surface, scheme: colorScheme)
        let shape = RoundedRectangle(cornerRadius: PlainpostTokens.Radius.keycap, style: .continuous)
        Text(keys)
            .font(PlainpostTokens.Typography.keycap)
            .foregroundStyle(look.label)
            .lineLimit(1)
            .padding(.horizontal, 5)
            .frame(minWidth: Self.height, minHeight: Self.height)
            .background(look.fill, in: shape)
            .overlay {
                if let stroke = look.stroke { shape.strokeBorder(stroke, lineWidth: look.strokeWidth) }
            }
            .fixedSize()
            .accessibilityHidden(true)
    }
}

/// Where a hint strip sits: the window's bottom band, or a palette's footer.
public enum HintStripSurface: Equatable, Sendable {
    case chrome, overlay
}

/// The one strip under the work and under a palette (the hint strip, the selection bar that
/// takes its place, a palette's caption): 28 pt, `Typography.caption` in secondary, one line,
/// a hairline on its top edge; on the chrome the strip's band (`hintStripSurface`).
private struct HintStripChrome: ViewModifier {
    let surface: HintStripSurface
    let horizontalPadding: CGFloat
    @Environment(\.colorScheme) private var colorScheme

    func body(content: Content) -> some View {
        content
            .font(PlainpostTokens.Typography.caption)
            .foregroundStyle(.secondary)
            .lineLimit(1)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, horizontalPadding)
            .frame(height: PlainpostTokens.Shell.hintStripHeight)
            .background(surface == .chrome ? PlainpostTokens.Palette.hintStripSurface : .clear)
            .overlay(alignment: .top) {
                Rectangle()
                    .fill(surface == .chrome ? PlainpostTokens.Palette.hairline : PlainpostTokens.Elevation.overlayDivider(colorScheme))
                    .frame(height: 1)
            }
    }
}

extension View {
    /// The hint strip's chrome; see `HintStripChrome`.
    func hintStripChrome(_ surface: HintStripSurface = .chrome, horizontalPadding: CGFloat = PlainpostTokens.Spacing.m) -> some View {
        modifier(HintStripChrome(surface: surface, horizontalPadding: horizontalPadding))
    }
}
