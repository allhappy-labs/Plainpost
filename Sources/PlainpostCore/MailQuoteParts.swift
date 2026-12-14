import Foundation

/// Splits a compose body into what the person wrote and the quoted mail under it, so the
/// writing menu sends only the former to AI. A fresh reply's quote is added at send
/// (`ComposerViewModel.input`). A forward's message and a reopened draft's reply quote are
/// in the body itself.
public enum MailQuoteParts {
    /// The line `ComposerViewModel.prepareForward` writes above a forwarded message.
    public static let forwardMarker = "---------- Forwarded message ----------"

    /// Where quoted mail starts in `body`, as a UTF-16 offset (the unit of an editor's
    /// selection). Detection errs toward "quoted", since quoted mail must never reach AI.
    /// Quoted mail starts at the first of:
    /// - a forward's header line, or an Outlook-style "-----Original Message-----" line
    /// - a block of "From:" followed by "Sent:" or "Date:" and "To:" or "Subject:" lines, or
    ///   "Begin forwarded message:" over such a block
    /// - a reply's attribution line ("… wrote:") that ends in a colon and has a "> " quote under
    ///   it, with or without a blank line between, together with the "On …" line it wraps from
    /// - a "> " line that opens the body
    /// Attributions, markers and header labels are also recognised in German, French, Spanish,
    /// Italian, Dutch, Polish, Ukrainian and Russian (`MailQuoteVocabulary`), ignoring
    /// case. A line of prose that only looks like one, with no quote or header block behind
    /// it, stays the author's. Nil when `body` quotes nothing. Lines end with LF, CRLF or CR.
    public static func quoteStart(in body: String) -> Int? {
        let lines = lines(of: body)
        for (index, line) in lines.enumerated() {
            let trimmed = line.text
            if trimmed == forwardMarker || MailQuoteVocabulary.isMarkerLine(trimmed) { return line.offset }
            if MailQuoteVocabulary.isFromHeader(trimmed), hasMailHeaderBlock(after: index, in: lines) {
                return line.offset
            }
            if MailQuoteVocabulary.isForwardIntro(trimmed),
               let next = nextNonBlank(after: index, in: lines),
               MailQuoteVocabulary.isFromHeader(next.text),
               hasMailHeaderBlock(after: next.index, in: lines) {
                return line.offset
            }
            if trimmed.hasSuffix(":"), let next = nextNonBlank(after: index, in: lines), next.text.hasPrefix(">") {
                // An attribution starts the quote at its first line. Any other line before a quote
                // is the author's own sentence, and only the quote below it is quoted mail.
                let start = attributionStart(endingAt: index, in: lines)
                return start.map { lines[$0].offset } ?? lines[next.index].offset
            }
            if trimmed.hasPrefix(">"), lines[..<index].allSatisfy({ $0.text.isEmpty }) { return line.offset }
        }
        return nil
    }

    private struct Line {
        /// UTF-16 offset of the line in the body.
        let offset: Int
        /// The line without its terminator, and trimmed.
        let text: String
    }

    private static func lines(of body: String) -> [Line] {
        var lines: [Line] = []
        let source = body as NSString
        source.enumerateSubstrings(in: NSRange(location: 0, length: source.length), options: .byLines) { text, range, _, _ in
            lines.append(Line(offset: range.location, text: (text ?? "").trimmingCharacters(in: .whitespacesAndNewlines)))
        }
        return lines
    }

    private static func nextNonBlank(after index: Int, in lines: [Line]) -> (index: Int, text: String)? {
        guard let next = lines.indices.dropFirst(index + 1).first(where: { !lines[$0].text.isEmpty }) else { return nil }
        return (next, lines[next].text)
    }

    /// Whether the header lines under the "From:" line at `index` carry a date and a recipient
    /// or subject, as a forwarded or replied-to message's header block does.
    private static func hasMailHeaderBlock(after index: Int, in lines: [Line]) -> Bool {
        let block = lines[(index + 1)...].prefix(6).prefix { !$0.text.isEmpty }
        return MailQuoteVocabulary.isMailHeaderBlock(block.map(\.text))
    }

    /// The line an attribution that ends on `index` starts on, or nil when the line isn't one.
    /// The attribution is the colon-ending line itself, or the line directly before it when that
    /// one holds the verb and opens like an attribution with a date or address ("Am 26.09.2026
    /// um 09:00 schrieb Maria Chen" then "<maria@x.example>:"). A long one wraps over up to
    /// four lines, so this follows directly adjacent lines up to the one that opens it, but
    /// never into a plain sentence of the author's above.
    private static func attributionStart(endingAt index: Int, in lines: [Line]) -> Int? {
        let vocabulary = MailQuoteVocabulary.self
        if vocabulary.isAttribution(lines[index].text) { return openingLine(ofAttributionEndingAt: index, in: lines) }
        guard index > 0, !lines[index - 1].text.isEmpty else { return nil }
        let previous = lines[index - 1].text
        guard vocabulary.isAttribution(previous), vocabulary.opensAttribution(previous),
              vocabulary.hasSignal(previous) else { return nil }
        return index - 1
    }

    private static func openingLine(ofAttributionEndingAt index: Int, in lines: [Line]) -> Int {
        let vocabulary = MailQuoteVocabulary.self
        var start = index
        while true {
            let text = lines[start].text
            if vocabulary.opensAttribution(text), vocabulary.hasSignal(text) { return start }
            guard start > 0, index - start < 3, !lines[start - 1].text.isEmpty else { return start }
            // A line with an address in it is the middle of a wrapped attribution; a plain sentence
            // is the author's.
            guard vocabulary.hasAddress(lines[start - 1].text) || vocabulary.opensAttribution(lines[start - 1].text),
                  vocabulary.hasSignal(lines[start - 1].text) else { return start }
            start -= 1
        }
    }

    /// The text the person wrote (trimmed), and the quoted mail under it (verbatim), if any.
    public static func split(_ body: String) -> (authored: String, quoted: String?) {
        guard let start = quoteStart(in: body) else {
            return (body.trimmingCharacters(in: .whitespacesAndNewlines), nil)
        }
        let source = body as NSString
        return (
            source.substring(to: start).trimmingCharacters(in: .whitespacesAndNewlines),
            source.substring(from: start)
        )
    }

    /// What the person wrote in `body`, trimmed, without the quoted or forwarded mail under it:
    /// the whole body when nothing is quoted, and empty for a pure forward.
    public static func ownText(of body: String) -> String { split(body).authored }

    /// The body with `authored` above `quoted`, a blank line between them.
    public static func joined(authored: String, quoted: String?) -> String {
        guard let quoted else { return authored }
        return authored.isEmpty ? quoted : authored + "\n\n" + quoted
    }

    /// `rewritten` with the whitespace `original` had at its start and end, so a rewritten
    /// selection doesn't run into the text around it.
    public static func keepingEdges(of original: String, around rewritten: String) -> String {
        let leading = original.prefix { $0.isWhitespace }
        let trailing = String(original.reversed().prefix { $0.isWhitespace }.reversed())
        return String(leading) + rewritten.trimmingCharacters(in: .whitespacesAndNewlines) + trailing
    }
}
