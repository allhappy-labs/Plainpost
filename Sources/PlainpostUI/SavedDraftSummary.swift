import Foundation
import PlainpostCore

/// How a draft saved in the composer reads in a Drafts list: who it's to,
/// its subject, and its first authored line (never a quoted one, nor the
/// "On … wrote:" line above a quote).
struct SavedDraftSummary: Equatable {
    let recipients: String
    /// The recipients as a mail row's title names them: display names where the draft has
    /// them, else a name from the address. "No Recipients" when there are none.
    let recipientNames: String
    let subject: String
    let preview: String

    init(_ draft: Draft) {
        let everyone = (draft.to + draft.cc).map(\.rawValue)
        recipients = everyone.isEmpty ? "No Recipients" : everyone.joined(separator: ", ")
        let names = everyone.map { address in
            MailSenderDisplay.name(displayName: draft.recipientNames[address.lowercased()], address: address)
        }
        recipientNames = names.isEmpty ? "No Recipients" : names.joined(separator: ", ")
        let trimmed = draft.subject.trimmingCharacters(in: .whitespacesAndNewlines)
        subject = trimmed.isEmpty ? "No Subject" : trimmed
        preview = Self.firstAuthoredLine(draft.bodyPlain)
    }

    /// The first non-empty line that isn't quoted and isn't the attribution introducing a quote.
    private static func firstAuthoredLine(_ body: String) -> String {
        let lines = body
            .split(whereSeparator: \.isNewline)
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }
        for (index, line) in lines.enumerated() where !line.hasPrefix(">") {
            let introducesQuote = line.hasSuffix(":") && lines.indices.contains(index + 1) && lines[index + 1].hasPrefix(">")
            if !introducesQuote { return line }
        }
        return ""
    }
}
