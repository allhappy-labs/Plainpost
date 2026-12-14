import Foundation
import ParleyCore
import PlainpostAgent
import PlainpostCore

/// The agent's tools that change mail. The mailbox and label tools are the action contract's (`ContractAgentTool`,
/// one per catalogue entry the core executes): the core decides whether a person answers a card first, records how to
/// undo the change, and puts it on the one undo stack as Ask Mail's. Drafts are saved, not sent; sending a draft made
/// in this chat always asks, and so does adding a calendar event or a reminder.
enum MailAgentWriteTools {
    /// How much of a draft's body the send card shows, which scrolls.
    static let shownBodyLimit = 1_500

    /// The draft's body for the send card: whole up to `shownBodyLimit`, else cut with how much is left.
    static func shownBody(_ body: String) -> String {
        let text = body.trimmingCharacters(in: .whitespacesAndNewlines)
        guard text.count > shownBodyLimit else { return text.isEmpty ? "(empty message)" : text }
        return String(text.prefix(shownBodyLimit)) + "… (\(text.count - shownBodyLimit) more characters)"
    }

    /// `reviewsInList` (the Mac's Ask Mail): a card's messages show in the mail list for review instead of on the card.
    @MainActor
    static func make(backend: any MailAgentBackend, reviewsInList: Bool = false) -> [any AgentTool] {
        let contract: [any AgentTool] = ContractAgentTool.make(
            catalog: backend.actionCatalog(), actions: backend.agentMailActions(),
            host: MailAgentContractHost(backend: backend), reviewsInList: reviewsInList
        )
        return contract + [
            CreateReplyDraft(backend: backend), CreateDraft(backend: backend),
            UpdateDraft(backend: backend), SendDraft(backend: backend),
            AddCalendarEvent(backend: backend), AddReminder(backend: backend),
        ]
    }

    /// Refuses while the mailbox is read-only.
    static func requireWritable(_ backend: any MailAgentBackend) async throws {
        guard await backend.allowsMutations() else {
            throw AgentToolError(code: "read_only", message: "This mailbox is read-only right now.")
        }
    }

    /// What a confirmation card lists, when the mail list doesn't show the change for review:
    /// every message it would change as a row, the same rows a found list shows, none left
    /// out (the card scrolls when the list is long). A row opens its message and can be
    /// unticked. Messages that can't be read have no row; nil when none can.
    static func cardBlock(_ ids: [String], backend: any MailAgentBackend) async -> ParleyBlock? {
        let messages = await summaries(ids, backend: backend)
        guard !messages.isEmpty else { return nil }
        return MailMessagesBlock(title: "", rows: messages.map { MailMessagesBlock.Row($0) })
            .parleyBlock(id: "confirm-messages-\(UUID().uuidString.prefix(8))")
    }

    /// The messages of `ids` that can be read, in order.
    static func summaries(_ ids: [String], backend: any MailAgentBackend) async -> [MessageSummary] {
        var messages: [MessageSummary] = []
        for id in ids {
            if let message = try? await backend.message(MessageID(id)) { messages.append(message) }
        }
        return messages
    }
}

/// What a contract tool shows and checks, from the chat's mail backend: the same rows a found list shows, the
/// account's label names, the mailbox's read-only state and its refresh once a change is in.
struct MailAgentContractHost: ContractToolHost {
    let backend: any MailAgentBackend

    func allowsMutations() async -> Bool { await backend.allowsMutations() }

    func cardBlock(_ messageIDs: [String]) async -> ParleyBlock? {
        await MailAgentWriteTools.cardBlock(messageIDs, backend: backend)
    }

    /// Each row in the folder it is in now, so a message the step moved says where it went.
    func stepDetail(_ messageIDs: [String]) async -> ParleyBlock? {
        MailMessagesBlock.stepDetail(await MailAgentWriteTools.summaries(messageIDs, backend: backend))
    }

    func labelTitle(_ labelID: String, messageID: String?) async -> String? {
        let accountID: AccountID? = if let messageID { await backend.accountID(for: MessageID(messageID)) } else { nil }
        return ((try? await backend.labels(accountID: accountID)) ?? []).first { $0.id == labelID }?.title
    }

    func actionsSettled() async { await backend.actionsSettled() }
}

// MARK: - Drafts

private func draftOutput(_ draft: MailAgentDraft, summary: String) -> AgentToolOutput {
    AgentToolOutput(
        content: ["draft_id": .string(draft.id), "to": .array(draft.to.map(AgentJSON.string)), "subject": .string(draft.subject)],
        summary: summary, blocks: [MailDraftBlock(draft).parleyBlock()], introducedIDs: [draft.id]
    )
}

private struct CreateReplyDraft: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "create_reply_draft", title: "Drafting reply", doneTitle: "Drafted reply", failedTitle: "Couldn't draft the reply", systemImage: "arrowshape.turn.up.left",
                            description: "Save a reply to a message: addressed to its sender, under its subject, and kept in its conversation. Use it for every reply. It is not sent. body is plain text or Markdown.",
                            parameters: ["type": "object", "properties": ["message_id": ["type": "string"], "body": ["type": "string"]],
                                         "required": ["message_id", "body"]])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let id = try MailAgentReadTools.requireMessage(arguments, context)
        try context.requireInScope([id.rawValue])   // a conversation chat replies only within it
        try await MailAgentWriteTools.requireWritable(backend)
        let draft = try await backend.createReplyDraft(to: id, body: arguments["body"]?.string ?? "")
        var output = draftOutput(draft, summary: "Draft saved")
        if let message = try? await backend.message(id) { output.detailBlock = MailMessagesBlock.stepDetail([message]) }
        return output
    }
}

private struct CreateDraft: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "create_draft", title: "Drafting message", doneTitle: "Drafted message", failedTitle: "Couldn't draft the message", systemImage: "square.and.pencil",
                            description: "Save a draft that starts a new conversation. Never use it to answer a message; that is create_reply_draft. It is not sent. to is comma-separated addresses.",
                            parameters: ["type": "object", "properties": ["to": ["type": "string"], "subject": ["type": "string"], "body": ["type": "string"]],
                                         "required": ["to", "subject", "body"]])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        // A reply written as a new message goes out without In-Reply-To or References, so it
        // leaves its conversation, here and in the recipient's mail.
        let subject = (arguments["subject"]?.string ?? "").trimmingCharacters(in: .whitespaces)
        if subject.range(of: "re:", options: [.anchored, .caseInsensitive]) != nil {
            throw AgentToolError(code: "use_reply_draft",
                                 message: "A reply is drafted with create_reply_draft on the message it answers, so it stays in that conversation.")
        }
        try await MailAgentWriteTools.requireWritable(backend)
        let draft = try await backend.createDraft(to: arguments["to"]?.string ?? "", subject: arguments["subject"]?.string ?? "",
                                                  body: arguments["body"]?.string ?? "")
        return draftOutput(draft, summary: "Draft saved")
    }
}

private struct UpdateDraft: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "update_draft", title: "Editing draft", doneTitle: "Edited draft", failedTitle: "Couldn't edit the draft", systemImage: "pencil", description: "Replace the body of a draft created in this chat.",
                            parameters: ["type": "object", "properties": ["draft_id": ["type": "string"], "body": ["type": "string"]],
                                         "required": ["draft_id", "body"]])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let id = try draftID(arguments, context)
        try await MailAgentWriteTools.requireWritable(backend)
        return draftOutput(try await backend.updateDraft(id, body: arguments["body"]?.string ?? ""), summary: "Draft updated")
    }
}

private struct SendDraft: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "send_draft", title: "Sending", doneTitle: "Sent", failedTitle: "Couldn't send", systemImage: "paperplane",
                            description: "Send a draft created in this chat. The user must approve.",
                            parameters: ["type": "object", "properties": ["draft_id": ["type": "string"]], "required": ["draft_id"]])
    }
    func confirmation(for arguments: AgentJSON, context: AgentToolContext) async -> ParleyConfirmation? {
        let id = arguments["draft_id"]?.string ?? ""
        let draft = await backend.draft(id)
        var detail = id
        if let draft {
            // Not only who and what about: the words that go out, and anyone the conversation
            // doesn't already include, so mail to a stranger can't be waved through unseen.
            var lines = ["To \(draft.to.joined(separator: ", ")) · \(draft.subject)"]
            let added = await Self.newRecipients(of: draft, knownIDs: context.knownIDs, backend: backend)
            if !added.isEmpty { lines.append("New recipients: \(added.joined(separator: ", "))") }
            lines.append(MailAgentWriteTools.shownBody(draft.body))
            detail = lines.joined(separator: "\n")
        }
        return ParleyConfirmation(id: "confirm-send-\(id)-\(UUID().uuidString.prefix(6))", title: "Send this email?",
                                  detail: detail, approveTitle: "Send", cancelTitle: "Cancel", isDestructive: false)
    }

    /// The draft's recipients who wrote or received none of the mail this chat has read or shown:
    /// people the conversation doesn't already include.
    static func newRecipients(of draft: MailAgentDraft, knownIDs: Set<String>, backend: any MailAgentBackend) async -> [String] {
        var known: Set<String> = []
        for id in knownIDs.sorted().prefix(300) {
            guard let message = try? await backend.message(MessageID(id)) else { continue }
            known.insert(address(message.from.rawValue))
            for recipient in message.to + message.cc { known.insert(address(recipient.rawValue)) }
        }
        return draft.to.filter { !known.contains(address($0)) }
    }

    /// An address to compare: the part in angle brackets when there is one, lowercased.
    private static func address(_ text: String) -> String {
        var value = text
        if let open = value.lastIndex(of: "<"), let close = value.lastIndex(of: ">"), open < close {
            value = String(value[value.index(after: open)..<close])
        }
        return value.trimmingCharacters(in: .whitespaces).lowercased()
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let id = try draftID(arguments, context)
        try await MailAgentWriteTools.requireWritable(backend)
        try await backend.sendDraft(id)
        return AgentToolOutput(content: ["sent": .string(id)], summary: "Sending — you can undo it for \(UndoSendCoordinator.undoWindowSeconds) seconds from the mailbox")
    }
}

/// The `draft_id` argument, refused unless the draft was made earlier in this chat.
private func draftID(_ arguments: AgentJSON, _ context: AgentToolContext) throws -> String {
    guard let id = arguments["draft_id"]?.string, !id.isEmpty else { throw AgentToolError.invalidArguments("draft_id is required.") }
    try context.requireKnown([id])
    return id
}

// MARK: - Calendar and reminders

/// An ISO-8601 date-time with an offset or `Z`, nil when absent, refused when unreadable.
private func isoDate(_ value: AgentJSON?, field: String) throws -> Date? {
    guard let text = value?.string, !text.isEmpty else { return nil }
    let formatter = ISO8601DateFormatter()
    formatter.formatOptions = [.withInternetDateTime]
    if let date = formatter.date(from: text) { return date }
    formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
    if let date = formatter.date(from: text) { return date }
    throw AgentToolError.invalidArguments("\(field) must be an ISO-8601 date-time with a time zone, e.g. 2026-10-15T18:30:00+02:00.")
}

/// A date for a confirmation card: readable when it parses, as given otherwise.
private func shownDate(_ value: AgentJSON?) -> String? {
    guard let text = value?.string, !text.isEmpty else { return nil }
    return ((try? isoDate(value, field: "")) ?? nil)?.formatted(date: .abbreviated, time: .shortened) ?? text
}

/// The route an approval named, until the run it approved.
private final class ApprovedEventRoute: @unchecked Sendable {
    private let lock = NSLock()
    private var approved: (arguments: AgentJSON, route: AskMailEventRoute)?
    func set(_ route: AskMailEventRoute, for arguments: AgentJSON) { lock.withLock { approved = (arguments, route) } }
    func take(for arguments: AgentJSON) -> AskMailEventRoute? {
        lock.withLock {
            defer { approved = nil }
            return approved?.arguments == arguments ? approved?.route : nil
        }
    }
}

private struct AddCalendarEvent: AgentTool {
    let backend: any MailAgentBackend
    private let approved = ApprovedEventRoute()
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "add_calendar_event", title: "Adding to Calendar", doneTitle: "Added to Calendar", failedTitle: "Couldn't add to Calendar", systemImage: "calendar.badge.plus",
                            description: "Add an event to the user's default calendar. Dates are ISO-8601 with a time zone. The user must approve.",
                            parameters: ["type": "object",
                                         "properties": ["title": ["type": "string"], "start": ["type": "string"], "end": ["type": "string"],
                                                        "location": ["type": "string"], "notes": ["type": "string"]],
                                         "required": ["title", "start"]])
    }
    /// No card for an event `run` will refuse (unreadable dates, an end before the start), so
    /// the error reaches the model without asking the user to approve it.
    func confirmation(for arguments: AgentJSON, context: AgentToolContext) async -> ParleyConfirmation? {
        let end: Date?
        do { end = try isoDate(arguments["end"], field: "end") } catch { return nil }
        guard let start = (try? isoDate(arguments["start"], field: "start")) ?? nil, (end ?? start) >= start else { return nil }
        let route = await backend.eventRoute()
        // Nothing to approve: `run` says why.
        if case .unavailable = route { return nil }
        approved.set(route, for: arguments)
        return ParleyConfirmation(id: "confirm-event-\(UUID().uuidString.prefix(6))",
                           title: "Add “\(arguments["title"]?.string ?? "Event")” to \(route.calendarName)?",
                           detail: [Self.when(arguments), arguments["location"]?.string].compactMap { $0 }.joined(separator: " · "),
                           approveTitle: "Add", cancelTitle: "Cancel", isDestructive: false)
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        guard let title = arguments["title"]?.string, !title.isEmpty else { throw AgentToolError.invalidArguments("title is required.") }
        guard let start = try isoDate(arguments["start"], field: "start") else { throw AgentToolError.invalidArguments("start is required.") }
        let end = try isoDate(arguments["end"], field: "end")
        if let end, end < start { throw AgentToolError.invalidArguments("end must not be before start.") }
        let item = AskMailCalendarItem(title: title, start: start, end: end,
                                       location: arguments["location"]?.string, notes: arguments["notes"]?.string)
        // No approval means there was nowhere to approve: never add now, if that changed.
        guard let route = approved.take(for: arguments) else {
            if case .unavailable(let reason) = await backend.eventRoute() { throw AgentToolError.failed(reason) }
            throw AgentToolError.failed("This event wasn’t approved, so it wasn’t added. Ask again to add it.")
        }
        try await backend.addEvent(item, expecting: route)
        return AgentToolOutput(content: ["added": true], summary: "Added to \(route.calendarName)")
    }

    /// The start, and the end when given: its time alone on the same day, else date and time.
    private static func when(_ arguments: AgentJSON) -> String? {
        guard let start = shownDate(arguments["start"]) else { return nil }
        guard let endText = arguments["end"]?.string, !endText.isEmpty else { return start }
        guard let end = (try? isoDate(arguments["end"], field: "")) ?? nil else { return "\(start) – \(endText)" }
        let sameDay = ((try? isoDate(arguments["start"], field: "")) ?? nil).map { Calendar.current.isDate($0, inSameDayAs: end) } ?? false
        return "\(start) – \(end.formatted(date: sameDay ? .omitted : .abbreviated, time: .shortened))"
    }
}

private struct AddReminder: AgentTool {
    let backend: any MailAgentBackend
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "add_reminder", title: "Adding reminder", doneTitle: "Added reminder", failedTitle: "Couldn't add the reminder", systemImage: "checklist",
                            description: "Add a reminder to the user's default list. due is ISO-8601 with a time zone. The user must approve.",
                            parameters: ["type": "object",
                                         "properties": ["title": ["type": "string"], "due": ["type": "string"], "notes": ["type": "string"]],
                                         "required": ["title", "due"]])
    }
    func confirmation(for arguments: AgentJSON, context: AgentToolContext) async -> ParleyConfirmation? {
        ParleyConfirmation(id: "confirm-reminder-\(UUID().uuidString.prefix(6))",
                           title: "Add reminder “\(arguments["title"]?.string ?? "")”?",
                           detail: shownDate(arguments["due"]) ?? "", approveTitle: "Add", cancelTitle: "Cancel", isDestructive: false)
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        guard let title = arguments["title"]?.string, !title.isEmpty else { throw AgentToolError.invalidArguments("title is required.") }
        guard let due = try isoDate(arguments["due"], field: "due") else { throw AgentToolError.invalidArguments("due is required.") }
        try await backend.addReminder(AskMailReminderItem(title: title, due: due, notes: arguments["notes"]?.string))
        return AgentToolOutput(content: ["added": true], summary: "Reminder added")
    }
}

