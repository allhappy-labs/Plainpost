import Foundation
import ParleyCore
import PlainpostAgent
import PlainpostCore

enum MailAgentReadTools {
    static func make(backend: any MailAgentBackend) -> [any AgentTool] {
        [SearchMail(backend: backend), ReadMessage(backend: backend), ReadThread(backend: backend),
         ListAccounts(backend: backend), ListMailboxes(backend: backend), ListLabels(backend: backend),
         GetSummary(backend: backend), ShowMessages(backend: backend)]
    }

    /// The key under which a result carries what other people wrote (sender, subject, snippet,
    /// body, recipients, file names), apart from what the app knows itself (IDs, dates, flags).
    /// The system prompt tells the model to treat everything under it as data.
    static let untrustedKey = "untrusted"

    /// `fields` as a result's third-party text, under `untrustedKey`.
    static func untrusted(_ fields: [String: AgentJSON]) -> AgentJSON {
        .object([untrustedKey: .object(fields)])
    }

    /// A result row: the app's own fields at the top and, under `untrustedKey`, the third-party ones.
    static func row(_ own: [String: AgentJSON], untrusted fields: [String: AgentJSON]) -> AgentJSON {
        .object(own.merging([untrustedKey: .object(fields)]) { first, _ in first })
    }

    static func messageRow(_ message: MessageSummary, snippet: String? = nil) -> AgentJSON {
        row([
            "message_id": .string(message.id.rawValue),
            "conversation_key": .string(MailThreading.listGroupKey(for: message)),
            "date": MailAgentText.iso(message.sentAt),
            "unread": .bool(!message.isSeen),
            "flagged": .bool(message.isFlagged),
            "mailbox": .string(message.mailboxPath),
        ], untrusted: [
            "from": .string(MailAgentText.sender(message)),
            "subject": .string(message.subject),
            "snippet": .string(snippet ?? message.preview),
        ])
    }

    /// A search result row. Compact: the ID, the sender's name, the subject, the day, and whether
    /// it is unread. With a `snippet` (the search's `details`): the sender's address, folder,
    /// flag and snippet too. What the query already fixes (`fixed`) is left out of every row.
    static func searchRow(_ message: MessageSummary, snippet: String?, fixed: SearchFixedFields) -> AgentJSON {
        var row: [String: AgentJSON] = [
            "message_id": .string(message.id.rawValue),
            "date": message.sentAt.map { .string(searchDay.string(from: $0)) } ?? .null,
        ]
        var untrusted: [String: AgentJSON] = [
            "from": .string(snippet == nil ? (message.fromDisplayName ?? message.from.rawValue) : MailAgentText.sender(message)),
            "subject": .string(message.subject),
        ]
        if !fixed.readState { row["unread"] = .bool(!message.isSeen) }
        if let snippet {
            if !fixed.flagged { row["flagged"] = .bool(message.isFlagged) }
            if !fixed.mailbox { row["mailbox"] = .string(message.mailboxPath) }
            untrusted["snippet"] = .string(snippet)
        }
        return Self.row(row, untrusted: untrusted)
    }

    /// A search row's day, in the user's time zone, as the prompt gives today.
    private static let searchDay: DateFormatter = {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.calendar = Calendar(identifier: .gregorian)
        formatter.dateFormat = "yyyy-MM-dd"
        return formatter
    }()

    static func requireMessage(_ arguments: AgentJSON, _ context: AgentToolContext) throws -> MessageID {
        guard let id = arguments["message_id"]?.string, !id.isEmpty else {
            throw AgentToolError.invalidArguments("message_id is required.")
        }
        try context.requireKnown([id])
        return MessageID(id)
    }
}

private struct SearchMail: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(
            name: "search_mail", title: "Searching mail", doneTitle: "Searched mail", failedTitle: "Couldn't search mail", systemImage: "magnifyingglass",
            description: """
            Search the user's mail: subjects, senders, recipients, attachment names and message text.
            Returns individual messages, newest-relevant first: ID, sender, subject, date and, unless the query \
            already says, whether each is unread. When the result has next_offset, more messages match than it \
            shows: say so, and to see them call again with the same query and offset set to next_offset.
            Choose the narrowest field from this registry:
            \(MailSearchFieldRegistry.fieldGuide)
            """,
            parameters: [
                "type": "object",
                "properties": [
                    "query": ["type": "string", "description": "Search text with optional field syntax, e.g. from:anna is:unread date:2026-10-01..2026-10-10"],
                    "limit": ["type": "integer", "description": "1-50, default 25"],
                    "offset": ["type": "integer", "description": "next_offset from a previous search with the same query, to see more"],
                    "details": ["type": "boolean", "description": "Also return each message's address, folder, flag and a snippet. Off by default: sender, subject and date are usually enough to tell messages apart."],
                ],
                "required": ["query"],
            ],
            readsUntrusted: true
        )
    }

    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let query = arguments["query"]?.string ?? ""
        guard !query.trimmingCharacters(in: .whitespaces).isEmpty else { throw AgentToolError.invalidArguments("query is required.") }
        let limit = min(50, max(1, arguments["limit"]?.int ?? 25))
        let details = arguments["details"]?.bool ?? false
        let offset = max(0, arguments["offset"]?.int ?? 0)
        guard offset <= Self.maximumOffset else {
            throw AgentToolError.invalidArguments("offset can be at most \(Self.maximumOffset). Narrow the search instead.")
        }
        let page: (hits: [MailMessageSearchHit], more: Bool)
        do { page = try await Self.page(query: query, offset: offset, limit: limit, backend: backend) }
        catch let error as MailSearchError { throw AgentToolError.failed("\(error)") }
        var found: [(message: MessageSummary, snippet: String)] = []
        // How many of the page's hits are used up once each found row is shown.
        var usedThrough: [Int] = []
        for (index, hit) in page.hits.enumerated() {
            guard let message = try await backend.message(hit.messageID) else { continue }
            found.append((message, hit.snippet.text))
            usedThrough.append(index + 1)
        }
        let fixed = SearchFixedFields(query: query)
        let fitted = Self.fitted(found, row: { message, snippet in
            MailAgentReadTools.searchRow(message, snippet: details ? snippet : nil, fixed: fixed)
        }) { shown in
            let used = shown < found.count ? usedThrough[shown - 1] : page.hits.count
            return page.more || used < page.hits.count ? offset + used : nil
        }
        let shown = fitted.ids.count
        return AgentToolOutput(content: fitted.content, summary: shown == 1 ? "1 result" : "\(shown) results",
                               detail: "query: \(query)", introducedIDs: fitted.ids,
                               detailBlock: MailMessagesBlock.stepDetail(found.prefix(shown).map(\.message)))
    }

    /// How far the model may page into one search.
    static let maximumOffset = 1_000

    /// The hits from `offset` on, at most `limit`, and whether more follow. The model pages by
    /// offset, never by the search's own cursor: a cursor runs to hundreds of characters, and one
    /// copied out of an earlier turn's shortened result came back cut off. A later page walks
    /// the cursor from the start in big steps instead.
    static func page(query: String, offset: Int, limit: Int,
                     backend: any MailAgentBackend) async throws -> (hits: [MailMessageSearchHit], more: Bool) {
        let step = offset == 0 ? limit : MailSearchRequest.maximumLimit
        var hits: [MailMessageSearchHit] = []
        var cursor: MailSearchCursor?
        repeat {
            let response = try await backend.search(MailSearchRequest(query: query, mode: .messages, limit: step, cursor: cursor))
            hits += response.hits.compactMap { if case let .message(hit) = $0 { hit } else { nil } }
            cursor = response.nextCursor
        } while cursor != nil && hits.count < offset + limit
        let end = offset + limit
        return (Array(hits.dropFirst(offset).prefix(limit)), hits.count > end || cursor != nil)
    }

    /// Room left under the executor's 8,000-character result budget for JSON escaping.
    static let resultBudget = 7_600
    static let snippetLimit = 160

    /// The results as JSON that fits `resultBudget`: snippets shrink evenly first, and only when the
    /// rows alone overflow are the least relevant ones left out, for the next page.
    /// `nextOffset` gives where the next page starts once the first `shown` rows are shown, or
    /// nil when nothing is left.
    static func fitted(_ found: [(message: MessageSummary, snippet: String)],
                       row: (MessageSummary, String) -> AgentJSON = { MailAgentReadTools.searchRow($0, snippet: $1, fixed: SearchFixedFields(query: "")) },
                       nextOffset: (_ shown: Int) -> Int?) -> (content: AgentJSON, ids: [String]) {
        func content(_ count: Int, snippet limit: Int) -> AgentJSON {
            let rows = found.prefix(count).map { row($0.message, String($0.snippet.prefix(limit))) }
            var content: [String: AgentJSON] = ["results": .array(rows)]
            if let next = nextOffset(count) { content["next_offset"] = .number(Double(next)) }
            return .object(content)
        }
        var count = found.count
        while count > 1, content(count, snippet: 0).compactString.count > resultBudget { count -= 1 }
        let bare = content(count, snippet: 0).compactString.count
        var limit = min(snippetLimit, max(0, (resultBudget - bare) / max(1, count)))
        while limit > 0, content(count, snippet: limit).compactString.count > resultBudget { limit /= 2 }
        return (content(count, snippet: limit), found.prefix(count).map(\.message.id.rawValue))
    }
}

private struct ReadMessage: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "read_message", title: "Reading message", doneTitle: "Read message", failedTitle: "Couldn't read the message", systemImage: "envelope.open",
                            description: "Read one message's text and headers. A long body comes in parts: when the result has next_offset, call again with offset set to it to read on.",
                            parameters: ["type": "object",
                                         "properties": ["message_id": ["type": "string"], "offset": ["type": "integer"]],
                                         "required": ["message_id"]],
                            readsUntrusted: true)
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let id = try MailAgentReadTools.requireMessage(arguments, context)
        guard let message = try await backend.message(id) else { throw AgentToolError.failed("That message is no longer available.") }
        let offset = max(0, arguments["offset"]?.int ?? 0)
        let body = MailAgentText.body(of: message, from: offset, limit: MailAgentText.readPartLimit)
        var row = MailAgentReadTools.messageRow(message).object ?? [:]
        var untrusted = row[MailAgentReadTools.untrustedKey]?.object ?? [:]
        untrusted["snippet"] = nil
        untrusted["to"] = .array(message.to.map { .string($0.rawValue) })
        untrusted["cc"] = .array(message.cc.map { .string($0.rawValue) })
        untrusted["attachments"] = .array(message.attachments.map { .string($0.filename) })
        untrusted["body"] = .string(body.text)
        row[MailAgentReadTools.untrustedKey] = .object(untrusted)
        if let next = body.nextOffset {
            row["truncated"] = true
            row["next_offset"] = .number(Double(next))
        }
        return AgentToolOutput(content: .object(row), summary: message.subject, introducedIDs: [id.rawValue],
                               detailBlock: MailMessagesBlock.stepDetail([message]))
    }
}

private struct ReadThread: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "read_thread", title: "Reading conversation", doneTitle: "Read conversation", failedTitle: "Couldn't read the conversation", systemImage: "text.bubble",
                            description: "Read the conversation that a message belongs to, oldest first. Long conversations return their newest 8 messages and an omitted count.",
                            parameters: ["type": "object", "properties": ["message_id": ["type": "string"]], "required": ["message_id"]],
                            readsUntrusted: true)
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let id = try MailAgentReadTools.requireMessage(arguments, context)
        guard let anchor = try await backend.message(id) else { throw AgentToolError.failed("That message is no longer available.") }
        var messages = try await backend.thread(conversationKey: MailThreading.listGroupKey(for: anchor),
                                                accountID: backend.accountID(for: id))
        if messages.isEmpty { messages = [anchor] }
        // Keep the newest messages so the result fits the executor's budget instead of being cut.
        let omitted = max(0, messages.count - 8)
        messages = Array(messages.suffix(8))
        let perMessage = max(300, 5_000 / messages.count)
        let rows: [AgentJSON] = messages.map { message in
            var row = MailAgentReadTools.messageRow(message).object ?? [:]
            row["conversation_key"] = nil
            var untrusted = row[MailAgentReadTools.untrustedKey]?.object ?? [:]
            untrusted["snippet"] = nil
            let body = MailAgentText.body(of: message, limit: perMessage)
            untrusted["body"] = .string(body.text)
            row[MailAgentReadTools.untrustedKey] = .object(untrusted)
            if body.truncated { row["truncated"] = true }
            return .object(row)
        }
        var content: [String: AgentJSON] = ["messages": .array(rows)]
        if omitted > 0 { content["omitted"] = .number(Double(omitted)) }
        return AgentToolOutput(content: .object(content),
                               summary: messages.count == 1 ? "1 message" : "\(messages.count) messages",
                               introducedIDs: messages.map(\.id.rawValue),
                               detailBlock: MailMessagesBlock.stepDetail(messages))
    }
}

private struct ListAccounts: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "list_accounts", title: "Listing accounts", doneTitle: "Listed accounts", failedTitle: "Couldn't list accounts", systemImage: "person.crop.circle", description: "The user's mail accounts.",
                            parameters: ["type": "object", "properties": [:]])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let accounts = await backend.accounts()
        let rows: [AgentJSON] = accounts.map { ["account_id": .string($0.id.rawValue), "name": .string($0.displayName), "email": .string($0.email.rawValue)] }
        return AgentToolOutput(content: ["accounts": .array(rows)], summary: "\(rows.count) accounts")
    }
}

private struct ListMailboxes: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "list_mailboxes", title: "Listing folders", doneTitle: "Listed folders", failedTitle: "Couldn't list folders", systemImage: "folder", description: "Folders of one account, or all accounts.",
                            parameters: ["type": "object", "properties": ["account_id": ["type": "string"]]])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let mailboxes = try await backend.mailboxes(accountID: arguments["account_id"]?.string.map { AccountID($0) })
        let rows: [AgentJSON] = mailboxes.map { ["account_id": .string($0.accountID.rawValue), "name": .string($0.name), "path": .string($0.path)] }
        return AgentToolOutput(content: ["mailboxes": .array(rows)], summary: "\(rows.count) folders")
    }
}

private struct ListLabels: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "list_labels", title: "Listing labels", doneTitle: "Listed labels", failedTitle: "Couldn't list labels", systemImage: "tag", description: "The user's labels.",
                            parameters: ["type": "object", "properties": ["account_id": ["type": "string"]]])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let labels = try await backend.labels(accountID: arguments["account_id"]?.string.map { AccountID($0) })
        let rows: [AgentJSON] = labels.map { ["label_id": .string($0.id), "title": .string($0.title)] }
        return AgentToolOutput(content: ["labels": .array(rows)], summary: "\(rows.count) labels")
    }
}

private struct GetSummary: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "get_summary", title: "Summarizing", doneTitle: "Summarized", failedTitle: "Couldn't summarize", systemImage: "text.alignleft", description: "A short summary of the conversation a message belongs to.",
                            parameters: ["type": "object", "properties": ["message_id": ["type": "string"]], "required": ["message_id"]],
                            readsUntrusted: true)
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let id = try MailAgentReadTools.requireMessage(arguments, context)
        let summary = try await backend.summarize(id)
        let message = try? await backend.message(id)
        // A summary is the message's own text, shortened.
        return AgentToolOutput(content: MailAgentReadTools.untrusted(["summary": .string(summary)]), summary: "Done",
                               detailBlock: MailMessagesBlock.stepDetail(message.map { [$0] } ?? []))
    }
}

private struct ShowMessages: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "show_messages", title: "Showing messages", doneTitle: "Showed messages", failedTitle: "Couldn't show messages", systemImage: "list.bullet.rectangle",
                            description: "Show messages to the user as a tappable list, up to 200. Prefer this over writing long lists.",
                            parameters: ["type": "object",
                                         "properties": ["message_ids": ["type": "array", "items": ["type": "string"]],
                                                        "title": ["type": "string"]],
                                         "required": ["message_ids"]])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let ids = (arguments["message_ids"]?.array ?? []).compactMap(\.string)
        guard !ids.isEmpty else { throw AgentToolError.invalidArguments("message_ids is required.") }
        try context.requireKnown(ids)
        var rows: [MailMessagesBlock.Row] = []
        for id in ids.prefix(200) {
            guard let message = try await backend.message(MessageID(id)) else { continue }
            rows.append(.init(message, id: id))
        }
        let block = MailMessagesBlock(title: arguments["title"]?.string ?? "", rows: rows)
        return AgentToolOutput(content: ["shown": .number(Double(rows.count)),
                                         "note": "The user sees these as a list. Don't list them again in your reply: say in a sentence or two what stands out, and offer what to do with them through suggest_followups."],
                               summary: "\(rows.count) shown",
                               blocks: [block.parleyBlock(id: "messages-\(UUID().uuidString.prefix(8))")])
    }
}

/// What a search query already fixes, so its rows don't repeat it: read state (is:read,
/// is:unread), flag (is:flagged) and folder (in:, mailbox:).
struct SearchFixedFields: Equatable {
    var readState = false
    var flagged = false
    var mailbox = false

    init(query: String) {
        func has(_ pattern: String) -> Bool {
            query.range(of: #"(?<![A-Za-z0-9_])-?"# + pattern, options: [.regularExpression, .caseInsensitive]) != nil
        }
        readState = has(#"is:(un)?read\b"#)
        flagged = has(#"is:(un)?flagged\b"#)
        mailbox = has(#"(in|mailbox):"#)
    }
}
