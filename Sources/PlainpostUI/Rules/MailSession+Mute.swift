import Foundation
import PlainpostCore
import PlainpostDB

/// Mute's targets for a shown conversation, from the session's own reads.
extension MailSession {
    /// Mute for the conversation `messageID` is in: its root Message-ID in its account. Nil
    /// when it has none (no Message-ID on its first message and no References on its newest):
    /// that conversation can't be muted.
    /// Read once per message after each load (`messageFacts`), as the "…" menu asks on every
    /// redraw.
    func muteThreadTarget(forMessageID messageID: String) -> MuteTarget? {
        messageFacts.muteTarget(messageID) { readMuteThreadTarget(forMessageID: $0) }
    }

    /// The core finds the root (`MakeMuteRule`); a core that can't answer leaves the conversation
    /// unmutable for now, never muted by a guess.
    private func readMuteThreadTarget(forMessageID messageID: String) -> MuteTarget? {
        let messages = conversationMessages(messageID)
        guard let accountID = menuAccount(forMessageID: messageID)?.id else { return nil }
        let subject = messages.first?.subject ?? messageSummary(messageID)?.subject ?? ""
        return try? mute.policy.threadMuteTarget(messages: messages, subject: subject, accountID: accountID)
    }

    /// The thread mute over the conversation `messageID` is in: by its own root Message-ID, else
    /// by any root its messages carry (the Muted view lists a conversation by those). Nil
    /// when it isn't muted. Both apps' Mute/Unmute read it, once per message for each rules list
    /// (`messageFacts`), as rows and menus ask on every redraw.
    func threadMuteRule(forMessageID messageID: String) -> MailRule? {
        messageFacts.threadMuteRule(messageID, revision: mute.revision) { messageID in
            MutedView.threadRule(
                mute: mute, target: muteThreadTarget(forMessageID: messageID),
                messages: conversationMessages(messageID), accountID: menuAccount(forMessageID: messageID)?.id
            )
        }
    }

    /// The roles of every folder the message has a copy in; without that record, the folder it
    /// is shown from (`shownIn`, else its own). `fresh` reads the copies again instead of the
    /// facts read when the conversation was shown.
    func copyRoles(ofMessage messageID: String, shownIn: String?, fresh: Bool = false) -> [MailboxFolder.Role?] {
        guard let accountID = menuAccount(forMessageID: messageID)?.id else { return [] }
        var paths = fresh ? messageMailboxPaths(messageID) : copyMailboxPaths(of: messageID)
        if paths.isEmpty, let shown = menuMailboxPath(of: messageID, shownIn: shownIn) {
            paths = [shown]
        }
        return paths.map { directory.role(ofPath: $0, forAccount: accountID) }
    }

    /// Unmute a conversation: its thread mute goes and, when the conversation is Done (the Done
    /// that went with the mute), it goes back to the Inbox through `mute.moveToInbox`, which the
    /// host connects first. Nothing when it isn't muted.
    func unmuteConversation(_ messageID: String, shownIn: String?) {
        guard let rule = threadMuteRule(forMessageID: messageID) else { return }
        // Fresh: the Done that went with the mute moved the conversation after it was opened, so
        // the copies read then still name the Inbox.
        let restore = NotDone.isDone(copyRoles: copyRoles(ofMessage: messageID, shownIn: shownIn, fresh: true)) ? messageID : nil
        Task { await mute.unmute(ruleID: rule.id, restoreToInboxMessageID: restore) }
    }

    /// The sender Mute sender would mute: the message's sender, never one of the user's own
    /// addresses (nil then).
    func muteSenderAddress(forMessageID messageID: String) -> String? {
        messageFacts.muteSender(messageID) { readMuteSenderAddress(forMessageID: $0) }
    }

    private func readMuteSenderAddress(forMessageID messageID: String) -> String? {
        guard let from = messageSummary(messageID)?.from.rawValue else { return nil }
        let address = EmailAddress.normalized(from)
        guard !address.isEmpty, !menuOwnAddresses.contains(address) else { return nil }
        return address
    }
}
