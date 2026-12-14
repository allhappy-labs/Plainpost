#if DEBUG
import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostTestSupport

/// An installed store as the CLI finds one (P5-cli): `<root>/Plainpost.sqlite` with a writer core's file beside it
/// (`<root>/Core/core-mail.sqlite`), holding one fixture account with an Inbox, a two-message
/// conversation, a newsletter and a label. The seed writes through a test seeding attach before the check; the
/// CLI's stores attach the core's file read-only and read it through a reader core, as production's do.
public final class CLIReadFixtureWorld: @unchecked Sendable {
    public static let accountID = AccountID("acc_cli_read_example_test")
    public static let email = "reader@example.test"
    public static let firstMessageID = MessageID("msg_cli_read_first")
    public static let replyMessageID = MessageID("msg_cli_read_reply")
    public static let newsletterID = MessageID("msg_cli_read_news")
    public static let subject = "Lunch on Friday"
    public static let body = "Can we meet at noon on Friday?"
    public static let labelID = "lbl_cli_read_travel"

    public let root: URL
    public let databaseURL: URL
    public let coreDirectory: URL
    public let writer: PlainpostCore
    public var coreFile: URL { coreDirectory.appendingPathComponent("core-mail.sqlite") }
    /// The conversation's thread, as the store threaded it.
    public private(set) var threadID: ThreadID!

    public init() throws {
        root = SQLiteTestFiles.directory("cli-read")
        coreDirectory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: coreDirectory, withIntermediateDirectories: true)
        writer = try PlainpostCore(configuration: .init(dataDirectory: coreDirectory, role: .writer))
        databaseURL = root.appendingPathComponent("Plainpost.sqlite")

        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        let seed = try SQLiteMailStore(path: databaseURL.path)
        try seed.migrate()
        let account = Account(
            id: Self.accountID, displayName: "Reader", email: EmailAddress(Self.email),
            imapHost: "imap.example.test", smtpHost: "smtp.example.test"
        )
        try seed.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_cli_read_inbox"), accountID: account.id, name: "Inbox", path: "INBOX",
                           specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        )
        let day = Date(timeIntervalSince1970: 1_790_000_000)
        let messages: [(MessageSummary, Int)] = [
            (MessageSummary(id: Self.firstMessageID, threadID: ThreadID("thr_cli_read_lunch"),
                            from: EmailAddress("alice@example.test"), fromDisplayName: "Alice", subject: Self.subject,
                            preview: "Can we meet", body: Self.body, smartCategory: .personal, sentAt: day), 1),
            (MessageSummary(id: Self.replyMessageID, threadID: ThreadID("thr_cli_read_lunch"),
                            from: EmailAddress(Self.email), subject: "Re: \(Self.subject)", preview: "Noon works",
                            body: "Noon works.", smartCategory: .personal, isSeen: true,
                            sentAt: day.addingTimeInterval(3_600)), 2),
            (MessageSummary(id: Self.newsletterID, threadID: ThreadID("thr_cli_read_news"),
                            from: EmailAddress("news@example.test"), subject: "Weekly digest", preview: "This week",
                            body: "This week in mail.", smartCategory: .newsletter, sentAt: day.addingTimeInterval(7_200)), 3),
        ]
        for (message, uid) in messages {
            _ = try seed.commitIncomingMessage(
                message,
                metadata: IncomingMessageSearchMetadata(
                    to: [EmailAddress(Self.email)], cc: [], bcc: [], attachments: [], messageIdentifiers: []
                ),
                accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: uid, notificationEligible: false
            )
        }
        try seed.saveMailLabel(try MailLabelDefinition.validated(
            id: Self.labelID, title: "Travel", description: "", isSmartInboxEnabled: false, scope: .account(account.id)
        ))
        threadID = try seed.messageSummary(id: Self.firstMessageID)?.threadID
    }

    public func close() {
        CoreMailStoreReaders.uninstall(forCoreFile: coreFile)
        CoreMailStoreWriters.uninstall(forCoreFile: coreFile)
        writer.close()
        try? FileManager.default.removeItem(at: root)
    }
}
#endif
