import Foundation
import PlainpostCore
import PlainpostDB

/// The read commands' answers (P5-cli, R4-follow 2): `account list`, `mailbox list`, `mail read`, `mail thread`,
/// `smart-inbox show` and `label list`, and the MCP tools and resources that mirror them, build their payloads here,
/// so a command and its tool answer alike. The store is the installed app's (`PlainpostCLIRunner.mailReadStore`):
/// accounts are the app DB's, everything else reads through the CLI's reader core (`coreReads()`). There is no
/// fixture behind them: a store without a core reader refuses (`CLIMailReadError.unavailable`).
struct CLIMailReads {
    let store: SQLiteMailStore

    /// The core's cap on one `Mailboxes` request (`CoreAPIV1.mailboxesLimitMaximum`).
    static let mailboxLimit = 100_000
    static let smartInboxDefaultLimit = 100
    static let smartInboxMaximumLimit = 1_000

    func accounts() -> [[String: Any]] {
        store.accounts.map(Self.accountJSON)
    }

    func mailboxes(accountID: String?) throws -> [[String: Any]] {
        try store.mailboxes(
            limit: Self.mailboxLimit,
            accountFilter: MailboxAccountFilter(accountID.map { AccountID($0) })
        ).map(Self.mailboxJSON)
    }

    /// One message: its headers, or its body or attachments' metadata when `include` asks and the actor may read
    /// them.
    func message(id: String, include: String?, actor: Actor) throws -> [String: Any] {
        guard let message = try store.messageSummary(id: MessageID(id)) else {
            throw CLIMailReadError.messageNotFound
        }
        var payload = Self.messageJSON(message)
        payload["seen"] = message.isSeen
        switch include {
        case "body":
            try MessageReadPolicy.validateBodyRead(actor: actor)
            payload["body"] = message.body
        case "attachments":
            try MessageReadPolicy.validateAttachmentRead(actor: actor)
            payload["attachments"] = try store.incomingMessageAttachmentMetadata(messageID: message.id).map {
                [
                    "part_path": $0.partPath,
                    "filename": $0.filename,
                    "mime_type": $0.mimeType ?? NSNull(),
                    "size": $0.byteCount,
                    "inline": $0.contentID != nil,
                    // False for a Direct account's file over 1 MiB that downloads when it is first opened (#60):
                    // its size is then the server's declared size.
                    "downloaded": !$0.isPending,
                ] as [String: Any]
            }
        default:
            payload["headers"] = [
                "from": message.from.rawValue,
                "to": message.to.map(\.rawValue),
                "cc": message.cc.map(\.rawValue),
                "subject": message.subject,
                "date": message.sentAt.map(Self.timestamp) ?? NSNull(),
                "message_id": message.rfcMessageID ?? NSNull(),
            ] as [String: Any]
        }
        return payload
    }

    /// A thread's summary: its subject (its first message's), participants and messages, oldest first. A thread
    /// the store has messages for but no thread row (mail threaded on arrival) reads from its messages.
    func thread(id: String) throws -> [String: Any] {
        let threadID = ThreadID(id)
        let thread = try store.thread(id: threadID)
        let messages = try store.messageSummaries(threadID: threadID)
        guard thread != nil || !messages.isEmpty else { throw CLIMailReadError.threadNotFound }
        var participants = thread?.participantEmails.map(\.rawValue) ?? []
        for address in messages.flatMap({ [$0.from] + $0.to + $0.cc }).map(\.rawValue) where !participants.contains(address) {
            participants.append(address)
        }
        return [
            "id": id,
            "account_id": thread?.accountID.rawValue ?? store.accountID(forMessageID: messages[0].id)?.rawValue ?? NSNull(),
            "subject": messages.first?.subject ?? thread?.subjectNormalized ?? "",
            "participants": participants,
            "message_ids": messages.map(\.id.rawValue),
        ]
    }

    /// The Smart Inbox's live messages, newest first, of one category or all, at most `limit`.
    func smartInbox(category: String?, limit: Int?) throws -> [String: Any] {
        let smartCategory = try category.map { raw -> SmartCategory in
            guard let value = SmartCategory(rawValue: raw) else { throw CLIMailReadError.invalidCategory }
            return value
        }
        let limit = limit ?? Self.smartInboxDefaultLimit
        guard (1...Self.smartInboxMaximumLimit).contains(limit) else { throw CLIMailReadError.invalidLimit }
        let matching = try store.smartInboxListMessages()
            .filter { smartCategory == nil || $0.smartCategory == smartCategory }
            .sorted { ($0.sentAt ?? .distantPast, $1.id.rawValue) > ($1.sentAt ?? .distantPast, $0.id.rawValue) }
        return [
            "category": category ?? "all",
            "total": matching.count,
            "messages": matching.prefix(limit).map(Self.listMessageJSON),
        ]
    }

    /// The labels in effect for an account, or every label.
    func labels(accountID: String?) throws -> [[String: Any]] {
        try store.mailLabels(effectiveFor: accountID.map { AccountID($0) }).map { label in
            [
                "id": label.id,
                "title": label.title,
                "description": label.description,
                "account_id": label.scope.accountID?.rawValue ?? NSNull(),
                "smart_inbox": label.isSmartInboxEnabled,
                "auto_done": label.autoDone,
            ] as [String: Any]
        }
    }

    // MARK: JSON

    static func accountJSON(_ account: Account) -> [String: Any] {
        [
            "id": account.id.rawValue,
            "display_name": account.displayName,
            "email": account.email.rawValue,
            "imap_host": account.imapHost,
            "smtp_host": account.smtpHost,
        ]
    }

    static func mailboxJSON(_ mailbox: Mailbox) -> [String: Any] {
        [
            "id": mailbox.id.rawValue,
            "account_id": mailbox.accountID.rawValue,
            "name": mailbox.name,
            "path": mailbox.path,
            "special_use": mailbox.specialUse ?? NSNull(),
        ]
    }

    static func messageJSON(_ message: MessageSummary) -> [String: Any] {
        [
            "id": message.id.rawValue,
            "thread_id": message.threadID?.rawValue ?? NSNull(),
            "from": message.from.rawValue,
            "subject": message.subject,
            "preview": message.preview,
            "category": message.smartCategory.rawValue,
            "labels": message.labels,
            "mailbox": message.mailboxPath,
            "deleted": message.isDeleted,
        ]
    }

    static func listMessageJSON(_ message: MailboxListMessage) -> [String: Any] {
        [
            "id": message.id.rawValue,
            "thread_id": message.threadID?.rawValue ?? NSNull(),
            "from": message.from.rawValue,
            "subject": message.subject,
            "preview": message.preview,
            "category": message.smartCategory.rawValue,
            "labels": message.labels,
            "mailbox": message.mailboxPath,
            "deleted": message.isDeleted,
            "seen": message.isSeen,
            "date": message.sentAt.map(timestamp) ?? NSNull(),
        ]
    }

    private static func timestamp(_ date: Date) -> String {
        date.formatted(.iso8601)
    }
}

/// Why a read command answered nothing, with the code the CLI prints (and an MCP error's `data.code`).
enum CLIMailReadError: Error, Equatable {
    /// No installed store, no core file beside it, or no reader core on it.
    case unavailable
    case messageNotFound
    case threadNotFound
    case invalidCategory
    case invalidLimit

    var code: String {
        switch self {
        case .unavailable: "MAIL_UNAVAILABLE"
        case .messageNotFound: "MESSAGE_NOT_FOUND"
        case .threadNotFound: "THREAD_NOT_FOUND"
        case .invalidCategory, .invalidLimit: "VALIDATION_FAILED"
        }
    }

    var message: String {
        switch self {
        case .unavailable:
            "Plainpost's mail isn't available: no mail store with its core file. Open Plainpost to set it up, then try again."
        case .messageNotFound: "Message not found."
        case .threadNotFound: "Thread not found."
        case .invalidCategory:
            "Unknown Smart Inbox category. Use one of: \(SmartCategory.allCases.map(\.rawValue).joined(separator: ", "))."
        case .invalidLimit: "The limit must be an integer from 1 through \(CLIMailReads.smartInboxMaximumLimit)."
        }
    }

    /// A store's read that found no core reader is the same refusal.
    static func from(_ error: Error) -> CLIMailReadError? {
        if let readError = error as? CLIMailReadError { return readError }
        if error is CoreReadBoundaryError { return .unavailable }
        return nil
    }
}
