import Foundation
import ParleyCore

/// How a reply's mentions of messages show. The model names a message by its alias, alone
/// ("m11"), in brackets ("[m11]") or as a list ("(m12, m13)"); the reader sees a numbered
/// citation for each, and the reply's cited messages are listed after it. Numbers count from
/// 1 in each reply, in the order the messages are first cited.
public struct AgentCitations: Sendable {
    /// What citation `number` of the message `id` reads as, e.g. a markdown link.
    public var cite: @Sendable (_ number: Int, _ id: String) -> String
    /// The list shown after a reply that cited `ids`, in number order; nil shows none.
    public var sources: @Sendable (_ ids: [String]) async -> ParleyBlock?

    public init(cite: @escaping @Sendable (_ number: Int, _ id: String) -> String,
                sources: @escaping @Sendable (_ ids: [String]) async -> ParleyBlock?) {
        self.cite = cite; self.sources = sources
    }

    // MARK: Finding mentions

    /// An alias: "m" and a number, not inside a longer word.
    private static let alias = #"(?<![A-Za-z0-9_])m\d+(?![A-Za-z0-9_])"#
    /// A list of aliases in parentheses, "(m12, m13 and m14)"; an alias in brackets, "[m11]";
    /// or an alias alone.
    private static let mention = try! NSRegularExpression(pattern: [
        #"\(\s*\[?m\d+\]?(?:\s*(?:,|;|&|and)\s*\[?m\d+\]?)*\s*\)"#,
        #"\[m\d+\]"#,
        alias,
    ].joined(separator: "|"))
    private static let aliasInside = try! NSRegularExpression(pattern: #"m\d+"#)
    /// The end of text that may still grow into a mention: an open list of aliases, an alias
    /// (or its "m", or "[m") at the very end, or a lone "[" whose alias is still to come.
    private static let unfinished = try! NSRegularExpression(
        pattern: #"(?:\(\s*(?:\[?m\d*\]?\s*(?:,|;|&|and|an|a)?\s*)*|\[?(?<![A-Za-z0-9_])m\d*|\[)\z"#
    )

    /// A model's own citation marker, e.g. "\u{E200}cite\u{E202}turn0\u{E201}", and any other
    /// private-use character: none of it means anything to the reader.
    private static let modelMarker = try! NSRegularExpression(pattern: "\u{E200}[^\u{E201}]*\u{E201}|[\u{E000}-\u{F8FF}]")

    static func withoutModelMarkers(_ text: String) -> String {
        modelMarker.stringByReplacingMatches(in: text, range: NSRange(location: 0, length: (text as NSString).length), withTemplate: "")
    }

    /// `text` with each mention of a message `resolve` knows replaced by its citations. A
    /// message keeps the number it was given earlier in the reply (`numbers`, by real ID);
    /// one cited for the first time gets the next number. Mentions `resolve` doesn't know stay
    /// as written.
    func cited(_ text: String, resolve: (String) -> String?, numbers: inout [String: Int]) -> String {
        let text = Self.withoutModelMarkers(text)
        let source = text as NSString
        var result = ""
        var last = 0
        for match in Self.mention.matches(in: text, range: NSRange(location: 0, length: source.length)) {
            let written = source.substring(with: match.range)
            let ids = Self.aliasInside.matches(in: written, range: NSRange(location: 0, length: (written as NSString).length))
                .compactMap { resolve((written as NSString).substring(with: $0.range)) }
            guard !ids.isEmpty else { continue }
            result += source.substring(with: NSRange(location: last, length: match.range.location - last))
            var seen: Set<String> = []
            for id in ids where seen.insert(id).inserted {
                let number = numbers[id] ?? (numbers.count + 1)
                numbers[id] = number
                result += cite(number, id)
            }
            last = match.range.location + match.range.length
        }
        result += source.substring(from: last)
        return result
    }

    /// Where the part of `text` that can be shown now ends: before an unfinished mention at
    /// its end, which waits for more text.
    static func settledLength(of text: String) -> Int {
        let source = text as NSString
        // A model's own citation marker still being written waits for its end, to be dropped whole.
        let open = source.range(of: "\u{E200}", options: .backwards)
        if open.location != NSNotFound,
           source.range(of: "\u{E201}", range: NSRange(location: open.location, length: source.length - open.location)).location == NSNotFound {
            return open.location
        }
        guard let match = unfinished.firstMatch(in: text, range: NSRange(location: 0, length: source.length)),
              match.range.length > 0 else { return source.length }
        return match.range.location
    }
}

/// The citing step of a reply's text as it streams: shows what is settled, cited, and holds
/// back a mention that may still be growing ("m1" that becomes "m12").
struct CitingText {
    let citations: AgentCitations
    private var held = ""
    /// Each cited message's number in this reply, by real ID.
    private(set) var numbers: [String: Int] = [:]

    init(citations: AgentCitations) { self.citations = citations }

    /// The cited text of `chunk` that can show now.
    mutating func add(_ chunk: String, resolve: (String) -> String?) -> String {
        held += chunk
        let settled = AgentCitations.settledLength(of: held)
        let ready = (held as NSString).substring(to: settled)
        held = (held as NSString).substring(from: settled)
        return citations.cited(ready, resolve: resolve, numbers: &numbers)
    }

    /// Everything still held back, cited: at the end of the reply or before a tool runs.
    mutating func flush(resolve: (String) -> String?) -> String {
        defer { held = "" }
        return citations.cited(held, resolve: resolve, numbers: &numbers)
    }

    /// The cited messages' IDs, in number order.
    var citedIDs: [String] { numbers.sorted { $0.value < $1.value }.map(\.key) }
}
