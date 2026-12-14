import Foundation
import PlainpostAgent

/// What the user has on screen, as Ask Mail's scope: the open conversation, or else the mail
/// list they are looking at with its category and filter, and its rows as they show them.
enum MailAgentScreenContext {
    /// How many of a list's rows the chat is told; the rest it learns by searching.
    static let maxRows = 30

    /// The list on screen. `parts` name it, broadest first ("Smart Inbox", "People", "Unread
    /// only"); the key stays the same while only its rows change, so the chat updates in place.
    static func list(parts: [String], rows: [MessageRowModel]) -> AgentScope {
        let names = parts.filter { !$0.isEmpty }
        return .list(
            key: "list:" + names.joined(separator: "|"),
            title: names.joined(separator: " · "),
            rows: rows.prefix(maxRows).map { row in
                AgentScope.Row(id: row.id, sender: row.senderDisplayName ?? row.sender, subject: row.subject,
                               date: row.dateLabel, isUnread: row.isUnread)
            },
            totalCount: rows.count
        )
    }

    /// The messages Ask Mail put in the mail list, as the chat's scope: they are what "these"
    /// means while they show.
    static func shownList(_ list: AskMailShownList) -> AgentScope {
        Self.list(parts: ["Ask Mail", list.title], rows: list.rows.filter { list.selected.contains($0.id) })
    }
}
