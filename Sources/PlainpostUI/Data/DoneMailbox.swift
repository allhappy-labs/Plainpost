import Foundation
import PlainpostCore
import PlainpostDB

/// The Done view: conversations with a copy in the account's archive (`\Archive`, or Gmail's
/// All Mail) and none in its Inbox, Junk or Trash, unless the thread is only the user's own
/// sent mail. Under All accounts it spans every account with an archive; an account without
/// one has no Done.
enum DoneMailbox {
    /// One account's Done folders, from its folder list (`mailboxes`) and its directory
    /// folders (`folders`, which name a Node mirror's folders too). Nil when it has no archive.
    static func paths(for account: Account, mailboxes: [Mailbox], folders: [MailboxFolder]) -> DoneMailboxPaths? {
        let mailboxes = mailboxes.filter { $0.accountID == account.id }
        let folders = folders.filter { $0.accountID == account.id }
        guard let archive = ArchiveMailbox.path(in: mailboxes) ?? folders.first(where: { $0.role == .archive })?.path
        else { return nil }
        let inbox = folders.first { $0.role == .inbox }?.path ?? "INBOX"
        let junk = [JunkMailbox.path(in: mailboxes)].compactMap { $0 } + folders.filter { $0.role == .junk }.map(\.path)
        let trash = [TrashMailbox.path(in: mailboxes)].compactMap { $0 } + folders.filter { $0.role == .trash }.map(\.path)
        var excluded: [String] = []
        for path in [inbox] + junk + trash
        where !excluded.contains(where: { $0.caseInsensitiveCompare(path) == .orderedSame }) {
            excluded.append(path)
        }
        return DoneMailboxPaths(accountID: account.id, archive: archive, excluded: excluded,
                                sent: sentPath(of: account, folders: folders))
    }

    /// The account's configured Sent folder (`accounts.sent_mailbox`). An account saved without
    /// one reads as "Sent"; when it has no such folder, its Sent-role folder stands in (Gmail's
    /// `[Gmail]/Sent Mail`).
    static func sentPath(of account: Account, folders: [MailboxFolder]) -> String? {
        let configured = account.sentMailbox
        let listed = folders.contains { $0.path.caseInsensitiveCompare(configured) == .orderedSame }
        if !listed, let role = folders.first(where: { $0.role == .sent })?.path { return role }
        return configured
    }

    /// The same, from a Sync Node snapshot's messages (any order, one entry per copy). Their
    /// folders' roles come from the folder names, as the Node gives no special-use flags.
    static func rows(from messages: [MessageSummary], limit: Int) -> [MessageRowModel] {
        let live = messages.filter { !$0.isDeleted }
        var copyRoles: [MessageID: Set<MailboxFolder.Role>] = [:]
        for message in live {
            copyRoles[message.id, default: []].insert(MailboxDirectoryModel.role(path: message.mailboxPath, specialUse: nil))
        }
        func key(_ message: MessageSummary) -> String {
            StarredMailbox.listGroupKey(threadID: message.threadID, messageID: message.id, subject: message.subject)
        }
        // A conversation counts once one of its messages has no copy in Sent, and not at all
        // while one of its messages has a copy in the Inbox, Junk or Trash.
        var received = Set<String>()
        var notDone = Set<String>()
        for message in live {
            let roles = copyRoles[message.id] ?? []
            if !roles.contains(.sent) { received.insert(key(message)) }
            if !roles.isDisjoint(with: [.inbox, .junk, .trash]) { notDone.insert(key(message)) }
        }
        var seen = Set<String>()
        return live
            .filter { message in
                (copyRoles[message.id] ?? []).contains(.archive)
                    && received.contains(key(message)) && !notDone.contains(key(message))
            }
            .sorted { lhs, rhs in
                let lhsDate = lhs.sentAt ?? .distantPast
                let rhsDate = rhs.sentAt ?? .distantPast
                return lhsDate == rhsDate ? lhs.id.rawValue > rhs.id.rawValue : lhsDate > rhsDate
            }
            .filter { seen.insert(key($0)).inserted }
            .prefix(limit)
            .map(MessageRowModel.init(message:))
    }
}
