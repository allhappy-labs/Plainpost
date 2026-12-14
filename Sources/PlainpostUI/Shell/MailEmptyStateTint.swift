import SwiftUI

/// The tints empty lists use: the one accent, grey for the quiet lists, red only for Junk.
enum MailEmptyStateTint {
    static let mail = PlainpostTokens.Palette.accent
    static let done = PlainpostTokens.Palette.accent
    static let drafts = PlainpostTokens.Palette.accent
    static let starred = PlainpostTokens.Palette.accent
    static let muted = Color.gray
    static let reminders = PlainpostTokens.Palette.accent
    static let scheduled = PlainpostTokens.Palette.accent
    static let trash = Color.gray
    static let junk = PlainpostTokens.Palette.statusError
    static let neutral = PlainpostTokens.Palette.secondaryText
}
