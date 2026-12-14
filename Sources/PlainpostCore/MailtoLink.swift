import Foundation

/// A `mailto:` link (RFC 6068), as Plainpost opens it when it's the default mail app: the
/// addresses in the path and in `to`, `cc` and `bcc`, and a percent-decoded subject and body.
/// Every other header (`from`, `in-reply-to`, …) is ignored. Capped: 100 recipients, a
/// 998-character subject and a 256 KB body.
public struct MailtoLink: Codable, Hashable, Sendable {
    public let to: [String]
    public let cc: [String]
    public let bcc: [String]
    public let subject: String?
    public let body: String?

    public init(to: [String], cc: [String], bcc: [String], subject: String?, body: String?) {
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.body = body
    }

    /// At most this many recipients in all; later ones are dropped.
    public static let maxRecipients = 100
    /// A header line's limit (RFC 5322).
    public static let maxSubjectLength = 998
    public static let maxBodyBytes = 256 * 1024

    /// Nil only when the scheme isn't mailto. Entries that aren't addresses are skipped, so a
    /// click on a link with no usable address still opens a draft with its subject and body.
    public init?(url: URL) {
        guard url.scheme?.lowercased() == "mailto",
              let components = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return nil }
        var budget = Self.maxRecipients
        func take(_ list: String) -> [String] {
            let found = Array(Self.addresses(list).prefix(max(budget, 0)))
            budget -= found.count
            return found
        }
        var to = take(components.percentEncodedPath.removingPercentEncoding ?? "")
        var cc: [String] = []
        var bcc: [String] = []
        var subject: String?
        var body: String?
        for item in components.queryItems ?? [] {
            let value = item.value ?? ""
            switch item.name.lowercased() {
            case "to": to += take(value)
            case "cc": cc += take(value)
            case "bcc": bcc += take(value)
            case "subject": subject = String(Self.oneLine(value).prefix(Self.maxSubjectLength))
            case "body":
                let text = value.replacingOccurrences(of: "\r\n", with: "\n").replacingOccurrences(of: "\r", with: "\n")
                body = Self.prefix(text, utf8Bytes: Self.maxBodyBytes)
            default: break
            }
        }
        self.init(to: to, cc: cc, bcc: bcc, subject: subject, body: body)
    }

    /// One field's addresses: entries split on "," or ";" outside quotes and angle brackets,
    /// each a plain address or "Name <address>"; the others are skipped.
    static func addresses(_ list: String) -> [String] {
        var entries: [String] = []
        var current = ""
        var quoted = false
        var angled = false
        for character in list {
            switch character {
            case "\"": quoted.toggle()
            case "<" where !quoted: angled = true
            case ">" where !quoted: angled = false
            case ",", ";":
                if !quoted, !angled {
                    entries.append(current)
                    current = ""
                    continue
                }
            default: break
            }
            current.append(character)
        }
        entries.append(current)
        return entries.compactMap(address(inEntry:))
    }

    /// The address of one entry: a plain addr-spec, or the one inside "Name <…>".
    public static func address(inEntry entry: String) -> String? {
        let trimmed = entry.trimmingCharacters(in: .whitespaces)
        if trimmed.hasSuffix(">"), let open = trimmed.lastIndex(of: "<") {
            return addrSpec(String(trimmed[trimmed.index(after: open)..<trimmed.index(before: trimmed.endIndex)]))
        }
        return addrSpec(trimmed)
    }

    private static func prefix(_ text: String, utf8Bytes limit: Int) -> String {
        guard text.utf8.count > limit else { return text }
        var result = ""
        var used = 0
        for character in text {
            let size = character.utf8.count
            guard used + size <= limit else { break }
            result.append(character)
            used += size
        }
        return result
    }

    /// `value`, trimmed, when it is one `local@domain`: nothing that could start another
    /// address or header (no comma, angle bracket, whitespace, CR or LF), one "@", both sides
    /// non-empty.
    public static func addrSpec(_ value: String) -> String? {
        let address = value.trimmingCharacters(in: .whitespaces)
        let forbidden = CharacterSet(charactersIn: ",<>;\"()").union(.whitespacesAndNewlines).union(.controlCharacters)
        guard address.unicodeScalars.allSatisfy({ !forbidden.contains($0) }) else { return nil }
        let parts = address.split(separator: "@", omittingEmptySubsequences: false)
        guard parts.count == 2, !parts[0].isEmpty, !parts[1].isEmpty else { return nil }
        return address
    }

    /// CR and LF become spaces, and the ends are trimmed: a header value is one line.
    public static func oneLine(_ value: String) -> String {
        value.replacingOccurrences(of: "\r\n", with: " ")
            .replacingOccurrences(of: "\r", with: " ")
            .replacingOccurrences(of: "\n", with: " ")
            .trimmingCharacters(in: .whitespaces)
    }
}
