import Foundation

/// How `DraftRenderer` writes a part's content and an attachment's name, so every line of the
/// message is CRLF-terminated, at most 998 characters (RFC 5322) and 7-bit: the message goes
/// out the same over SMTP without SMTPUTF8 or 8BITMIME (Purelymail), into IMAP APPEND and to Graph.
/// Twin: Services/PlainpostGo/core/mail/compose/encoding.go, pinned by Protocol/draft-render-v1.
///
/// - Text (text/plain, text/html): line endings (CRLF, CR or LF) become CRLF. Pure ASCII with
///   every line at most 998 bytes and no NUL goes as `7bit`, as written; anything else as
///   `quoted-printable` (RFC 2045 6.7), encoded lines at most 76 characters.
/// - Attachments: base64 in lines of 76 characters (RFC 2045 6.8).
/// - Attachment names: a name of printable ASCII stays a quoted `name=` / `filename=`. Any
///   other name is sent the way Thunderbird and Apple Mail send it: `filename*=UTF-8''…`
///   (RFC 2231, with `filename*0*=` continuations past 78 characters) on Content-Disposition,
///   and RFC 2047 encoded words in the Content-Type `name=` for clients that don't read RFC 2231.
enum OutgoingMIMEEncoding {
    static let maximumLineBytes = 998

    /// The `Content-Transfer-Encoding` value and the encoded body of a UTF-8 text part.
    static func textPart(_ text: String) -> (transferEncoding: String, body: String) {
        let lines = normalizedLines(Array(text.utf8))
        let isSevenBit = lines.allSatisfy { line in
            line.count <= maximumLineBytes && line.allSatisfy { $0 >= 1 && $0 <= 127 }
        }
        if isSevenBit {
            return ("7bit", lines.map { String(decoding: $0, as: UTF8.self) }.joined(separator: "\r\n"))
        }
        return ("quoted-printable", lines.map(quotedPrintableLine).joined(separator: "\r\n"))
    }

    /// `bytes` split at each CRLF, CR or LF.
    static func normalizedLines(_ bytes: [UInt8]) -> [[UInt8]] {
        var lines: [[UInt8]] = []
        var current: [UInt8] = []
        var index = 0
        while index < bytes.count {
            let byte = bytes[index]
            if byte == 13 || byte == 10 {
                lines.append(current)
                current = []
                if byte == 13, index + 1 < bytes.count, bytes[index + 1] == 10 { index += 1 }
            } else {
                current.append(byte)
            }
            index += 1
        }
        lines.append(current)
        return lines
    }

    /// One line (no line break in it) as quoted-printable: `=` and bytes outside printable ASCII
    /// as `=XX`, a space or tab ending the line too, and soft breaks (`=` CRLF) so no encoded
    /// line is longer than 76 characters. An `=XX` never splits.
    static func quotedPrintableLine(_ line: [UInt8]) -> String {
        let hex = Array("0123456789ABCDEF".utf8)
        var output: [UInt8] = []
        var length = 0
        for (index, byte) in line.enumerated() {
            var token: [UInt8]
            let isLast = index == line.count - 1
            if (byte == 32 || byte == 9) && !isLast {
                token = [byte]
            } else if byte >= 33, byte <= 126, byte != 61 {
                token = [byte]
            } else {
                token = [61, hex[Int(byte >> 4)], hex[Int(byte & 0x0F)]]
            }
            if length + token.count > 75 {
                output += [61, 13, 10]
                length = 0
            }
            output += token
            length += token.count
        }
        return String(decoding: output, as: UTF8.self)
    }

    /// `data` as base64 in CRLF-separated lines of 76 characters.
    static func base64Lines(_ data: Data) -> String {
        let encoded = Array(data.base64EncodedString().utf8)
        var lines: [String] = []
        var start = 0
        while start < encoded.count {
            let end = min(start + 76, encoded.count)
            lines.append(String(decoding: encoded[start..<end], as: UTF8.self))
            start = end
        }
        return lines.joined(separator: "\r\n")
    }

    /// The Content-Type and Content-Disposition header lines of an attachment part.
    static func attachmentHeaders(mimeType: String, filename: String) -> (contentType: [String], disposition: [String]) {
        if filename.utf8.allSatisfy({ $0 >= 32 && $0 <= 126 }) {
            let quoted = filename.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")
            return (
                ["Content-Type: \(mimeType); name=\"\(quoted)\""],
                ["Content-Disposition: attachment; filename=\"\(quoted)\""]
            )
        }
        // ` name="` is 7 characters: a first word of 42 bytes (68 characters) and the closing quote
        // keep the line within 78; later lines are a space, a 72-character word and the quote.
        let words = MailboxHeaderFormat.encodedWords(filename, firstWordBytes: 42)
        var contentType = ["Content-Type: \(mimeType);"]
        for (index, word) in words.enumerated() {
            let prefix = index == 0 ? " name=\"" : " "
            let suffix = index == words.count - 1 ? "\"" : ""
            contentType.append(prefix + word + suffix)
        }
        return (contentType, ["Content-Disposition: attachment;"] + extendedParameterLines(name: "filename", value: filename))
    }

    /// `name*=UTF-8''value` (RFC 2231), percent-encoded, or as `name*0*=`, `name*1*=`, …
    /// continuations when one line would pass 78 characters. A character's `%XX` bytes never
    /// split across lines, so each segment is whole UTF-8 for decoders that read them one by one.
    static func extendedParameterLines(name: String, value: String) -> [String] {
        let hex = Array("0123456789ABCDEF".utf8)
        let attributeChars = Set("!#$&+-.^_`|~".utf8)
        var tokens: [String] = []
        for scalar in value.unicodeScalars {
            var token = ""
            for byte in String(scalar).utf8 {
                let isAlphanumeric = (48...57).contains(byte) || (65...90).contains(byte) || (97...122).contains(byte)
                if isAlphanumeric || attributeChars.contains(byte) {
                    token += String(UnicodeScalar(byte))
                } else {
                    token += String(decoding: [37, hex[Int(byte >> 4)], hex[Int(byte & 0x0F)]], as: UTF8.self)
                }
            }
            tokens.append(token)
        }
        let charset = "UTF-8''"
        let single = " \(name)*=\(charset)\(tokens.joined())"
        if single.utf8.count <= 78 { return [single] }
        var lines: [String] = []
        var current = ""
        func prefix(_ index: Int) -> String { " \(name)*\(index)*=" + (index == 0 ? charset : "") }
        for token in tokens {
            // The line also takes the `;` that separates it from the next.
            if !current.isEmpty, prefix(lines.count).utf8.count + current.utf8.count + token.utf8.count + 1 > 78 {
                lines.append(prefix(lines.count) + current)
                current = ""
            }
            current += token
        }
        lines.append(prefix(lines.count) + current)
        return lines.enumerated().map { index, line in index < lines.count - 1 ? line + ";" : line }
    }
}
