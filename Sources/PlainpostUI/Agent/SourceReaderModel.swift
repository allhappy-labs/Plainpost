import Combine
import Foundation
import PlainpostCore

/// The source reader over the Ask Mail chat (iPhone).
///
/// - It loads the message's conversation, and marks the message read as opening it anywhere does.
/// - It runs the reader's actions through the chat's mail services, as one Ask Mail batch.
/// - Archive, Delete and Move close the reader and leave the chat's row saying where the message went.
/// - Reply, Reply All and Forward close it and hand Compose the conversation.
@MainActor
final class SourceReaderModel: ObservableObject {
    enum Content: Equatable {
        case loading
        /// Deleted or gone since the agent listed it.
        case unavailable
        case thread(ThreadDetailModel)
    }

    @Published private(set) var content: Content
    @Published private(set) var isFlagged = false
    @Published private(set) var isUnread = false
    /// What the last action couldn't do, for an alert; nil when nothing failed.
    @Published private(set) var failure: String?
    let source: PresentedSource
    private let backend: any MailAgentBackend
    private weak var chat: AgentChatModel?
    /// Marking the message read on opening. An action waits for it, so a Mark as Unread tapped
    /// meanwhile isn't undone by the open finishing after it.
    private var markingRead: Task<Void, Never>?
    /// An action is running: a second tap on the same button does nothing until it is done.
    private var isPerforming = false

    init(source: PresentedSource, backend: any MailAgentBackend, chat: AgentChatModel?) {
        self.source = source
        self.backend = backend
        self.chat = chat
        content = source.isAvailable ? .loading : .unavailable
    }

    var allowsMutations: Bool { backend.allowsMutations() }

    /// Loads the conversation, then marks the message read.
    func load() async {
        guard source.isAvailable else { return }
        let id = MessageID(source.messageID)
        guard let thread = await backend.sourceThread(for: id),
              thread.messages.contains(where: { $0.id == source.messageID }) else {
            content = .unavailable
            return
        }
        content = .thread(thread)
        isFlagged = (try? await backend.message(id))?.isFlagged ?? false
        let marking = Task { [weak self] in
            await self?.backend.markOpened(id)
            self?.isUnread = false
        }
        markingRead = marking
        await marking.value
    }

    func perform(_ action: InboxMailAction) async {
        guard !isPerforming else { return }
        isPerforming = true
        defer { isPerforming = false }
        await markingRead?.value
        failure = nil
        let result: InboxMailActionResult
        do {
            result = try await backend.perform(action, messageID: MessageID(source.messageID), shownIn: source.mailboxPath)
        } catch {
            failure = Self.failureMessage(for: action)
            return
        }
        backend.actionsSettled()
        switch action {
        case .flag: isFlagged = true
        case .unflag: isFlagged = false
        case .markRead: isUnread = false
        case .markUnread: isUnread = true
        case .archive, .delete, .deletePermanently, .move, .markAsJunk, .markNotJunk:
            if let label = MailSourceRowState.label(after: action, result: result, messageID: source.messageID, backend: backend) {
                chat?.noteMoved(source.messageID, label: label)
            }
            chat?.closeSource()
        }
    }

    /// Reply, Reply All or Forward: the reader closes first, then Compose opens over the chat.
    func compose(_ request: ComposeRequest) {
        guard case let .thread(thread) = content else { return }
        chat?.closeSource(thenCompose: SourceCompose(request: request, thread: thread))
    }

    func close() { chat?.closeSource() }

    @discardableResult
    func showInMailbox() -> Task<Void, Never>? {
        guard source.isAvailable else { return nil }
        return chat?.showInMailbox(source)
    }

    func clearFailure() { failure = nil }

    static func failureMessage(for action: InboxMailAction) -> String {
        let what = switch action {
        case .markRead: "mark it read"
        case .markUnread: "mark it unread"
        case .flag: "flag it"
        case .unflag: "remove the flag"
        case .archive: "archive it"
        case .delete: "move it to Trash"
        case .deletePermanently: "delete it"
        case .move: "move it"
        case .markAsJunk: "move it to Junk"
        case .markNotJunk: "move it to the Inbox"
        }
        return "Couldn’t \(what). Try again."
    }
}
