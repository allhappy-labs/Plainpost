import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// Search through the core (Spec A phase 5, decisions 1–3; P5-S2a): `Search`, `SearchSuggestions`,
/// `SearchIndexState` and `ParseSearchQuery` on the reader the store's core file has (`CoreMailStoreReaders`: the
/// iPhone's writer core, the Mac app's reader core). The engine, the grammar and the cursors are the core's; this
/// maps the app's search models to core-api-v1 and back.
///
/// - Searches and suggestions are submits: cancelling the calling task cancels the query in the core (decision 3).
/// - The grammar takes `now` and an IANA zone from the host (the core never reads its own clock or zone for it).
/// - Paging refusals keep their meaning: `staleCursor` (the store changed under the cursor, or a store reset gave
///   the file a new key) is the view model's quiet restart from page 1; `invalidCursor` (a cursor the core didn't
///   sign) is an error.
/// - The field's synchronous answers (`MailSearchQueryParsing`) are calls, made on the caller's thread.
public final class CoreMailSearchService: MailSearchService, MailSearchQueryParsing, @unchecked Sendable {
    private let reader: @Sendable () throws -> any CoreMailStoreReading
    private let selectedAccountID: AccountID?
    private let now: @Sendable () -> Date
    private let timeZone: @Sendable () -> TimeZone
    private let snippetMarkerNonce: (@Sendable () -> String)?

    /// Searches every account in the store, or with `selectedAccountID` only that one (a selected-account
    /// runtime): the core binds the scope as `SQLiteMailSearchService` did.
    public convenience init(store: SQLiteMailStore, selectedAccountID: AccountID? = nil) {
        self.init(store: store, selectedAccountID: selectedAccountID, now: { Date() },
                  timeZone: { TimeZone.autoupdatingCurrent })
    }

    package convenience init(
        store: SQLiteMailStore,
        selectedAccountID: AccountID? = nil,
        now: @escaping @Sendable () -> Date,
        timeZone: @escaping @Sendable () -> TimeZone,
        snippetMarkerNonce: (@Sendable () -> String)? = nil
    ) {
        self.init(
            reader: { try store.coreReads("CoreMailSearchService").reader },
            selectedAccountID: selectedAccountID, now: now, timeZone: timeZone, snippetMarkerNonce: snippetMarkerNonce
        )
    }

    /// Over a reader directly (the reader is looked up per request, so a host's install after construction counts).
    package init(
        reader: @escaping @Sendable () throws -> any CoreMailStoreReading,
        selectedAccountID: AccountID? = nil,
        now: @escaping @Sendable () -> Date = { Date() },
        timeZone: @escaping @Sendable () -> TimeZone = { TimeZone.autoupdatingCurrent },
        snippetMarkerNonce: (@Sendable () -> String)? = nil
    ) {
        self.reader = reader
        self.selectedAccountID = selectedAccountID
        self.now = now
        self.timeZone = timeZone
        self.snippetMarkerNonce = snippetMarkerNonce
    }

    // MARK: MailSearchService

    public func search(_ request: MailSearchRequest) async throws -> MailSearchResponse {
        try Self.requireQueryWithinBounds(request.query)
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .search(.init(
            query: request.query, scope: Self.scope(request.scope),
            mode: request.mode == .messages ? .messages : .conversations, limit: request.limit,
            cursor: request.cursor?.rawValue, now: now().timeIntervalSince1970, timeZone: zoneIdentifier(),
            selectedAccountID: selectedAccountID?.rawValue, snippetMarkerNonce: snippetMarkerNonce?()
        ))))
        // The page is read straight into the app's models (P5-S2c), not through the generated codecs.
        let raw: CoreRawResponse
        do {
            raw = try await reader().submitRawJSON(envelope)
        } catch is CancellationError {
            throw MailSearchError.cancelled
        } catch {
            throw Task.isCancelled ? MailSearchError.cancelled : MailSearchError.unavailable
        }
        return try CoreSearchPageDecoder.response(raw)
    }

    public func suggestions(_ request: MailSearchSuggestionRequest) async throws -> [MailSearchSuggestionSection] {
        try Self.requireQueryWithinBounds(request.query)
        let result = try await submit(.searchSuggestions(.init(
            query: request.query, scope: Self.scope(request.scope), recentQueries: request.recentQueries,
            activeRange: request.activeRange.map(CoreSearchMapping.range), selectedAccountID: selectedAccountID?.rawValue
        )))
        guard case .searchSuggestionsResult(let suggestions) = result else { throw MailSearchError.unavailable }
        return suggestions.sections.map { section in
            MailSearchSuggestionSection(
                kind: MailSearchSuggestionKind(rawValue: section.kind.rawValue) ?? .filters,
                items: section.items.map { item in
                    MailSearchSuggestionItem(
                        id: item.id, title: item.title, detail: item.detail, insertion: item.insertion,
                        replacementRange: item.replacementRange.map(CoreSearchMapping.range)
                    )
                }
            )
        }
    }

    public func indexState() async -> MailSearchIndexState {
        guard let result = try? await submit(.searchIndexState(.init(selectedAccountID: selectedAccountID?.rawValue))),
              case .searchIndexStateResult(let state) = result else { return .unavailable }
        return MailSearchIndexState(rawValue: state.state.rawValue) ?? .unavailable
    }

    // MARK: MailSearchQueryParsing

    /// The parse the search field shows (`ParseSearchQuery`, no scope): the expression, tokens and canonical query,
    /// or the grammar's error.
    public func parse(_ query: String) throws -> MailSearchParsedQuery {
        try Self.requireQueryWithinBounds(query)
        let result = try parseResult(query, selection: nil)
        if let error = result.error { throw CoreSearchMapping.error(error) }
        guard let parsed = result.parsed else { throw MailSearchError.unavailable }
        return try CoreSearchMapping.parsedQuery(parsed)
    }

    public func suggestionContext(in query: String, selection: MailSearchTextRange) -> MailSearchSuggestionContext? {
        guard Self.isWithinBounds(query),
              let context = try? parseResult(query, selection: selection).suggestionContext else { return nil }
        return MailSearchSuggestionContext(
            replacementRange: CoreSearchMapping.range(context.replacementRange),
            canonicalField: context.canonicalField
        )
    }

    public func presentationTokens(in query: String) -> [MailSearchPresentationToken]? {
        try? parse(query).tokens
    }

    public func refinements(
        query: String, scope: MailSearchSelectionScope, hasResults: Bool,
        accounts: [CoreAPIV1.SearchRefinementAccount], senders: [CoreAPIV1.SearchRefinementSender]
    ) -> [CoreAPIV1.SearchRefinement] {
        guard hasResults, Self.isWithinBounds(query),
              let result = try? call(.searchRefinements(.init(
                  query: query, scope: Self.scope(scope), hasResults: hasResults,
                  accounts: accounts.isEmpty ? nil : Array(accounts.prefix(Self.refinementAccountsMax)),
                  senders: senders.isEmpty ? nil : Array(senders.prefix(Self.refinementSendersMax)),
                  now: now().timeIntervalSince1970, timeZone: zoneIdentifier()
              ))),
              case .searchRefinementsResult(let refined) = result else { return [] }
        return refined.refinements
    }

    /// The most accounts and senders one `SearchRefinements` takes (its schema's `maxItems`).
    static let refinementAccountsMax = CoreAPIV1.searchRefinementsAccountsMaxItems
    static let refinementSendersMax = CoreAPIV1.searchRefinementsSendersMaxItems

    // MARK: Transport

    private func parseResult(_ query: String, selection: MailSearchTextRange?) throws -> CoreAPIV1.ParseSearchQueryResult {
        let result = try call(.parseSearchQuery(.init(
            query: query, now: now().timeIntervalSince1970, timeZone: zoneIdentifier(),
            selection: selection.map(CoreSearchMapping.range)
        )))
        guard case .parseSearchQueryResult(let parsed) = result else { throw MailSearchError.unavailable }
        return parsed
    }

    private func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        let response: CoreAPIV1.ResponseEnvelope
        do {
            response = try await reader().submitRaw(envelope)
        } catch is CancellationError {
            throw MailSearchError.cancelled
        } catch {
            throw Task.isCancelled ? MailSearchError.cancelled : MailSearchError.unavailable
        }
        return try CoreSearchMapping.result(of: response)
    }

    private func call(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        let raw: Data
        do {
            raw = try reader().callRaw(JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request)))
        } catch {
            throw MailSearchError.unavailable
        }
        guard let response = try? JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw) else {
            throw MailSearchError.unavailable
        }
        return try CoreSearchMapping.result(of: response)
    }

    private func zoneIdentifier() -> String {
        timeZone().identifier
    }

    private static func scope(_ scope: MailSearchSelectionScope) -> CoreAPIV1.SearchScope {
        .init(accountIDs: scope.accountIDs.map(\.rawValue), mailboxIDs: scope.mailboxIDs.map(\.rawValue))
    }

    /// The grammar's limit (`MailSearchQueryBounds`: 2,048 characters, at most 4 bytes each) is answered here for a
    /// query far above it, so a pasted megabyte never crosses the ABI; the core answers the same refusal for one
    /// nearer the limit.
    private static func isWithinBounds(_ query: String) -> Bool {
        query.utf8.count <= MailSearchQueryBounds.maximumQueryUTF8Bytes
    }

    private static func requireQueryWithinBounds(_ query: String) throws {
        guard isWithinBounds(query) else {
            throw MailSearchError.requestTooLarge(maximum: MailSearchQueryBounds.maximumQueryCharacters)
        }
    }
}

// MARK: - Ask Mail's lexical retrieval

/// Ask Mail's lexical retrieval through the core (`KnowledgeSearch`; P5-S2a): `rankedMailSearch` (the
/// natural-language query, filters, account and active conversation) and `searchMessages` (the whole-text phrase).
/// The candidates carry the core's message summary, List-Unsubscribe included, with an excerpt of the plain body
/// (issue 91: `bodyExcerptBytes`) and no HTML: Ask Mail sends the model 1,400 characters of a body, and 32 whole
/// newsletters were a 9 MiB reply with no ceiling.
enum CoreMailKnowledgeSearch {
    /// The plain body bytes a ranked candidate carries: well past the 1,400 characters the evidence prompt keeps.
    static let bodyExcerptBytes = 8_192

    static func ranked(_ query: MailKnowledgeQuery, client: CoreReadClient) throws -> [RankedMailKnowledgeCandidate] {
        let result = try client.call(.knowledgeSearch(.init(ranked: .init(
            text: bounded(query.text), scope: query.scope == .activeConversation ? .activeConversation : .allMail,
            activeConversationKey: query.activeConversationKey, accountID: query.accountID?.rawValue,
            filter: .init(
                unreadOnly: query.filter.unreadOnly,
                mailbox: CoreAPIV1.KnowledgeFilterMailbox(rawValue: query.filter.mailbox.rawValue) ?? .any,
                senderContains: query.filter.senderContains,
                sentAfter: query.filter.sentAfter?.timeIntervalSince1970,
                sentBefore: query.filter.sentBefore?.timeIntervalSince1970,
                categories: query.filter.categories.map(\.rawValue)
            ),
            limit: clamped(query.limit), bodyExcerptBytes: bodyExcerptBytes
        ))))
        guard case .knowledgeSearchResult(let answer) = result else { throw CoreReadClient.ReadError.unexpectedResult }
        return (answer.candidates ?? []).map { candidate in
            RankedMailKnowledgeCandidate(
                message: CoreReadMapping.summary(candidate.message), snippet: candidate.snippet,
                lexicalRank: candidate.lexicalRank, lexicalScore: candidate.lexicalScore
            )
        }
    }

    static func phrase(_ text: String, limit: Int, client: CoreReadClient) throws -> [MessageID] {
        let normalized = text.trimmingCharacters(in: .whitespacesAndNewlines)
        // A phrase past the transport's bound matches no stored document.
        guard !normalized.isEmpty, normalized.utf8.count <= CoreAPIV1.knowledgePhraseTextMaxLength else { return [] }
        let result = try client.call(.knowledgeSearch(.init(phrase: .init(text: normalized, limit: clamped(limit)))))
        guard case .knowledgeSearchResult(let answer) = result else { throw CoreReadClient.ReadError.unexpectedResult }
        return (answer.messageIDs ?? []).map { MessageID($0) }
    }

    /// The ranked query keeps its first twelve tokens, so text past the transport's bound can't change it.
    private static func bounded(_ text: String) -> String {
        guard text.utf8.count > CoreAPIV1.knowledgeRankedTextMaxLength else { return text }
        var prefix = ""
        var bytes = 0
        for character in text {
            bytes += character.utf8.count
            guard bytes <= CoreAPIV1.knowledgeRankedTextMaxLength else { break }
            prefix.append(character)
        }
        return prefix
    }

    private static func clamped(_ limit: Int) -> Int {
        min(max(limit, CoreAPIV1.knowledgeRankedLimitMinimum), CoreAPIV1.knowledgeRankedLimitMaximum)
    }
}

// MARK: - Search repair after the split

extension SQLiteMailStore {
    /// After this writer's store split brought Swift-projected rows into the core's file (ImportPending deleted its
    /// `search_repair` marker; decision 9), asks the writer core to run the repair pass: it recomputes each imported
    /// search document and rewrites only those that differ. Both apps' split paths call it once the core's reader
    /// is installed (the iPhone's writer core, the Mac service's). Nil when the split didn't run now or no reader is
    /// installed; a writer core that opens with the marker absent runs the pass anyway (a crash in between).
    @discardableResult
    public func submitSearchRepairAfterSplit() -> Task<SearchRepairOutcome?, Never>? {
        guard case .split = storeSplitOutcome, let reader = coreMailReader else { return nil }
        return Task.detached(priority: .utility) {
            do {
                let result = try await CoreReadClient(reader: reader).submit(.repairSearch(.init()))
                guard case .repairSearchResult(let repaired) = result else { return nil }
                return SearchRepairOutcome(done: repaired.done, checked: repaired.checked, rewritten: repaired.rewritten)
            } catch {
                return nil
            }
        }
    }
}

/// What the core's search repair pass did (`RepairSearch`): the documents it checked and rewrote, and whether it
/// finished (the marker is back).
public struct SearchRepairOutcome: Equatable, Sendable {
    public let done: Bool
    public let checked: Int
    public let rewritten: Int

    public init(done: Bool, checked: Int, rewritten: Int) {
        self.done = done
        self.checked = checked
        self.rewritten = rewritten
    }
}

// MARK: - Mapping

/// core-api-v1's search values as the app's search models (`MailSearchModels`), lossless both ways where the app
/// keeps the fact.
package enum CoreSearchMapping {
    static func result(of response: CoreAPIV1.ResponseEnvelope) throws -> CoreAPIV1.Result {
        if response.ok, let result = response.result { return result }
        guard let failure = response.error else { throw MailSearchError.unavailable }
        if let searchError = failure.searchError { throw error(searchError) }
        switch failure.code {
        case .closed where Task.isCancelled: throw MailSearchError.cancelled
        default: throw MailSearchError.unavailable
        }
    }

    package static func error(_ e: CoreAPIV1.SearchError) -> MailSearchError {
        let range = e.range.map(range)
        switch e.code {
        case .invalidQUERY: return .invalidQuery(reason: e.reason ?? "", range: range)
        case .unsupportedFIELD: return .unsupportedField(name: e.name ?? "", range: range ?? .init(location: 0, length: 0))
        case .unsupportedVALUE: return .unsupportedValue(field: e.field ?? "", range: range ?? .init(location: 0, length: 0))
        case .requestTOOLARGE: return .requestTooLarge(maximum: e.maximum ?? MailSearchQueryBounds.maximumQueryCharacters)
        case .invalidCURSOR: return .invalidCursor
        case .staleCURSOR: return .staleCursor
        case .searchREBUILDING: return .rebuilding
        case .searchUNAVAILABLE: return .unavailable
        case .cancelled: return .cancelled
        }
    }

    static func range(_ r: CoreAPIV1.SearchTextRange) -> MailSearchTextRange {
        MailSearchTextRange(location: r.location, length: r.length)
    }

    static func range(_ r: MailSearchTextRange) -> CoreAPIV1.SearchTextRange {
        .init(location: r.location, length: r.length)
    }

    static func date(_ seconds: Double?) -> Date? {
        seconds.map(Date.init(timeIntervalSince1970:))
    }

    package static func parsedQuery(_ p: CoreAPIV1.ParsedSearchQuery) throws -> MailSearchParsedQuery {
        MailSearchParsedQuery(
            expression: try expression(p.expression),
            tokens: p.tokens.map { token in
                MailSearchPresentationToken(
                    kind: MailSearchPresentationTokenKind(rawValue: token.kind.rawValue) ?? .text,
                    text: token.text, sourceRange: range(token.range)
                )
            },
            canonicalQuery: p.canonicalQuery
        )
    }

    struct Unmappable: Error {}

    static func expression(_ e: CoreAPIV1.SearchExpression) throws -> MailSearchQueryExpression {
        let children = try (e.children ?? []).map(expression)
        switch e.type {
        case .matchAll: return .matchAll
        case .term: return .term(e.text ?? "", prefix: e.prefix ?? false)
        case .phrase: return .phrase(e.text ?? "")
        case .field:
            guard let field = e.field.flatMap({ MailSearchTextField(rawValue: $0.rawValue) }), let child = children.first
            else { throw Unmappable() }
            return .field(field, child)
        case .content:
            guard let value = e.content.flatMap({ MailSearchContentFilter(rawValue: $0.rawValue) }) else { throw Unmappable() }
            return .content(value)
        case .state:
            guard let value = e.state.flatMap({ MailSearchStateFilter(rawValue: $0.rawValue) }) else { throw Unmappable() }
            return .state(value)
        case .location:
            guard let value = e.location.flatMap({ MailSearchLocationFilter(rawValue: $0.rawValue) }) else { throw Unmappable() }
            return .location(value)
        case .date: return .date(MailSearchDateInterval(lowerBound: date(e.lowerBound), upperBound: date(e.upperBound)))
        case .all: return .all(children)
        case .any: return .any(children)
        case .not:
            guard let child = children.first else { throw Unmappable() }
            return .not(child)
        }
    }

    static func snippet(_ s: CoreAPIV1.SearchSnippet) throws -> MailSearchSnippet {
        try MailSearchSnippet(text: s.text, highlights: s.highlights.map(range))
    }

    package static func hit(_ hit: CoreAPIV1.SearchHit) throws -> MailSearchHit {
        switch hit {
        case .message(let m):
            return .message(MailMessageSearchHit(
                stableID: m.stableID, messageID: MessageID(m.messageID), threadID: ThreadID(m.threadID),
                accountID: AccountID(m.accountID), sender: EmailAddress(m.sender), senderDisplayName: m.senderDisplayName,
                recipients: m.recipients.map { EmailAddress($0) }, subject: m.subject, sentAt: date(m.sentAt),
                snippet: try snippet(m.snippet), isUnread: m.isUnread, isFlagged: m.isFlagged, isDelegated: m.isDelegated,
                mailboxIDs: m.mailboxIDs.map { MailboxID($0) }, hasAttachments: m.hasAttachments,
                hasDocuments: m.hasDocuments, subjectSnippet: try m.subjectSnippet.map(snippet)
            ))
        case .conversation(let c):
            return .conversation(MailConversationSearchHit(
                stableID: c.stableID, threadID: ThreadID(c.threadID), accountID: AccountID(c.accountID),
                bestMatchingMessageID: MessageID(c.bestMatchingMessageID), subject: c.subject,
                participants: c.participants, latestActivity: date(c.latestActivity), snippet: try snippet(c.snippet),
                matchingMessageCount: c.matchingMessageCount, totalMessageCount: c.totalMessageCount,
                receivedMessageCount: c.receivedMessageCount, unreadMessageCount: c.unreadMessageCount,
                hasAttachments: c.hasAttachments, hasDocuments: c.hasDocuments,
                bestMatchSender: c.bestMatchSender.map { EmailAddress($0) },
                bestMatchSenderDisplayName: c.bestMatchSenderDisplayName,
                subjectSnippet: try c.subjectSnippet.map(snippet)
            ))
        }
    }
}
