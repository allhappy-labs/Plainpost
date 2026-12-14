import Foundation

/// Body-free metadata used to build mailbox and conversation lists.
public struct MailboxListMessage: Equatable, Sendable, Identifiable {
    public let id: MessageID
    public let threadID: ThreadID?
    public let from: EmailAddress
    public let fromDisplayName: String?
    public let subject: String
    public let preview: String
    public let smartCategory: SmartCategory
    public let smartPriority: SmartPriority
    public let smartRequiresAction: Bool
    public let smartConfidence: Double?
    public let labels: [String]
    public let isSeen: Bool
    /// Some copy of the message carries \\Flagged.
    public let isFlagged: Bool
    public let mailboxPath: String
    public let isDeleted: Bool
    public let sentAt: Date?
    /// The account whose mailbox holds the message, when the query knows it.
    public let accountID: AccountID?
    /// When a reminder on this conversation came back, while it's unseen. Only an Inbox split's
    /// list says so; it puts the row on top of Important with a "Reminder" chip.
    public var returnedReminderAt: Date?

    public init(
        id: MessageID,
        threadID: ThreadID?,
        from: EmailAddress,
        fromDisplayName: String? = nil,
        subject: String,
        preview: String,
        smartCategory: SmartCategory,
        smartPriority: SmartPriority = .normal,
        smartRequiresAction: Bool = false,
        smartConfidence: Double? = nil,
        labels: [String] = [],
        isSeen: Bool = false,
        mailboxPath: String = "INBOX",
        isDeleted: Bool = false,
        sentAt: Date? = nil,
        accountID: AccountID? = nil,
        isFlagged: Bool = false,
        returnedReminderAt: Date? = nil
    ) {
        self.isFlagged = isFlagged
        self.returnedReminderAt = returnedReminderAt
        self.id = id
        self.threadID = threadID
        self.from = from
        self.fromDisplayName = fromDisplayName
        self.subject = subject
        self.preview = preview
        self.smartCategory = smartCategory
        self.smartPriority = smartPriority
        self.smartRequiresAction = smartRequiresAction
        self.smartConfidence = smartConfidence
        self.labels = labels
        self.isSeen = isSeen
        self.mailboxPath = mailboxPath
        self.isDeleted = isDeleted
        self.sentAt = sentAt
        self.accountID = accountID
    }
}

/// Exact unread conversation total for a mailbox, computed without loading message bodies.
public struct MailboxUnreadConversationCounts: Equatable, Sendable {
    public let total: Int

    public init(total: Int) {
        self.total = total
    }
}
