import Foundation

/// The one rule for list previews: every whitespace run (spaces, tabs,
/// line and paragraph breaks, non-breaking spaces) becomes a single space.
/// Some senders put HTML in the plain-text part; a preview of that is the
/// text a person would read in it, not its markup or its styles. Links are
/// left out (with their tracking queries), and so is a newsletter's opening
/// "View in browser" line.
public enum MailPreviewNormalizer {
    public static func normalized(_ text: String, limit: Int = 500) -> String {
        let readable = isMarkup(text) ? readableText(inMarkup: text) : bounded(text, limit: limit)
        let linkless = collapsed(withoutLeadingViewInBrowser(readable))
            .replacingOccurrences(of: linkMarker, with: " ", options: .regularExpression)
            .replacingOccurrences(of: bareLink, with: " ", options: .regularExpression)
        let spaced = collapsed(linkless)
        let preview = hasByte(spaced, "{") ? collapsed(withoutStylesheets(spaced, limit: limit)) : spaced
        return String(preview.prefix(max(0, limit)))
    }

    /// Plain text read for a preview of `limit` characters: what links, a "View in browser"
    /// line and spacing leave out is far less than this. Text that may open with a stylesheet
    /// (it has a brace) is read further, since a stylesheet can run for pages before the text.
    private static func bounded(_ text: String, limit: Int) -> String {
        let plain = max(limit, 1) * 16
        guard text.utf8.count > plain else { return text }
        let head = String(text.prefix(plain))
        return hasByte(head, "{") ? String(text.prefix(max(limit, 1) * 128)) : head
    }

    /// An ASCII character test over the UTF-8 bytes: much cheaper than a `Character` search.
    private static func hasByte(_ text: String, _ ascii: Unicode.Scalar) -> Bool {
        text.utf8.contains(UInt8(ascii: ascii))
    }

    /// A link standing as its own word: `https://…`, `http://…` or `www.…`, its query (`utm_*`
    /// and the like) included. A domain without either (`x.com`) is a word a person wrote.
    private static let bareLink = #"(?i)(?<!\S)(?:https?://|www\.)\S*"#

    /// "View in browser", "View online", "View this email in your browser", "View it in your
    /// browser" opening the text, ended by `.`, `|` or `:`, a line break, the link it offers or
    /// the end. The link goes with the other links. "View online banking" is a sentence: kept.
    private static let leadingViewInBrowser = try? NSRegularExpression(
        pattern: #"\A\s*view[ \t]+(?:(?:this[ \t]+(?:e-?mail|message)|it)[ \t]+)?(?:in[ \t]+(?:your[ \t]+|a[ \t]+)?browser|online)[ \t]*(?:[.|:]+|(?=[\r\n])|(?=[\[<(]?\s*(?:https?://|www\.))|\z)"#,
        options: [.caseInsensitive]
    )

    private static func withoutLeadingViewInBrowser(_ text: String) -> String {
        guard let leadingViewInBrowser,
              let match = leadingViewInBrowser.firstMatch(in: text, range: NSRange(text.startIndex..., in: text)),
              let range = Range(match.range, in: text) else { return text }
        return String(text[range.upperBound...])
    }

    /// Every whitespace run becomes one space. A run of invisible characters between spaces
    /// (`\u{200C} \u{200C} …`, which senders put after a preheader so clients show no body text
    /// there) goes too; one inside a word stays.
    ///
    /// Regular expressions rather than a walk over `Character`s: a preview is made for every
    /// message synced, and a migration may make one for every message stored.
    private static func collapsed(_ text: String) -> String {
        let spaced = text.replacingOccurrences(of: whitespaceRun, with: " ", options: .regularExpression)
        guard let invisibleCharacter,
              invisibleCharacter.firstMatch(in: spaced, range: NSRange(spaced.startIndex..., in: spaced)) != nil else {
            return spaced.trimmingCharacters(in: .whitespaces)
        }
        return spaced.replacingOccurrences(of: invisibleWord, with: "", options: .regularExpression)
            .replacingOccurrences(of: " {2,}", with: " ", options: .regularExpression)
            .trimmingCharacters(in: .whitespaces)
    }

    /// What `Character.isWhitespace` calls whitespace: ICU's `\s` with the vertical tab and NEL.
    private static let whitespaceRun = #"[\s\u000B\u0085]+"#
    private static let invisibleCharacter = try? NSRegularExpression(pattern: #"[\p{Cf}\u034F]"#)
    /// A word made only of invisible characters.
    private static let invisibleWord = #"(?<![^ ])[\p{Cf}\u034F]+(?![^ ])"#


    /// What a plain-text part leaves where the HTML had an image or a link: `[https://…]`,
    /// `<https://…>`, `(https://…)`, `[image: logo]`, `[cid:…]`. A stored preview may end inside one.
    private static let linkMarker = #"(?i)[\[<(]\s*(?:(?:https?://|www\.|mailto:|cid:)[^\]>)\s]*|image:[^\]>)]*)\s*(?:[\]>)]|\z)"#

    /// Some senders make the plain-text part from their HTML page, so it holds the page's
    /// stylesheet as text: `Coop .ExternalClass { width: 100%; } …`, or a whole `<style>` element.
    /// Every style rule is left out wherever it is, with the `96` Outlook's settings block leaves
    /// beside it (`<o:PixelsPerInch>96</o:PixelsPerInch>`). `text` has its whitespace collapsed;
    /// reading stops once there is text for a preview of `limit` characters.
    private static func withoutStylesheets(_ text: String, limit: Int) -> String {
        guard hasByte(text, "{") else { return text }
        let text = text.replacingOccurrences(of: styleElement, with: " ", options: .regularExpression)
        let nsText = text as NSString
        var words: [String] = []
        var kept = 0
        var location = 0
        while location < nsText.length, kept < limit {
            if nsText.character(at: location) == UInt16(UInt8(ascii: " ")) {
                location += 1
            } else if let end = stylesheetEnd(in: text, length: nsText.length, from: location) {
                if words.last == "96" { words.removeLast() }
                location = end
            } else {
                let space = nsText.range(of: " ", options: .literal, range: NSRange(location: location, length: nsText.length - location))
                let wordEnd = space.location == NSNotFound ? nsText.length : space.location
                words.append(nsText.substring(with: NSRange(location: location, length: wordEnd - location)))
                kept += wordEnd - location + 1
                location = wordEnd
            }
        }
        return words.joined(separator: " ")
    }

    /// A `<style>` element in the plain text, or the start of one a stored preview was cut inside.
    private static let styleElement = #"(?is)<style\b[^>]*>.*?(?:</style\s*>|\z)"#

    /// Where a stylesheet starting at `start` ends, or nil when none starts there. It takes a
    /// selector and a declaration such as `width: 100%`, so a brace or two in a person's text,
    /// a template field or a code sample is not one.
    private static func stylesheetEnd(in text: String, length: Int, from start: Int) -> Int? {
        func match(_ expression: NSRegularExpression?, at location: Int) -> NSRange? {
            let range = NSRange(location: location, length: length - location)
            return expression?.firstMatch(in: text, options: .anchored, range: range)?.range
        }
        let nsText = text as NSString
        var location = start
        var rules = 0
        var declared = false
        var depth = 0
        while true {
            if location < length, nsText.character(at: location) == UInt16(UInt8(ascii: " ")) { location += 1 }
            if location == length { break }
            if let found = match(cssComment, at: location) {
                location = NSMaxRange(found)
            } else if let found = match(cssRule, at: location) {
                rules += 1
                declared = declared || nsText.range(of: ":", options: .literal, range: found).location != NSNotFound
                location = NSMaxRange(found)
            } else if let found = match(cssBlockOpening, at: location) {
                depth += 1
                location = NSMaxRange(found)
            } else if depth > 0, nsText.character(at: location) == UInt16(UInt8(ascii: "}")) {
                depth -= 1
                location += 1
            } else if rules > 0, let found = match(outlookPixelsPerInch, at: location) {
                location = NSMaxRange(found)
            } else if rules > 0, let found = match(strayCSSClosing, at: location) {
                // Some senders' text drops the selector of a block but keeps its body.
                location = NSMaxRange(found)
            } else if let found = match(unfinishedCSS, at: location),
                      rules > 0 || (!nsText.substring(with: found).hasPrefix("/*") && nsText.range(of: "{", options: .literal, range: found).location != NSNotFound) {
                // A stored preview is cut at its limit, so it may end inside a rule or a comment.
                rules += 1
                declared = declared || nsText.range(of: ":", options: .literal, range: found).location != NSNotFound
                location = length
            } else {
                break
            }
        }
        return rules > 0 && declared ? location : nil
    }

    private static let cssCommentPattern = #"/\*[\s\S]*?\*/"#
    private static let cssGap = #"(?:\s|"# + cssCommentPattern + ")*+"
    /// A selector is made of element names, `*`, classes, ids, attributes and pseudo-classes,
    /// so the words of a sentence before a stylesheet are never taken for one. The quantifiers
    /// are possessive: a row like `*****` is read once, not tried split every possible way.
    private static let cssElement = #"(?:html|body|table|thead|tbody|tfoot|tr|td|th|div|span|p|a|img|ul|ol|li|dl|dt|dd|h[1-6]|br|hr|center|font|b|strong|i|em|u|s|small|big|sup|sub|blockquote|pre|code|section|header|footer|article|nav|main|figure|picture|video|iframe|svg|form|input|button|label|select|textarea)(?![-\w])"#
    private static let cssCompound = #"(?:"# + cssElement + #"|\*|[.#][-\w]+|\[[^\]]*\]|::?[-\w]+(?:\([^)]*\))?)++"#
    private static let cssSeparator = cssGap + "[,>+~]?" + cssGap
    private static let cssSelector = #"(?:@(?:font-face|page|-ms-viewport|viewport)"# + cssGap + "|" + cssCompound + "(?:" + cssSeparator + cssCompound + ")*+" + cssGap + ")"
    private static let cssDeclaration = #"[-\w]+\s*:[^{};]*"#
    private static let cssDeclarations = #"\{"# + cssGap + "(?:" + cssDeclaration + ";" + cssGap + ")*(?:" + cssDeclaration + #")?\}"#

    private static let cssComment = try? NSRegularExpression(pattern: cssCommentPattern)
    private static let cssRule = try? NSRegularExpression(pattern: cssSelector + cssDeclarations)
    private static let outlookPixelsPerInch = try? NSRegularExpression(pattern: #"96(?= |\z)"#)
    private static let strayCSSClosing = try? NSRegularExpression(pattern: "(?:" + cssDeclaration + ";" + cssGap + #")*\}"#)
    private static let cssBlockOpening = try? NSRegularExpression(pattern: #"@(?:media|supports|document|-[a-z]+-document|container|layer)\b[^{};]*\{"#)
    private static let unfinishedCSS = try? NSRegularExpression(
        pattern: #"(?:/\*[\s\S]*|"# + cssCompound + "(?:" + cssSeparator + cssCompound + ")*+(?:" + cssSeparator + #"[.#:]?)?(?:\{[^{}]*)?)\z"#
    )

    /// Text that opens with an HTML tag. A bare link such as `<https://example.com>` does not.
    private static let openingTag = try? NSRegularExpression(
        pattern: #"\A\s*<(?:!doctype|!--|(?:html|head|body|meta|style|title|div|span|p|table|tbody|tr|td|center|font|a|img|br|h[1-6]|ul|ol|section|article|header|b|strong|i|em)(?=[\s/>]))"#,
        options: [.caseInsensitive]
    )

    static func isMarkup(_ text: String) -> Bool {
        // The tag opens the text, so a long plain body costs one failed match at its start.
        guard hasByte(text, "<"), let openingTag else { return false }
        let head = String(text.prefix(200))
        return openingTag.firstMatch(in: head, range: NSRange(head.startIndex..., in: head)) != nil
    }

    /// A stored preview is cut at its limit, so the markup may end inside a tag or a stylesheet.
    private static func readableText(inMarkup markup: String) -> String {
        var complete = markup
        for unfinished in [#"(?is)<(style|script|head|title)\b(?:(?!</\1\s*>).)*\z"#, #"(?s)<[^>]*\z"#] {
            complete = complete.replacingOccurrences(of: unfinished, with: "", options: .regularExpression)
        }
        return EmailBodyRenderer.render(.html(complete)).safeText
    }
}
