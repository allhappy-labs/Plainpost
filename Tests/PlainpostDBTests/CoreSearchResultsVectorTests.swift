import Foundation
import GRDB
import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
import XCTest

/// Reads Protocol/search-results-v1 through the bridge (P5-S2a): what the apps' search answers over a stored corpus, now
/// that it runs in the core.
/// - search-v1.json: each case stores its accounts, mailboxes and messages through `SQLiteMailStore` as
///   `SearchResultsVectorTests` does (the DEBUG seeding attach writes the core's file, the Swift projection writer its
///   search documents, as ImportPending brings them over), then runs its steps through `CoreMailSearchService` on the
///   store's reader core (`Search`, `SearchSuggestions`, `SearchIndexState` submits), with the case's now, zone and nonce.
/// - knowledge-v1.json: Ask Mail's lexical retrieval, `rankedMailSearch` and `searchMessages`, which call the core's
///   `KnowledgeSearch`.
/// Raw bm25 scores, the index revision and cursor bytes aren't pinned: a later page follows the previous step's
/// `nextCursor`. The Go reader is `TestVectorSearchResults` (core/store/sqlite); the Swift capture reader
/// (`SearchResultsVectorTests`) goes with the Swift service in P5-S2b.
final class CoreSearchResultsVectorTests: XCTestCase {
    private static let family = "search-results-v1"

    func testVectorSearch() async throws {
        try await run("search-v1.json") { vector in
            try await Self.searchCase(try vector.decodeInput(SearchInput.self))
        }
    }

    func testVectorKnowledge() async throws {
        try await run("knowledge-v1.json") { vector in
            try Self.knowledgeCase(try vector.decodeInput(KnowledgeInput.self))
        }
    }

    // MARK: - Input

    fileprivate struct AccountInput: Decodable {
        let id: String
        let email: String
    }

    fileprivate struct MailboxInput: Decodable {
        let id: String
        let accountID: String
        let name: String
        let path: String
        let specialUse: String?
    }

    fileprivate struct AttachmentInput: Decodable {
        let filename: String
        let mimeType: String?
    }

    fileprivate struct MembershipInput: Decodable {
        let mailboxPath: String
        let uid: Int
        let flags: String
    }

    fileprivate struct MessageInput: Decodable {
        let id: String
        let accountID: String
        let threadID: String?
        let from: String
        let fromDisplayName: String?
        let subject: String
        let preview: String
        let body: String
        let bodyHTML: String?
        let labels: [String]
        let isSeen: Bool
        let isDeleted: Bool
        let sentAt: String?
        let to: [String]
        let cc: [String]
        let bcc: [String]
        let attachments: [AttachmentInput]
        let identifiers: [String]
        let smartCategory: String
        let memberships: [MembershipInput]
    }

    private struct RangeInput: Decodable {
        let start: Int
        let length: Int
    }

    private struct ScopeInput: Decodable {
        let accountIDs: [String]
        let mailboxIDs: [String]

        var scope: MailSearchSelectionScope {
            MailSearchSelectionScope(accountIDs: accountIDs.map { AccountID($0) }, mailboxIDs: mailboxIDs.map { MailboxID($0) })
        }
    }

    private enum CursorInput: Decodable {
        case none, previous, text(String)

        init(from decoder: Decoder) throws {
            if let word = try? decoder.singleValueContainer().decode(String.self) {
                switch word {
                case "none": self = .none
                case "previous": self = .previous
                default: throw SwiftCapturedVectors.Unreadable(description: "unknown cursor \(word)")
                }
                return
            }
            struct Literal: Decodable { let text: String }
            self = .text(try Literal(from: decoder).text)
        }
    }

    private struct SearchStep: Decodable {
        let query: String
        let scope: ScopeInput
        let mode: MailSearchMode
        let limit: Int
        let cursor: CursorInput
    }

    private struct SuggestionStep: Decodable {
        let query: String
        let scope: ScopeInput
        let recentQueries: [String]
        let activeRange: RangeInput?
    }

    private struct ClockStep: Decodable { let seconds: Int }
    private struct StateStep: Decodable { let accountID: String; let state: String }
    private struct HoldStep: Decodable { let messageID: String; let accountID: String; let hold: String }
    private struct Empty: Decodable {}

    private struct Step: Decodable {
        let search: SearchStep?
        let suggestions: SuggestionStep?
        let indexState: Empty?
        let advanceClock: ClockStep?
        let commit: MessageInput?
        let setIndexState: StateStep?
        let holdFromInbox: HoldStep?
    }

    private struct SearchInput: Decodable {
        let now: String
        let timeZone: String
        let snippetMarkerNonce: String?
        let selectedAccountID: String?
        let accounts: [AccountInput]
        let mailboxes: [MailboxInput]
        let messages: [MessageInput]
        let steps: [Step]
    }

    private struct FilterInput: Decodable {
        let unreadOnly: Bool
        let mailbox: MailMailboxFilter
        let senderContains: String?
        let sentAfter: String?
        let sentBefore: String?
        let categories: [String]
    }

    private struct RankedRequest: Decodable {
        let text: String
        let scope: MailRetrievalScope
        let activeConversationKey: String?
        let accountID: String?
        let filter: FilterInput
        let limit: Int
    }

    private struct PhraseRequest: Decodable {
        let query: String
        let limit: Int
    }

    private struct KnowledgeRequest: Decodable {
        let ranked: RankedRequest?
        let searchMessages: PhraseRequest?
    }

    private struct KnowledgeInput: Decodable {
        let accounts: [AccountInput]
        let mailboxes: [MailboxInput]
        let messages: [MessageInput]
        let request: KnowledgeRequest
    }

    // MARK: - Cases

    private static func searchCase(_ input: SearchInput) async throws -> ProtocolJSON {
        let corpus = try CoreCorpus(accounts: input.accounts, mailboxes: input.mailboxes, messages: input.messages)
        defer { corpus.remove() }
        let clock = CoreVectorClock(try SwiftCapturedVectors.date(input.now))
        let nonce = input.snippetMarkerNonce
        let zone = try SwiftCapturedVectors.timeZone(input.timeZone)
        var nonceSource: (@Sendable () -> String)?
        if let nonce { nonceSource = { nonce } }
        let service = CoreMailSearchService(
            store: corpus.store,
            selectedAccountID: input.selectedAccountID.map { AccountID($0) },
            now: { clock.now() },
            timeZone: { zone },
            snippetMarkerNonce: nonceSource
        )
        var results: [ProtocolJSON] = []
        var previousCursor: MailSearchCursor?
        for (index, step) in input.steps.enumerated() {
            if let search = step.search {
                let cursor: MailSearchCursor?
                switch search.cursor {
                case .none: cursor = nil
                case .text(let text): cursor = MailSearchCursor(rawValue: text)
                case .previous:
                    guard let previousCursor else {
                        throw SwiftCapturedVectors.Unreadable(description: "step \(index): no previous nextCursor to follow")
                    }
                    cursor = previousCursor
                }
                do {
                    let response = try await service.search(MailSearchRequest(
                        query: search.query, scope: search.scope.scope, mode: search.mode, limit: search.limit, cursor: cursor
                    ))
                    previousCursor = response.nextCursor
                    results.append(.object([
                        "canonicalQuery": .string(response.parsedQuery.canonicalQuery),
                        "hits": .array(response.hits.map(hitJSON)),
                        "hasMore": .bool(response.nextCursor != nil),
                    ]))
                } catch let error as MailSearchError {
                    previousCursor = nil
                    results.append(.object(["error": errorJSON(error)]))
                }
            } else if let suggestions = step.suggestions {
                do {
                    let sections = try await service.suggestions(MailSearchSuggestionRequest(
                        query: suggestions.query,
                        scope: suggestions.scope.scope,
                        recentQueries: suggestions.recentQueries,
                        activeRange: suggestions.activeRange.map { MailSearchTextRange(location: $0.start, length: $0.length) }
                    ))
                    results.append(.object(["sections": .array(sections.map(sectionJSON))]))
                } catch let error as MailSearchError {
                    results.append(.object(["error": errorJSON(error)]))
                }
            } else if step.indexState != nil {
                results.append(.object(["indexState": .string(await service.indexState().rawValue)]))
            } else if let advance = step.advanceClock {
                clock.advance(by: TimeInterval(advance.seconds))
                results.append(.object([:]))
            } else if let message = step.commit {
                try corpus.commit(message)
                results.append(.object([:]))
            } else if let state = step.setIndexState {
                try corpus.setIndexState(state.state, accountID: state.accountID)
                results.append(.object([:]))
            } else if let hold = step.holdFromInbox {
                try corpus.holdFromInbox(hold.messageID, accountID: hold.accountID, hold: hold.hold, at: clock.now())
                results.append(.object([:]))
            } else {
                throw SwiftCapturedVectors.Unreadable(description: "step \(index) names no known kind")
            }
        }
        return .object(["steps": .array(results)])
    }

    private static func knowledgeCase(_ input: KnowledgeInput) throws -> ProtocolJSON {
        let corpus = try CoreCorpus(accounts: input.accounts, mailboxes: input.mailboxes, messages: input.messages)
        defer { corpus.remove() }
        if let ranked = input.request.ranked {
            let filter = MailKnowledgeFilter(
                unreadOnly: ranked.filter.unreadOnly,
                mailbox: ranked.filter.mailbox,
                senderContains: ranked.filter.senderContains,
                sentAfter: try ranked.filter.sentAfter.map(SwiftCapturedVectors.date),
                sentBefore: try ranked.filter.sentBefore.map(SwiftCapturedVectors.date),
                categories: try ranked.filter.categories.map { raw in
                    guard let category = SmartCategory(rawValue: raw) else {
                        throw SwiftCapturedVectors.Unreadable(description: "unknown category \(raw)")
                    }
                    return category
                }
            )
            let candidates = try corpus.store.rankedMailSearch(MailKnowledgeQuery(
                text: ranked.text,
                scope: ranked.scope,
                activeConversationKey: ranked.activeConversationKey,
                accountID: ranked.accountID.map { AccountID($0) },
                filter: filter,
                limit: ranked.limit
            ))
            return .object(["candidates": .array(candidates.map { candidate -> ProtocolJSON in
                .object([
                    "messageID": .string(candidate.message.id.rawValue),
                    "lexicalRank": .integer(Int64(candidate.lexicalRank)),
                    "snippet": .string(candidate.snippet),
                ])
            })])
        }
        if let phrase = input.request.searchMessages {
            let ids = try corpus.store.searchMessages(phrase.query, limit: phrase.limit)
            return .object(["messageIDs": .array(ids.map { ProtocolJSON.string($0.rawValue) })])
        }
        throw SwiftCapturedVectors.Unreadable(description: "the request names no known kind")
    }

    // MARK: - Output

    private static func utc(_ date: Date?) -> ProtocolJSON {
        date.map { .string(SwiftCapturedVectors.utc($0)) } ?? .null
    }

    private static func optional(_ value: String?) -> ProtocolJSON {
        value.map(ProtocolJSON.string) ?? .null
    }

    private static func rangeJSON(_ range: MailSearchTextRange) -> ProtocolJSON {
        .object(["start": .integer(Int64(range.location)), "length": .integer(Int64(range.length))])
    }

    private static func snippetJSON(_ snippet: MailSearchSnippet?) -> ProtocolJSON {
        guard let snippet else { return .null }
        return .object(["text": .string(snippet.text), "highlights": .array(snippet.highlights.map(rangeJSON))])
    }

    private static func hitJSON(_ hit: MailSearchHit) -> ProtocolJSON {
        switch hit {
        case .message(let hit):
            return .object([
                "type": .string("message"),
                "stableID": .string(hit.stableID),
                "messageID": .string(hit.messageID.rawValue),
                "threadID": .string(hit.threadID.rawValue),
                "accountID": .string(hit.accountID.rawValue),
                "sender": .string(hit.sender.rawValue),
                "senderDisplayName": optional(hit.senderDisplayName),
                "recipients": .array(hit.recipients.map { .string($0.rawValue) }),
                "subject": .string(hit.subject),
                "sentAt": utc(hit.sentAt),
                "snippet": snippetJSON(hit.snippet),
                "subjectSnippet": snippetJSON(hit.subjectSnippet),
                "isUnread": .bool(hit.isUnread),
                "isFlagged": .bool(hit.isFlagged),
                "isDelegated": .bool(hit.isDelegated),
                "mailboxIDs": .array(hit.mailboxIDs.map { .string($0.rawValue) }),
                "hasAttachments": .bool(hit.hasAttachments),
                "hasDocuments": .bool(hit.hasDocuments),
            ])
        case .conversation(let hit):
            return .object([
                "type": .string("conversation"),
                "stableID": .string(hit.stableID),
                "threadID": .string(hit.threadID.rawValue),
                "accountID": .string(hit.accountID.rawValue),
                "bestMatchingMessageID": .string(hit.bestMatchingMessageID.rawValue),
                "subject": .string(hit.subject),
                "participants": .array(hit.participants.map(ProtocolJSON.string)),
                "latestActivity": utc(hit.latestActivity),
                "snippet": snippetJSON(hit.snippet),
                "subjectSnippet": snippetJSON(hit.subjectSnippet),
                "matchingMessageCount": .integer(Int64(hit.matchingMessageCount)),
                "totalMessageCount": .integer(Int64(hit.totalMessageCount)),
                "receivedMessageCount": hit.receivedMessageCount.map { .integer(Int64($0)) } ?? .null,
                "unreadMessageCount": .integer(Int64(hit.unreadMessageCount)),
                "hasAttachments": .bool(hit.hasAttachments),
                "hasDocuments": .bool(hit.hasDocuments),
                "bestMatchSender": optional(hit.bestMatchSender?.rawValue),
                "bestMatchSenderDisplayName": optional(hit.bestMatchSenderDisplayName),
            ])
        }
    }

    private static func sectionJSON(_ section: MailSearchSuggestionSection) -> ProtocolJSON {
        .object([
            "kind": .string(section.kind.rawValue),
            "items": .array(section.items.map { item in
                .object([
                    "id": .string(item.id),
                    "title": .string(item.title),
                    "detail": .string(item.detail),
                    "insertion": .string(item.insertion),
                    "replacementRange": item.replacementRange.map(rangeJSON) ?? .null,
                ])
            }),
        ])
    }

    private static func errorJSON(_ error: MailSearchError) -> ProtocolJSON {
        var object: [String: ProtocolJSON] = ["code": .string(error.code)]
        switch error {
        case .invalidQuery(let reason, let range):
            object["reason"] = .string(reason)
            object["range"] = range.map(rangeJSON) ?? .null
        case .unsupportedField(let name, let range):
            object["name"] = .string(name)
            object["range"] = rangeJSON(range)
        case .unsupportedValue(let field, let range):
            object["field"] = .string(field)
            object["range"] = rangeJSON(range)
        case .requestTooLarge(let maximum):
            object["maximum"] = .integer(Int64(maximum))
        case .invalidCursor, .staleCursor, .rebuilding, .unavailable, .cancelled:
            break
        }
        return .object(object)
    }

    // MARK: - Running

    private func run(_ file: String, _ body: (ProtocolVectorCase) async throws -> ProtocolJSON) async throws {
        let cases = try ProtocolVectors.load(family: Self.family, file: file).cases
        var failures: [ProtocolVectorError] = []
        var ran = 0
        var pending: [String] = []
        for vector in cases {
            if vector.pendingOnSwift != nil {
                pending.append(vector.id)
                continue
            }
            ran += 1
            do {
                try SwiftCapturedVectors.check(try await body(vector), vector, family: Self.family, file: file)
            } catch let error as ProtocolVectorError where error.caseID == vector.id {
                failures.append(error)
            } catch {
                failures.append(.failed(caseID: vector.id, underlying: "\(error)"))
            }
        }
        if !failures.isEmpty {
            throw ProtocolVectorError.cases(location: "\(Self.family)/fixtures/\(file)", failures: failures)
        }
        XCTAssertEqual(ran, file == "search-v1.json" ? 157 : 27)
        print("\(Self.family)/\(file): \(ran) case(s) run, \(pending.count) pending skipped \(pending)")
    }
}

/// One case's store: a fresh `SQLiteMailStore` holding the corpus, written the way a sync writes it.
private final class CoreCorpus {
    let store: SQLiteMailStore
    private let directory: URL

    init(accounts: [CoreSearchResultsVectorTests.AccountInput], mailboxes: [CoreSearchResultsVectorTests.MailboxInput], messages: [CoreSearchResultsVectorTests.MessageInput]) throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-search-vectors-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
        try store.cacheAccounts(accounts.map {
            Account(id: AccountID($0.id), displayName: $0.id, email: EmailAddress($0.email),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        })
        try store.cacheMailboxes(mailboxes.map {
            Mailbox(id: MailboxID($0.id), accountID: AccountID($0.accountID), name: $0.name, path: $0.path,
                    specialUse: $0.specialUse)
        })
        for message in messages {
            try commit(message)
        }
    }

    /// Commits the message once per membership (as a sync meets each copy), then sets the memberships' IMAP flags
    /// and refreshes its search document.
    func commit(_ message: CoreSearchResultsVectorTests.MessageInput) throws {
        guard let first = message.memberships.first else {
            throw SwiftCapturedVectors.Unreadable(description: "\(message.id) has no membership")
        }
        let summary = MessageSummary(
            id: MessageID(message.id),
            threadID: message.threadID.map { ThreadID($0) },
            from: EmailAddress(message.from),
            fromDisplayName: message.fromDisplayName,
            subject: message.subject,
            preview: message.preview,
            smartCategory: try category(message.smartCategory),
            labels: message.labels,
            isSeen: message.isSeen,
            mailboxPath: first.mailboxPath,
            isDeleted: message.isDeleted,
            body: message.body,
            bodyHTML: message.bodyHTML,
            sentAt: try message.sentAt.map(SwiftCapturedVectors.date),
            to: message.to.map { EmailAddress($0) },
            cc: message.cc.map { EmailAddress($0) }
        )
        // The corpus is what the store keeps: a value the model would rewrite is a mistake in the case list.
        guard summary.body == message.body, summary.preview == message.preview,
              summary.fromDisplayName == message.fromDisplayName, summary.bodyHTML == message.bodyHTML else {
            throw SwiftCapturedVectors.Unreadable(
                description: "\(message.id): MessageSummary would store a different body, preview, display name or HTML"
            )
        }
        let metadata = IncomingMessageSearchMetadata(
            to: message.to.map { EmailAddress($0) },
            cc: message.cc.map { EmailAddress($0) },
            bcc: message.bcc.map { EmailAddress($0) },
            attachments: message.attachments.map { .init(filename: $0.filename, mimeType: $0.mimeType) },
            messageIdentifiers: message.identifiers
        )
        for membership in message.memberships {
            _ = try store.commitIncomingMessage(
                summary, metadata: metadata, accountID: AccountID(message.accountID),
                mailboxPath: membership.mailboxPath, uidValidity: 1, uid: membership.uid, notificationEligible: false
            )
        }
        let flagged = message.memberships.filter { !$0.flags.isEmpty }
        guard !flagged.isEmpty else { return }
        try store.databasePool.write { database in
            for membership in flagged {
                try database.execute(
                    sql: """
                        UPDATE mailbox_messages SET flags = ?
                        WHERE account_id = ? AND mailbox_path = ? AND uid_validity = 1 AND uid = ?
                        """,
                    arguments: [membership.flags, message.accountID, membership.mailboxPath, membership.uid]
                )
                guard database.changesCount == 1 else {
                    throw SwiftCapturedVectors.Unreadable(description: "\(message.id): no membership to flag")
                }
            }
            try SQLiteMailSearchProjectionWriter.refresh(messageID: MessageID(message.id), database: database)
        }
    }

    func setIndexState(_ state: String, accountID: String) throws {
        try store.databasePool.write { database in
            try database.execute(
                sql: "UPDATE mail_search_state SET state = ? WHERE account_id = ?", arguments: [state, accountID]
            )
            guard database.changesCount == 1 else {
                throw SwiftCapturedVectors.Unreadable(description: "no index state row for \(accountID)")
            }
        }
    }

    /// Holds a stored message out of the Inbox list: an unreleased skipInbox or moveToJunk rule hold, or a live
    /// Direct snooze on this device.
    func holdFromInbox(_ messageID: String, accountID: String, hold: String, at now: Date) throws {
        let seconds = now.timeIntervalSince1970
        try store.databasePool.write { database in
            switch hold {
            case "skipInbox", "moveToJunk":
                try database.execute(
                    sql: """
                        INSERT INTO mail_rule_message_actions (message_id, account_id, action, source_rule_ids_json, created_at)
                        VALUES (?, ?, ?, '[]', ?)
                        """,
                    arguments: [messageID, accountID, hold, seconds]
                )
            case "directSnooze":
                let job = "vector-snooze-\(messageID)"
                try database.execute(
                    sql: "INSERT INTO core_direct_snoozes (job_id, account_id, snoozed_at) VALUES (?, ?, ?)",
                    arguments: [job, accountID, seconds]
                )
                try database.execute(
                    sql: "INSERT INTO core_direct_snoozed_messages (job_id, message_id, position) VALUES (?, ?, 0)",
                    arguments: [job, messageID]
                )
            default:
                throw SwiftCapturedVectors.Unreadable(description: "unknown hold \(hold)")
            }
        }
    }

    func remove() {
        try? FileManager.default.removeItem(at: directory)
    }

    private func category(_ raw: String) throws -> SmartCategory {
        guard let category = SmartCategory(rawValue: raw) else {
            throw SwiftCapturedVectors.Unreadable(description: "unknown category \(raw)")
        }
        return category
    }
}

private final class CoreVectorClock: @unchecked Sendable {
    private let lock = NSLock()
    private var value: Date

    init(_ value: Date) {
        self.value = value
    }

    func now() -> Date {
        lock.withLock { value }
    }

    func advance(by interval: TimeInterval) {
        lock.withLock { value = value.addingTimeInterval(interval) }
    }
}
