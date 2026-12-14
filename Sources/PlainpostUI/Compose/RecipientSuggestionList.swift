import SwiftUI

/// The people a recipient field offers for what's typed, best first: a grey initial, the name,
/// and the address with when they were last mailed ("emailed 2d ago"). The first row is what
/// Return or a comma accepts, so it sits on a subtle highlight.
struct RecipientSuggestionList: View {
    let suggestions: [RecipientSuggestion]
    let choose: (RecipientSuggestion) -> Void
    var now = Date()
    /// The row the keys are on.
    var highlighted = 0
    /// Inline in a form, a row's highlight reaches past the text column into the margin. In a
    /// floating dropdown it stays inside the panel, inset from its edge.
    var isFloating = false

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
            ForEach(Array(suggestions.enumerated()), id: \.element.id) { index, suggestion in
                Button { choose(suggestion) } label: { row(suggestion, isTop: index == highlighted) }
                    .buttonStyle(.plain)
                    .accessibilityLabel(suggestion.name.map { "\($0), \(suggestion.address)" } ?? suggestion.address)
                    .accessibilityHint(index == 0 ? "Return adds this person" : "")
                    .accessibilityIdentifier("compose.suggestion.\(suggestion.id)")
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("composer.recipient-suggestions")
    }

    private func row(_ suggestion: RecipientSuggestion, isTop: Bool) -> some View {
        HStack(spacing: PlainpostTokens.Spacing.m) {
            RecipientAvatar(initial: Self.initial(of: suggestion), diameter: Self.avatarSize)
            VStack(alignment: .leading, spacing: 1) {
                Text(suggestion.name ?? suggestion.address)
                    .font(PlainpostTokens.Typography.body)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .lineLimit(1)
                Text(detail(suggestion))
                    .font(.footnote)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .lineLimit(1)
            }
            Spacer(minLength: 0)
        }
        .padding(.horizontal, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
        .padding(.vertical, 7)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(isTop ? PlainpostTokens.Palette.softFill : Color.clear,
                    in: RoundedRectangle(cornerRadius: isFloating ? PlainpostTokens.Radius.control : PlainpostTokens.Radius.card,
                                         style: .continuous))
        .padding(.horizontal, isFloating ? 0 : -10)
        .contentShape(Rectangle())
    }

    private static var avatarSize: CGFloat {
        #if os(macOS)
        26
        #else
        34
        #endif
    }

    private func detail(_ suggestion: RecipientSuggestion) -> String {
        let hint = suggestion.hint(now: now) ?? (suggestion.source == .contact ? "Contacts" : "from your mail")
        return suggestion.name == nil ? hint : "\(suggestion.address) · \(hint)"
    }

    private static func initial(of suggestion: RecipientSuggestion) -> String {
        RecipientToken(address: suggestion.address, name: suggestion.name).initial
    }
}

/// A round grey initial, the suggestions' stand-in for a photo.
struct RecipientAvatar: View {
    let initial: String
    var diameter: CGFloat = 20
    var isInvalid = false

    var body: some View {
        Text(initial)
            .font(PlainpostTokens.Typography.glyph(diameter * 0.42, weight: .medium))
            .foregroundStyle(isInvalid ? PlainpostTokens.Palette.statusError : PlainpostTokens.Palette.secondaryText)
            .frame(width: diameter, height: diameter)
            .background(PlainpostTokens.Palette.softFill, in: Circle())
            .accessibilityHidden(true)
    }
}
