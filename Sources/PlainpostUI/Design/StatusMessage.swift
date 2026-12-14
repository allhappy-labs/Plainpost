import SwiftUI

/// A status message's size: `regular` under a form row or a field (a save result, a credential
/// check), `compact` inside a row or a small panel (a row's problem, a field hint).
public enum StatusMessageSize: Equatable, Sendable, CaseIterable {
    case regular, compact
}

/// One status line's look: the kind's glyph in its colour, and the words in it too, except an
/// info or neutral line, whose words stay secondary (only the outcome of something is coloured).
/// Pure, so one test covers both apps.
public struct StatusMessageLook: Equatable {
    public let glyph: Color
    public let text: Color
    public let font: Font
    public let spacing: CGFloat

    public static func look(_ kind: StatusKind, size: StatusMessageSize = .regular) -> StatusMessageLook {
        let text: Color = switch kind {
        case .error, .warning, .success: kind.color
        case .info, .neutral: PlainpostTokens.Palette.secondaryText
        }
        return .init(
            glyph: kind.color,
            text: text,
            font: size == .regular ? PlainpostTokens.Typography.callout : PlainpostTokens.Typography.footnote,
            spacing: size == .regular ? PlainpostTokens.Spacing.s : PlainpostTokens.Spacing.xs)
    }
}

/// The one small inline status line, on both apps: a settings save's result, a credential
/// check, a field's problem, a step's error. Its colour and glyph come from `kind` (which the
/// model publishes: `credentialSettingsMessageKind`, `accountDeletionMessageKind`, calendar's
/// `statusMessageKind`), never from the words. It wraps rather than truncates; the glyph is
/// decorative, so VoiceOver reads the words.
struct StatusMessage: View {
    let kind: StatusKind
    let text: String
    /// A glyph of the line's own ("lock.shield", "clock"); the kind's by default.
    var systemImage: String? = nil
    var showsGlyph = true
    var size: StatusMessageSize = .regular

    init(
        _ kind: StatusKind, _ text: String, systemImage: String? = nil, showsGlyph: Bool = true,
        size: StatusMessageSize = .regular
    ) {
        self.kind = kind
        self.text = text
        self.systemImage = systemImage
        self.showsGlyph = showsGlyph
        self.size = size
    }

    var body: some View {
        let look = StatusMessageLook.look(kind, size: size)
        HStack(alignment: .firstTextBaseline, spacing: look.spacing) {
            if showsGlyph {
                Image(systemName: systemImage ?? kind.systemImage)
                    .foregroundStyle(look.glyph)
                    .accessibilityHidden(true)
            }
            Text(text)
                .foregroundStyle(look.text)
                .fixedSize(horizontal: false, vertical: true)
        }
        .font(look.font)
        .accessibilityElement(children: .combine)
    }
}
