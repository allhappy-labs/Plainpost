import PlainpostCore

/// Each message's account and stored folder, for what views ask on every redraw: the message
/// menu's entries (Mute's target and the thread mute), the list rows' Mark as Spam and Snooze…, Move to's folders and Archive or
/// Delete. The store is read once per message after the list or thread loads; the session
/// forgets everything when either loads again or the store changes, so a moved message is
/// read afresh.
@MainActor
final class MessageFactsCache {
    private var accounts: [String: Account?] = [:]
    private var mailboxPaths: [String: String?] = [:]
    private var copyPaths: [String: [String]] = [:]
    private var muteTargets: [String: MuteTarget?] = [:]
    private var muteSenders: [String: String?] = [:]
    private var threadMuteRules: [String: (revision: Int, rule: MailRule?)] = [:]
    private var listUnsubscribes: [String: ListUnsubscribe?] = [:]

    func account(_ messageID: String, read: (String) -> Account?) -> Account? {
        if let known = accounts[messageID] { return known }
        let account = read(messageID)
        accounts[messageID] = .some(account)
        return account
    }

    func mailboxPath(_ messageID: String, read: (String) -> String?) -> String? {
        if let known = mailboxPaths[messageID] { return known }
        let path = read(messageID)
        mailboxPaths[messageID] = .some(path)
        return path
    }

    /// Every mailbox the message has a copy in.
    func copyPaths(_ messageID: String, read: (String) -> [String]) -> [String] {
        if let known = copyPaths[messageID] { return known }
        let paths = read(messageID)
        copyPaths[messageID] = paths
        return paths
    }

    /// The conversation's Mute target (its root Message-ID); nil when it can't be muted.
    func muteTarget(_ messageID: String, read: (String) -> MuteTarget?) -> MuteTarget? {
        if let known = muteTargets[messageID] { return known }
        let target = read(messageID)
        muteTargets[messageID] = .some(target)
        return target
    }

    /// The sender Mute sender would mute.
    func muteSender(_ messageID: String, read: (String) -> String?) -> String? {
        if let known = muteSenders[messageID] { return known }
        let sender = read(messageID)
        muteSenders[messageID] = .some(sender)
        return sender
    }

    /// The thread mute the conversation is under, as the mute rules at `revision` answer it: a
    /// rules change (a new revision) reads it again.
    func threadMuteRule(_ messageID: String, revision: Int, read: (String) -> MailRule?) -> MailRule? {
        if let known = threadMuteRules[messageID], known.revision == revision { return known.rule }
        let rule = read(messageID)
        threadMuteRules[messageID] = (revision, rule)
        return rule
    }

    /// The message's List-Unsubscribe links, for Unsubscribe's offer.
    func listUnsubscribe(_ messageID: String, read: (String) -> ListUnsubscribe?) -> ListUnsubscribe? {
        if let known = listUnsubscribes[messageID] { return known }
        let links = read(messageID)
        listUnsubscribes[messageID] = .some(links)
        return links
    }

    func forget() {
        accounts.removeAll()
        mailboxPaths.removeAll()
        copyPaths.removeAll()
        muteTargets.removeAll()
        muteSenders.removeAll()
        threadMuteRules.removeAll()
        listUnsubscribes.removeAll()
    }
}
