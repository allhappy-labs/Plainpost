import Foundation
import PlainpostCore

extension MailSession {
    /// The role of the folder a message is filed in, for lists that span folders: Starred, Muted
    /// or a label can show mail that's already Done.
    func triageRole(ofMessage messageID: String) -> MailboxFolder.Role? {
        guard let account = menuAccount(forMessageID: messageID)?.id,
              let path = menuMailboxPath(of: messageID, shownIn: nil) else { return nil }
        return directory.role(ofPath: path, forAccount: account)
    }

    /// The account's Inbox folder, which an account-scoped Inbox reads; nil until the directory has it.
    func inboxFolder(ofAccount account: AccountID) -> MailFolderRef? {
        directory.sections.first { $0.id == account }?.folders.first { $0.role == .inbox }.map {
            MailFolderRef(accountID: $0.accountID, path: $0.path, name: $0.name, role: $0.role)
        }
    }

    /// Runs an action that doesn't open UI, on a row or the open conversation.
    func performTriage(_ resolved: MailResolvedAction, messageID: String, shownIn: String?, scope: MailActionScope) {
        if let mail = resolved.mail {
            actions.perform(mail, messageID: messageID, shownIn: shownIn, scope: scope)
            return
        }
        switch resolved.action {
        case .done:
            // Not done: back to the account's Inbox.
            guard let account = menuAccount(forMessageID: messageID) else { return }
            actions.perform(.move(to: directory.inboxMailboxPath(forAccount: account.id)), messageID: messageID,
                            shownIn: shownIn, isNotDone: true, scope: scope)
        case .spam:
            if let action = spamRowAction(forMessageID: messageID, shownIn: shownIn).mailAction {
                actions.perform(action, messageID: messageID, shownIn: shownIn, scope: scope)
            }
        case .mute:
            if threadMuteRule(forMessageID: messageID) != nil {
                // Unmute: a Done conversation goes back to the Inbox, as Not done does.
                mute.moveToInbox = { [weak self] id in
                    guard let self, let account = self.menuAccount(forMessageID: id) else { return }
                    self.actions.perform(.move(to: self.directory.inboxMailboxPath(forAccount: account.id)), messageID: id,
                                         shownIn: shownIn, isNotDone: true, scope: scope)
                }
                unmuteConversation(messageID, shownIn: shownIn)
                return
            }
            guard let target = muteThreadTarget(forMessageID: messageID) else { return }
            mute.markDone = { [weak self] id, onUndo in
                guard let self else { return false }
                self.actions.perform(.archive, messageID: id, shownIn: shownIn, isMute: true, onUndo: onUndo, scope: scope)
                return true
            }
            Task { await mute.mute(target, conversationMessageID: messageID) }
        default:
            break
        }
    }
}
