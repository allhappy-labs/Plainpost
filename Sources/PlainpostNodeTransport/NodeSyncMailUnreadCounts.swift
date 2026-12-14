import Foundation
import PlainpostAccountProtocol
import PlainpostProtocolTypes

/// One provider mailbox's unread message count, as `GET /v1/mail/unread-counts`
/// reports it. `mailboxPath` is the provider mailbox name exactly as mirror
/// coordinates carry it, so it keys the same local `mailbox_path`.
/// `unreadConversations` is an inbox's unread conversations, at most `unread`,
/// served only on `GET /v1/mail/unread-counts/conversations`.
public struct NodeSyncMailboxUnreadCount: Equatable, Sendable {
    public let inbox: Bool
    public let mailboxPath: String
    public let unread: Int
    public let unreadConversations: Int?

    public init(inbox: Bool, mailboxPath: String, unread: Int, unreadConversations: Int? = nil) throws {
        guard NodeSyncMailModeValidation.mailboxPath(mailboxPath), unread >= 0 else { throw NodeSyncError.invalidValue }
        if let unreadConversations {
            guard inbox, unreadConversations >= 0, unreadConversations <= unread else { throw NodeSyncError.invalidValue }
        }
        self.inbox = inbox
        self.mailboxPath = mailboxPath
        self.unread = unread
        self.unreadConversations = unreadConversations
    }
}

/// One provider account's mailboxes, sorted by path bytes, at most one the inbox.
public struct NodeSyncAccountUnreadCounts: Equatable, Sendable {
    public let logicalMailboxID: LogicalMailboxID
    public let mailboxes: [NodeSyncMailboxUnreadCount]

    public init(logicalMailboxID: LogicalMailboxID, mailboxes: [NodeSyncMailboxUnreadCount]) throws {
        guard NodeSyncMailModeValidation.logicalMailboxID(logicalMailboxID),
              mailboxes.count <= NodeSyncMailUnreadCounts.maximumMailboxes,
              NodeSyncMailModeValidation.sortedUniqueUTF8(mailboxes.map(\.mailboxPath)),
              mailboxes.filter(\.inbox).count <= 1 else { throw NodeSyncError.invalidValue }
        self.logicalMailboxID = logicalMailboxID
        self.mailboxes = mailboxes
    }
}

/// `node-sync.mail-unread-counts.v1`: the Node's unread count of every provider
/// account of the session's Node account, sorted by logical mailbox bytes.
/// It is the count the app badge sums over inboxes, so a device that mirrors
/// only recent mail can still show the true number.
public struct NodeSyncMailUnreadCounts: Equatable, Sendable {
    public static let maximumAccounts = NodeSyncV1PlatformSchema.mailUnreadCountsAccountsMaxItems
    public static let maximumMailboxes = NodeSyncV1PlatformSchema.accountUnreadCountsMailboxesMaxItems

    public let accounts: [NodeSyncAccountUnreadCounts]

    public init(accounts: [NodeSyncAccountUnreadCounts]) throws {
        guard accounts.count <= Self.maximumAccounts,
              NodeSyncMailModeValidation.sortedUniqueBytes(accounts.map { Array($0.logicalMailboxID.rawValue) })
        else { throw NodeSyncError.invalidValue }
        self.accounts = accounts
    }
}

public extension NodeSyncCapabilities {
    /// The Node answers `GET /v1/mail/unread-counts`.
    static let mailUnreadCounts = "mail_unread_counts.v1"
}

public extension NodeSyncPlatformCodec {
    static let mailUnreadCountsPath = "/v1/mail/unread-counts"

    static func decodeMailUnreadCounts(_ data: Data) throws -> NodeSyncMailUnreadCounts {
        let wire: MailUnreadCountsWire = try decodeFamily(data, "node-sync.mail-unread-counts.v1")
        return try NodeSyncMailUnreadCounts(accounts: wire.accounts.map { account in
            try NodeSyncAccountUnreadCounts(
                logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(account.logicalMailboxID),
                mailboxes: try account.mailboxes.map { mailbox in
                    try NodeSyncMailboxUnreadCount(
                        inbox: mailbox.inbox, mailboxPath: mailbox.mailboxPath, unread: try count(mailbox.unread),
                        unreadConversations: try mailbox.unreadConversations.map(count)
                    )
                }
            )
        })
    }

    static func encodeMailUnreadCounts(_ value: NodeSyncMailUnreadCounts) throws -> Data {
        try canonical(MailUnreadCountsWire(accounts: try value.accounts.map { account in
            AccountUnreadCountsWire(
                logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(account.logicalMailboxID),
                mailboxes: account.mailboxes.map {
                    MailboxUnreadCountWire(
                        inbox: $0.inbox, mailboxPath: $0.mailboxPath, unread: String($0.unread),
                        unreadConversations: $0.unreadConversations.map { String($0) }
                    )
                }
            )
        }, kind: "node-sync.mail-unread-counts.v1"))
    }
}

public extension NodeSyncClient {
    /// Every provider mailbox's unread count, the count the Node's badge sums.
    /// Ask only a Node that lists `NodeSyncCapabilities.mailUnreadCounts`; an
    /// older Node answers `NodeSyncClientError.notFound`.
    func mailUnreadCounts() async throws -> NodeSyncMailUnreadCounts {
        let response = try await execute(method: "GET", path: NodeSyncPlatformCodec.mailUnreadCountsPath, body: Data(), retryable: true)
        return try decoded(response, NodeSyncPlatformCodec.decodeMailUnreadCounts)
    }

    /// Whether the Node reports unread counts. A Node without the capability
    /// list (404) has none; any other failure throws: ask again later.
    func supportsMailUnreadCounts() async throws -> Bool {
        do {
            return try await capabilities().features.contains(NodeSyncCapabilities.mailUnreadCounts)
        } catch NodeSyncClientError.notFound {
            return false
        }
    }
}

/// A canonical decimal count that fits Int64.
private func count(_ text: String) throws -> Int {
    guard let value = UInt64(text), String(value) == text, value <= UInt64(Int64.max) else { throw NodeSyncError.invalidValue }
    return Int(value)
}

private struct MailboxUnreadCountWire: Codable {
    let inbox: Bool
    let mailboxPath: String
    let unread: String
    let unreadConversations: String?
}
private struct AccountUnreadCountsWire: Codable { let logicalMailboxID: String; let mailboxes: [MailboxUnreadCountWire] }
private struct MailUnreadCountsWire: Codable, PlatformKindWire { let accounts: [AccountUnreadCountsWire]; let kind: String }
