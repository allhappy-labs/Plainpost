import SwiftUI
#if canImport(UIKit)
import UIKit
#elseif canImport(AppKit)
import AppKit
#endif

/// A neutral palette with one accent, the environment's tint: Send, Stop and nothing else
/// wear it. Every colour adapts to light and dark mode.
enum ParleyStyle {
    /// The user's bubble and the suggestion buttons: a cool slate grey.
    static let slateFill = adaptive(light: 0xE7E9EE, dark: 0x3A404B)
    /// A pressed suggestion button.
    static let slatePressedFill = adaptive(light: 0xD8DBE2, dark: 0x4A5160)
    /// The composer's raised surface.
    static let fieldFill = adaptive(light: 0xFFFFFF, dark: 0x2C2C2F)
    static let fieldEdge = adaptive(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.08, darkAlpha: 0.10)
    /// A quiet capsule: the scope chip, a citation's disc.
    static let quietFill = adaptive(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.07, darkAlpha: 0.13)
    static let quietText = Color.secondary
    /// Send at rest, with nothing to send: a neutral grey circle (black 6% light, white 10%
    /// dark) with a tertiary arrow, as the host app's disabled primary is. A 40% accent circle
    /// read as broken in light (white on pale blue) and as enabled navy in dark.
    static let restFill = adaptive(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.06, darkAlpha: 0.10)
    /// The arrow on `restFill`: tertiary, so the circle reads as waiting, not as a control.
    static let restIcon = adaptive(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.30, darkAlpha: 0.32)
    static let cardFill = Color.secondary.opacity(0.12)
    static let cardRadius: CGFloat = 14
    static let bubbleRadius: CGFloat = 16
    /// A suggestion button's corners: a rounded rectangle, not a pill.
    static let chipRadius: CGFloat = 10
    static let spacing: CGFloat = 10
    /// Above an assistant reply that follows the user's question, and above the next question.
    static let turnSpacing: CGFloat = 18
    /// Between consecutive tool rows, so a run of steps reads as one group.
    static let toolStepSpacing: CGFloat = 2
    /// Between the last reply and the follow-up suggestions after it.
    static let followUpSpacing: CGFloat = 14
    /// Between the scope chip and the composer.
    static let composerSpacing: CGFloat = 8
    /// Above and below the empty state, so it never touches the header or the composer.
    static let emptyStatePadding: CGFloat = 16
    /// Extra space between a reply's lines, for an airy read. `MarkdownView` honours it;
    /// `MarkdownText` (replies with citations) sets each paragraph's own style and keeps its spacing.
    static let replyLineSpacing: CGFloat = 6
    static let rowFont = Font.callout
    /// A suggestion row's title: 13 pt on the Mac, the body size on the iPhone.
    #if os(macOS)
    static let suggestionRowFont = Font.system(size: 13)
    #else
    static let suggestionRowFont = Font.body
    #endif
    /// Between the last suggestion row and the composer field (with the composer's own 6 pt).
    static let suggestionsAboveComposer: CGFloat = 10
    /// Between the empty state's message and the suggestion rows under it.
    static let emptyToRowsSpacing: CGFloat = 14
    static let monoFont = Font.system(.caption, design: .monospaced)

    static func adaptive(light: UInt32, dark: UInt32, lightAlpha: CGFloat = 1, darkAlpha: CGFloat = 1) -> Color {
        #if canImport(UIKit)
        Color(uiColor: UIColor { traits in
            traits.userInterfaceStyle == .dark ? platform(dark, alpha: darkAlpha) : platform(light, alpha: lightAlpha)
        })
        #elseif canImport(AppKit)
        Color(nsColor: NSColor(name: nil) { appearance in
            appearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua ? platform(dark, alpha: darkAlpha) : platform(light, alpha: lightAlpha)
        })
        #endif
    }

    #if canImport(UIKit)
    private static func platform(_ hex: UInt32, alpha: CGFloat) -> UIColor {
        UIColor(red: CGFloat((hex >> 16) & 0xFF) / 255, green: CGFloat((hex >> 8) & 0xFF) / 255,
                blue: CGFloat(hex & 0xFF) / 255, alpha: alpha)
    }
    #elseif canImport(AppKit)
    private static func platform(_ hex: UInt32, alpha: CGFloat) -> NSColor {
        NSColor(srgbRed: CGFloat((hex >> 16) & 0xFF) / 255, green: CGFloat((hex >> 8) & 0xFF) / 255,
                blue: CGFloat(hex & 0xFF) / 255, alpha: alpha)
    }
    #endif
}
