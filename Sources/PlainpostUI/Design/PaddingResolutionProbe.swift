import SwiftUI

/// `.padding(edges, a + b)` written the way the views write it, so `PaddingResolutionTests` can
/// check it is SwiftUI's padding. When a dependency's View extensions leaked into every file,
/// MarkdownView's heading-only `padding(_:_:for:)` (which only sets an environment value) won
/// that call from SwiftUI's, and the views it sat on padded nothing. `MemberImportVisibility`
/// (Package.swift, the iPhone app's Base.xcconfig) keeps a file to the modules it imports.
struct PaddingResolutionProbe: View {
    var body: some View {
        Color.clear
            .padding(.horizontal, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
    }
}
