import Foundation
import PlainpostCore

/// Checks the composer makes about a message before it goes: whether it is about to show
/// strangers each other's addresses, and whether it mentions an attachment it doesn't have.
/// Pure functions of the composer's text, so they're tested without any UI.
enum ComposeContextChecks {
    /// The people a message to `to` and `cc` would introduce to each other, or nil when it
    /// wouldn't. `to` and `cc` are the composer's comma-separated fields; entries may be
    /// `Name <address>`, and only entries that look like addresses count.
    ///
    /// The people are To and Cc together, lowercased, without `ownAddresses`. They are flagged
    /// when there are at least 3 of them across at least 2 domains, and no recent message went
    /// between all of them (`haveCorresponded`). When `haveCorresponded` can't tell yet (nil:
    /// the history hasn't loaded), nobody is flagged. Three colleagues at one company already know
    /// each other's addresses, and two people are a plain introduction. Bcc never counts: no
    /// one sees it.
    static func severalPeople(
        to: String,
        cc: String,
        ownAddresses: Set<String>,
        haveCorresponded: (Set<String>) -> Bool?
    ) -> Set<String>? {
        let own = Set(ownAddresses.map { $0.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() })
        let people = Set(
            (RecipientTokenModel.prefilled(to).tokens + RecipientTokenModel.prefilled(cc).tokens)
                .filter(\.isValid)
                .map(\.id)
        ).subtracting(own)
        guard people.count >= 3 else { return nil }
        let domains = Set(people.compactMap { $0.split(separator: "@").last.map(String.init) })
        guard domains.count >= 2, haveCorresponded(people) == false else { return nil }
        return people
    }

    /// Whether what the person wrote says something is attached. Only the authored part counts
    /// (`MailQuoteParts.split`), and lines quoted with ">" inside it are skipped too, so a
    /// quoted "see the attachment" from someone else never asks.
    ///
    /// The words are matched ignoring case, as whole words (a letter or digit on either side
    /// means it's part of another word). Words that mostly mean something else on their own
    /// aren't listed: French "joint" (a seal, a joint) needs "ci-joint" or "pièce jointe", and
    /// Russian "прилага..." is limited to "прилагаю", "прилагается" and "прилагаем" so
    /// "прилагательное" (adjective) doesn't ask. Some listed words have a second meaning
    /// ("attached to the idea", "вложение" as an investment, "adjunto" as a deputy); asking
    /// once too often costs a tap, while a missing file costs a second email.
    static func mentionsAttachment(bodyMarkdown: String) -> Bool {
        let authored = MailQuoteParts.split(bodyMarkdown).authored
        // Composed form, so an "è" typed as e plus an accent matches the pattern's "è".
        let ownLines = authored.precomposedStringWithCanonicalMapping
            .components(separatedBy: .newlines)
            .filter { !$0.trimmingCharacters(in: .whitespaces).hasPrefix(">") }
            .joined(separator: "\n")
        guard !ownLines.isEmpty else { return false }
        let range = NSRange(ownLines.startIndex..., in: ownLines)
        return attachmentPattern.firstMatch(in: ownLines, range: range) != nil
    }

    /// Each language's words, as regular expression alternatives. Stems end in `\p{L}*` where
    /// every ending means the same thing.
    static let attachmentWords: [String] = [
        // English: attach, attached, attaches, attaching, attachment(s), enclosed. "Find
        // attached", "see attached", "I've attached" and "I attach" all contain one of these.
        #"attach(?:ed|es|ing|ments?)?"#, "enclosed",
        // German: anbei, angehängt, Anhang (also "im Anhang", "Anhänge"), beigefügt.
        "anbei", "angehängt", "anhang", "anhänge", "beigefügt",
        // French: ci-joint(e)(s), pièce(s) jointe(s) (also "en pièce jointe").
        #"ci-joint(?:e|s|es)?"#, #"pièces?\s+jointes?"#,
        // Ukrainian: вкладення, у вкладенні, додаю, прикріплюю/прикріплено/..., додано файл.
        #"вкладенн\p{L}*"#, "додаю", #"прикріпл\p{L}*"#, #"додано\s+файл\p{L}*"#,
        // Russian: вложение/вложении/во вложении/..., прикрепляю/прикреплено/..., прилагаю.
        #"вложени\p{L}*"#, #"прикрепл\p{L}*"#, "прилагаю", "прилагается", "прилагаем",
        // Spanish: adjunto, adjunta(s), adjuntos, adjuntado(s), adjuntamos (also "te adjunto",
        // "archivo adjunto").
        #"adjunt(?:o|os|a|as|ado|ados|ada|adas|amos|ando)"#,
    ]

    /// `attachmentWords` as one pattern, each alternative bounded by anything that isn't a
    /// letter or digit, spelled out rather than `\b` so the rule reads the same for every
    /// script and for the hyphen in "ci-joint".
    private static let attachmentPattern: NSRegularExpression = {
        let words = attachmentWords.joined(separator: "|")
        // Built from fixed literals above, so it always compiles.
        return try! NSRegularExpression(
            pattern: #"(?<![\p{L}\p{N}])(?:"# + words + #")(?![\p{L}\p{N}])"#,
            options: [.caseInsensitive]
        )
    }()
}
