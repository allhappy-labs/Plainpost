import Foundation
import PlainpostCore

/// A compose recipient field.
public enum RecipientFieldKind: String, CaseIterable, Hashable, Sendable {
    case to, cc, bcc

    public var title: String {
        switch self {
        case .to: "To"
        case .cc: "Cc"
        case .bcc: "Bcc"
        }
    }
}

/// One committed recipient: the address the draft carries, and a name to show for it when
/// one is known (picked from a suggestion, or pasted as `Name <address>`).
struct RecipientToken: Equatable, Hashable, Identifiable, Sendable {
    let address: String
    let name: String?

    /// The address compared as the composer compares addresses: ignoring case.
    var id: String { address.lowercased() }

    /// Whether it looks like an address that can be sent to; otherwise the chip shows red and
    /// Send waits for it to be fixed or removed.
    var isValid: Bool { MailContact.isPlausibleEmailAddress(address) }

    /// The chip's text: the name, else the address's local part, as the mail list shows senders.
    var displayName: String { name ?? MailSenderDisplay.name(displayName: nil, address: address) }

    /// How the composer's text writes it: `Name <address>` (quoted when the name holds a comma
    /// or another special), else the address. The draft reads the name back for the headers.
    var entryText: String { MailboxHeaderFormat.displayForm(address: address, name: name) }

    /// The avatar's letter.
    var initial: String {
        let source = displayName.first { $0.isLetter || $0.isNumber } ?? address.first ?? "?"
        return String(source).uppercased()
    }
}

/// A recipient field's comma-separated text as committed tokens plus the fragment being
/// typed. `ComposerViewModel` keeps the text, so `ComposerDraftBuilder` is unchanged; the token
/// UI edits it through this, on iPhone and Mac alike.
struct RecipientTokenModel: Equatable, Sendable {
    /// What a suggestion lookup answers for a typed fragment: the best match's address and name.
    typealias Suggest = (String) -> (address: String, name: String?)?

    private(set) var tokens: [RecipientToken]
    private(set) var fragment: String
    /// The token a tap selected (its `id`). Removing a token takes this deliberate step first,
    /// as in Apple Mail: a single tap never removes one.
    private(set) var selected: String?
    /// The typed text that last became a chip. A text field can hand the same text back once
    /// more after the commit cleared it ("mar," again); taking it twice would add a red chip.
    private var lastCommittedTyping: String?

    /// Text as typed: every part before the last comma (outside quotes and angle brackets) is
    /// a token; the rest is the fragment.
    init(text: String) {
        let parts = Self.split(text, at: { $0 == "," }).map { $0.trimmingCharacters(in: .whitespaces) }
        tokens = []
        fragment = parts.last ?? ""
        selected = nil
        for part in parts.dropLast() where !part.isEmpty {
            for token in Self.entries(inPart: part) { append(token) }
        }
    }

    /// Text set from outside (a reply's recipients, a restored draft): every part is a token.
    /// It splits where the composer's recipient parsing does: commas, semicolons, line breaks.
    static func prefilled(_ text: String) -> RecipientTokenModel {
        var model = RecipientTokenModel(text: "")
        for part in listParts(text) { model.commit(part) }
        return model
    }

    /// The composer's text: "Ann <a@x>, b@y, " and then the fragment. A token's name is part of
    /// it, so the draft writes it in the To and Cc headers and a reopened draft shows it;
    /// the draft's recipients (the envelope) are still the bare addresses.
    var text: String { tokens.map { "\($0.entryText), " }.joined() + fragment }

    /// The committed addresses, lowercased, for leaving them out of suggestions.
    var excluded: Set<String> { Set(tokens.map(\.id)) }

    /// Adds `entry` (an address, or `Name <address>`) as a token, once ignoring case, and
    /// clears the fragment. `name` overrides a name in the entry.
    mutating func commit(_ entry: String, name: String? = nil) {
        selected = nil
        if let name, !name.isEmpty {
            append(RecipientToken(address: Self.entry(entry).address, name: name))
        } else {
            // Every address in it becomes a chip, as the draft reads the field
            // (`ComposerDraftBuilder.parseRecipients`): none is dropped.
            for token in Self.entries(inPart: entry) { append(token) }
        }
        fragment = ""
    }

    /// Typing. A trailing comma or semicolon commits what came before it: the address as typed
    /// when it is one, else the top suggestion for it, else the text as an invalid chip to fix.
    /// A trailing space commits too, but only after something that looks like an address. A
    /// pasted list commits every entry in it.
    mutating func setFragment(_ typed: String, accepting suggest: Suggest = { _ in nil }) {
        if typed == lastCommittedTyping, fragment.isEmpty { return }
        var typed = typed
        if let last = lastCommittedTyping, fragment.isEmpty, typed.count > last.count, typed.hasPrefix(last) {
            // Fast typing: the field handed back the committed text with the next keystrokes
            // after it ("ada@x.com,b"). Only what follows is new.
            typed = String(typed.dropFirst(last.count))
        }
        let before = tokens.count
        applyTyping(typed, accepting: suggest)
        lastCommittedTyping = tokens.count != before || (fragment.isEmpty && !typed.isEmpty) ? typed : nil
    }

    private mutating func applyTyping(_ typed: String, accepting suggest: Suggest) {
        selected = nil
        if Self.looksLikeList(typed) {
            var parts = Self.listParts(typed)
            // The field echoing names already here with the next keystroke after them
            // ("ada@x.com,b", even after a stale echo cleared `lastCommittedTyping`): that
            // last part is still being typed. A real paste's last word stays a chip to fix.
            var unfinished = ""
            if parts.count > 1, let last = typed.last, last != ",", last != ";", !last.isNewline,
               let tail = parts.last?.trimmingCharacters(in: .whitespaces), !tail.contains("@"),
               parts.dropLast().flatMap({ Self.entries(inPart: $0) }).allSatisfy({ excluded.contains($0.id) }) {
                unfinished = tail
                parts.removeLast()
            }
            for entry in parts.flatMap({ Self.entries(inPart: $0) }) { append(entry) }
            fragment = unfinished
            return
        }
        guard let last = typed.last else { fragment = ""; return }
        let before = String(typed.dropLast())
        if last == "," || last == ";" {
            accept(before, suggest: suggest)
        } else if last == " ", before.contains("@") {
            commit(before)
        } else {
            fragment = typed
        }
    }

    /// Return: the fragment becomes a token by the same rule as a typed comma. Nothing happens
    /// for an empty fragment.
    mutating func submit(accepting suggest: Suggest = { _ in nil }) {
        accept(fragment, suggest: suggest)
    }

    private mutating func accept(_ typed: String, suggest: Suggest) {
        let trimmed = typed.trimmingCharacters(in: .whitespaces)
        guard !trimmed.isEmpty else { fragment = ""; return }
        if !MailContact.isPlausibleEmailAddress(trimmed), let match = suggest(trimmed) {
            commit(match.address, name: match.name)
        } else {
            commit(trimmed)
        }
    }

    mutating func remove(_ id: String) {
        tokens.removeAll { $0.id == id.lowercased() }
        if selected == id.lowercased() { selected = nil }
    }

    /// Takes a token out to change it: it goes back to being the fragment.
    mutating func edit(_ id: String) {
        guard let token = tokens.first(where: { $0.id == id.lowercased() }) else { return }
        remove(id)
        fragment = token.address
    }

    /// A tap on a token: selects it, or clears the selection when it was already selected.
    mutating func toggleSelection(_ id: String) {
        selected = selected == id ? nil : id
    }

    /// Removes the selected token, if there is one.
    mutating func removeSelected() {
        guard let selected else { return }
        remove(selected)
    }

    /// Backspace with nothing typed: the selected token goes, else the last one, whole.
    mutating func deleteBackward() {
        guard fragment.isEmpty else { return }
        if let selected {
            remove(selected)
        } else if let last = tokens.last {
            remove(last.id)
        }
    }

    /// Moves the token `id` from the field `source` holds to the field `destination` holds
    /// (To, Cc, Bcc), keeping its name. Returns both fields' new text; unchanged when the token
    /// isn't in `source`.
    static func move(_ id: String, from source: String, to destination: String) -> (source: String, destination: String) {
        var from = prefilled(source)
        guard let token = from.tokens.first(where: { $0.id == id.lowercased() }) else { return (source, destination) }
        from.remove(id)
        var into = prefilled(destination)
        into.append(token)
        return (from.text, into.text)
    }

    private mutating func append(_ token: RecipientToken) {
        guard !token.address.isEmpty, !excluded.contains(token.id) else { return }
        tokens.append(token)
    }

    // MARK: Parsing

    /// Whether `text` holds more than one entry: what a paste brings, since typing commits
    /// at each separator.
    private static func looksLikeList(_ text: String) -> Bool {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.contains(where: { $0 == "," || $0 == ";" || $0.isNewline }) {
            // A single entry ending in a separator is ordinary typing.
            return listParts(String(trimmed.dropLast())).count > 1 || listEntries(text).count > 1
        }
        return trimmed.filter { $0 == "@" }.count > 1
    }

    /// The entries in a pasted list. It splits at commas, semicolons and line breaks, and at
    /// spaces between addresses (a single-line field turns a pasted list's line breaks into
    /// spaces). `Name <address>` keeps its name; words before an address name it; a word after
    /// one is an entry of its own.
    static func listEntries(_ text: String) -> [RecipientToken] {
        listParts(text).flatMap { entries(inPart: $0) }
    }

    /// `text` split at commas, semicolons and line breaks outside quotes and angle brackets,
    /// so `"Doe, John" <j@x.com>` stays one entry.
    static func listParts(_ text: String) -> [String] {
        split(text, at: { $0 == "," || $0 == ";" || $0.isNewline })
            .filter { !$0.trimmingCharacters(in: .whitespaces).isEmpty }
    }

    /// `text` split at commas, semicolons and line breaks outside quotes and angle brackets, empty
    /// pieces kept: the last piece is what comes after the last separator.
    static func splitKeepingEmpties(_ text: String) -> [String] {
        split(text, at: { $0 == "," || $0 == ";" || $0.isNewline })
    }

    /// `text` split at each `separator` outside quotes and angle brackets, empty pieces kept.
    /// Inside quotes a backslash escapes the next character (`"Ann \"A\" Lee"`).
    private static func split(_ text: String, at separator: (Character) -> Bool) -> [String] {
        var parts: [String] = []
        var current = ""
        var inQuotes = false
        var escaped = false
        var angleDepth = 0
        for character in text {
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
            } else if !inQuotes, angleDepth == 0, separator(character) {
                parts.append(current)
                current = ""
                continue
            }
            current.append(character)
        }
        parts.append(current)
        return parts
    }

    /// The entries of one piece (no separators outside quotes and brackets). Every address in
    /// it is an entry; text left over that isn't an address (a word after `<…>`, an empty
    /// `<>`) is an entry too, so it shows as an invalid chip rather than vanishing.
    static func entries(inPart rawPart: String) -> [RecipientToken] {
        var part = rawPart.trimmingCharacters(in: .whitespaces)
        var found: [RecipientToken] = []
        // `Name <address>` pieces first, each with whatever words lead up to it as its name.
        while let open = part.firstIndex(of: "<"), let close = part[open...].firstIndex(of: ">") {
            let lead = String(part[..<open])
            let address = part[part.index(after: open)..<close].trimmingCharacters(in: .whitespaces)
            let leadWords = quotedAwareWords(lead)
            // Addresses typed bare before the bracketed one are entries of their own; a quoted
            // name (`"ann@x.com" <ann@x.com>`) and a repeat of the bracketed address aren't.
            let bare = leadWords.filter {
                !$0.quoted && $0.text.contains("@") && $0.text.lowercased() != address.lowercased()
            }
            found += bare.map { RecipientToken(address: $0.text, name: nil) }
            let name = leadWords.filter { $0.quoted || !$0.text.contains("@") }.map(\.text).joined(separator: " ")
                .trimmingCharacters(in: CharacterSet(charactersIn: "\"' "))
            if address.isEmpty {
                // `Name <>`: nothing to send to; kept as typed, to show red.
                found.append(RecipientToken(address: String(part[...close]).trimmingCharacters(in: .whitespaces), name: nil))
            } else {
                found.append(RecipientToken(address: address, name: name.isEmpty ? nil : name))
            }
            part = String(part[part.index(after: close)...]).trimmingCharacters(in: .whitespaces)
        }
        let words = part.split(whereSeparator: \.isWhitespace).map(String.init)
        guard !words.isEmpty else { return found }
        guard let firstAddress = words.firstIndex(where: { $0.contains("@") }) else {
            // No address at all: a name, or a typo, kept as one entry to fix.
            return found + [RecipientToken(address: words.joined(separator: " "), name: nil)]
        }
        let name = words[..<firstAddress].joined(separator: " ")
        found.append(RecipientToken(address: words[firstAddress], name: name.isEmpty ? nil : name))
        found += words[(firstAddress + 1)...].map { RecipientToken(address: $0, name: nil) }
        return found
    }

    /// `text`'s words, a quoted run (`"Doe, John"`) being one word marked quoted.
    private static func quotedAwareWords(_ text: String) -> [(text: String, quoted: Bool)] {
        var words: [(text: String, quoted: Bool)] = []
        var current = ""
        var inQuotes = false
        var escaped = false
        func flush(quoted: Bool) {
            let word = current.trimmingCharacters(in: .whitespaces)
            if !word.isEmpty { words.append((word, quoted)) }
            current = ""
        }
        for character in text {
            if escaped {
                current.append(character)
                escaped = false
            } else if inQuotes, character == "\\" {
                escaped = true
            } else if character == "\"" {
                flush(quoted: inQuotes)
                inQuotes.toggle()
            } else if !inQuotes, character.isWhitespace {
                flush(quoted: false)
            } else {
                current.append(character)
            }
        }
        flush(quoted: inQuotes)
        return words
    }

    /// One entry: `Name <address>` or a bare address (or whatever was typed, to show red).
    private static func entry(_ raw: String) -> RecipientToken {
        let trimmed = raw.trimmingCharacters(in: .whitespaces)
        if trimmed.contains("<"), let token = entries(inPart: trimmed).last { return token }
        return RecipientToken(address: trimmed, name: nil)
    }
}
