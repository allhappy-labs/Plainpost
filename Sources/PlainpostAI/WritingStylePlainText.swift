import Foundation

/// A writing style as plain English: models answer in Markdown even when asked not to, and a
/// style learned before the prompt asked for plain text may still hold it.
public enum WritingStylePlainText {
    /// Drops headings, list markers, quote markers, bold, italics and code marks. Lines of one
    /// paragraph join with a space; paragraphs stay apart.
    public static func clean(_ text: String) -> String {
        var paragraphs: [String] = []
        var current: [String] = []
        func flush() {
            if !current.isEmpty { paragraphs.append(current.joined(separator: " ")) }
            current = []
        }
        for rawLine in text.components(separatedBy: .newlines) {
            var line = rawLine.trimmingCharacters(in: .whitespaces)
            if line.isEmpty { flush(); continue }
            if line.hasPrefix("#") { flush(); continue }
            line = line.replacingOccurrences(of: #"^(?:>\s*)+"#, with: "", options: .regularExpression)
            line = line.replacingOccurrences(of: #"^(?:[-*•+]|\d+[.)])\s+"#, with: "", options: .regularExpression)
            line = line.replacingOccurrences(of: "**", with: "").replacingOccurrences(of: "__", with: "")
            line = line.replacingOccurrences(of: "`", with: "")
            line = line.replacingOccurrences(of: #"(?<![\w*])\*([^*\n]+)\*(?![\w*])"#, with: "$1", options: .regularExpression)
            line = line.replacingOccurrences(of: #"(?<![\w_])_([^_\n]+)_(?![\w_])"#, with: "$1", options: .regularExpression)
            line = line.trimmingCharacters(in: .whitespaces)
            if !line.isEmpty { current.append(line) }
        }
        flush()
        return paragraphs.joined(separator: "\n\n")
    }
}
