import Foundation

public enum EmailBodyKind: String, Equatable, Sendable {
    case plainText = "plain_text"
    case html
}

public enum EmailBodyInput: Equatable, Sendable {
    case plainText(String)
    case html(String)
}

public struct RenderedEmailBody: Equatable, Sendable {
    public let kind: EmailBodyKind
    public let safeText: String
    public let safeHTML: String?
    public let blockedRemoteImageURLs: [String]

    public init(kind: EmailBodyKind, safeText: String, safeHTML: String? = nil, blockedRemoteImageURLs: [String]) {
        self.kind = kind
        self.safeText = safeText
        self.safeHTML = safeHTML
        self.blockedRemoteImageURLs = blockedRemoteImageURLs
    }

    /// Whether a reader has anything to show: text, or for HTML an image, drawing or
    /// background. A subject-only message (Gmail sends `<div dir="ltr"><br></div>`) has none,
    /// and neither has one whose only image is a tracking pixel. What a sender's stylesheet
    /// hides only the rendered page knows: the reader's height script reports such a page as
    /// blank (`HTMLMessageDocument.heightObserverScript`).
    public var hasVisibleContent: Bool {
        let blank = CharacterSet.whitespacesAndNewlines
            .union(CharacterSet(charactersIn: "\u{200B}\u{200C}\u{200D}\u{2060}\u{FEFF}"))
        if !safeText.unicodeScalars.allSatisfy(blank.contains) { return true }
        guard kind == .html, let safeHTML else { return false }
        let range = NSRange(safeHTML.startIndex..<safeHTML.endIndex, in: safeHTML)
        let markup = Self.trackingPixelRegex?.stringByReplacingMatches(
            in: safeHTML, range: range, withTemplate: ""
        ) ?? safeHTML
        return Self.visualMarkupRegex?.firstMatch(
            in: markup,
            range: NSRange(markup.startIndex..<markup.endIndex, in: markup)
        ) != nil
    }

    /// An image that declares itself at most 2 px wide or tall, by attribute or style (not a
    /// `border-width` or `max-height`).
    private static let trackingPixelRegex = try? NSRegularExpression(
        pattern: #"(?is)<img\b[^>]*?(?<![-\w])(?:width|height)\s*[=:]\s*["']?\s*[0-2](?:\.\d+)?(?:px)?(?![\d.%])[^>]*>"#
    )

    private static let visualMarkupRegex = try? NSRegularExpression(
        pattern: #"(?i)<(img|svg|video|audio|picture|canvas|hr|input|button|select|textarea)\b|\bbackground(-image)?\s*[:=]"#
    )
}

public enum EmailBodyRenderer {
    private static let remoteImageRegex = try? NSRegularExpression(
        pattern: #"(?is)<img\b[^>]*\bsrc\s*=\s*["']([^"']+)["'][^>]*>"#
    )

    /// What a model reads of a message: its text, else what its HTML shows, else its preview.
    public static func promptText(body: String, html: String?, preview: String, maximumHTMLCharacters: Int = 262_144) -> String {
        func isBlank(_ text: String) -> Bool { text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
        guard isBlank(body) else { return body }
        if let html, !isBlank(html) {
            let text = render(.html(String(html.prefix(maximumHTMLCharacters)))).safeText
            if !isBlank(text) { return text }
        }
        return preview
    }

    /// The text a reply or forward quotes: what a person reads in the message, never its
    /// markup. Some senders put their HTML in the plain-text part, and some send only HTML;
    /// either is quoted as the text the HTML shows, its paragraphs and lines kept.
    public static func quotableText(_ text: String, html: String? = nil) -> String {
        if MailPreviewNormalizer.isMarkup(text) { return render(.html(text)).safeText }
        if text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, let html,
           !html.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            return render(.html(html)).safeText
        }
        return text
    }

    public static func render(_ input: EmailBodyInput) -> RenderedEmailBody {
        switch input {
        case let .plainText(text):
            return RenderedEmailBody(
                kind: .plainText,
                safeText: text.cleaningGeneratedMarkup().normalizingDisplayWhitespace(),
                safeHTML: nil,
                blockedRemoteImageURLs: []
            )
        case let .html(html):
            return renderHTML(html)
        }
    }

    private static func renderHTML(_ html: String) -> RenderedEmailBody {
        let safeHTML = html.cleaningGeneratedMarkup().applying(Rule.unsafeMarkup)
        let blockedURLs = remoteImageURLs(in: safeHTML)
        let stripped = safeHTML
            .applying(Rule.textOnly)
            .decodingMinimalHTMLEntities()
            .normalizingDisplayWhitespace()

        return RenderedEmailBody(
            kind: .html,
            safeText: stripped,
            safeHTML: safeHTML,
            blockedRemoteImageURLs: blockedURLs
        )
    }

    public static func remoteImageURLs(inHTML html: String) -> [String] {
        remoteImageURLs(in: html)
    }

    private static func remoteImageURLs(in html: String) -> [String] {
        guard let regex = remoteImageRegex else {
            return []
        }
        let range = NSRange(html.startIndex..<html.endIndex, in: html)
        return regex.matches(in: html, range: range).compactMap { match in
            guard match.numberOfRanges > 1, let valueRange = Range(match.range(at: 1), in: html) else {
                return nil
            }
            let value = String(html[valueRange])
            return value.lowercased().hasPrefix("http://") || value.lowercased().hasPrefix("https://") ? value : nil
        }
    }
}

/// One rewrite of an email body, compiled once rather than on every render. `literal` is
/// letter-free text every match contains; a body without it skips the pass.
private struct Rule: @unchecked Sendable {
    let regex: NSRegularExpression?
    let template: String
    let literal: [UInt8]?

    init(_ pattern: String, _ template: String = "", literal: String? = nil) {
        regex = try? NSRegularExpression(pattern: pattern)
        self.template = template
        self.literal = literal.map { Array($0.utf8) }
    }

    /// Comments and merge tags. Most mail has no merge tag, and the line pattern is one of
    /// the slowest passes on a large body. A stylesheet wrapped in a comment (Outlook's, and
    /// many others') loses only the comment's markers, which CSS ignores; one that would hide
    /// the stylesheet's end is a comment like any other.
    static let generatedMarkup = [
        Rule(#"(?is)(<style\b[^>]*>\s*)<!--((?:(?!</style)(?!<!--).)*?)-->(\s*</style)"#, "$1$2$3", literal: "<!--"),
        Rule(#"(?is)<!--.*?-->"#, literal: "<!--"),
        Rule(#"(?im)^.*\*\|[^|]+\|\*.*$"#, literal: "*|"),
        Rule(#"(?is)\*\|[^|]+\|\*"#, literal: "*|"),
    ]

    /// Scripts, frames, plugins, refreshes, base and link elements, event handlers and
    /// `javascript:` URLs. The handler patterns start only at the beginning of a whitespace
    /// run: the leftmost match always does, and retrying from inside a long run made those
    /// passes quadratic.
    static let unsafeMarkup = [
        Rule(#"(?is)<script\b[^>]*>.*?</script>"#),
        Rule(#"(?is)<iframe\b[^>]*>.*?</iframe>"#),
        Rule(#"(?is)<object\b[^>]*>.*?</object>"#),
        Rule(#"(?is)<embed\b[^>]*>"#),
        Rule(#"(?is)<meta\b[^>]*http-equiv\s*=\s*["']?refresh["']?[^>]*>"#),
        Rule(#"(?is)<base\b[^>]*>"#),
        Rule(#"(?is)<link\b[^>]*>"#),
        Rule(#"(?is)(?<!\s)\s+on[a-z]+\s*=\s*(["']).*?\1"#),
        Rule(#"(?is)(?<!\s)\s+on[a-z]+\s*=\s*[^\s>]+"#),
        Rule(#"(?is)(href|src)\s*=\s*(["'])\s*javascript:[^"']*\2"#, "$1=\"#\""),
    ]

    /// Turns sanitized HTML into its text: styles and images go, block ends become line
    /// breaks, then every remaining tag goes.
    static let textOnly = [
        Rule(#"(?is)<style\b[^>]*>.*?</style>"#),
        Rule(#"(?is)<img\b[^>]*>"#),
        Rule(#"(?i)</p\s*>"#, "\n\n"),
        Rule(#"(?i)</div\s*>"#, "\n"),
        Rule(#"(?i)</li\s*>"#, "\n"),
        Rule(#"(?i)</tr\s*>"#, "\n"),
        Rule(#"(?i)<br\s*/?>"#, "\n"),
        Rule(#"(?is)<[^>]+>"#),
    ]
}

private extension String {
    func cleaningGeneratedMarkup() -> String {
        applying(Rule.generatedMarkup)
    }

    func applying(_ rules: [Rule]) -> String {
        rules.reduce(self) { text, rule in
            guard let regex = rule.regex else { return text }
            if let literal = rule.literal, !text.containsBytes(literal) { return text }
            let range = NSRange(text.startIndex..<text.endIndex, in: text)
            return regex.stringByReplacingMatches(in: text, range: range, withTemplate: rule.template)
        }
    }

    func containsBytes(_ needle: [UInt8]) -> Bool {
        var text = self
        return text.withUTF8 { bytes in
            guard let first = needle.first, bytes.count >= needle.count else { return false }
            var index = 0
            let last = bytes.count - needle.count
            while index <= last {
                if bytes[index] == first,
                   needle.indices.allSatisfy({ bytes[index + $0] == needle[$0] }) {
                    return true
                }
                index += 1
            }
            return false
        }
    }

    func decodingMinimalHTMLEntities() -> String {
        replacingOccurrences(of: "&nbsp;", with: " ")
            .replacingOccurrences(of: "&amp;", with: "&")
            .replacingOccurrences(of: "&lt;", with: "<")
            .replacingOccurrences(of: "&gt;", with: ">")
            .replacingOccurrences(of: "&quot;", with: "\"")
            .replacingOccurrences(of: "&#39;", with: "'")
    }

    func normalizingDisplayWhitespace() -> String {
        let lines = replacingOccurrences(of: "\r\n", with: "\n")
            .components(separatedBy: "\n")
            .map { line in
                line.split(whereSeparator: { $0 == " " || $0 == "\t" }).joined(separator: " ")
            }

        var normalized: [String] = []
        var previousWasBlank = true
        for line in lines {
            if line.isEmpty {
                if !previousWasBlank {
                    normalized.append("")
                }
                previousWasBlank = true
            } else {
                normalized.append(line)
                previousWasBlank = false
            }
        }
        while normalized.last?.isEmpty == true {
            normalized.removeLast()
        }
        return normalized.joined(separator: "\n")
    }
}

public extension MessageSummary {
    /// What a model reads of this message (`EmailBodyRenderer.promptText`); empty when there's
    /// nothing to read yet.
    var promptText: String {
        EmailBodyRenderer.promptText(body: body, html: bodyHTML, preview: preview)
    }
}
