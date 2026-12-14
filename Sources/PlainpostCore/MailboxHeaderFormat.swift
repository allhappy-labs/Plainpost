import Foundation

/// How a recipient with a display name is written: in a To or Cc header (RFC 5322 with
/// RFC 2047 encoded words), and in the composer's recipient text.
///
/// The envelope never sees any of this: a draft's `to`, `cc` and `bcc` stay bare addresses.
public enum MailboxHeaderFormat {
    /// RFC 5322 `atext` plus the space between words: a name made only of these is written
    /// as is; anything else is quoted.
    private static let atomCharacters = CharacterSet(
        charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!#$%&'*+-/=?^_`{|}~ "
    )

    /// `name` with control characters (a pasted line break) turned into spaces, runs of
    /// whitespace collapsed and the ends trimmed.
    public static func cleanedName(_ name: String) -> String {
        let spaced = String(String.UnicodeScalarView(name.unicodeScalars.map {
            CharacterSet.controlCharacters.contains($0) || CharacterSet.newlines.contains($0) ? " " : $0
        }))
        return spaced.split(whereSeparator: \.isWhitespace).joined(separator: " ")
    }

    /// `name` as an RFC 5322 phrase in ASCII: atoms as they are, else a quoted string with `\`
    /// and `"` escaped. Non-ASCII names aren't handled here (see `headerMailbox`).
    public static func quotedIfNeeded(_ name: String) -> String {
        if !name.isEmpty, name.unicodeScalars.allSatisfy({ atomCharacters.contains($0) }) { return name }
        return quoted(name)
    }

    private static func quoted(_ name: String) -> String {
        let escaped = name.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
        return "\"\(escaped)\""
    }

    /// The composer's form: `Jane Doe <j@x>`, `"Doe, Jane" <j@x>`, `Jürgen Müller <j@x>`; the
    /// bare address when there is no name. Nothing is encoded, and a name is quoted (with `\`
    /// and `"` escaped) only when it holds an RFC 5322 special, so the composer reads it back.
    public static func displayForm(address: String, name: String?) -> String {
        guard let name = name.map(cleanedName), !name.isEmpty, name.lowercased() != address.lowercased() else {
            return address
        }
        return "\(needsQuoting(name) ? quoted(name) : name) <\(address)>"
    }

    /// One mailbox as a header writes it: the bare address, or the name (quoted when it holds
    /// specials; RFC 2047 `=?UTF-8?B?…?=` words when it isn't ASCII) and `<address>`.
    public static func headerMailbox(address: String, name: String?) -> String {
        guard let name = name.map(cleanedName), !name.isEmpty, name.lowercased() != address.lowercased() else {
            return address
        }
        if name.unicodeScalars.allSatisfy(\.isASCII) {
            return "\(quotedIfNeeded(name)) <\(address)>"
        }
        return "\(encodedWords(name).joined(separator: " ")) <\(address)>"
    }

    /// A To or Cc header for `mailboxes`: one line, as these headers always were, folded
    /// between mailboxes only when the line would pass 78 characters.
    public static func addressListLines(name: String, _ mailboxes: [(address: String, name: String?)]) -> [String] {
        let entries = mailboxes.map { headerMailbox(address: $0.address, name: $0.name) }
        let single = "\(name): \(entries.joined(separator: ", "))"
        // Unnamed lists keep the bytes they always had (a held draft compares them).
        if mailboxes.allSatisfy({ headerMailbox(address: $0.address, name: $0.name) == $0.address }) {
            return [single]
        }
        guard single.utf8.count > 78 else { return [single] }
        var lines: [String] = []
        var current = "\(name):"
        for (index, entry) in entries.enumerated() {
            let piece = index < entries.count - 1 ? "\(entry)," : entry
            // An entry's encoded words fold among themselves too.
            let words = piece.components(separatedBy: " ")
            for word in words {
                if current != "\(name):", current.utf8.count + 1 + word.utf8.count > 78 {
                    lines.append(current)
                    current = " \(word)"
                } else {
                    current += " \(word)"
                }
            }
        }
        lines.append(current)
        return lines
    }

    /// A recipient value split into its address and name: `Name <address>` (the name unquoted)
    /// or a bare address. Older drafts can hold the named form in a recipient itself.
    public static func parts(of value: String) -> (address: String, name: String?) {
        let trimmed = value.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.hasSuffix(">"), let open = trimmed.lastIndex(of: "<") else { return (trimmed, nil) }
        let address = trimmed[trimmed.index(after: open)..<trimmed.index(before: trimmed.endIndex)]
            .trimmingCharacters(in: .whitespaces)
        var name = trimmed[..<open].trimmingCharacters(in: .whitespaces)
        if name.count >= 2, name.hasPrefix("\""), name.hasSuffix("\"") {
            var unquoted = ""
            var escaped = false
            for character in name.dropFirst().dropLast() {
                if escaped || character != "\\" {
                    unquoted.append(character)
                    escaped = false
                } else {
                    escaped = true
                }
            }
            name = unquoted
        }
        guard !address.isEmpty else { return (trimmed, nil) }
        return (address, name.isEmpty ? nil : name)
    }

    /// `value` as RFC 2047 B-encoded UTF-8 words of at most 75 characters, a character never
    /// split across two words. The first word holds at most `firstWordBytes` bytes, the rest 45.
    static func encodedWords(_ value: String, firstWordBytes: Int = 45) -> [String] {
        // `=?UTF-8?B?` and `?=` take 12 characters; 45 bytes are 60 in base64, so 72 in all.
        let wordBytes = 45
        var words: [String] = []
        var chunk = Data()
        for character in value {
            let bytes = Data(String(character).utf8)
            if !chunk.isEmpty, chunk.count + bytes.count > (words.isEmpty ? firstWordBytes : wordBytes) {
                words.append("=?UTF-8?B?\(chunk.base64EncodedString())?=")
                chunk = Data()
            }
            chunk.append(bytes)
        }
        if !chunk.isEmpty { words.append("=?UTF-8?B?\(chunk.base64EncodedString())?=") }
        return words
    }

    private static func needsQuoting(_ name: String) -> Bool {
        name.contains { "()<>[]:;@\\,.\"".contains($0) }
    }
}
