import Foundation
import PlainpostCore

/// What a conversation can have done to it, by swipe, bar, menu or selection, on both apps.
/// The action layout (`MailActionLayout`) stores these by raw value; the shared selection
/// plan (`MailSelectionPlan`) resolves each chosen row with them.
enum MailTriageAction: String, Codable, CaseIterable, Sendable {
    case markUnread, remindMe, done, star, move, label, trash, spam, mute
}

extension MailTriageAction {
    /// The command it stands for in the catalogue (`MailCommandCatalog`): a pair's first, which `resolve` turns into
    /// the one it is on a row (Star or Unstar).
    var command: MailCommandID {
        switch self {
        case .markUnread: .markUnread
        case .remindMe: .snooze
        case .done: .archive
        case .star: .flag
        case .move: .move
        case .label: .labelAdd
        case .trash: .trash
        case .spam: .spam
        case .mute: .mute
        }
    }

    /// Its name in Customize Actions and wherever it can't resolve (a read-only account).
    var catalogueTitle: String { MailCommandCatalog[command].shortTitle }

    var catalogueImage: String { MailCommandCatalog[command].systemImage }

    /// The Mac's mailbox key for this action as it resolved (`MailKeyMap`): Not done is ⇧E, and
    /// Trash is ⌫ (# too). Nil for none.
    func keys(resolvedTitle: String? = nil) -> String? {
        switch self {
        case .done: resolvedTitle == MailTriageAction.notDoneTitle ? MailCommandCatalog[.unarchive].key?.display : MailCommandCatalog[.archive].key?.display
        case .trash: "⌫"
        default: MailCommandCatalog[command].key?.display
        }
    }

    static let notDoneTitle = "Not done"

    /// Triage acts on the conversation's place in the inbox; organise files or marks it. The
    /// Mac's header groups a run of each into its own capsule.
    enum ActionGroup: Equatable, Sendable { case triage, organise }

    var group: ActionGroup {
        switch self {
        case .star, .move, .label: .organise
        case .markUnread, .remindMe, .done, .trash, .spam, .mute: .triage
        }
    }
}

/// A row or conversation, as an action resolves on it.
struct MailActionContext: Equatable, Sendable {
    let isUnread: Bool
    let isFlagged: Bool
    let allowsMutations: Bool
    let offersPermanentDelete: Bool
    let folderRole: MailboxFolder.Role?
    let primaryRemoval: InboxMailAction
    /// The conversation is under a thread mute, so Mute offers Unmute. Hosts work it out only
    /// where Unmute is offered (the open conversation, the Muted view's rows), never per row of
    /// every list (`MailSession.threadMuteRule` reads the conversation).
    var isMuted = false
}

struct MailResolvedAction: Equatable, Sendable {
    let action: MailTriageAction
    /// The catalogue command it resolved to (`mail.unflag` for a starred row's Star).
    let command: MailCommandID
    let title: String
    let systemImage: String
    let mail: InboxMailAction?
    let isDestructive: Bool
    let opensUI: Bool
}

extension MailTriageAction {
    /// This action on one row or conversation; nil where it isn't offered. `mail` is what to
    /// perform; without it, the host opens UI (`opensUI`) or works out the mail action itself
    /// (Not done needs the account's Inbox, Spam its Junk folder, Mute its rule).
    func resolve(in context: MailActionContext) -> MailResolvedAction? {
        guard context.allowsMutations else { return nil }
        func resolved(_ id: MailCommandID, mail: InboxMailAction? = nil, opensUI: Bool = false) -> MailResolvedAction {
            let command = MailCommandCatalog[id]
            return MailResolvedAction(
                action: self, command: id, title: command.title, systemImage: command.systemImage, mail: mail,
                isDestructive: command.isDestructive, opensUI: opensUI
            )
        }
        switch self {
        case .markUnread:
            return context.isUnread ? resolved(.markRead, mail: .markRead) : resolved(.markUnread, mail: .markUnread)
        case .remindMe:
            return resolved(.snooze, opensUI: true)
        case .done:
            return context.folderRole == .archive ? resolved(.unarchive) : resolved(.archive, mail: .archive)
        case .star:
            return context.isFlagged ? resolved(.unflag, mail: .unflag) : resolved(.flag, mail: .flag)
        case .move:
            return resolved(.move, opensUI: true)
        case .label:
            return resolved(.labelAdd, opensUI: true)
        case .trash:
            guard context.folderRole == .trash else { return resolved(.trash, mail: .delete) }
            // Only an account whose copy can really be erased offers this; a Sync Node can't.
            guard context.offersPermanentDelete else { return nil }
            return resolved(.erase, mail: .deletePermanently)
        case .spam:
            return resolved(context.folderRole == .junk ? .notSpam : .spam)
        case .mute:
            return resolved(context.isMuted ? .unmute : .mute)
        }
    }
}
