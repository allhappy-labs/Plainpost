import Foundation

/// The one place that decides whether a mailbox is an account's Sent folder: the server marks
/// it `\Sent` (SPECIAL-USE), or, with no other role mark, its name is a common Sent name. The
/// folder list labels Sent with it, and replies to the user's own messages use it.
public enum SentMailbox {
    /// Common Sent names, lowercased.
    public static let knownNames: Set<String> = ["sent", "sent mail", "sent items", "sent messages"]

    /// Special-use flags that name some other role, so a name alone never makes the folder Sent.
    private static let otherRoleFlags: Set<String> = ["\\inbox", "\\drafts", "\\trash", "\\junk", "\\archive", "\\all"]

    public static func isSent(path: String, specialUse: String?) -> Bool {
        if let flag = specialUse?.lowercased() {
            if flag == "\\sent" { return true }
            if otherRoleFlags.contains(flag) { return false }
        }
        guard path.caseInsensitiveCompare("INBOX") != .orderedSame else { return false }
        return knownNames.contains(lastPathComponent(of: path).lowercased())
    }

    /// The account's Sent folder among its listed mailboxes: the first selectable one that
    /// `isSent`. A mailbox that can't be selected is never Sent, as on the Node.
    public static func path(in mailboxes: [Mailbox]) -> String? {
        mailboxes.first { $0.isSelectable && isSent(path: $0.path, specialUse: $0.specialUse) }?.path
    }

    /// The folder's own name: after the last "/", or after the last "." for servers (Courier,
    /// Dovecot's default) that nest folders as `INBOX.Sent`.
    public static func lastPathComponent(of path: String) -> String {
        if !path.contains("/"), path.uppercased().hasPrefix("INBOX.") {
            return path.split(separator: ".").last.map(String.init) ?? path
        }
        return path.split(separator: "/").last.map(String.init) ?? path
    }
}

public extension MailboxRepository {
    /// Whether a stored message is filed in the Sent folder of `accountID`, among its listed
    /// mailboxes.
    func isInSentFolder(_ message: MessageSummary, accountID: AccountID) -> Bool {
        let mailboxes = self.mailboxes.filter { $0.accountID == accountID }
        let specialUse = mailboxes.first { $0.path.caseInsensitiveCompare(message.mailboxPath) == .orderedSame }?.specialUse
        return SentMailbox.isSent(path: message.mailboxPath, specialUse: specialUse)
    }
}
