import PlainpostCore

/// A list row's preview, as the Mac and iPhone rows show it.
enum MailPreviewText {
    /// The iPhone row's preview: the stored preview normalized (previews stored before the
    /// normalizer existed still hold doubled spaces and line breaks), ending in one "…" when
    /// it was cut short.
    static func display(_ stored: String) -> String {
        ellipsized(MailPreviewNormalizer.normalized(stored))
    }

    /// One line of a Mac row's subject or preview, cheaply (a row draws it on every paint):
    /// every whitespace run, line breaks included, becomes one space, so a preview runs on to
    /// the row's end instead of stopping at its first line break ("7pm?…" with the rest of the
    /// mail unread); at most `limit` characters, a cut ending in "…".
    static func oneLine(_ text: String, limit: Int) -> String {
        let head = text.prefix(limit)
        let wasCut = head.endIndex < text.endIndex
        let line = needsCollapsing(head)
            ? head.split(whereSeparator: \.isWhitespace).joined(separator: " ")
            : String(head)
        return wasCut ? withoutTrailingCut(line) + ellipsis : ellipsized(line)
    }

    /// The one ellipsis character.
    static let ellipsis = "\u{2026}"

    /// A text that ends cut short ("...", "….", "10:00....") ends in one "…" after its last
    /// word: the dots, whitespace and the punctuation before them (",", ";", ":", "-") go first.
    /// A sentence's own full stop ("See you there.") is left alone.
    static func ellipsized(_ text: String) -> String {
        guard endsCutShort(text) else { return text }
        let kept = withoutTrailingCut(text)
        return kept.isEmpty ? "" : kept + ellipsis
    }

    /// Ends in "…" or two or more dots, give or take trailing whitespace.
    private static func endsCutShort(_ text: String) -> Bool {
        // Fast path: most previews end in a letter, digit or a single full stop.
        guard let last = text.unicodeScalars.last,
              last == "." || last == "\u{2026}" || last.properties.isWhitespace else { return false }
        let trimmed = text.unicodeScalars.reversed().drop { $0.properties.isWhitespace }
        var dots = 0
        for scalar in trimmed {
            if scalar == "\u{2026}" { return true }
            guard scalar == "." else { break }
            dots += 1
            if dots >= 2 { return true }
        }
        return false
    }

    /// `text` without what a cut leaves at its end: whitespace, dots, ellipses and the
    /// separating punctuation before them.
    private static func withoutTrailingCut(_ text: String) -> String {
        var scalars = Substring(text).unicodeScalars
        while let last = scalars.last, last.properties.isWhitespace || trailingCut.contains(last) {
            scalars.removeLast()
        }
        return String(scalars)
    }

    private static let trailingCut: Set<Unicode.Scalar> = [".", "\u{2026}", ",", ";", ":", "-", "\u{2013}", "\u{2014}"]

    /// Whether `text` holds anything but single spaces between its words.
    private static func needsCollapsing(_ text: Substring) -> Bool {
        var previousWasSpace = true
        for byte in text.utf8 {
            switch byte {
            case 0x20:
                if previousWasSpace { return true }
                previousWasSpace = true
            case 0x09, 0x0A, 0x0B, 0x0C, 0x0D:
                return true
            case 0xC2, 0xE2, 0xE3:
                // The lead bytes of NBSP, NEL and the other Unicode spaces (and of much else:
                // the split is right either way, only slower).
                return true
            default:
                previousWasSpace = false
            }
        }
        return previousWasSpace && !text.isEmpty
    }
}
