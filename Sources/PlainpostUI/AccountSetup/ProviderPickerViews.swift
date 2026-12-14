import SwiftUI

/// The provider picker's look, shared by the Mac and the iPhone: the brand marks and the
/// provider cards.
extension EmailFirstSetupModel.Provider {
    var name: String {
        switch self {
        case .google: EmailFirstSetupCopy.googleName
        case .microsoft: EmailFirstSetupCopy.microsoftName
        case .other: EmailFirstSetupCopy.otherName
        }
    }

    var providers: String {
        switch self {
        case .google: EmailFirstSetupCopy.googleProviders
        case .microsoft: EmailFirstSetupCopy.microsoftProviders
        case .other: EmailFirstSetupCopy.otherProviders
        }
    }

    var placeholder: String {
        switch self {
        case .google: EmailFirstSetupCopy.googlePlaceholder
        case .microsoft: EmailFirstSetupCopy.microsoftPlaceholder
        case .other: EmailFirstSetupCopy.emailPlaceholder
        }
    }
}

/// A provider's mark on a rounded tile.
struct ProviderMark: View {
    let provider: EmailFirstSetupModel.Provider
    var size: CGFloat = 40

    var body: some View {
        ZStack {
            switch provider {
            case .google:
                tile(.white)
                GoogleGlyph().frame(width: size * 0.5, height: size * 0.5)
            case .microsoft:
                tile(.white)
                MicrosoftGlyph().frame(width: size * 0.46, height: size * 0.46)
            case .other:
                RoundedRectangle(cornerRadius: size * 0.26, style: .continuous)
                    .fill(PlainpostTokens.Palette.accent.opacity(0.14))
                Image(systemName: "at")
                    .font(PlainpostTokens.Typography.glyph(size * 0.42, weight: .semibold))
                    .foregroundStyle(PlainpostTokens.Palette.accent)
            }
        }
        .frame(width: size, height: size)
        .accessibilityHidden(true)
    }

    private func tile(_ color: Color) -> some View {
        RoundedRectangle(cornerRadius: size * 0.26, style: .continuous)
            .fill(color)
            .overlay(
                RoundedRectangle(cornerRadius: size * 0.26, style: .continuous)
                    .strokeBorder(Color.black.opacity(0.08), lineWidth: 1))
            .shadow(color: .black.opacity(0.08), radius: 1.5, y: 1)
    }
}

/// Google's four-colour G, drawn: a ring in four arcs and the blue bar.
struct GoogleGlyph: View {
    private static let blue = Color(red: 66 / 255, green: 133 / 255, blue: 244 / 255)
    private static let green = Color(red: 52 / 255, green: 168 / 255, blue: 83 / 255)
    private static let yellow = Color(red: 251 / 255, green: 188 / 255, blue: 5 / 255)
    private static let red = Color(red: 234 / 255, green: 67 / 255, blue: 53 / 255)

    var body: some View {
        GeometryReader { proxy in
            let side = min(proxy.size.width, proxy.size.height)
            let line = side * 0.2
            let ring = Circle().inset(by: line / 2)
            ZStack {
                ring.trim(from: 0, to: 0.125).stroke(Self.blue, lineWidth: line)
                ring.trim(from: 0.125, to: 0.375).stroke(Self.green, lineWidth: line)
                ring.trim(from: 0.375, to: 0.6).stroke(Self.yellow, lineWidth: line)
                ring.trim(from: 0.6, to: 0.875).stroke(Self.red, lineWidth: line)
                Rectangle()
                    .fill(Self.blue)
                    .frame(width: side / 2, height: line)
                    .offset(x: side / 4)
            }
            .frame(width: side, height: side)
        }
        .aspectRatio(1, contentMode: .fit)
    }
}

/// Microsoft's four squares.
struct MicrosoftGlyph: View {
    var body: some View {
        GeometryReader { proxy in
            let side = min(proxy.size.width, proxy.size.height)
            let gap = side / 11
            let square = (side - gap) / 2
            VStack(spacing: gap) {
                HStack(spacing: gap) {
                    Rectangle().fill(Color(red: 242 / 255, green: 80 / 255, blue: 34 / 255))
                    Rectangle().fill(Color(red: 127 / 255, green: 186 / 255, blue: 0))
                }
                HStack(spacing: gap) {
                    Rectangle().fill(Color(red: 0, green: 164 / 255, blue: 239 / 255))
                    Rectangle().fill(Color(red: 1, green: 185 / 255, blue: 0))
                }
            }
            .frame(width: square * 2 + gap, height: square * 2 + gap)
        }
        .aspectRatio(1, contentMode: .fit)
    }
}

/// One row of the picker: the mark, the provider and what it covers, a chevron.
struct ProviderCard: View {
    let provider: EmailFirstSetupModel.Provider
    let action: () -> Void
    @Environment(\.dynamicTypeSize) private var typeSize

    var body: some View {
        Button(action: action) {
            // At accessibility sizes the lines wrap: the tile stays with the name, at the top.
            HStack(alignment: typeSize.isAccessibilitySize ? .top : .center, spacing: PlainpostTokens.Spacing.m) {
                ProviderMark(provider: provider)
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    Text(provider.name)
                        .font(PlainpostTokens.Typography.headline)
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    Text(provider.providers)
                        .font(PlainpostTokens.Typography.callout)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .fixedSize(horizontal: false, vertical: true)
                }
                Spacer(minLength: PlainpostTokens.Spacing.s)
                Image(systemName: "chevron.right")
                    .font(PlainpostTokens.Typography.footnote.weight(.semibold))
                    .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
            }
            .padding(.horizontal, PlainpostTokens.Spacing.l)
            .padding(.vertical, PlainpostTokens.Spacing.m)
            .frame(maxWidth: .infinity, alignment: .leading)
            .contentShape(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
        }
        .buttonStyle(.selectableCard())
        .accessibilityLabel("\(provider.name), \(provider.providers)")
        .accessibilityIdentifier("setup.provider.\(provider.rawValue)")
    }
}
