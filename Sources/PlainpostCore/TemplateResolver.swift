import Foundation

/// A template variable and its marker, e.g. `{{recipient.first_name}}`.
public enum TemplateVariable: String, CaseIterable, Sendable {
    case myFirstName = "my.first_name"
    case myLastName = "my.last_name"
    case myFullName = "my.full_name"
    case recipientFirstName = "recipient.first_name"
    case recipientLastName = "recipient.last_name"
    case recipientFullName = "recipient.full_name"

    public var marker: String { "{{\(rawValue)}}" }

    public var title: String {
        switch self {
        case .myFirstName: "My First Name"
        case .myLastName: "My Last Name"
        case .myFullName: "My Full Name"
        case .recipientFirstName: "Recipient First Name"
        case .recipientLastName: "Recipient Last Name"
        case .recipientFullName: "Recipient Full Name"
        }
    }

    public var isRecipient: Bool { rawValue.hasPrefix("recipient.") }
}

/// Who a template is applied for: the sending account's name, and the first To recipient's
/// name (nil when there is no To recipient).
public struct TemplateContext: Equatable, Sendable {
    public let sender: PersonName
    public let recipient: PersonName?

    public init(sender: PersonName, recipient: PersonName?) {
        self.sender = sender
        self.recipient = recipient
    }
}

/// A template with every variable filled in. It never holds a marker.
public struct ResolvedTemplate: Equatable, Sendable {
    public let to: [String]
    public let cc: [String]
    public let bcc: [String]
    public let subject: String
    public let bodyMarkdown: String
    /// Variables the template used that resolved to nothing, in first-use order (subject, then
    /// body). The UI uses this only to say "Recipient name unknown".
    public let unresolvedVariables: [TemplateVariable]

    public init(to: [String], cc: [String], bcc: [String], subject: String, bodyMarkdown: String, unresolvedVariables: [TemplateVariable]) {
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyMarkdown = bodyMarkdown
        self.unresolvedVariables = unresolvedVariables
    }
}

/// The fields of an open draft that a template is applied to.
public struct TemplateComposeFields: Equatable, Sendable {
    public var to: String
    public var cc: String
    public var bcc: String
    public var subject: String
    public var bodyMarkdown: String

    public init(to: String, cc: String, bcc: String, subject: String, bodyMarkdown: String) {
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyMarkdown = bodyMarkdown
    }
}

/// Recipient fields as the composer reads them: entries split on commas, semicolons and line
/// breaks, compared by address ignoring case.
public enum TemplateRecipientList {
    /// The entries in `field`, split at commas, semicolons and line breaks outside quotes and
    /// angle brackets, so `"Doe, Jane" <j@x>` stays one entry.
    public static func split(_ field: String) -> [String] {
        var parts: [String] = []
        var current = ""
        var inQuotes = false
        var escaped = false
        var angleDepth = 0
        for character in field {
            if escaped {
                escaped = false
            } else if inQuotes, character == "\\" {
                escaped = true
            } else if character == "\"" {
                inQuotes.toggle()
            } else if !inQuotes, character == "<" {
                angleDepth += 1
            } else if !inQuotes, character == ">" {
                angleDepth = max(0, angleDepth - 1)
            } else if !inQuotes, angleDepth == 0, character == "," || character == ";" || character.isNewline {
                parts.append(current)
                current = ""
                continue
            }
            current.append(character)
        }
        parts.append(current)
        return parts
            .map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
    }

    /// The address in "Name <address>", else the trimmed entry.
    public static func address(_ entry: String) -> String {
        let trimmed = entry.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let open = trimmed.lastIndex(of: "<"),
              let close = trimmed[open...].firstIndex(of: ">") else { return trimmed }
        return String(trimmed[trimmed.index(after: open)..<close]).trimmingCharacters(in: .whitespacesAndNewlines)
    }

    public static func addressKey(_ entry: String) -> String { address(entry).lowercased() }

    /// `field` with each of `additions` it lacks appended, ", "-separated. Unchanged when
    /// nothing is missing.
    public static func union(_ field: String, adding additions: [String]) -> String {
        var keys = Set(split(field).map(addressKey))
        let appended = additions.filter { keys.insert(addressKey($0)).inserted }
        guard !appended.isEmpty else { return field }
        let existing = field
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .trimmingCharacters(in: CharacterSet(charactersIn: ",;"))
            .trimmingCharacters(in: .whitespacesAndNewlines)
        return ([existing].filter { !$0.isEmpty } + appended).joined(separator: ", ")
    }
}

/// Fills a template's variables (spec D2, D4–D6) and merges it into a draft (D7).
public enum TemplateResolver {
    /// The line a forward's quoted message starts with. A template's body goes above it.
    public static let forwardedMessageHeader = "---------- Forwarded message ----------"

    /// A complete marker. The field is bounded and stays on one line, so a stray `{{my.` can't
    /// swallow a paragraph.
    private static let markerPattern = #"\{\{\s{0,16}(my|recipient)\s{0,16}\.([^{}\n]{0,64})\}\}"#
    /// A marker that is complete or only started (`{{my.first_name`, `{{my.first_name}`). Nothing
    /// of ours may survive in the output, so these are blanked too, however much it is padded
    /// with spaces. A marker that never closes
    /// takes only its field name, not the words after it. `{{foo}}` is not ours.
    private static let leftoverPattern =
        #"\{\{\s*(?:my|recipient)\s*\.(?:[^{}\n]{0,64}\}\}|[\w\-]{0,64}\}?)"#
    /// Stands in for a variable that resolved to nothing until the line is tidied.
    private static let emptied = "\u{E000}"

    public static func apply(_ template: MailTemplate, context: TemplateContext) -> ResolvedTemplate {
        var unresolved: [TemplateVariable] = []
        let subject = fill(template.subject, context: context, unresolved: &unresolved, oneLine: true)
        let body = fill(template.bodyMarkdown, context: context, unresolved: &unresolved)
        return ResolvedTemplate(
            to: recipients(template.to),
            cc: recipients(template.cc),
            bcc: recipients(template.bcc),
            subject: subject.trimmingCharacters(in: .whitespacesAndNewlines),
            bodyMarkdown: body,
            unresolvedVariables: unresolved
        )
    }

    /// D7: recipients are added when missing, the subject is set only when empty, and the
    /// body goes after what is written, above a forwarded message or a quote.
    public static func merge(_ resolved: ResolvedTemplate, into fields: TemplateComposeFields) -> TemplateComposeFields {
        var merged = fields
        merged.to = TemplateRecipientList.union(fields.to, adding: resolved.to)
        merged.cc = TemplateRecipientList.union(fields.cc, adding: resolved.cc)
        merged.bcc = TemplateRecipientList.union(fields.bcc, adding: resolved.bcc)
        if fields.subject.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            merged.subject = resolved.subject
        }
        merged.bodyMarkdown = insertBody(resolved.bodyMarkdown, into: fields.bodyMarkdown)
        return merged
    }

    /// Variables are for the subject and body (D1). Any marker typed into a recipient field
    /// resolves to nothing, so it never becomes a recipient.
    private static func recipients(_ field: String) -> [String] {
        var ignored: [TemplateVariable] = []
        let blank = TemplateContext(sender: .unknown, recipient: nil)
        return TemplateRecipientList.split(fill(field, context: blank, unresolved: &ignored))
    }

    /// `oneLine` collapses line breaks and runs of whitespace inside the values filled in, for
    /// the subject.
    private static func fill(
        _ text: String, context: TemplateContext, unresolved: inout [TemplateVariable], oneLine: Bool = false
    ) -> String {
        let source = text.replacingOccurrences(of: emptied, with: "")
        guard let regex = try? NSRegularExpression(pattern: markerPattern, options: [.caseInsensitive]) else { return source }
        let ns = source as NSString
        var result = ""
        var location = 0
        var leftEmpty = false
        for match in regex.matches(in: source, range: NSRange(location: 0, length: ns.length)) {
            result += ns.substring(with: NSRange(location: location, length: match.range.location - location))
            location = match.range.location + match.range.length
            let scope = ns.substring(with: match.range(at: 1)).lowercased()
            let field = ns.substring(with: match.range(at: 2)).trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
            let variable = TemplateVariable(rawValue: "\(scope).\(field)")
            let value = variable.map {
                let value = markerSafe(Self.value(of: $0, in: context))
                return oneLine ? PersonName.singleLine(value) : value
            } ?? ""
            if value.isEmpty {
                if let variable, !unresolved.contains(variable) { unresolved.append(variable) }
                result += emptied
                leftEmpty = true
            } else {
                result += value
            }
        }
        result += ns.substring(from: location)
        // Filling can assemble a marker from what surrounds it (`{{my.{{my.first_name}}}}`,
        // `{{{recipient.first_name}}}` with a name of `{my.first_name}`), and a template can hold
        // a marker that never closes. None of those may survive.
        if let leftover = try? NSRegularExpression(pattern: leftoverPattern, options: [.caseInsensitive]) {
            while leftover.firstMatch(in: result, range: NSRange(result.startIndex..., in: result)) != nil {
                result = leftover.stringByReplacingMatches(
                    in: result, range: NSRange(result.startIndex..., in: result), withTemplate: emptied
                )
                leftEmpty = true
            }
            if leftEmpty { result = tidy(result) }
            // Tidying joins what was around a blank, which could assemble one more.
            while leftover.firstMatch(in: result, range: NSRange(result.startIndex..., in: result)) != nil {
                result = leftover.stringByReplacingMatches(in: result, range: NSRange(result.startIndex..., in: result), withTemplate: "")
            }
            return result
        }
        return leftEmpty ? tidy(result) : result
    }

    private static func value(of variable: TemplateVariable, in context: TemplateContext) -> String {
        switch variable {
        case .myFirstName: context.sender.first
        case .myLastName: context.sender.last
        case .myFullName: context.sender.full
        case .recipientFirstName: context.recipient?.first ?? ""
        case .recipientLastName: context.recipient?.last ?? ""
        case .recipientFullName: context.recipient?.full ?? ""
        }
    }

    /// A value never brings a marker of its own: runs of braces shrink to one.
    private static func markerSafe(_ value: String) -> String {
        var value = value
        while value.contains("{{") { value = value.replacingOccurrences(of: "{{", with: "{") }
        while value.contains("}}") { value = value.replacingOccurrences(of: "}}", with: "}") }
        return value
    }

    /// Removes what an empty variable leaves behind, only on lines that had one:
    /// "Hi ⟨⟩," → "Hi,", "Hi ⟨⟩ there" → "Hi there", "⟨⟩, thanks" → "thanks", "Best, ⟨⟩" → "Best,".
    private static func tidy(_ text: String) -> String {
        let mark = "\\x{E000}"
        let rules: [(pattern: String, template: String)] = [
            ("\(mark)( +\(mark))+", emptied),
            (" +\(mark)(?=[,.;:!?])", ""),
            ("^( *)\(mark)[,;:]? *", "$1"),
            (" +\(mark) +", " "),
            (" +\(mark)$", ""),
            (mark, ""),
        ]
        return text.components(separatedBy: "\n").map { line in
            guard line.contains(emptied) else { return line }
            return rules.reduce(line) { line, rule in
                line.replacingOccurrences(of: rule.pattern, with: rule.template, options: .regularExpression)
            }
        }.joined(separator: "\n")
    }

    private static func insertBody(_ addition: String, into body: String) -> String {
        let addition = addition.trimmingCharacters(in: .newlines)
        guard !addition.trimmingCharacters(in: .whitespaces).isEmpty else { return body }
        let lines = body.components(separatedBy: "\n")
        let boundary = lines.indices.first { index in
            let line = lines[index].trimmingCharacters(in: .whitespaces)
            if line == forwardedMessageHeader { return true }
            return line.hasSuffix("wrote:") && index + 1 < lines.count && lines[index + 1].hasPrefix(">")
        }
        var head = (boundary.map { Array(lines[..<$0]) } ?? lines).joined(separator: "\n")
        while let last = head.last, last.isWhitespace { head.removeLast() }
        let tail = boundary.map { lines[$0...].joined(separator: "\n") } ?? ""
        let joinedHead = head.isEmpty ? addition : "\(head)\n\n\(addition)"
        return tail.isEmpty ? joinedHead : "\(joinedHead)\n\n\(tail)"
    }
}
