import Foundation
import SwiftUI

enum MarkdownEditorCommand {
    case bold, italic, bulletList, numberedList, link, quote, code
}

struct MarkdownEditorFormattingResult: Equatable {
    let markdown: String
    let selection: NSRange
}

/// A non-empty selection in the editor, with the text it was read from so a later
/// replacement can check nothing moved.
struct MarkdownEditorSelection: Equatable {
    let text: String
    let range: NSRange
    let source: String
}

enum MarkdownEditorFormatting {
    static func apply(
        _ command: MarkdownEditorCommand,
        to markdown: String,
        selection: NSRange
    ) -> MarkdownEditorFormattingResult {
        let source = markdown as NSString
        let safeLocation = min(max(selection.location, 0), source.length)
        let safeLength = min(max(selection.length, 0), source.length - safeLocation)
        let range = NSRange(location: safeLocation, length: safeLength)
        let selected = source.substring(with: range)

        switch command {
        case .bold:
            return wrap(selected, prefix: "**", suffix: "**", placeholder: "bold text", range: range, source: source)
        case .italic:
            return wrap(selected, prefix: "*", suffix: "*", placeholder: "italic text", range: range, source: source)
        case .code:
            return wrap(selected, prefix: "`", suffix: "`", placeholder: "code", range: range, source: source)
        case .link:
            let label = selected.isEmpty ? "link text" : selected
            let replacement = "[\(label)](https://)"
            return replace(source, range: range, with: replacement, selection: NSRange(location: range.location + label.count + 3, length: 8))
        case .bulletList:
            return toggleLines(prefix: "- ", markdown: source, selection: range)
        case .numberedList:
            return toggleNumberedLines(markdown: source, selection: range)
        case .quote:
            return toggleLines(prefix: "> ", markdown: source, selection: range)
        }
    }

    /// The text `range` selects in `markdown`, clamped to it; nil when that is empty or only
    /// whitespace. `range` counts UTF-16 units, as NSTextView does.
    static func selection(in markdown: String, range: NSRange) -> MarkdownEditorSelection? {
        let source = markdown as NSString
        let location = min(max(range.location, 0), source.length)
        let length = min(max(range.length, 0), source.length - location)
        let clamped = NSRange(location: location, length: length)
        let text = source.substring(with: clamped)
        guard !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return nil }
        return MarkdownEditorSelection(text: text, range: clamped, source: markdown)
    }

    /// `selection.source` with `replacement` in place of the selection, which then selects it.
    static func replacing(_ selection: MarkdownEditorSelection, with replacement: String) -> MarkdownEditorFormattingResult {
        replace(
            selection.source as NSString,
            range: selection.range,
            with: replacement,
            selection: NSRange(location: selection.range.location, length: (replacement as NSString).length)
        )
    }

    private static func wrap(
        _ selected: String,
        prefix: String,
        suffix: String,
        placeholder: String,
        range: NSRange,
        source: NSString
    ) -> MarkdownEditorFormattingResult {
        let content = selected.isEmpty ? placeholder : selected
        if selected.hasPrefix(prefix), selected.hasSuffix(suffix), selected.count >= prefix.count + suffix.count {
            let unwrapped = String(selected.dropFirst(prefix.count).dropLast(suffix.count))
            return replace(source, range: range, with: unwrapped, selection: NSRange(location: range.location, length: (unwrapped as NSString).length))
        }
        let replacement = "\(prefix)\(content)\(suffix)"
        return replace(source, range: range, with: replacement, selection: NSRange(location: range.location + prefix.count, length: (content as NSString).length))
    }

    private static func toggleLines(prefix: String, markdown: NSString, selection: NSRange) -> MarkdownEditorFormattingResult {
        let lineRange = markdown.lineRange(for: selection)
        let lines = markdown.substring(with: lineRange).split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        let hasPrefix = lines.allSatisfy { $0.hasPrefix(prefix) || $0.isEmpty }
        let replacement = lines.map { line in
            hasPrefix && line.hasPrefix(prefix) ? String(line.dropFirst(prefix.count)) : (line.isEmpty ? line : prefix + line)
        }.joined(separator: "\n")
        return replace(markdown, range: lineRange, with: replacement, selection: NSRange(location: lineRange.location, length: (replacement as NSString).length))
    }

    private static func toggleNumberedLines(markdown: NSString, selection: NSRange) -> MarkdownEditorFormattingResult {
        let lineRange = markdown.lineRange(for: selection)
        let lines = markdown.substring(with: lineRange).split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        let expression = try? NSRegularExpression(pattern: #"^\d+\.\s+"#)
        let numbered = lines.allSatisfy { line in
            line.isEmpty || expression?.firstMatch(in: line, range: NSRange(line.startIndex..., in: line)) != nil
        }
        let replacement = lines.enumerated().map { index, line in
            guard !line.isEmpty else { return line }
            if numbered, let expression {
                return expression.stringByReplacingMatches(in: line, range: NSRange(line.startIndex..., in: line), withTemplate: "")
            }
            return "\(index + 1). \(line)"
        }.joined(separator: "\n")
        return replace(markdown, range: lineRange, with: replacement, selection: NSRange(location: lineRange.location, length: (replacement as NSString).length))
    }

    private static func replace(_ source: NSString, range: NSRange, with replacement: String, selection: NSRange) -> MarkdownEditorFormattingResult {
        MarkdownEditorFormattingResult(
            markdown: source.replacingCharacters(in: range, with: replacement),
            selection: selection
        )
    }
}

/// The body's formatting keys while the editor has the keyboard, whether or not the formatting
/// row shows: ⌘B bold, ⌘I italic, ⇧⌘7 numbered list, ⇧⌘8 bullet list, ⇧⌘9 quote. Keys are read
/// with ⌘ applied, as menus read them, so a Cyrillic layout's ⌘И is still ⌘B.
enum MarkdownEditorShortcut {
    static func command(key: String?, command: Bool, shift: Bool, option: Bool = false, control: Bool = false) -> MarkdownEditorCommand? {
        guard command, !option, !control, let key = key?.lowercased() else { return nil }
        switch (key, shift) {
        case ("b", false): return .bold
        case ("i", false): return .italic
        case ("7", true): return .numberedList
        case ("8", true): return .bulletList
        case ("9", true): return .quote
        default: return nil
        }
    }

    /// The key shown in a tooltip.
    static func label(for command: MarkdownEditorCommand) -> String? {
        switch command {
        case .bold: "⌘B"
        case .italic: "⌘I"
        case .numberedList: "⇧⌘7"
        case .bulletList: "⇧⌘8"
        case .quote: "⇧⌘9"
        case .code, .link: nil
        }
    }

    static func help(_ title: String, _ command: MarkdownEditorCommand) -> String {
        label(for: command).map { "\(title) (\($0))" } ?? title
    }
}

/// The body's formatting tools: a transparent row of grey glyphs above the text (primary on
/// hover). Hidden until "Aa" in the footer asks for it; the keys work either way. No band, so
/// the card stays one surface.
struct MarkdownFormattingToolbar: View {
    let controller: ComposeEditorController

    var body: some View {
        HStack(spacing: 2) {
            command(.bold, image: "bold", help: "Bold")
            command(.italic, image: "italic", help: "Italic")
            divider
            command(.bulletList, image: "list.bullet", help: "Bullet list")
            command(.numberedList, image: "list.number", help: "Numbered list")
            command(.quote, image: "text.quote", help: "Quote")
            command(.code, image: "chevron.left.forwardslash.chevron.right", help: "Inline code")
            divider
            command(.link, image: "link", help: "Link")
            Spacer()
        }
        // The first glyph's ink lines up with the text under it; the frame stays inside the editor's margin.
        .padding(.leading, -2)
        .padding(.trailing, 4)
        .frame(height: 28)
        .accessibilityIdentifier("compose.formatting")
    }

    private var divider: some View {
        Rectangle().fill(PlainpostTokens.Palette.hairline).frame(width: 1, height: 14).padding(.horizontal, 4)
    }

    private func command(_ command: MarkdownEditorCommand, image: String, help: String) -> some View {
        Button { controller.apply(command) } label: {
            Image(systemName: image)
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m))
                .frame(width: 26, height: 26)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plainpostIcon(.none))
        .help(MarkdownEditorShortcut.help(help, command))
        .accessibilityLabel(help)
    }
}
