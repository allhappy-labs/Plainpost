import SwiftUI

/// The first page: the app icon, "Welcome to Plainpost", the tagline and three lines on what
/// Plainpost does, with Get started held at the bottom. No Skip and no step dots.
struct OnboardingWelcomePage: View {
    let start: () -> Void
    /// The copy runs past the screen (large text): a hairline sets the pinned button off from it.
    @State private var overflows = false

    #if os(iOS)
    // geometry: the icon on the phone, and its room under the status bar
    private static let iconSize: CGFloat = 96
    private static let topRoom: CGFloat = 56
    #else
    private static let iconSize: CGFloat = 112
    private static let topRoom: CGFloat = 72
    #endif
    /// The welcome column: narrower than the pages, so the lines read as a block.
    private static let columnWidth: CGFloat = 420

    var body: some View {
        VStack(spacing: 0) {
            ScrollView {
                VStack(spacing: PlainpostTokens.Spacing.xxl) {
                    PlainpostAppIconMark(size: Self.iconSize)
                        .padding(.top, Self.topRoom)
                    VStack(spacing: PlainpostTokens.Spacing.s) {
                        Text(OnboardingCopy.welcomeTitle)
                            .font(PlainpostTokens.Typography.pageTitle.weight(.bold))
                            .multilineTextAlignment(.center)
                            .fixedSize(horizontal: false, vertical: true)
                            .accessibilityAddTraits(.isHeader)
                        Text(OnboardingCopy.tagline)
                            .font(PlainpostTokens.Typography.body)
                            .foregroundStyle(.secondary)
                            .multilineTextAlignment(.center)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xl) {
                        ForEach(OnboardingCopy.welcomeFeatures, id: \.title) { feature in
                            WelcomeFeatureRow(symbol: feature.symbol, title: feature.title, detail: feature.detail)
                        }
                    }
                    .padding(.top, PlainpostTokens.Spacing.m)
                }
                .frame(maxWidth: Self.columnWidth)
                .padding(.horizontal, PlainpostTokens.Spacing.xxl)
                .padding(.bottom, PlainpostTokens.Spacing.xxl)
                .frame(maxWidth: .infinity)
            }
            .scrollBounceBehavior(.basedOnSize)
            .onScrollGeometryChange(for: Bool.self) { geometry in
                geometry.contentSize.height - geometry.contentOffset.y - geometry.contentInsets.top > geometry.containerSize.height + 1
            } action: { _, more in overflows = more }
            Divider().opacity(overflows ? 1 : 0)
            Button(action: start) {
                OnboardingButtonLabel(OnboardingCopy.getStarted)
            }
            // The column's width on both apps: Welcome's one way in.
            .buttonStyle(.plainpost(.primary, size: .large, fillsWidth: true))
            .keyboardShortcut(.defaultAction)
            .accessibilityIdentifier("onboarding.welcome.start")
            .frame(maxWidth: Self.columnWidth)
            .padding(.horizontal, PlainpostTokens.Spacing.xxl)
            .padding(.top, PlainpostTokens.Spacing.m)
            .padding(.bottom, PlainpostTokens.Spacing.xxl)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("onboarding.page.welcome")
    }
}

/// One of Welcome's lines: the symbol on a soft accent tile, a title and a line under it.
private struct WelcomeFeatureRow: View {
    let symbol: String
    let title: String
    let detail: String

    // geometry: the symbol's tile, the size of a list row's icon
    private static let tile: CGFloat = 40

    var body: some View {
        HStack(alignment: .top, spacing: PlainpostTokens.Spacing.l) {
            RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous)
                .fill(PlainpostTokens.Palette.accent.opacity(0.12))
                .frame(width: Self.tile, height: Self.tile)
                .overlay(
                    Image(systemName: symbol)
                        .font(PlainpostTokens.Typography.glyph(18, weight: .semibold))
                        .foregroundStyle(PlainpostTokens.Palette.accent))
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                Text(title)
                    .font(PlainpostTokens.Typography.headline)
                    .fixedSize(horizontal: false, vertical: true)
                Text(detail)
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            Spacer(minLength: 0)
        }
        .accessibilityElement(children: .combine)
    }
}
