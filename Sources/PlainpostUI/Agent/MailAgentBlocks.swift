import Foundation
import ParleyCore
import PlainpostCore

struct MailMessagesBlock: Codable, Equatable {
    static let kind = "mail.messages"
    struct Row: Codable, Equatable, Identifiable {
        var id: String
        var sender: String
        var subject: String
        var date: Date?
        var unread: Bool
        /// The folder the message was in when the agent showed it; nil in lists saved before
        /// rows kept it, which are then never marked as moved.
        var mailboxPath: String? = nil
    }
    var title: String
    var rows: [Row]
    /// Rows numbered from 1, as a reply's sources are, matching its citations.
    var numbered: Bool? = nil

    func parleyBlock(id: String) -> ParleyBlock {
        ParleyBlock(id: id, kind: Self.kind, payload: (try? JSONEncoder().encode(self)) ?? Data())
    }

    /// The messages a step read or changed, for its details; nil when there are none.
    static func stepDetail(_ messages: [MessageSummary]) -> ParleyBlock? {
        guard !messages.isEmpty else { return nil }
        return MailMessagesBlock(title: "", rows: messages.map { Row($0) })
            .parleyBlock(id: "step-messages-\(UUID().uuidString.prefix(8))")
    }
}

extension MailMessagesBlock.Row {
    /// A row for `message` in the folder it is in now. `id` is the ID the agent used, when
    /// it was given one.
    init(_ message: MessageSummary, id: String? = nil) {
        self.init(id: id ?? message.id.rawValue, sender: message.fromDisplayName ?? message.from.rawValue,
                  subject: message.subject, date: message.sentAt, unread: !message.isSeen,
                  mailboxPath: message.mailboxPath)
    }
}

/// A draft the agent saved, shown with Open in Compose.
struct MailDraftBlock: Codable, Equatable {
    static let kind = "mail.draft"
    var draftID: String
    var to: [String]
    var subject: String
    var body: String

    init(_ draft: MailAgentDraft) { draftID = draft.id; to = draft.to; subject = draft.subject; body = draft.body }

    func parleyBlock() -> ParleyBlock {
        ParleyBlock(id: "draft-\(draftID)-\(UUID().uuidString.prefix(4))", kind: Self.kind, payload: (try? JSONEncoder().encode(self)) ?? Data())
    }
}
