import Foundation

/// The inline reply's one-line header: "Draft to Anna Li" for one person (their full name, known
/// from `name`, else the address), "Draft to Anna, Ben +2" by first name for several, or
/// "New message" / "Forward" before there are recipients.
enum ComposeHeaderTitle {
    /// The line in two parts: `lead` ("Draft", "Forward", "New message") in semibold primary, so
    /// the line reads as yours rather than as another message (and not as a link, which the
    /// accent means), then `rest` (" to Anna Li") quiet.
    struct Parts: Equatable {
        let lead: String
        let rest: String

        var text: String { lead + rest }
    }

    static let draftWord = "Draft"

    static func parts(
        mode: ComposerPresentationMode, to: String, isForward: Bool = false, name: (String) -> String? = { _ in nil }
    ) -> Parts {
        let full = text(mode: mode, to: to, isForward: isForward, name: name)
        guard full.hasPrefix(draftWord + " ") else { return Parts(lead: full, rest: "") }
        return Parts(lead: draftWord, rest: String(full.dropFirst(draftWord.count)))
    }

    static func text(
        mode _: ComposerPresentationMode, to: String, isForward: Bool = false, name: (String) -> String? = { _ in nil }
    ) -> String {
        // The closing comma commits the last address too; what's half typed isn't named yet.
        let tokens = RecipientTokenModel(text: to + ",").tokens.filter(\.isValid)
        guard !tokens.isEmpty else { return isForward ? "Forward" : "New message" }
        if tokens.count == 1, let token = tokens.first {
            let full = (token.name ?? name(token.address))?.trimmingCharacters(in: .whitespaces)
            return "Draft to " + (full.flatMap { $0.isEmpty ? nil : $0 } ?? token.address)
        }
        let shown = tokens.prefix(2).map { token -> String in
            let full = token.name ?? name(token.address)
            return full?.split(whereSeparator: \.isWhitespace).first.map(String.init) ?? token.address
        }
        let extra = tokens.count - shown.count
        return "Draft to " + shown.joined(separator: ", ") + (extra > 0 ? " +\(extra)" : "")
    }
}

/// A compose window's title: "New Message" until a subject is typed, then the subject, as Mail does.
public enum ComposeWindowTitle {
    public static let untitled = "New Message"

    public static func text(subject: String) -> String {
        let trimmed = subject.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? untitled : trimmed
    }
}

/// The empty body's text: what goes there, "Write a reply…" or "Write a message…". Never an AI
/// tip: the hint strip already shows ⌘J and the footer has the ✦ button (r5 panel).
enum ComposePlaceholder {
    static let reply = "Write a reply…"
    static let message = "Write a message…"

    static func text(mode: ComposerPresentationMode) -> String {
        mode == .newMessage ? message : reply
    }
}
