import SwiftUI

/// The split bar's look on both apps (the iPhone's floating pill, the Mac's list header): a glass
/// capsule holding the splits' names, dim, and a clear glass lens over the chosen one, lit.
enum SplitPillStyle {
    /// A split's arrival: the lens moving to its name (and on the iPhone the list's slide). Unhurried, no bounce.
    static let slide: Animation = .smooth(duration: 0.45)
    /// The lens: clear glass, faintly tinted so it reads on any wallpaper.
    static let lens: Glass = .clear.tint(Color.primary.opacity(0.08))

    /// Under the lens a veil, so whatever lies behind the bar is calm there: clear glass would show
    /// it sharp, since glass doesn't see the glass under it.
    static var veil: Color {
        #if os(iOS)
        Color(uiColor: .systemBackground).opacity(0.55)
        #else
        Color(nsColor: .windowBackgroundColor).opacity(0.55)
        #endif
    }

    #if os(iOS)
    static let font: Font = .body.weight(.semibold)
    #else
    static let font: Font = PlainpostTokens.Typography.headerTab.weight(.semibold)
    #endif
    static let horizontalPadding: CGFloat = 12
    static let minWidth: CGFloat = 44
}

/// One split's name and unread count, as the bar draws it: secondary while dim, primary lit, one
/// weight either way so the lit name lies exactly over the dim one.
struct SplitPillName: View {
    let title: String
    let count: Int?
    let lit: Bool
    /// The row's height, which is also the name's click or tap target.
    let height: CGFloat
    /// A dim name under the pointer (the Mac), a little brighter.
    var hovered = false

    var body: some View {
        HStack(spacing: 4) {
            Text(title)
            if let count {
                Text(count, format: .number).monospacedDigit()
            }
        }
        .font(SplitPillStyle.font)
        .foregroundStyle(lit ? Color.primary : (hovered ? Color.primary.opacity(0.8) : Color.secondary))
        .lineLimit(1)
        #if os(iOS)
        .fixedSize()
        #endif
        .padding(.horizontal, SplitPillStyle.horizontalPadding)
        .frame(minWidth: SplitPillStyle.minWidth, minHeight: height)
        .contentShape(Rectangle())
    }
}
