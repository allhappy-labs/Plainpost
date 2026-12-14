import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostDB
import XCTest

/// `CoreMailSearchService` (P5-S2a), the apps' search through the store's reader core: what the vector families
/// don't pin. Paging refusals keep their meaning across the bridge, the field's synchronous grammar answers its
/// suggestion context and tokens, Ask Mail's candidates carry the message's List-Unsubscribe, and a store without a reader is
/// unavailable, never a crash.
final class CoreMailSearchServiceTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    // MARK: Cursors

    /// After a ResetStore the core's file has a new cursor key, so a cursor from before answers STALE_CURSOR (the
    /// view model's quiet restart from page 1), where a cursor the core never signed is INVALID_CURSOR (an error).
    /// Another store's file stands for the reset file: its own key, the same mail.
    func testACursorFromBeforeAStoreResetIsStaleAndOneTheCoreNeverSignedIsInvalid() async throws {
        let before = try store(messages: 3)
        let afterReset = try store(messages: 3)
        let page1 = try await CoreMailSearchService(store: before)
            .search(MailSearchRequest(query: "project", mode: .messages, limit: 1))
        XCTAssertEqual(page1.hits.count, 1)
        let cursor = try XCTUnwrap(page1.nextCursor)

        let page2 = try await CoreMailSearchService(store: before)
            .search(MailSearchRequest(query: "project", mode: .messages, limit: 1, cursor: cursor))
        XCTAssertEqual(page2.hits.count, 1, "the same file pages on")
        XCTAssertNotEqual(page2.hits.first?.id, page1.hits.first?.id)

        await assertSearch(afterReset, cursor: cursor, throws: .staleCursor)
        await assertSearch(before, cursor: MailSearchCursor(rawValue: "not-a-cursor"), throws: .invalidCursor)
        var forged = Array(cursor.rawValue)
        forged[forged.count / 2] = forged[forged.count / 2] == "A" ? "B" : "A"
        await assertSearch(before, cursor: MailSearchCursor(rawValue: String(forged)), throws: .invalidCursor)
    }

    private func assertSearch(
        _ store: SQLiteMailStore, cursor: MailSearchCursor, throws expected: MailSearchError,
        file: StaticString = #filePath, line: UInt = #line
    ) async {
        do {
            _ = try await CoreMailSearchService(store: store)
                .search(MailSearchRequest(query: "project", mode: .messages, limit: 1, cursor: cursor))
            XCTFail("expected \(expected)", file: file, line: line)
        } catch {
            XCTAssertEqual(error as? MailSearchError, expected, file: file, line: line)
        }
    }

    // MARK: The field's grammar

    /// The suggestion context the view model reads synchronously on every selection change comes from the core's
    /// `ParseSearchQuery` (search-query-v1 doesn't pin it; the Go port's unit cases came from the Swift grammar's,
    /// deleted in P5-f): the word under the caret and the field it sits in.
    func testTheSuggestionContextIsTheWordAndFieldUnderTheSelection() throws {
        let service = CoreMailSearchService(store: try store(messages: 0))
        func context(_ query: String, at location: Int, length: Int = 0) -> MailSearchSuggestionContext? {
            service.suggestionContext(in: query, selection: .init(location: location, length: length))
        }
        XCTAssertEqual(context("from:alex", at: 9), .init(replacementRange: .init(location: 5, length: 4), canonicalField: "from"))
        XCTAssertEqual(context("fro", at: 3), .init(replacementRange: .init(location: 0, length: 3), canonicalField: nil))
        XCTAssertEqual(context("to:", at: 3), .init(replacementRange: .init(location: 3, length: 0), canonicalField: "to"))
        XCTAssertEqual(
            context("project from:al", at: 15), .init(replacementRange: .init(location: 13, length: 2), canonicalField: "from")
        )
        XCTAssertEqual(
            context("from:(al OR bob)", at: 8), .init(replacementRange: .init(location: 6, length: 2), canonicalField: "from")
        )
        XCTAssertNil(context("from:alex", at: 10), "a selection past the query has none")
    }

    /// The chips' presentation tokens are the parse's tokens (search-query-v1 pins those); a query that doesn't parse
    /// has none.
    func testThePresentationTokensAreTheParsesTokens() throws {
        let service = CoreMailSearchService(store: try store(messages: 0))
        for query in ["from:alex budget", #"subject:"Q3 plan" -has:attachment"#, "(a OR b) to:sam", "before:2026-03-01"] {
            let tokens = try XCTUnwrap(service.presentationTokens(in: query), query)
            XCTAssertFalse(tokens.isEmpty, query)
            XCTAssertEqual(tokens, try service.parse(query).tokens, query)
        }
        XCTAssertNil(service.presentationTokens(in: "from:"))
        XCTAssertNil(service.presentationTokens(in: "(open"))
        XCTAssertThrowsError(try service.parse("from:")) { error in
            XCTAssertEqual((error as? MailSearchError)?.code, "INVALID_QUERY")
        }
    }

    /// `MailSearchQueryBounds` (the host's check and the MCP tool's `maxLength`) is the core's: the grammar takes a
    /// query of exactly the maximum characters and refuses one more with that maximum.
    func testTheQueryBoundsAreTheCores() throws {
        let service = CoreMailSearchService(store: try store(messages: 0))
        let maximum = MailSearchQueryBounds.maximumQueryCharacters
        XCTAssertNoThrow(try service.parse(String(repeating: "a", count: maximum)))
        XCTAssertThrowsError(try service.parse(String(repeating: "a", count: maximum + 1))) { error in
            XCTAssertEqual(error as? MailSearchError, .requestTooLarge(maximum: maximum))
        }
        XCTAssertEqual(MailSearchQueryBounds.maximumQueryUTF8Bytes, maximum * 4)
    }

    /// A pasted query far past the grammar's limit is refused here, before it crosses the ABI.
    func testAQueryFarPastTheLimitIsTooLargeWithoutAskingTheCore() async throws {
        let service = CoreMailSearchService(reader: { throw CancellationError() })
        let huge = String(repeating: "x", count: 9_000)
        do {
            _ = try await service.search(MailSearchRequest(query: huge))
            XCTFail("expected requestTooLarge")
        } catch {
            XCTAssertEqual(error as? MailSearchError, .requestTooLarge(maximum: 2_048))
        }
        XCTAssertNil(service.suggestionContext(in: huge, selection: .init(location: 0, length: 0)))
    }

    /// Without a reader for the store's core file (a host that didn't install one) search is unavailable: no
    /// fallback, no crash, and the field just has no suggestion context.
    func testWithoutAReaderSearchIsUnavailable() async throws {
        let service = CoreMailSearchService(reader: { throw CoreReadBoundaryError.noCoreReader(function: "test") })
        do {
            _ = try await service.search(MailSearchRequest(query: "project"))
            XCTFail("expected unavailable")
        } catch {
            XCTAssertEqual(error as? MailSearchError, .unavailable)
        }
        let indexState = await service.indexState()
        XCTAssertEqual(indexState, .unavailable)
        XCTAssertNil(service.suggestionContext(in: "from:a", selection: .init(location: 6, length: 0)))
        XCTAssertNil(service.presentationTokens(in: "from:a"))
    }

    func testIndexStateAndSuggestionsAnswerThroughTheCore() async throws {
        let store = try store(messages: 2)
        let service = CoreMailSearchService(store: store)
        let state = await service.indexState()
        XCTAssertEqual(state, .ready)
        let sections = try await service.suggestions(MailSearchSuggestionRequest(
            query: "from:sen", recentQueries: ["project"], activeRange: .init(location: 5, length: 3)
        ))
        XCTAssertTrue(sections.contains { $0.kind == .people }, "\(sections)")
        let selected = CoreMailSearchService(store: store, selectedAccountID: AccountID("acc_other"))
        let selectedState = await selected.indexState()
        XCTAssertEqual(selectedState, .unavailable, "an account the store doesn't have")
    }

    // MARK: The page's decoder (P5-S2c)

    /// `CoreSearchPageDecoder` reads the core's pages into the same models as the generated codecs did, from a
    /// call's envelope and from a submit's CallResult event, over messages and conversations, every page of a
    /// cursor, escapes and non-ASCII text, and refusals (which keep the generated path's meaning).
    func testThePageDecoderMatchesTheGeneratedCodecs() async throws {
        let store = try store(messages: 0)
        let hostile = "Project \"q\" \\ <b>&amp;</b> \u{2028} é 😀 \t tab"
        for index in 0..<23 {
            try commit(store, id: "m\(index)", subject: index % 5 == 0 ? hostile : "Project update \(index)",
                       listUnsubscribe: nil, uid: index + 1)
        }
        let reader = try XCTUnwrap(store.coreMailReader)
        var compared = 0
        for query in ["project", "from:sender", #""project update""#, "subject:(update OR q)", "nothingmatches"] {
            for mode in [CoreAPIV1.SearchMode.messages, .conversations] {
                var cursor: String?
                repeat {
                    let request = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .search(.init(
                        query: query, scope: .init(accountIDs: [], mailboxIDs: []), mode: mode, limit: 7,
                        cursor: cursor, now: 1_794_304_800, timeZone: "Europe/Berlin"
                    ))))
                    let raw = try reader.callRaw(request)
                    let generated = try Self.generatedResponse(raw)
                    XCTAssertEqual(try CoreSearchPageDecoder.response(.init(data: raw, form: .envelope)), generated, query)
                    let submitted = try await reader.submitRawJSON(request)
                    XCTAssertEqual(submitted.form, .callResultEvent)
                    let fromEvent = try CoreSearchPageDecoder.response(submitted)
                    XCTAssertEqual(fromEvent.hits, generated.hits, query)
                    compared += generated.hits.count
                    cursor = generated.nextCursor?.rawValue
                } while cursor != nil
            }
        }
        XCTAssertGreaterThan(compared, 100)

        // A refusal keeps its meaning, through either form.
        let refused = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .search(.init(
            query: "from:", scope: .init(accountIDs: [], mailboxIDs: []), mode: .messages, limit: 7,
            now: 1_794_304_800, timeZone: "Europe/Berlin"
        ))))
        for raw in [CoreRawResponse(data: try reader.callRaw(refused), form: .envelope), try await reader.submitRawJSON(refused)] {
            XCTAssertThrowsError(try CoreSearchPageDecoder.response(raw)) { error in
                XCTAssertEqual((error as? MailSearchError)?.code, "INVALID_QUERY")
            }
        }
    }

    /// What the generated decoder refuses, the page's decoder refuses as unavailable: a missing member, a number
    /// for a boolean, a fraction for a count, an unknown hit kind or mode, text that isn't JSON.
    func testThePageDecoderRefusesWhatTheGeneratedCodecsRefuse() throws {
        let hit = #"{"kind":"message","stableID":"s","messageID":"m","threadID":"t","accountID":"a","sender":"x@y","recipients":[],"subject":"S","snippet":{"text":"S","highlights":[{"location":0,"length":1}]},"isUnread":false,"isFlagged":false,"isDelegated":false,"mailboxIDs":[],"hasAttachments":false,"hasDocuments":false}"#
        let conversation = #"{"kind":"conversation","stableID":"c","threadID":"t","accountID":"a","bestMatchingMessageID":"m","subject":"S","participants":["P"],"latestActivity":1780000000.25,"snippet":{"text":"S","highlights":[]},"matchingMessageCount":1,"totalMessageCount":2,"receivedMessageCount":2,"unreadMessageCount":0,"hasAttachments":true,"hasDocuments":false}"#
        func page(_ hits: String, mode: String = "messages") -> CoreRawResponse {
            CoreRawResponse(data: Data(#"{"ok":true,"result":{"kind":"SearchResult","parsedQuery":{"expression":{"type":"term","text":"s","prefix":true},"tokens":[],"canonicalQuery":"s"},"mode":"\#(mode)","scope":{"accountIDs":[],"mailboxIDs":[]},"hits":[\#(hits)],"indexRevision":"1"}}"#.utf8), form: .envelope)
        }
        for valid in [page(hit), page(conversation, mode: "conversations"), page("\(hit),\(conversation)")] {
            XCTAssertEqual(try CoreSearchPageDecoder.response(valid), try Self.generatedResponse(valid.data))
        }
        let event = CoreRawResponse(
            data: Data(#"{"seq":9,"event":{"kind":"CallResult","callID":3,"response":"#.utf8) + page(hit).data + Data("}}".utf8),
            form: .callResultEvent
        )
        XCTAssertEqual(try CoreSearchPageDecoder.response(event), try Self.generatedResponse(page(hit).data))

        let refused: [CoreRawResponse] = [
            page(hit.replacingOccurrences(of: #""subject":"S","#, with: "")),
            page(hit.replacingOccurrences(of: #""isUnread":false"#, with: #""isUnread":0"#)),
            page(conversation.replacingOccurrences(of: #""totalMessageCount":2"#, with: #""totalMessageCount":2.5"#)),
            page(hit.replacingOccurrences(of: #""kind":"message""#, with: #""kind":"thread""#)),
            page(hit, mode: "threads"),
            page(hit.replacingOccurrences(of: #""sender":"x@y""#, with: #""sender":null"#)),
            CoreRawResponse(data: Data("not json".utf8), form: .envelope),
            CoreRawResponse(data: page(hit).data, form: .callResultEvent),
        ]
        for raw in refused {
            XCTAssertThrowsError(try Self.generatedResponse(raw.form == .envelope ? raw.data : Data("x".utf8)))
            XCTAssertThrowsError(try CoreSearchPageDecoder.response(raw)) { error in
                XCTAssertEqual(error as? MailSearchError, .unavailable, String(decoding: raw.data, as: UTF8.self))
            }
        }
    }

    /// The page as the generated codecs read it (the path before P5-S2c).
    private static func generatedResponse(_ raw: Data) throws -> MailSearchResponse {
        let response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        guard case .searchResult(let page) = try CoreSearchMapping.result(of: response) else { throw MailSearchError.unavailable }
        return MailSearchResponse(
            parsedQuery: try CoreSearchMapping.parsedQuery(page.parsedQuery),
            mode: page.mode == .messages ? .messages : .conversations,
            scope: MailSearchSelectionScope(
                accountIDs: page.scope.accountIDs.map { AccountID($0) }, mailboxIDs: page.scope.mailboxIDs.map { MailboxID($0) }
            ),
            hits: try page.hits.map(CoreSearchMapping.hit),
            nextCursor: page.nextCursor.map(MailSearchCursor.init(rawValue:)),
            indexRevision: page.indexRevision
        )
    }

    // MARK: Ask Mail

    /// knowledge-v1 pins Ask Mail's order and snippets, not the candidates' message facts. Swift's ranked row read no
    /// List-Unsubscribe column (its candidates had none); the core's `KnowledgeSearch` returns the full message
    /// summary, so a candidate carries the links an Ask Mail answer can offer, as `messageSummary(id:)` does.
    func testAskMailCandidatesCarryTheMessagesListUnsubscribe() throws {
        let store = try store(messages: 0)
        let header = ListUnsubscribe.parse(
            listUnsubscribe: "<https://lists.example.com/u?id=42>, <mailto:leave@lists.example.com>",
            listUnsubscribePost: "List-Unsubscribe=One-Click"
        )
        XCTAssertNotNil(header)
        try commit(store, id: "news", subject: "Weekly lisbon digest", listUnsubscribe: header)
        try commit(store, id: "plain", subject: "Lisbon trip", listUnsubscribe: nil)

        let candidates = try store.rankedMailSearch(MailKnowledgeQuery(
            text: "lisbon", scope: .allMail, activeConversationKey: nil, accountID: nil,
            filter: MailKnowledgeFilter(), limit: 10
        ))
        XCTAssertEqual(Set(candidates.map(\.message.id.rawValue)), ["news", "plain"])
        XCTAssertEqual(candidates.first { $0.message.id.rawValue == "news" }?.message.listUnsubscribe, header)
        XCTAssertNil(candidates.first { $0.message.id.rawValue == "plain" }?.message.listUnsubscribe)
        XCTAssertEqual(candidates.map(\.lexicalRank), Array(1...candidates.count))
        XCTAssertEqual(try store.searchMessages("weekly lisbon"), [MessageID("news")])
        XCTAssertEqual(try store.searchMessages("   "), [])
    }

    // MARK: Fixtures

    private func store(messages count: Int) throws -> SQLiteMailStore {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("core-search-service-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
        // Test core files are copies of one template, so they'd share its cursor key; a file the core made has
        // its own (the DDL's randomblob), as each one here must.
        try store.databasePool.write { database in
            try database.execute(sql: """
                UPDATE core.core_store_meta SET value = lower(hex(randomblob(32))) WHERE key = 'search_cursor_key'
                """)
        }
        try store.cacheAccounts([Account(
            id: Self.account, displayName: "Me", email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )])
        try store.cacheMailboxes([Mailbox(
            id: MailboxID("mb-inbox"), accountID: Self.account, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"
        )])
        for index in 0..<count {
            try commit(store, id: "m\(index)", subject: "Project update \(index)", listUnsubscribe: nil, uid: index + 1)
        }
        return store
    }

    private static let account = AccountID("acc_core_search")

    private func commit(
        _ store: SQLiteMailStore, id: String, subject: String, listUnsubscribe: ListUnsubscribe?, uid: Int? = nil
    ) throws {
        let message = MessageSummary(
            id: MessageID(id), threadID: ThreadID("thread-\(id)"), from: EmailAddress("sender@example.com"),
            fromDisplayName: "Sender", subject: subject, preview: subject, smartCategory: .personal, labels: [],
            isSeen: false, mailboxPath: "INBOX", isDeleted: false, body: subject,
            sentAt: Date(timeIntervalSince1970: 1_780_000_000 + Double(uid ?? id.count))
        ).withListUnsubscribe(listUnsubscribe)
        _ = try store.commitIncomingMessage(
            message,
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: Self.account, mailboxPath: "INBOX", uidValidity: 1, uid: uid ?? (100 + id.count),
            notificationEligible: false
        )
    }
}
