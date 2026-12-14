import Foundation

/// A deliberately small, deterministic Markdown profile for authored mail.
/// HTML is created only when a message is rendered for delivery.
public enum MarkdownEmailRenderer {
    public static func canonicalize(_ markdown: String) -> String {
        markdown
            .replacingOccurrences(of: "\r\n", with: "\n")
            .replacingOccurrences(of: "\r", with: "\n")
            .split(separator: "\n", omittingEmptySubsequences: false)
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .joined(separator: "\n")
            .trimmingCharacters(in: .newlines)
    }

    public static func plainText(from markdown: String) -> String {
        let canonical = canonicalize(markdown)
        var lines: [String] = []
        var isCodeBlock = false
        for line in canonical.split(separator: "\n", omittingEmptySubsequences: false) {
            var value = String(line)
            if value.hasPrefix("```") {
                isCodeBlock.toggle()
                continue
            }
            if value.hasPrefix("> ") { value.removeFirst(2) }
            // A link's destination is kept as written: it is set aside (U+FFFF n U+FFFF) while
            // the markers are stripped, so a `*` or a backtick in it stays.
            var destinations: [String] = []
            value = replaceLinks(in: value) { label, url in
                destinations.append(url)
                return "\(label) <\u{FFFF}\(destinations.count - 1)\u{FFFF}>"
            }
            value = value.replacingOccurrences(of: "**", with: "")
            value = value.replacingOccurrences(of: "`", with: "")
            value = replacePattern(#"(?<!\*)\*([^*]+)\*"#, in: value, template: "$1")
            for (index, destination) in destinations.enumerated() {
                value = value.replacingOccurrences(of: "<\u{FFFF}\(index)\u{FFFF}>", with: "<\(destination)>")
            }
            lines.append(value)
        }
        return lines.joined(separator: "\n")
    }

    public static func html(from markdown: String) -> String {
        let canonical = canonicalize(markdown)
        var output: [String] = []
        var listKind: ListKind?
        var isCodeBlock = false

        func closeList() {
            if let activeListKind = listKind {
                output.append("</\(activeListKind.rawValue)>")
                listKind = nil
            }
        }

        // Lines with no blank between them are one paragraph, as in a quote: a single Return
        // is a line break, and only a blank line makes the wider paragraph gap.
        var paragraph: [String] = []

        func closeParagraph() {
            guard !paragraph.isEmpty else { return }
            output.append("<p>\(paragraph.joined(separator: "<br>\n"))</p>")
            paragraph = []
        }

        var quote: [(depth: Int, text: String)] = []

        func closeQuote() {
            guard !quote.isEmpty else { return }
            output.append(quoteHTML(quote))
            quote = []
        }

        for rawLine in canonical.split(separator: "\n", omittingEmptySubsequences: false) {
            let line = String(rawLine)
            if !isCodeBlock, let quoted = quoteLine(line) {
                closeParagraph()
                closeList()
                quote.append(quoted)
                continue
            }
            closeQuote()
            if line.hasPrefix("```") {
                closeParagraph()
                closeList()
                if isCodeBlock { output.append("</code></pre>") } else { output.append("<pre><code>") }
                isCodeBlock.toggle()
                continue
            }
            if isCodeBlock {
                output.append(escape(line))
                continue
            }
            if line.isEmpty {
                closeParagraph()
                closeList()
                continue
            }
            if let item = listItem(line) {
                closeParagraph()
                if listKind != item.kind {
                    closeList()
                    listKind = item.kind
                    output.append("<\(item.kind.rawValue)>")
                }
                output.append("<li>\(inlineHTML(item.text))</li>")
                continue
            }
            closeList()
            paragraph.append(inlineHTML(line))
        }
        closeParagraph()
        closeQuote()
        closeList()
        if isCodeBlock { output.append("</code></pre>") }
        return output.joined(separator: "\n")
    }

    private enum ListKind: String { case ul, ol }

    /// A quoted line's nesting depth and text: ">" or "> text", nested as "> > text" or ">> text".
    private static func quoteLine(_ line: String) -> (depth: Int, text: String)? {
        var rest = Substring(line)
        var depth = 0
        while rest.hasPrefix(">") {
            let after = rest.dropFirst()
            // ">text" with nothing between is not a quote marker.
            guard after.isEmpty || after.hasPrefix(" ") || after.hasPrefix(">") else { break }
            depth += 1
            rest = after.hasPrefix(" ") ? after.dropFirst() : after
        }
        return depth > 0 ? (depth, String(rest)) : nil
    }

    /// A run of quoted lines as one quote, the way mail clients send it: nested by depth, an
    /// empty quoted line starting a new paragraph, and the lines between kept apart. The text
    /// is someone else's, so it is escaped and nothing more.
    private static func quoteHTML(_ lines: [(depth: Int, text: String)]) -> String {
        let open = #"<blockquote type="cite" style="margin:0 0 0 0.8ex;border-left:1px solid #ccc;padding-left:1ex">"#
        var html = ""
        var depth = 0
        var paragraph: [String] = []

        func closeParagraph() {
            guard !paragraph.isEmpty else { return }
            html += "<p>\(paragraph.joined(separator: "<br>\n"))</p>"
            paragraph = []
        }

        for line in lines {
            if line.depth != depth {
                closeParagraph()
                while depth < line.depth { html += open; depth += 1 }
                while depth > line.depth { html += "</blockquote>"; depth -= 1 }
            }
            if line.text.isEmpty { closeParagraph() } else { paragraph.append(escape(line.text)) }
        }
        closeParagraph()
        html += String(repeating: "</blockquote>", count: depth)
        return html
    }

    private static func listItem(_ line: String) -> (kind: ListKind, text: String)? {
        if line.hasPrefix("- ") || line.hasPrefix("* ") {
            return (.ul, String(line.dropFirst(2)))
        }
        let expression = try? NSRegularExpression(pattern: #"^\d+\.\s+(.+)$"#)
        let range = NSRange(line.startIndex..., in: line)
        guard let match = expression?.firstMatch(in: line, range: range), let textRange = Range(match.range(at: 1), in: line) else {
            return nil
        }
        return (.ol, String(line[textRange]))
    }

    private static func inlineHTML(_ text: String) -> String {
        var value = escape(text)
        // A link's destination is taken verbatim: it is set aside as `<n>` (a `<` the escaped
        // line can't hold otherwise) while the emphasis and code passes run, so a `*` or a
        // backtick in it stays one, and it is escaped once, for the attribute.
        var destinations: [String] = []
        value = replaceLinks(in: value) { label, escapedURL in
            let url = unescape(escapedURL)
            guard allowedLink(url) else { return label }
            destinations.append(attributeEscape(url))
            return #"<a href="<\#(destinations.count - 1)>">\#(label)</a>"#
        }
        value = replacePattern(#"\*\*([^*]+)\*\*"#, in: value, template: "<strong>$1</strong>")
        value = replacePattern(#"(?<!\*)\*([^*]+)\*"#, in: value, template: "<em>$1</em>")
        value = replacePattern(#"`([^`]+)`"#, in: value, template: "<code>$1</code>")
        for (index, destination) in destinations.enumerated() {
            value = value.replacingOccurrences(of: "\"<\(index)>\"", with: "\"\(destination)\"")
        }
        return value
    }

    /// `escape` undone: the text as written.
    private static func unescape(_ value: String) -> String {
        value
            .replacingOccurrences(of: "&lt;", with: "<")
            .replacingOccurrences(of: "&gt;", with: ">")
            .replacingOccurrences(of: "&amp;", with: "&")
    }

    /// `value` escaped for a double-quoted HTML attribute.
    private static func attributeEscape(_ value: String) -> String {
        escape(value).replacingOccurrences(of: "\"", with: "&quot;")
    }

    private static func replaceLinks(in value: String, replacement: (String, String) -> String) -> String {
        let expression = try? NSRegularExpression(pattern: #"\[([^\]]+)\]\(([^\s)]+)\)"#)
        guard let expression else { return value }
        return replacingLinks(expression, in: value, replacement: replacement)
    }

    private static func replacingLinks(
        _ expression: NSRegularExpression,
        in value: String,
        replacement: (String, String) -> String
    ) -> String {
        var result = value
        let matches = expression.matches(in: value, range: NSRange(value.startIndex..., in: value)).reversed()
        for match in matches {
            guard let full = Range(match.range, in: result),
                  let labelRange = Range(match.range(at: 1), in: value),
                  let urlRange = Range(match.range(at: 2), in: value)
            else { continue }
            result.replaceSubrange(full, with: replacement(String(value[labelRange]), String(value[urlRange])))
        }
        return result
    }

    private static func replacePattern(_ pattern: String, in value: String, template: String) -> String {
        let expression = try? NSRegularExpression(pattern: pattern)
        return expression?.stringByReplacingMatches(in: value, range: NSRange(value.startIndex..., in: value), withTemplate: template) ?? value
    }

    private static func allowedLink(_ value: String) -> Bool {
        guard let components = URLComponents(string: value), let scheme = components.scheme?.lowercased() else {
            return false
        }
        return ["https", "http", "mailto"].contains(scheme)
    }

    private static func escape(_ value: String) -> String {
        value
            .replacingOccurrences(of: "&", with: "&amp;")
            .replacingOccurrences(of: "<", with: "&lt;")
            .replacingOccurrences(of: ">", with: "&gt;")
    }
}
