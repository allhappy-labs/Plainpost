import SwiftUI

/// What a status message says about the outcome: its colour (`Palette.status…`) and glyph come
/// from this, never from matching the message's words. `neutral` is a passing line with no
/// outcome (a host's note, "Saved to Drafts"): grey, with the info glyph.
public enum StatusKind: Equatable, Sendable, CaseIterable {
    case error, warning, success, info, neutral

    public var color: Color {
        switch self {
        case .error: PlainpostTokens.Palette.statusError
        case .warning: PlainpostTokens.Palette.statusWarning
        case .success: PlainpostTokens.Palette.statusSuccess
        case .info: PlainpostTokens.Palette.statusInfo
        case .neutral: PlainpostTokens.Palette.secondaryText
        }
    }

    public var systemImage: String {
        switch self {
        case .error: "exclamationmark.circle.fill"
        case .warning: "exclamationmark.triangle.fill"
        case .success: "checkmark.circle.fill"
        case .info: "info.circle"
        case .neutral: "info.circle"
        }
    }
}
