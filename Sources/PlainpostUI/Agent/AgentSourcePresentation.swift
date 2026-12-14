import Foundation

/// A message the agent showed, opened over the chat on iPhone: where it is now, or nowhere.
struct PresentedSource: Identifiable, Equatable, Sendable {
    let messageID: String
    /// The folder it is in now; nil when it no longer exists, and the reader says so.
    let mailboxPath: String?
    var id: String { messageID }
    var isAvailable: Bool { mailboxPath != nil }

    /// Whether the message is one of `thread`'s, e.g. the conversation open under the ✦ chat.
    func isIn(_ thread: ThreadDetailModel?) -> Bool {
        thread?.messages.contains { $0.id == messageID } ?? false
    }
}

/// Reply, Reply All or Forward from the source reader: what to open in Compose once the reader
/// has closed, with the conversation it came from (the mailbox may be showing another).
struct SourceCompose: Equatable {
    let request: ComposeRequest
    let thread: ThreadDetailModel
}
