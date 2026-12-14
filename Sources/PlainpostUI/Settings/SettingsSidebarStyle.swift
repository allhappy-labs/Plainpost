import SwiftUI

/// The settings sidebar's glyphs are the kit's `IconTile` in its `glyph` style: SF Symbols at
/// one size (16 pt) and one weight (regular, never the filled variant) in a fixed 20 × 20 box,
/// a wide one (Signatures' scribble) scaled to fit. On the Mac they are the main window's quiet
/// grey line icons; only the chosen row's wears the accent.
enum SettingsSymbols {
    /// A mail account's glyph, in the sidebar and on its page's header alike.
    static let account = "envelope"
}

/// An account row's subtitle ("Gmail", "Via Plainpost Sync"): every one alike, chosen row or
/// not. Mac: regular, secondary, 11 pt.
struct SettingsAccountSubtitle: View {
    let text: String

    var body: some View {
        Text(text)
            #if os(macOS)
            .font(PlainpostTokens.Typography.caption)
            // A fixed grey, not a hierarchical style: the selected row's emphasis turned those
            // white, so the subtitle outweighed the unselected rows' titles.
            .foregroundStyle(PlainpostTokens.Palette.secondaryIcon)
            .environment(\.backgroundProminence, .standard)
            #else
            .font(PlainpostTokens.Typography.caption)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            #endif
            .lineLimit(1)
    }
}

extension View {
    /// The Mac sidebar at the app's own sizes (13 pt rows, 15 pt glyphs), not the system's
    /// sidebar icon size, which drew 22 pt glyphs over 13 pt labels.
    func settingsSidebarRowSize() -> some View {
        #if os(macOS)
        environment(\.sidebarRowSize, .medium)
        #else
        self
        #endif
    }
}

/// An account row's "needs attention" mark, the same in the Mac sidebar and the iPhone list:
/// the form kit's attention glyph in its colour (`FormStatusKind.attention`).
struct SettingsAttentionMark: View {
    var body: some View {
        Image(systemName: FormStatusKind.attention.systemImage ?? "exclamationmark.triangle.fill")
            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s))
            .foregroundStyle(FormStatusKind.attention.color)
            .accessibilityLabel("Needs attention")
    }
}
