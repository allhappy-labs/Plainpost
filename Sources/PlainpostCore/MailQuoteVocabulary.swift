import Foundation

/// The words that mark quoted or forwarded mail, in the languages people here write in:
/// English, German, French, Spanish, Italian, Dutch, Polish, Ukrainian and Russian. Matching
/// ignores case and diacritics, so "Ursprüngliche" and "ursprungliche" are the same word.
/// `MailQuoteParts` uses it to keep quoted mail away from AI.
enum MailQuoteVocabulary {
    /// Lowercases and strips accents. Everything compared here goes through it, both the text
    /// and the lists below, so they stay in step.
    static func fold(_ text: String) -> String {
        text.folding(options: [.caseInsensitive, .diacriticInsensitive], locale: nil)
    }

    private static func folded(_ phrases: [String]) -> [String] { phrases.map(fold) }

    /// The verbs that end a reply's attribution line: "On … wrote:", "Le … a écrit :",
    /// "El … escribió:", "Il … ha scritto:", "W dniu … napisał(a):", "… пише:",
    /// "… написав(ла):", "… писал(а):", and Apple Mail's "… het volgende geschreven:".
    private static let finalVerbs = folded([
        "wrote",
        "schrieb", "geschrieben", "schreef", "geschreven",
        "a écrit",
        "escribió", "ha escrito",
        "ha scritto",
        "napisał", "napisała",
        "пише", "написав", "написала",
        "писал", "писала", "пишет", "написал",
    ])

    /// German and Dutch put the sender after the verb: "Am … schrieb Maria Chen <m@x>:",
    /// "Op … schreef Maria Chen:".
    private static let medialVerbs = folded(["schrieb", "schreef"])

    /// How the first line of an attribution usually begins, to find where a wrapped one starts.
    private static let attributionOpeners = folded([
        "on ", "am ", "le ", "el ", "il ", "op ", "w dniu ", "dnia ", "в ", "у ",
    ])

    /// The text of a dashed marker line: "---------- Forwarded message ----------",
    /// "-----Ursprüngliche Nachricht-----", "-------- Message d'origine --------", …
    private static let markerPhrases = folded([
        "original message", "forwarded message",
        "ursprüngliche nachricht", "originalnachricht", "original-nachricht", "weitergeleitete nachricht",
        "message d'origine", "message d’origine", "message transféré", "message réexpédié",
        "mensaje original", "mensaje reenviado",
        "messaggio originale", "messaggio inoltrato",
        "oorspronkelijk bericht", "oorspronkelijke bericht", "origineel bericht", "doorgestuurd bericht",
        "oryginalna wiadomość", "wiadomość oryginalna", "przekazana wiadomość", "przesłana wiadomość",
        "вихідне повідомлення", "оригінальне повідомлення", "переслане повідомлення", "пересланий лист",
        "исходное сообщение", "оригинальное сообщение", "пересылаемое сообщение", "пересланное сообщение",
    ])

    /// The line that introduces a forwarded message without dashes ("Begin forwarded message:"),
    /// which must be followed by a header block.
    private static let forwardIntros = folded([
        "begin forwarded message", "anfang der weitergeleiteten nachricht",
        "début du message réexpédié", "inicio del mensaje reenviado", "inizio messaggio inoltrato",
        "begin doorgestuurd bericht", "początek przekazanej wiadomości",
        "початок пересланого повідомлення", "начало пересланного сообщения",
    ])

    private static let fromKeys = Set(folded(["from", "von", "de", "da", "van", "od", "від", "от", "от кого"]))
    private static let dateKeys = Set(folded([
        "sent", "date", "datum", "gesendet", "gesendet am", "envoyé", "envoyé le", "fecha", "fecha de envío",
        "enviado", "enviado el", "data", "inviato", "inviato il", "verzonden", "verzonden op",
        "wysłano", "wyslano", "відправлено", "надіслано", "дата", "отправлено",
    ]))
    private static let recipientKeys = Set(folded([
        "to", "subject", "an", "betreff", "à", "pour", "objet", "para", "asunto", "a", "oggetto",
        "aan", "onderwerp", "do", "temat", "кому", "тема", "до",
    ]))

    /// Whether `line` is shaped like the line that ends an attribution: it ends in the verb
    /// ("Maria Chen wrote:", "… a écrit :", "… napisał(a):"), or, in German and Dutch, has the
    /// sender after the verb ("Am 26.09.2026 um 09:00 schrieb Maria Chen <m@x>:"). A sentence
    /// that merely contains the verb ("As I wrote earlier, here is the quote:") is not one.
    static func isAttribution(_ line: String) -> Bool {
        var text = fold(line).trimmingCharacters(in: .whitespacesAndNewlines)
        if text.hasSuffix(":") { text.removeLast() }
        text = text.trimmingCharacters(in: .whitespacesAndNewlines)
        // "napisał(a)", "написав(ла)", "писал(а)"
        if text.hasSuffix(")"), let open = text.lastIndex(of: "("), text.distance(from: open, to: text.endIndex) <= 6 {
            text = String(text[..<open]).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        if finalVerbs.contains(where: { endsWithWord($0, text) }) { return true }
        for verb in medialVerbs {
            guard let found = firstWord(verb, in: text) else { continue }
            let rest = text[found.upperBound...]
            if hasSignal(String(text)) || rest.split(whereSeparator: \.isWhitespace).count <= 4 { return true }
        }
        return false
    }

    /// Whether `line` carries a date, a time or an address, as an attribution's first line does.
    static func hasSignal(_ line: String) -> Bool {
        line.contains { $0.isNumber || $0 == "@" || $0 == "<" }
    }

    /// Whether `line` has an address in it, as a wrapped attribution's middle line does.
    static func hasAddress(_ line: String) -> Bool {
        line.contains { $0 == "@" || $0 == "<" }
    }

    /// Whether `line` starts the way an attribution does ("On …", "Am …", "Le …").
    static func opensAttribution(_ line: String) -> Bool {
        let folded = fold(line)
        return attributionOpeners.contains { folded.hasPrefix($0) }
    }

    /// A dashed "Original Message" or "Forwarded message" line, in any listed language.
    static func isMarkerLine(_ line: String) -> Bool {
        let folded = fold(line)
        guard folded.hasPrefix("---"), folded.hasSuffix("---") else { return false }
        return markerPhrases.contains { folded.contains($0) }
    }

    static func isForwardIntro(_ line: String) -> Bool {
        let folded = fold(line)
        guard folded.hasSuffix(":") else { return false }
        return forwardIntros.contains { folded.contains($0) }
    }

    /// A "From:" header line, with the sender's label in any listed language ("Von:", "De :").
    static func isFromHeader(_ line: String) -> Bool {
        headerKey(of: line).map(fromKeys.contains) ?? false
    }

    /// Whether the header lines of a forwarded or replied-to message carry a date and a
    /// recipient or subject, whatever language their labels are in.
    static func isMailHeaderBlock(_ headerLines: [String]) -> Bool {
        let keys = Set(headerLines.compactMap(headerKey(of:)))
        return !keys.isDisjoint(with: dateKeys) && !keys.isDisjoint(with: recipientKeys)
    }

    private static func headerKey(of line: String) -> String? {
        guard let colon = line.firstIndex(of: ":") else { return nil }
        return fold(String(line[..<colon]).trimmingCharacters(in: .whitespacesAndNewlines))
    }

    private static func endsWithWord(_ word: String, _ text: String) -> Bool {
        guard text.hasSuffix(word) else { return false }
        let before = text.dropLast(word.count).last
        return before?.isLetter != true
    }

    /// The first place `word` appears in `text` not touching a letter on either side.
    private static func firstWord(_ word: String, in text: String) -> Range<String.Index>? {
        var searchRange = text.startIndex..<text.endIndex
        while let found = text.range(of: word, range: searchRange) {
            let before = found.lowerBound == text.startIndex ? nil : text[text.index(before: found.lowerBound)]
            let after = found.upperBound == text.endIndex ? nil : text[found.upperBound]
            if before?.isLetter != true, after?.isLetter != true { return found }
            searchRange = found.upperBound..<text.endIndex
        }
        return nil
    }
}
