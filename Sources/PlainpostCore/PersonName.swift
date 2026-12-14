import Foundation

/// A person's name split for template variables. Empty parts mean the part is unknown.
public struct PersonName: Equatable, Sendable {
    public let first: String
    public let last: String
    public let full: String

    public init(first: String, last: String, full: String) {
        self.first = first
        self.last = last
        self.full = full
    }

    public static let unknown = PersonName(first: "", last: "", full: "")

    public var isUnknown: Bool { full.isEmpty }

    /// Whitespace, line breaks and C0/C1 control characters. Format characters such as the
    /// zero-width joiner are kept: some names need them.
    static let separators = CharacterSet.whitespacesAndNewlines
        .union(CharacterSet(charactersIn: Unicode.Scalar(UInt8(0x00))...Unicode.Scalar(UInt8(0x1F))))
        .union(CharacterSet(charactersIn: Unicode.Scalar(UInt8(0x7F))...Unicode.Scalar(UInt8(0x9F))))

    /// `text` on one line: every run of whitespace, line breaks and control characters becomes
    /// one space, and the ends are trimmed.
    static func singleLine(_ text: String) -> String {
        text.components(separatedBy: separators).filter { !$0.isEmpty }.joined(separator: " ")
    }

    /// Words that follow a comma without being a given name: "Smith, Jr.", "Acme, Inc.".
    private static let suffixesAndCompanyForms: Set<String> = [
        "inc", "llc", "ltd", "gmbh", "ag", "sa", "jr", "sr", "ii", "iii", "iv", "md", "phd", "esq",
        "corp", "co", "llp", "lp", "plc", "bv", "nv", "sas", "sarl", "pty", "ltda", "limited",
        "incorporated", "cpa", "dds", "mba",
    ]

    private static func isSuffixOrCompanyForm(_ part: String) -> Bool {
        suffixesAndCompanyForms.contains(part.replacingOccurrences(of: ".", with: "").lowercased())
    }

    /// Splits a display name: "Ada Lovelace", "Lovelace, Ada", "Ada", or
    /// "Ada Lovelace <ada@example.com>". An address alone, or a name equal to `address`, is no
    /// name: a mailbox's local part ("info") is not a person's name.
    ///
    /// First name = the first word; last name = everything after it ("Mary Ann van der Berg"
    /// gives "Mary" and "Ann van der Berg"). That is wrong for some names. The rule lives only
    /// here, so it can improve in one place.
    public static func parse(displayName: String?, address: String? = nil) -> PersonName {
        guard let displayName else { return .unknown }
        var text = displayName
            .components(separatedBy: separators)
            .filter { !$0.isEmpty }
            .joined(separator: " ")
        if let open = text.lastIndex(of: "<"), text[open...].contains(">") {
            text = String(text[..<open])
        }
        text = text.trimmingCharacters(in: CharacterSet(charactersIn: "\"' ,;"))
        guard !text.isEmpty, !(text.contains("@") && !text.contains(" ")) else { return .unknown }
        if let address,
           text.caseInsensitiveCompare(address.trimmingCharacters(in: .whitespacesAndNewlines)) == .orderedSame {
            return .unknown
        }
        // "Lovelace, Ada": one comma with words on both sides is family name first.
        let commaParts = text.split(separator: ",", omittingEmptySubsequences: false)
        if commaParts.count == 2 {
            let family = commaParts[0].trimmingCharacters(in: .whitespaces)
            let given = commaParts[1].trimmingCharacters(in: .whitespaces)
            if !family.isEmpty, !given.isEmpty, !isSuffixOrCompanyForm(given) { text = "\(given) \(family)" }
        }
        let words = text.split(separator: " ").map(String.init)
        guard let firstWord = words.first else { return .unknown }
        return PersonName(
            first: firstWord.trimmingCharacters(in: CharacterSet(charactersIn: ",")),
            last: words.dropFirst().joined(separator: " "),
            full: text
        )
    }

    /// The first of `candidates` that yields a name, best first; `.unknown` when none does.
    public static func firstKnown(_ candidates: [String?], address: String?) -> PersonName {
        for candidate in candidates {
            let name = parse(displayName: candidate, address: address)
            if !name.isUnknown { return name }
        }
        return .unknown
    }
}
