import Foundation
import PlainpostCore
import SwiftUI

/// An open snippet picker: for a ";query" word being typed (`tokenRange` covers it, ";"
/// included), or from the snippets button or ⌘; (`tokenRange` nil: the snippet goes in at the
/// caret and replaces nothing).
struct ComposeSnippetSession: Equatable {
    var tokenRange: NSRange?
    var query: String
    /// The row Return picks.
    var highlighted: Int
    /// The caret, in the editor's coordinates, where the Mac and iPad show the picker.
    var anchor: CGRect?
}

/// Finds the ";query" word that ends at the caret.
enum ComposeSnippetTrigger {
    /// The longest query looked back for.
    static let maximumQueryLength = 40

    /// The ";" word ending at `caret` in `text`: ";" at the start of the text or after white
    /// space, then what's typed after it on the same line (which may hold spaces, but doesn't
    /// start with one). Nil when the caret isn't in one.
    static func token(in text: String, caret: Int) -> (range: NSRange, query: String)? {
        let source = text as NSString
        guard caret > 0, caret <= source.length else { return nil }
        var index = caret - 1
        while index >= 0, caret - index <= maximumQueryLength + 1 {
            let unit = source.character(at: index)
            if Self.isLineBreak(unit) { return nil }
            if unit == 0x3B { // ";"
                if index > 0, !Self.isWhitespace(source.character(at: index - 1)) { return nil }
                let query = source.substring(with: NSRange(location: index + 1, length: caret - index - 1))
                if query.first?.isWhitespace == true { return nil }
                return (NSRange(location: index, length: caret - index), query)
            }
            index -= 1
        }
        return nil
    }

    private static func isLineBreak(_ unit: unichar) -> Bool {
        unit == 0x0A || unit == 0x0D || unit == 0x2028 || unit == 0x2029
    }

    private static func isWhitespace(_ unit: unichar) -> Bool {
        unit == 0x20 || unit == 0x09 || unit == 0xA0 || isLineBreak(unit)
    }
}

/// Which templates a query finds: those whose name contains it, ignoring case and accents.
/// Names that start with it come first; otherwise most recently used first.
enum ComposeSnippetMatcher {
    /// `query` as typed, spaces included, so ";thank " still finds "Thank you" but
    /// ";thanks " finds nothing and the picker closes.
    static func matches(_ templates: [MailTemplate], query: String) -> [MailTemplate] {
        let ordered = MailTemplate.recentFirst(templates)
        guard !query.isEmpty else { return ordered }
        let options: String.CompareOptions = [.caseInsensitive, .diacriticInsensitive]
        let found = ordered.filter { $0.name.range(of: query, options: options) != nil }
        let prefixed = Set(found.filter { $0.name.range(of: query, options: options.union(.anchored)) != nil }.map(\.id))
        return found.filter { prefixed.contains($0.id) } + found.filter { !prefixed.contains($0.id) }
    }
}

/// The snippet picker's rows: the templates the query finds, the highlighted one first to
/// Return. A tap inserts. Opened from the snippets button it has a ✕, and with no templates it
/// is a calm hint closed the same way (or by the button again, Escape, or typing elsewhere).
/// iPhone shows it as a card above the keyboard; the Mac and iPad at the caret.
struct ComposeSnippetPicker: View {
    let controller: ComposeEditorController
    @ObservedObject var templates: SnippetsViewModel
    var maxHeight: CGFloat = 220

    var body: some View {
        if let session = controller.snippet {
            let matches = ComposeSnippetMatcher.matches(templates.templates, query: session.query)
            if matches.isEmpty {
                if session.tokenRange == nil {
                    HStack(alignment: .top, spacing: 12) {
                        Text(SnippetsViewModel.insertEmptyText)
                            .font(.footnote)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .fixedSize(horizontal: false, vertical: true)
                        Spacer(minLength: 0)
                        closeButton
                    }
                    .padding(.leading, 16)
                    .padding(.trailing, 10)
                    .padding(.vertical, 12)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("compose.snippet-picker")
                }
            } else {
                VStack(alignment: .leading, spacing: 0) {
                    if session.tokenRange == nil {
                        HStack {
                            Text("Snippets")
                                .font(PlainpostTokens.Typography.caption.weight(.medium))
                                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            Spacer(minLength: 0)
                            closeButton
                        }
                        .padding(.leading, 16)
                        .padding(.trailing, 10)
                        .padding(.top, 6)
                    }
                    ScrollViewReader { proxy in
                        ScrollView {
                            VStack(spacing: 2) {
                                ForEach(Array(matches.enumerated()), id: \.element.id) { index, template in
                                    row(template, isHighlighted: index == min(session.highlighted, matches.count - 1))
                                        .id(template.id)
                                }
                            }
                            .padding(6)
                        }
                        .frame(maxHeight: min(maxHeight, CGFloat(matches.count) * 52 + 12))
                        .onChange(of: session.highlighted) { _, index in
                            guard matches.indices.contains(index) else { return }
                            proxy.scrollTo(matches[index].id)
                        }
                    }
                }
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("compose.snippet-picker")
            }
        }
    }

    private var closeButton: some View {
        Button { controller.closeSnippetPicker() } label: {
            Image(systemName: "xmark")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs, weight: .semibold))
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .frame(width: 26, height: 26)
                .background(PlainpostTokens.Palette.softFill, in: Circle())
                .contentShape(Circle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Close Snippets")
        .accessibilityIdentifier("compose.snippet-picker.close")
    }

    private func row(_ template: MailTemplate, isHighlighted: Bool) -> some View {
        Button {
            controller.chooseSnippet(template)
        } label: {
            VStack(alignment: .leading, spacing: 2) {
                Text(template.name)
                    .font(.callout.weight(.medium))
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .lineLimit(1)
                let preview = Self.preview(template)
                if !preview.isEmpty {
                    Text(preview)
                        .font(.caption)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .lineLimit(1)
                }
            }
            .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
            .padding(.horizontal, 10)
            .background(isHighlighted ? PlainpostTokens.Palette.softFill : Color.clear,
                        in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(template.name)
        .accessibilityAddTraits(isHighlighted ? .isSelected : [])
        .accessibilityIdentifier("compose.snippet-picker.row.\(template.id)")
    }

    /// The body's first line with text, as a hint of what goes in.
    static func preview(_ template: MailTemplate) -> String {
        template.bodyMarkdown
            .split(whereSeparator: \.isNewline)
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .first { !$0.isEmpty } ?? ""
    }
}

/// The picker as a card at the caret, for the Mac and iPad editors.
struct ComposeSnippetPopover: View {
    let controller: ComposeEditorController
    let templates: SnippetsViewModel

    var body: some View {
        if let session = controller.snippet {
            let anchor = session.anchor ?? .zero
            ComposeSnippetPicker(controller: controller, templates: templates)
                .frame(width: 300)
                .background(PlainpostTokens.Palette.canvas, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
                .overlay(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous).strokeBorder(PlainpostTokens.Palette.hairline, lineWidth: 0.5))
                .shadow(color: .black.opacity(0.14), radius: 16, y: 6)
                .offset(x: max(0, anchor.minX - 12), y: anchor.maxY + 4)
                .onKeyPress(.escape) {
                    controller.closeSnippetPicker()
                    return .handled
                }
        }
    }
}
