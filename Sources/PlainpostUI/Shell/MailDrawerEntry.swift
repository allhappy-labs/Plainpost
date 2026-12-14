import Foundation

/// The drawer's mailbox rows, in order, with their titles and symbols: the one list the iPhone's
/// drawer (`MobileDrawerModel`) and the Mac's (`MailDrawerModel`) both build from. Each drawer
/// maps an entry to what it opens there and leaves out what its scope can't show (a role folder
/// the account doesn't have, Spam under All accounts).
enum MailDrawerEntry: String, CaseIterable, Sendable {
    case inbox, starred, drafts, notSent, sent, done, reminders, scheduled, muted, spam, trash

    var title: String {
        switch self {
        case .inbox: "Inbox"
        case .starred: "Starred"
        case .drafts: "Drafts"
        case .notSent: "Not Sent"
        case .sent: "Sent"
        case .done: "Done"
        case .reminders: "Reminders"
        case .scheduled: "Scheduled"
        case .muted: "Muted"
        case .spam: "Spam"
        case .trash: "Trash"
        }
    }

    var systemImage: String {
        switch self {
        case .inbox: "tray"
        case .starred: "star"
        case .drafts: "doc"
        case .notSent: "exclamationmark.circle"
        case .sent: "paperplane"
        case .done: "checkmark.circle"
        case .reminders: "clock"
        case .scheduled: "clock.arrow.circlepath"
        case .muted: "bell.slash"
        case .spam: "xmark.bin"
        case .trash: "trash"
        }
    }

    /// The account folder role the entry opens where one account shows, if it is one.
    var folderRole: MailboxFolder.Role? {
        switch self {
        case .inbox: .inbox
        case .drafts: .drafts
        case .sent: .sent
        case .spam: .junk
        case .trash: .trash
        case .starred, .notSent, .done, .reminders, .scheduled, .muted: nil
        }
    }

    /// The row draws in red: Not Sent, mail that didn't go out.
    var isAlert: Bool { self == .notSent }

    /// The entries a drawer lists, in order. Not Sent shows only while a Send didn't go out;
    /// Scheduled only where an account can schedule (a Node account).
    static func entries(notSentCount: Int, showsScheduled: Bool) -> [MailDrawerEntry] {
        allCases.filter { entry in
            switch entry {
            case .notSent: notSentCount > 0
            case .scheduled: showsScheduled
            default: true
            }
        }
    }

}
