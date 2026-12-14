#if os(macOS)
import Foundation

/// What a single key asks the mailbox to do. The root view performs it on the selection or
/// the open conversation.
enum MailKeyCommand: Equatable, Sendable {
    case next, previous, nextMessage, previousMessage, open, back, top, bottom
    case done, notDone, mute, remind, star, toggleRead, trash, spam, label, move
    case toggleSelect, extendDown, extendUp, selectAll, undo
    case nextSplit, previousSplit
    case compose, reply, replyAll, forward, search, shortcutList, summary
    case newEventFromConversation
    case go(MailGoTarget)
    case calendar(CalendarKeyCommand)
}

/// A single key in the calendar. J and K step by what the view shows: a day or a week.
enum CalendarKeyCommand: Equatable, Sendable {
    case newEvent, today, next, previous, openSelected
    /// D, W and A: Day, Week and Agenda.
    case mode(CalendarViewMode)
}

/// Where G then a letter goes.
enum MailGoTarget: String, CaseIterable, Sendable {
    case inbox, starred, drafts, sent, done, reminders, muted, allInboxes, labelPicker
}

/// Which part of the mailbox window single keys act on.
enum MailKeyFocus: Equatable, Sendable {
    case list, reader, none
    /// A page of the mail window that isn't the mail (Settings, Agent Approvals, AI Index Status, Scheduled): only
    /// the G chord, back to the mail.
    case utility
    /// A special list (Reminders, Agent Approvals): as `utility`, plus J, K, ↑, ↓ and ↩ on its rows.
    case specialList
    /// The week view: C, T, J, K and ↩. Other mail keys pass.
    case calendar

    /// The list or the reader: single keys act on mail.
    var actsOnMail: Bool { self == .list || self == .reader }
}
#endif

#if os(macOS)
extension MailKeyCommand {
    /// The key a header action stands for, so a click runs the key's own path: Done as it
    /// resolved (Not done is ⇧E's), Remind Me H, Mark Read/Unread U, and so on.
    static func reader(_ action: MailTriageAction, resolvedTitle: String?) -> MailKeyCommand {
        let command: MailCommandID = action == .done && resolvedTitle == MailTriageAction.notDoneTitle ? .unarchive : action.command
        // Every triage action's command has a key (`MailCommandCatalogTests`).
        return MailKeyCommand(command: command) ?? .done
    }

    /// The key path a catalogue command runs on the Mac: a pair's two IDs are one key, which
    /// resolves on its target as a swipe does (S stars or unstars). Nil for a command with no key.
    init?(command: MailCommandID) {
        switch command {
        case .archive: self = .done
        case .unarchive: self = .notDone
        case .snooze: self = .remind
        case .flag, .unflag: self = .star
        case .markRead, .markUnread: self = .toggleRead
        case .trash: self = .trash
        case .spam, .notSpam: self = .spam
        case .labelAdd: self = .label
        case .move: self = .move
        case .mute, .unmute: self = .mute
        case .reply: self = .reply
        case .replyAll: self = .replyAll
        case .forward: self = .forward
        case .summary: self = .summary
        default: return nil
        }
    }
}
#endif
