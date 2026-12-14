import Foundation
import PlainpostAgent
import PlainpostCore
import PlainpostProtocolTypes

/// What the agent's mail tools may do, implemented by the runtime with the same services the
/// mailbox UI uses, so every account mode (Mac service, iPhone Direct, Sync Node) behaves alike.
@MainActor
protocol MailAgentBackend: AnyObject, Sendable {
    func search(_ request: MailSearchRequest) async throws -> MailSearchResponse
    func message(_ id: MessageID) async throws -> MessageSummary?
    func thread(conversationKey: String, accountID: AccountID?) async throws -> [MessageSummary]
    func accountID(for messageID: MessageID) -> AccountID?
    func accounts() -> [Account]
    /// Who the user writes as and their writing style, for the drafts the agent writes.
    func writerVoice() -> MailAgentWriterVoice
    func mailboxes(accountID: AccountID?) throws -> [Mailbox]
    func labels(accountID: AccountID?) throws -> [MailLabelDefinition]
    func summarize(_ messageID: MessageID) async throws -> String
    func open(_ messageID: MessageID) async
    /// Where the message is now, for opening it over the chat; nil when it no longer exists.
    func presentationTarget(for id: MessageID) async -> PresentedSource?
    /// The conversation holding the message, as the reader shows it; nil when it can't be read.
    func sourceThread(for id: MessageID) async -> ThreadDetailModel?
    /// The person opened the message from the chat: it is marked read, as opening it anywhere is.
    func markOpened(_ id: MessageID) async

    /// False while the mailbox is read-only (offline lease, cached read-only runtime).
    func allowsMutations() -> Bool
    /// Ask Mail's way into the action contract (agent-actions slice 6): `PerformAction` as Ask Mail and nobody else,
    /// its changes on the session's undo stack. Nil without a core route (a preview, a read-only runtime): the mail
    /// tools then refuse.
    func agentMailActions() -> (any AgentMailActions)?
    /// The catalogue the mail tools are generated from: the core's `ActionCatalog`, or this build's when it can't be
    /// read (the same generated table).
    func actionCatalog() -> [MailActionsV1.ActionCatalogEntry]
    /// Runs one mailbox action the person chose in the chat's source reader (iPhone), through the same machinery as
    /// the mailbox UI. `shownIn` is the folder the message is in, so the action reaches that copy. Returns what the
    /// backend reported (where the message went); throws when it didn't apply. Ask Mail's own changes never come
    /// here: they are `agentMailActions()`'s.
    @discardableResult
    func perform(_ action: InboxMailAction, messageID: MessageID, shownIn: String?) async throws -> InboxMailActionResult
    /// Changes are in: refresh the mailbox once.
    func actionsSettled()
    func createReplyDraft(to messageID: MessageID, body: String) async throws -> MailAgentDraft
    func createDraft(to: String, subject: String, body: String) async throws -> MailAgentDraft
    func updateDraft(_ draftID: String, body: String) async throws -> MailAgentDraft
    /// Sends a draft made in this chat; the mailbox's Undo Send applies.
    func sendDraft(_ draftID: String) async throws
    /// A draft made in this chat, as it was last saved.
    func draft(_ id: String) -> MailAgentDraft?
    /// Opens Compose on a draft made in this chat.
    func openDraft(_ draftID: String) async
    func addEvent(_ item: AskMailCalendarItem) async throws
    /// Where `addEvent` would put an event now.
    func eventRoute() async -> AskMailEventRoute
    /// Adds it only if that is still where it goes.
    func addEvent(_ item: AskMailCalendarItem, expecting route: AskMailEventRoute) async throws
    func addReminder(_ item: AskMailReminderItem) async throws
}

extension MailAgentBackend {
    /// Who the user writes as and their writing style; none unless the backend has a store.
    func writerVoice() -> MailAgentWriterVoice { .none }
    func eventRoute() async -> AskMailEventRoute { .appleCalendar }
    func agentMailActions() -> (any AgentMailActions)? { nil }
    func actionCatalog() -> [MailActionsV1.ActionCatalogEntry] { MailActionsV1.catalog }
    func addEvent(_ item: AskMailCalendarItem, expecting route: AskMailEventRoute) async throws { try await addEvent(item) }
}

/// A draft the agent made, as the chat shows it.
struct MailAgentDraft: Sendable, Equatable {
    var id: String
    var to: [String]
    var subject: String
    var body: String
}

enum MailAgentText {
    /// What a person reads in the message, plain or from its HTML, trimmed to `limit`.
    static func body(of message: MessageSummary, limit: Int) -> (text: String, truncated: Bool) {
        let input: EmailBodyInput = message.bodyHTML.map(EmailBodyInput.html) ?? .plainText(message.body)
        let text = EmailBodyRenderer.render(input).safeText
        guard text.count > limit else { return (text, false) }
        return (String(text.prefix(limit)), true)
    }

    /// How much of a body one read_message call returns, leaving room for the headers within
    /// a tool result's budget.
    static let readPartLimit = 6_000

    /// One part of `message`'s text from character `offset`, and where the next part starts
    /// when there is more.
    static func body(of message: MessageSummary, from offset: Int, limit: Int) -> (text: String, nextOffset: Int?) {
        let input: EmailBodyInput = message.bodyHTML.map(EmailBodyInput.html) ?? .plainText(message.body)
        let text = EmailBodyRenderer.render(input).safeText
        let part = text.dropFirst(offset).prefix(limit)
        let end = offset + part.count
        return (String(part), end < text.count ? end : nil)
    }

    static func iso(_ date: Date?) -> AgentJSON {
        date.map { .string(ISO8601DateFormatter().string(from: $0)) } ?? .null
    }

    static func sender(_ message: MessageSummary) -> String {
        message.fromDisplayName.map { "\($0) <\(message.from.rawValue)>" } ?? message.from.rawValue
    }
}

/// A backend with no mail, for previews and sessions built without a runtime. Search fails,
/// so the agent says it can't reach mail rather than reporting an empty mailbox.
@MainActor
final class PreviewMailAgentBackend: MailAgentBackend {
    func search(_ request: MailSearchRequest) async throws -> MailSearchResponse { throw AgentToolError.failed("Preview") }
    func message(_ id: MessageID) async throws -> MessageSummary? { nil }
    func thread(conversationKey: String, accountID: AccountID?) async throws -> [MessageSummary] { [] }
    func accountID(for messageID: MessageID) -> AccountID? { nil }
    func accounts() -> [Account] { [] }
    func mailboxes(accountID: AccountID?) throws -> [Mailbox] { [] }
    func labels(accountID: AccountID?) throws -> [MailLabelDefinition] { [] }
    func summarize(_ messageID: MessageID) async throws -> String { "" }
    func open(_ messageID: MessageID) async {}
    func presentationTarget(for id: MessageID) async -> PresentedSource? { nil }
    func sourceThread(for id: MessageID) async -> ThreadDetailModel? { nil }
    func markOpened(_ id: MessageID) async {}
    func allowsMutations() -> Bool { false }
    func perform(_ action: InboxMailAction, messageID: MessageID, shownIn: String?) async throws -> InboxMailActionResult {
        throw AgentToolError.failed("Preview")
    }
    func actionsSettled() {}
    func createReplyDraft(to messageID: MessageID, body: String) async throws -> MailAgentDraft { throw AgentToolError.failed("Preview") }
    func createDraft(to: String, subject: String, body: String) async throws -> MailAgentDraft { throw AgentToolError.failed("Preview") }
    func updateDraft(_ draftID: String, body: String) async throws -> MailAgentDraft { throw AgentToolError.failed("Preview") }
    func sendDraft(_ draftID: String) async throws { throw AgentToolError.failed("Preview") }
    func draft(_ id: String) -> MailAgentDraft? { nil }
    func openDraft(_ draftID: String) async {}
    func addEvent(_ item: AskMailCalendarItem) async throws { throw AgentToolError.failed("Preview") }
    func addReminder(_ item: AskMailReminderItem) async throws { throw AgentToolError.failed("Preview") }
}
