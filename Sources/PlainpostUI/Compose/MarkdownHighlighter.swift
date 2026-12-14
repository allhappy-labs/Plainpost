import Foundation
import SwiftUI
#if os(macOS)
import AppKit
typealias ComposePlatformFont = NSFont
typealias ComposePlatformColor = NSColor
#else
import UIKit
typealias ComposePlatformFont = UIFont
typealias ComposePlatformColor = UIColor
#endif

/// Shows the body's Markdown as you type it: **bold**, *italic*, `code` and links. An edit
/// re-styles only the paragraph it touched (`paragraphRange(for:)` of the edited range); loading
/// or replacing the text styles all of it. No style reaches across a line break, so styling one
/// paragraph gives the same result as styling the whole text.
enum MarkdownHighlighter {
    struct Style {
        var font: ComposePlatformFont
        var boldFont: ComposePlatformFont
        var italicFont: ComposePlatformFont
        var codeFont: ComposePlatformFont
        var textColor: ComposePlatformColor
        var linkColor: ComposePlatformColor
        /// AI text waiting for Keep or Undo.
        var ghostColor: ComposePlatformColor

        /// Extra space between lines, for a calm, readable body.
        var lineSpacing: CGFloat = 0

        var baseAttributes: [NSAttributedString.Key: Any] {
            guard lineSpacing > 0 else { return [.font: font, .foregroundColor: textColor] }
            let paragraph = NSMutableParagraphStyle()
            paragraph.lineSpacing = lineSpacing
            return [.font: font, .foregroundColor: textColor, .paragraphStyle: paragraph]
        }

        @MainActor
        static var composer: Style {
            #if os(macOS)
            let size = PlainpostTokens.Typography.composeBodySize
            let font = NSFont.systemFont(ofSize: size)
            return Style(
                font: font,
                boldFont: .boldSystemFont(ofSize: size),
                italicFont: NSFontManager.shared.convert(font, toHaveTrait: .italicFontMask),
                codeFont: .monospacedSystemFont(ofSize: size - 1, weight: .regular),
                textColor: NSColor(PlainpostTokens.Palette.primaryText),
                linkColor: NSColor(PlainpostTokens.Palette.accent),
                ghostColor: NSColor(PlainpostTokens.Palette.tertiaryText)
            )
            #else
            let size = ComposeUITextView.bodyFontSize
            let font = UIFont.systemFont(ofSize: size)
            let italic = font.fontDescriptor.withSymbolicTraits(.traitItalic).map { UIFont(descriptor: $0, size: size) } ?? font
            return Style(
                font: font,
                boldFont: .boldSystemFont(ofSize: size),
                italicFont: italic,
                codeFont: .monospacedSystemFont(ofSize: size - 1, weight: .regular),
                textColor: .label,
                linkColor: UIColor(PlainpostTokens.Palette.accent),
                ghostColor: .tertiaryLabel,
                lineSpacing: ComposeUITextView.bodyLineSpacing
            )
            #endif
        }
    }

    private static let bold = try! NSRegularExpression(pattern: #"\*\*([^*\n\r\x{2028}\x{2029}]+)\*\*"#)
    private static let italic = try! NSRegularExpression(pattern: #"(?<!\*)\*([^*\n\r\x{2028}\x{2029}]+)\*"#)
    private static let code = try! NSRegularExpression(pattern: #"`([^`\n\r\x{2028}\x{2029}]+)`"#)
    private static let link = try! NSRegularExpression(pattern: #"\[([^\]\n\r\x{2028}\x{2029}]+)\]\((https?://[^\s)]+)\)"#)

    /// Styles the whole text: on load, and when the text is replaced.
    static func highlightAll(_ text: NSMutableAttributedString, style: Style) {
        highlight(text, in: NSRange(location: 0, length: text.length), style: style)
    }

    /// Styles the paragraphs `editedRange` (in the text as it is after the edit) touches.
    static func highlightEdit(_ text: NSMutableAttributedString, editedRange: NSRange, style: Style) {
        let length = text.length
        let location = min(max(editedRange.location, 0), length)
        let clamped = NSRange(location: location, length: min(max(editedRange.length, 0), length - location))
        highlight(text, in: (text.string as NSString).paragraphRange(for: clamped), style: style)
    }

    static func highlight(_ text: NSMutableAttributedString, in range: NSRange, style: Style) {
        guard range.length > 0 || text.length == 0 else { return }
        let string = text.string
        text.beginEditing()
        text.setAttributes(style.baseAttributes, range: range)
        for match in bold.matches(in: string, range: range) {
            text.addAttribute(.font, value: style.boldFont, range: match.range)
        }
        for match in italic.matches(in: string, range: range) {
            text.addAttribute(.font, value: style.italicFont, range: match.range)
        }
        for match in code.matches(in: string, range: range) {
            text.addAttribute(.font, value: style.codeFont, range: match.range)
        }
        for match in link.matches(in: string, range: range) {
            text.addAttribute(.foregroundColor, value: style.linkColor, range: match.range)
        }
        text.endEditing()
    }
}
