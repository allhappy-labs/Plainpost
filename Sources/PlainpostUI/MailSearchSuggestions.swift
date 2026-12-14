import Foundation
import PlainpostCore

/// One row of the compact suggestion list (the iPhone's Search screen). There is no query-syntax cheat sheet:
/// `from:` and friends still work, but nothing advertises them.
enum MailSearchSuggestionRow: Equatable, Identifiable {
    case askMail(query: String)
    case person(MailSearchSuggestionItem)
    case hasAttachment
    case recent(MailSearchSuggestionItem)

    var id: String {
        switch self {
        case .askMail: "ask-mail"
        case let .person(item): "person-\(item.id)"
        case .hasAttachment: "has-attachment"
        case let .recent(item): "recent-\(item.id)"
        }
    }
}

/// What the search suggestions show and what applying one does, once for both apps (R5: the iPhone had its own
/// copy). The Mac's popover lists `orderedSections`; the iPhone's compact list is `compactRows`. Both apply a
/// suggestion the view model still presents (`MailSearchViewModel.validatedSuggestionForApplication`) through
/// `MailSearchTextInsertion`: the Mac at its field's caret (its field applies the insertion request), the iPhone,
/// whose search field reports no caret, here (`applying(_:to:selection:)` with no selection).
enum MailSearchSuggestions {
    static let order: [MailSearchSuggestionKind] = [.recent, .people, .fields, .filters]

    /// The attachment filter the compact list offers.
    static let hasAttachmentFilter = "has:attachment"

    /// The Mac's popover: one section per kind, in `order`, without empty ones.
    static func orderedSections(_ sections: [MailSearchSuggestionSection]) -> [MailSearchSuggestionSection] {
        order.compactMap { kind in
            sections.first { $0.kind == kind && !$0.items.isEmpty }
        }
    }

    /// The compact list: up to three people, "Has attachment" (unless the query has it), up to five recent
    /// searches, then "Ask Mail about …" (when a provider can answer and there's a query).
    static func compactRows(
        query: String, sections: [MailSearchSuggestionSection], canAskMail: Bool
    ) -> [MailSearchSuggestionRow] {
        let trimmed = query.trimmingCharacters(in: .whitespacesAndNewlines)
        var rows: [MailSearchSuggestionRow] = []
        rows += sections.filter { $0.kind == .people }.flatMap(\.items).prefix(3).map(MailSearchSuggestionRow.person)
        if !trimmed.lowercased().contains(hasAttachmentFilter) { rows.append(.hasAttachment) }
        rows += sections.filter { $0.kind == .recent }.flatMap(\.items).prefix(5).map(MailSearchSuggestionRow.recent)
        // Last: the searches come first, and Ask Mail is the way on when they don't answer.
        if canAskMail, !trimmed.isEmpty { rows.append(.askMail(query: trimmed)) }
        return rows
    }

    /// The query after applying `item`. Its insertion replaces the range it names; without one it goes in at
    /// `selection` (the Mac field's caret), or replaces the whole query when there is no caret (the iPhone).
    static func applying(
        _ item: MailSearchSuggestionItem, to query: String, selection: NSRange? = nil
    ) -> MailSearchTextInsertionResult {
        guard item.replacementRange != nil || selection != nil else {
            return MailSearchTextInsertionResult(
                text: item.insertion, selectedRange: NSRange(location: item.insertion.utf16.count, length: 0)
            )
        }
        return MailSearchTextInsertion.apply(
            item.insertion, to: query,
            selectedRange: selection ?? NSRange(location: query.utf16.count, length: 0),
            replacementRange: item.replacementRange
        )
    }

    /// `filter` after the query (surrounding whitespace dropped), with a space after it for the next term.
    static func addingFilter(_ filter: String, to query: String) -> String {
        let trimmed = query.trimmingCharacters(in: .whitespaces)
        return MailSearchTextInsertion.apply(
            filter, to: trimmed, selectedRange: NSRange(location: trimmed.utf16.count, length: 0)
        ).text
    }
}
