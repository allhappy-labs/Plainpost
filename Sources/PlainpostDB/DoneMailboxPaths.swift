import PlainpostCore

/// One account's folders for the Done view, resolved by the caller from its folder list: its
/// archive (`ArchiveMailbox`: `\Archive`, or Gmail's All Mail), the folders whose copies keep a
/// message out of Done (Inbox, Junk, Trash), and its Sent folder.
public struct DoneMailboxPaths: Sendable, Equatable {
    public let accountID: AccountID
    public let archive: String
    public let excluded: [String]
    public let sent: String?

    public init(accountID: AccountID, archive: String, excluded: [String], sent: String?) {
        self.accountID = accountID
        self.archive = archive
        self.excluded = excluded
        self.sent = sent
    }
}
