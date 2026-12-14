#if os(macOS)
import SwiftUI

/// The dark command popover (spec §4.2): the shared palette surface, dark in both appearances.
/// Remind Me uses it.
struct PlainpostCommandPopover<Content: View>: View {
    private let width: CGFloat
    private let content: Content

    init(width: CGFloat = 340, @ViewBuilder content: () -> Content) {
        self.width = width
        self.content = content()
    }

    var body: some View {
        PlainpostPaletteSurface(width: width) { content }
            .environment(\.colorScheme, .dark)
    }
}
#endif
