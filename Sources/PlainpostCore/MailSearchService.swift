import Foundation
import PlainpostProtocolTypes

public protocol MailSearchService: Sendable {
    func search(_ request: MailSearchRequest) async throws -> MailSearchResponse
    func suggestions(
        _ request: MailSearchSuggestionRequest
    ) async throws -> [MailSearchSuggestionSection]
    func indexState() async -> MailSearchIndexState
}

/// The search grammar's synchronous answers for the search field, read while the user types (phase 5 plan,
/// decision 1; P5-S2a): the suggestion context under a selection, and the presentation tokens the field's chips are
/// made from. The apps answer them through the core (`CoreMailSearchService`, `ParseSearchQuery`).
public protocol MailSearchQueryParsing: Sendable {
    /// The replacement range and canonical field under `selection` (UTF-16), or nil when the query can't have one.
    func suggestionContext(in query: String, selection: MailSearchTextRange) -> MailSearchSuggestionContext?
    /// The query's presentation tokens, or nil when it doesn't parse.
    func presentationTokens(in query: String) -> [MailSearchPresentationToken]?
    /// The query's expression, tokens and canonical form, or the grammar's error (`MailSearchError`).
    func parse(_ query: String) throws -> MailSearchParsedQuery
    /// The chips above a result list and the search each one leads to (`SearchRefinements`, the core's), for the
    /// search as it stands and the senders of its loaded rows; none when the core can't answer.
    func refinements(
        query: String, scope: MailSearchSelectionScope, hasResults: Bool,
        accounts: [CoreAPIV1.SearchRefinementAccount], senders: [CoreAPIV1.SearchRefinementSender]
    ) -> [CoreAPIV1.SearchRefinement]
}

public extension MailSearchQueryParsing {
    func refinements(
        query: String, scope: MailSearchSelectionScope, hasResults: Bool,
        accounts: [CoreAPIV1.SearchRefinementAccount], senders: [CoreAPIV1.SearchRefinementSender]
    ) -> [CoreAPIV1.SearchRefinement] { [] }
}

public extension MailSearchQueryParsing {
    /// A request's query as a search reads it: the scope contract first, then a blank query with a scope is every
    /// message in it (`MailSearchRequest.validate`), else the query's parse.
    func parse(_ request: MailSearchRequest) throws -> MailSearchParsedQuery {
        try request.validate()
        guard !request.query.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            return MailSearchParsedQuery(
                expression: .matchAll, tokens: [], canonicalQuery: MailSearchQueryExpression.matchAll.canonicalDescription
            )
        }
        return try parse(request.query)
    }
}

/// The provider phase of a device-wide search: one search v2 chain on the Sync Node, after the
/// device's own index.
public protocol MailProviderPhaseSearching: Sendable {
    /// The accounts in `scope` this phase searches; empty when there is no phase.
    func providerAccounts(in scope: MailSearchSelectionScope) async -> [AccountID]
    /// One v2 page (cursor nil: the first) with hits mapped to this device's messages. Restarts
    /// once on 409 `stale_cursor`. A provider or Node failure is a last page with
    /// `bodySearched` false, never a throw; only cancellation throws.
    func page(_ request: MailSearchRequest) async throws -> MailSearchResponse
}

public actor MailSearchSession {
    private let capacity: Int
    private var queries: [String] = []

    public init(capacity: Int = 10) {
        self.capacity = min(10, max(1, capacity))
    }

    public func submit(_ rawQuery: String) {
        let query = rawQuery.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !query.isEmpty else { return }

        queries.removeAll { $0.caseInsensitiveCompare(query) == .orderedSame }
        queries.insert(query, at: 0)
        queries = Array(queries.prefix(capacity))
    }

    public func recentQueries() -> [String] {
        queries
    }

    public func clear() {
        queries.removeAll(keepingCapacity: false)
    }
}
