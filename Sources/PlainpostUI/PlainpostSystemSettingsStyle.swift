import SwiftUI

extension PlainpostSettingsSection {
    /// Every section wears the one accent: no coloured tiles.
    var settingsTint: Color { PlainpostTokens.Palette.accent }
}

struct SystemSettingsHero: View {
    let title: String
    let detail: String
    let systemImage: String
    let tint: Color
    @Environment(\.accessibilityReduceTransparency) private var systemReduceTransparency
    @Environment(\.colorSchemeContrast) private var systemContrast
    @Environment(\.mailAccessibilityPreviewOverrides) private var previewOverrides

    private var reduceTransparency: Bool {
        previewOverrides.reduceTransparency ?? systemReduceTransparency
    }

    private var increasedContrast: Bool {
        previewOverrides.increasedContrast ?? (systemContrast == .increased)
    }

    @ViewBuilder
    private var tileBackground: some View {
        let shape = RoundedRectangle(cornerRadius: PlainpostTokens.Radius.panel, style: .continuous)
        if reduceTransparency {
            shape.fill(PlainpostTokens.Palette.elevatedFill)
        } else {
            shape.fill(.regularMaterial)
        }
    }

    var body: some View {
        Group {
        #if os(iOS)
        HStack(alignment: .top, spacing: PlainpostTokens.Spacing.m) {
            Image(systemName: systemImage)
                .symbolVariant(.fill)
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl, weight: .semibold))
                .foregroundStyle(tint)
                .frame(width: 44, height: 44)
                .background { tileBackground }
                .clipShape(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
                .accessibilityHidden(true)

            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                Text(title)
                    .font(PlainpostTokens.Typography.sheetTitle)
                Text(detail)
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .fixedSize(horizontal: false, vertical: true)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.vertical, PlainpostTokens.Spacing.m)
        #else
        // One compact row: the sidebar already names the page.
        HStack(spacing: PlainpostTokens.Spacing.m) {
            Image(systemName: systemImage)
                .modifier(SystemSettingsHeroIcon(tint: tint))
                .accessibilityHidden(true)

            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                Text(title)
                    .modifier(SystemSettingsHeroTitle())
                    .lineLimit(1)
                    .truncationMode(.middle)
                if !detail.isEmpty {
                    Text(detail)
                        .font(PlainpostTokens.Typography.body)
                        .foregroundStyle(.secondary)
                        .lineLimit(2)
                }
            }
            Spacer(minLength: 0)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.vertical, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
        #endif
        }
        .accessibilityElement(children: .combine)
        .accessibilityLabel(Text(detail.isEmpty ? title : "\(title). \(detail)"))
    }
}

/// The hero's parts, for a header that lays out its own text (a Sync Node account's). iOS keeps
/// the compact row the account pages have always had there.
struct SystemSettingsHeroLayout<Content: View>: View {
    @ViewBuilder var content: Content

    var body: some View {
        #if os(iOS)
        HStack(spacing: PlainpostTokens.Spacing.m) { content }
        #else
        HStack(spacing: PlainpostTokens.Spacing.m) { content; Spacer(minLength: 0) }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.vertical, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
        #endif
    }
}

struct SystemSettingsHeroText<Content: View>: View {
    @ViewBuilder var content: Content

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) { content }
    }
}

struct SystemSettingsHeroTitle: ViewModifier {
    func body(content: Content) -> some View {
        #if os(iOS)
        content.font(.headline)
        #else
        // The app's one page title.
        content.font(PlainpostTokens.Typography.pageTitle)
        #endif
    }
}

struct SystemSettingsHeroIcon: ViewModifier {
    let tint: Color
    @Environment(\.accessibilityReduceTransparency) private var systemReduceTransparency
    @Environment(\.colorSchemeContrast) private var systemContrast
    @Environment(\.mailAccessibilityPreviewOverrides) private var previewOverrides

    func body(content: Content) -> some View {
        #if os(iOS)
        content.font(.title).foregroundStyle(.tint)
        #else
        // The section's glyph in the accent on a wash of it, as the sidebar marks the chosen
        // page and the iPhone list draws its glyphs: one branded tile (`IconTile`'s tinted look),
        // 32 pt, so it sits under the page title rather than outweighing it (r6).
        let increasedContrast = previewOverrides.increasedContrast ?? (systemContrast == .increased)
        let look = IconTileLook.look(.tinted, tint: tint)
        let shape = RoundedRectangle(cornerRadius: IconTileSize.large.radius, style: .continuous)
        content
            .font(PlainpostTokens.Typography.glyph(IconTileSize.large.glyphSize, weight: .medium))
            .foregroundStyle(look.glyph)
            .frame(width: IconTileSize.large.side, height: IconTileSize.large.side)
            .background { shape.fill(look.fill ?? .clear) }
            .overlay {
                if increasedContrast {
                    shape.strokeBorder(PlainpostTokens.Palette.primaryText.opacity(0.55), lineWidth: 2)
                }
            }
        #endif
    }
}
