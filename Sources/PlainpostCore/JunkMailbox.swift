import Foundation

/// The one place that decides whether a mailbox is an account's Junk folder. The Mailboxes
/// directory labels the folder with it (so Mark as Spam moves there), and the rule engine's
/// durable Junk move uses `path(in:)` below the UI. It picks the folder the way the Sync Node
/// does (`provider.imapJunkMailbox`; Protocol/folders-v1 pins both), in tiers:
/// 1. the folder the server flags `\Junk`, whatever its name (the first one, when the server
///    flags two, as with every other role);
/// 2. else a folder named exactly Junk, then one named exactly Spam (any case);
/// 3. else one whose last path component is Junk or Spam (`INBOX.Junk`, `[Gmail]/Spam`).
/// A folder whose flag, Trash or Archive gives it another role is never Junk by name, and a
/// folder that can't be selected (`\Noselect`, `\NonExistent`) is never Junk at all, as on the
/// Node. Two folders in the first tier that has any leave the account with no Junk folder.
/// Nothing is created.
public enum JunkMailbox {
    public static let noJunkMessage = "This account has no Junk folder"

    private static let names: Set<String> = ["junk", "spam"]

    /// The account's one Junk folder among its listed `mailboxes` (one account's). Nil when it
    /// has none, or when two folders tie for the role.
    public static func path(in mailboxes: [Mailbox]) -> String? {
        let candidates = firstTier(in: mailboxes)
        return candidates.count == 1 ? candidates[0] : nil
    }

    /// The folders that tie for the role, leaving the account with no Junk folder (Mark as
    /// Spam names the cause). Empty when the account has one Junk folder or none.
    public static func tiedPaths(in mailboxes: [Mailbox]) -> [String] {
        let candidates = firstTier(in: mailboxes)
        return candidates.count > 1 ? candidates : []
    }

    /// The paths in the first tier that has any.
    private static func firstTier(in listed: [Mailbox]) -> [String] {
        let mailboxes = listed.filter(\.isSelectable)
        if let flagged = mailboxes.first(where: { isJunkSpecialUse($0.specialUse) }) {
            return [flagged.path]
        }
        let named = mailboxes.filter { isNamedCandidate(path: $0.path, specialUse: $0.specialUse, accountMailboxes: mailboxes) }
        let tiers: [(Mailbox) -> Bool] = [
            { $0.path.caseInsensitiveCompare("junk") == .orderedSame },
            { $0.path.caseInsensitiveCompare("spam") == .orderedSame },
            { names.contains(lastComponent(of: $0.path).lowercased()) },
        ]
        for tier in tiers {
            let matches = named.filter(tier)
            if !matches.isEmpty { return matches.map(\.path) }
        }
        return []
    }

    /// Whether this one mailbox has the Junk role. With the account's whole folder list it is
    /// exactly `path(in:)`; without it, the mailbox alone decides by its flag or its name.
    public static func isJunk(path: String, specialUse: String?, accountMailboxes: [Mailbox] = []) -> Bool {
        if !accountMailboxes.isEmpty {
            return Self.path(in: accountMailboxes) == path
        }
        return isJunkSpecialUse(specialUse)
            || isNamedCandidate(path: path, specialUse: specialUse, accountMailboxes: [])
                && names.contains(lastComponent(of: path).lowercased())
    }

    /// A folder that may be Junk by its name: unflagged, not INBOX, and not the Trash or Archive.
    private static func isNamedCandidate(path: String, specialUse: String?, accountMailboxes: [Mailbox]) -> Bool {
        guard specialUse?.isEmpty ?? true, path.caseInsensitiveCompare("INBOX") != .orderedSame else { return false }
        if TrashMailbox.isTrash(path: path, specialUse: specialUse, accountMailboxes: accountMailboxes) { return false }
        return !ArchiveMailbox.isArchive(path: path, specialUse: specialUse, accountMailboxes: accountMailboxes)
    }

    /// The folder's own name: after the last "/" or "." (the Node's `lastIMAPPathComponent`).
    private static func lastComponent(of path: String) -> String {
        guard let index = path.lastIndex(where: { $0 == "/" || $0 == "." }) else { return path }
        return String(path[path.index(after: index)...])
    }

    private static func isJunkSpecialUse(_ specialUse: String?) -> Bool {
        specialUse?.caseInsensitiveCompare("\\Junk") == .orderedSame
    }
}
