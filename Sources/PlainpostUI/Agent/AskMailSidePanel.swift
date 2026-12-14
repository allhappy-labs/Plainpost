import SwiftUI

extension EnvironmentValues {
    /// How much of the mail's width, from the trailing edge, a panel over it covers; lists keep
    /// their rows out of it.
    @Entry var mailboxTrailingOverlayInset: CGFloat = 0
    /// Whether the mail list's rows drop their width cap (`MailboxListMetrics.maxRowWidth`):
    /// the Mac sets it while the drawer pushes the list, so the rows reach the window's edge.
    @Entry var mailboxRowsUncapped: Bool = false
}

#if os(macOS)
/// The Mac Ask Mail panel's sizes.
enum AskMailPanelLayout {
    /// 320 pt: the context column beside the inbox and reader as Superhuman's (~300 pt), so
    /// the list and the message keep the width (r7 panel: 360 pt was wider than it needed).
    static let defaultWidth: CGFloat = 320
    /// The leading hairline where the panel meets the work area.
    static let edgeWidth: CGFloat = 1
    static let widthRange: ClosedRange<CGFloat> = 300...560
    /// Where the panel's chosen width is kept between launches.
    static let widthDefaultsKey = "AskMail.panelWidth"

    static func clamped(_ width: CGFloat) -> CGFloat {
        min(max(width, widthRange.lowerBound), widthRange.upperBound)
    }
}

/// Ask Mail on the Mac: a full-height panel that slides in over the trailing side of the mail.
/// The system inspector it replaces resized the mail as it opened, and the toolbar faded its
/// buttons whenever the view under it changed size. The mail here keeps its size:
/// lists keep their rows clear of the panel (`mailboxTrailingOverlayInset`), and scroll views
/// get the same margin. Its leading edge drags to resize it, as the inspector's did.
struct AskMailSidePanel<Panel: View>: ViewModifier {
    let isPresented: Bool
    @ViewBuilder let panel: () -> Panel
    @AppStorage(AskMailPanelLayout.widthDefaultsKey) private var storedWidth = Double(AskMailPanelLayout.defaultWidth)
    /// The width when the current drag began; nil while not dragging.
    @State private var dragStartWidth: CGFloat?

    private var width: CGFloat { AskMailPanelLayout.clamped(CGFloat(storedWidth)) }

    func body(content: Content) -> some View {
        let inset = isPresented ? width : 0
        content
            .environment(\.mailboxTrailingOverlayInset, inset)
            .contentMargins(.trailing, inset, for: .scrollContent)
            .overlay(alignment: .trailing) {
                if isPresented {
                    HStack(spacing: 0) {
                        Color.clear
                            .frame(width: 1)
                            .overlay { resizeHandle }
                        panel()
                    }
                    // Its header in the title bar band, on the traffic lights' row with the list
                    // header's (`MailHeaderMetrics.topPadding(titleBarInset:)`).
                    .mailTitleBarBand()
                    // After the band: its measuring layer takes all the width it is offered, which
                    // spread the panel over the whole work area.
                    .frame(width: width)
                    // A column of its own, to the window's top edge as the rail is: its edge
                    // and colour run on under the title bar, its header lines up with the list's.
                    .background {
                        // A flat column, as Superhuman's context column is (r6 panel: the
                        // raised grey slab read as an iOS Settings sheet): the canvas in the
                        // light, one quiet step up in the dark (r8: one flat dark grey).
                        PlainpostTokens.Palette.panelSurface
                            .ignoresSafeArea(edges: .top)
                    }
                    // Its edge on the work area: the pane hairline, title bar included.
                    .overlay(alignment: .leading) {
                        Rectangle()
                            .fill(PlainpostTokens.Palette.hairline)
                            .frame(width: AskMailPanelLayout.edgeWidth)
                            .ignoresSafeArea(edges: .top)
                            .allowsHitTesting(false)
                            .accessibilityHidden(true)
                    }
                    .transition(.move(edge: .trailing))
                }
            }
            .animation(.snappy, value: isPresented)
    }

    /// A strip over the panel's edge that drags it wider or narrower.
    private var resizeHandle: some View {
        Color.clear
            .frame(width: 8)
            .contentShape(Rectangle())
            .pointerStyle(.frameResize(position: .leading))
            .gesture(
                DragGesture(minimumDistance: 1, coordinateSpace: .global)
                    .onChanged { drag in
                        let start = dragStartWidth ?? width
                        dragStartWidth = start
                        storedWidth = Double(AskMailPanelLayout.clamped(start - drag.translation.width))
                    }
                    .onEnded { _ in dragStartWidth = nil }
            )
            .accessibilityHidden(true)
    }
}

extension View {
    /// Shows `panel` as the Mac's Ask Mail side panel while `isPresented`.
    func askMailSidePanel<Panel: View>(isPresented: Bool, @ViewBuilder panel: @escaping () -> Panel) -> some View {
        modifier(AskMailSidePanel(isPresented: isPresented, panel: panel))
    }
}
#endif
