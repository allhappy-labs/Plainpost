import SwiftUI

/// A title-bar tab's measures (the list's split tabs, the right panel's Contact and Ask).
public enum PlainpostTabMetrics {
    public static let horizontalPadding: CGFloat = 10
    /// The chosen tab's underline: 2 pt of accent, 6 pt under the title's baseline.
    public static let underlineHeight: CGFloat = 2
    public static let underlineBaselineOffset: CGFloat = 6
}

/// A header tab: the chosen one primary over a 2 pt accent underline 6 pt under its baseline,
/// the others in the icon controls' grey; the pointer brings up the hover tile over an unchosen
/// tab only (`PlainpostIconButtonLook`'s colours, `hoverTile`'s fill).
public struct PlainpostTabButtonStyle: ButtonStyle {
    public var isSelected: Bool

    public init(isSelected: Bool) { self.isSelected = isSelected }

    public func makeBody(configuration: Configuration) -> some View {
        Face(configuration: configuration, isSelected: isSelected)
    }

    private struct Face: View {
        let configuration: Configuration
        let isSelected: Bool
        @Environment(\.isEnabled) private var isEnabled
        @State private var isHovered = false

        var body: some View {
            let look = PlainpostIconButtonLook.look(
                background: .tile, isEnabled: isEnabled, isHovered: isHovered && !isSelected,
                isPressed: configuration.isPressed && !isSelected)
            configuration.label
                .foregroundStyle(isSelected ? PlainpostTokens.Palette.primaryText : look.glyph)
                .overlay(alignment: Alignment(horizontal: .center, vertical: .firstTextBaseline)) {
                    if isSelected { PlainpostTabUnderline() }
                }
                .background {
                    if let fill = look.fill {
                        RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous).fill(fill)
                    }
                }
                .contentShape(Rectangle())
                .onHover { isHovered = $0 }
                .animation(.easeOut(duration: 0.12), value: isHovered)
        }
    }
}

/// The chosen tab's mark: a 2 pt accent rule `underlineBaselineOffset` under the title's
/// baseline, inset as the title is.
struct PlainpostTabUnderline: View {
    var body: some View {
        Capsule()
            .fill(PlainpostTokens.Palette.accent)
            .frame(height: PlainpostTabMetrics.underlineHeight)
            .padding(.horizontal, PlainpostTabMetrics.horizontalPadding)
            // Its top edge sits the offset below the label's baseline.
            .alignmentGuide(.firstTextBaseline) { _ in -PlainpostTabMetrics.underlineBaselineOffset }
            .accessibilityHidden(true)
    }
}

extension ButtonStyle where Self == PlainpostTabButtonStyle {
    public static func plainpostTab(isSelected: Bool) -> PlainpostTabButtonStyle {
        PlainpostTabButtonStyle(isSelected: isSelected)
    }
}
