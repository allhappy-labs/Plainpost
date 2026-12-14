import SwiftUI

/// An icon tile's look:
/// - `tinted`: the glyph in its tint on a 12% wash of it (a settings row's icon).
/// - `filled`: a white glyph on the solid tint (a toggle row's icon, an Ask block's kind).
/// - `glyph`: the glyph alone in the tile's box, grey, the accent while selected (the settings
///   sidebar's line icons).
public enum IconTileStyle: Equatable, Sendable {
    case tinted, filled, glyph(isSelected: Bool)
}

/// An icon tile's size: small 20 · regular 28 · large 32, each with one glyph size.
public enum IconTileSize: Equatable, Sendable, CaseIterable {
    case small, regular, large

    public var side: CGFloat {
        switch self {
        case .small: 20
        case .regular: 28
        case .large: 32
        }
    }

    public var glyphSize: CGFloat {
        switch self {
        case .small: PlainpostTokens.Metrics.Glyph.xs
        case .regular, .large: PlainpostTokens.Metrics.Glyph.m
        }
    }

    public var radius: CGFloat { self == .small ? PlainpostTokens.Radius.tag : PlainpostTokens.Radius.control }
}

/// One tile's colours. Pure, so one test covers both apps.
public struct IconTileLook: Equatable {
    public let glyph: Color
    public let fill: Color?

    /// A tinted tile's wash.
    public static let tintOpacity: Double = 0.12

    public static func look(_ style: IconTileStyle, tint: Color) -> IconTileLook {
        switch style {
        case .tinted: .init(glyph: tint, fill: tint.opacity(tintOpacity))
        case .filled: .init(glyph: PlainpostTokens.Palette.onAccent, fill: tint)
        case .glyph(let isSelected):
            .init(glyph: isSelected ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.secondaryText, fill: nil)
        }
    }
}

/// The one tinted-glyph tile: an SF Symbol centred in a rounded square of `size`.
struct IconTile: View {
    let symbol: String
    var tint: Color = PlainpostTokens.Palette.accent
    var size: IconTileSize = .regular
    var style: IconTileStyle = .tinted

    var body: some View {
        let look = IconTileLook.look(style, tint: tint)
        switch style {
        case .glyph:
            #if os(macOS)
            // Every glyph fits the same box (a wide one, Signatures' scribble, scaled to match)
            // at one weight, never the filled variant.
            Image(systemName: symbol)
                .resizable()
                .symbolRenderingMode(.monochrome)
                .scaledToFit()
                .symbolVariant(.none)
                .font(PlainpostTokens.Typography.glyph(size.side - 4))
                .foregroundStyle(look.glyph)
                .frame(maxWidth: size.side - 2, maxHeight: size.side - 4)
                .frame(width: size.side, height: size.side, alignment: .center)
            #else
            // The iPhone's lists size and tint their own row icons.
            Image(systemName: symbol)
            #endif
        case .tinted, .filled:
            Image(systemName: symbol)
                .font(PlainpostTokens.Typography.glyph(size.glyphSize, weight: style == .filled ? .semibold : .medium))
                .foregroundStyle(look.glyph)
                .frame(width: size.side, height: size.side)
                .background(look.fill ?? .clear, in: RoundedRectangle(cornerRadius: size.radius, style: .continuous))
                .accessibilityHidden(true)
        }
    }
}
