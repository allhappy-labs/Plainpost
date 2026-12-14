import Foundation
import PlainpostCore

/// What a message actually asks the model to translate. A piece is one distinct text, sent
/// once without the whitespace around it however many segments share it; a segment with no
/// letters in it (a price, a date, punctuation) is never sent and keeps its source text.
struct MailTranslationPlan: Sendable {
    /// The pieces to send, in the order their first segment appears.
    let pieces: [AITranslationSegment]
    /// How many of the message's segments the pieces cover.
    let translatableSegmentCount: Int
    private let targets: [String: [Target]]

    init(segments: [AITranslationSegment], bodyKind: EmailBodyKind) {
        var pieces: [AITranslationSegment] = []
        var pieceIDsByText: [String: String] = [:]
        var targets: [String: [Target]] = [:]
        var translatableSegmentCount = 0

        for segment in segments {
            let parts = segment.text.splittingOuterWhitespace()
            guard parts.core.hasTranslatableLetters(decodingEntities: bodyKind == .html) else {
                continue
            }
            let pieceID: String
            if let existing = pieceIDsByText[parts.core] {
                pieceID = existing
            } else {
                pieceID = String(pieces.count + 1)
                pieceIDsByText[parts.core] = pieceID
                pieces.append(AITranslationSegment(id: pieceID, text: parts.core))
            }
            targets[pieceID, default: []].append(
                Target(segmentID: segment.id, leading: parts.leading, trailing: parts.trailing)
            )
            translatableSegmentCount += 1
        }

        self.pieces = pieces
        self.translatableSegmentCount = translatableSegmentCount
        self.targets = targets
    }

    /// The pieces in request-sized groups: a group closes at `maxPieces` pieces or before it
    /// would pass `maxUTF8Bytes`, whichever comes first. A piece larger than the byte limit
    /// travels alone.
    func chunks(maxPieces: Int, maxUTF8Bytes: Int) -> [[AITranslationSegment]] {
        var result: [[AITranslationSegment]] = []
        var current: [AITranslationSegment] = []
        var currentByteCount = 0

        for piece in pieces {
            let byteCount = piece.text.utf8.count
            if !current.isEmpty,
               current.count >= maxPieces || currentByteCount + byteCount > maxUTF8Bytes {
                result.append(current)
                current = []
                currentByteCount = 0
            }
            current.append(piece)
            currentByteCount += byteCount
        }
        if !current.isEmpty {
            result.append(current)
        }
        return result
    }

    /// Each translated piece handed to every segment that shares it, inside that segment's own
    /// whitespace. Keyed by segment ID; a segment whose piece has no translation is left out.
    func segmentTranslations(_ pieceTranslations: [String: String]) -> [String: String] {
        var result: [String: String] = [:]
        for (pieceID, translation) in pieceTranslations {
            for target in targets[pieceID] ?? [] {
                result[target.segmentID] = target.leading + translation + target.trailing
            }
        }
        return result
    }

    /// How many segments the given pieces cover.
    func translatedSegmentCount<IDs: Sequence>(for pieceIDs: IDs) -> Int where IDs.Element == String {
        pieceIDs.reduce(0) { $0 + (targets[$1]?.count ?? 0) }
    }

    private struct Target: Sendable {
        let segmentID: String
        let leading: String
        let trailing: String
    }
}

private extension String {
    /// HTML entities that never stand for a letter, so a segment made of them needs no model.
    static let nonLetterEntityNames: Set<String> = [
        "amp", "apos", "bull", "cent", "copy", "dagger", "deg", "emsp", "ensp", "euro", "gt",
        "hellip", "laquo", "larr", "ldquo", "lsaquo", "lsquo", "lt", "mdash", "middot", "nbsp",
        "ndash", "para", "pound", "quot", "raquo", "rarr", "rdquo", "reg", "rsaquo", "rsquo",
        "sect", "shy", "thinsp", "times", "trade", "yen", "zwj", "zwnj",
    ]

    static let entityRegex = try! NSRegularExpression(
        pattern: #"&(?:#([0-9]{1,7})|#[xX]([0-9a-fA-F]{1,6})|([A-Za-z][A-Za-z0-9]{1,31}));"#
    )

    /// Whether there is anything here for a translator: at least one letter. In HTML an
    /// entity counts as the character it stands for, so `&nbsp;&middot;` has none.
    func hasTranslatableLetters(decodingEntities: Bool) -> Bool {
        guard decodingEntities, contains("&") else {
            return unicodeScalars.contains(where: \.properties.isAlphabetic)
        }

        let text = self as NSString
        var cursor = 0
        for match in Self.entityRegex.matches(in: self, range: NSRange(location: 0, length: text.length)) {
            let between = text.substring(with: NSRange(location: cursor, length: match.range.location - cursor))
            if between.unicodeScalars.contains(where: \.properties.isAlphabetic) { return true }
            cursor = NSMaxRange(match.range)

            let decimal = match.range(at: 1), hex = match.range(at: 2), name = match.range(at: 3)
            if name.location != NSNotFound {
                if !Self.nonLetterEntityNames.contains(text.substring(with: name)) { return true }
            } else {
                let value = decimal.location != NSNotFound
                    ? UInt32(text.substring(with: decimal), radix: 10)
                    : UInt32(text.substring(with: hex), radix: 16)
                if let scalar = value.flatMap(Unicode.Scalar.init), scalar.properties.isAlphabetic {
                    return true
                }
            }
        }
        return text.substring(from: cursor).unicodeScalars.contains(where: \.properties.isAlphabetic)
    }
}
