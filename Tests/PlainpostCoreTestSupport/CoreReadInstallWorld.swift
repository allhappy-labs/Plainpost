#if DEBUG
import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

/// A writer core in `<root>/Core` holding one Direct account with one Inbox message, and the app database beside
/// it, as the apps lay their files out: what each host's reader install is checked against (phase 5 plan,
/// decision 5; P5-r0b's per-host tests). The seed writes through a test seeding attach before the check; the
/// stores the check opens attach the core's file read-only, as production's do.
public final class CoreReadInstallWorld: @unchecked Sendable {
    public static let accountID = AccountID("acc_read_seam_example_test")
    public static let messageID = MessageID("msg_read_seam")
    public static let subject = "Read through the core"

    public let root: URL
    public let databaseURL: URL
    public let coreDirectory: URL
    /// The core that made the file: the iPhone's and the service's kind.
    public let writer: PlainpostCore
    public var coreFile: URL { coreDirectory.appendingPathComponent("core-mail.sqlite") }

    public init() throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("read-seam-\(UUID().uuidString.prefix(8))", isDirectory: true)
        coreDirectory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: coreDirectory, withIntermediateDirectories: true)
        writer = try PlainpostCore(configuration: .init(dataDirectory: coreDirectory, role: .writer))
        databaseURL = root.appendingPathComponent("Plainpost.sqlite")

        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        let seed = try SQLiteMailStore(path: databaseURL.path)
        try seed.migrate()
        let account = Account(
            id: Self.accountID, displayName: "Reader", email: EmailAddress("reader@example.test"),
            imapHost: "imap.example.test", smtpHost: "smtp.example.test"
        )
        try seed.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_read_seam_inbox"), accountID: account.id, name: "Inbox", path: "INBOX",
                           specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        )
        _ = try seed.commitIncomingMessage(
            MessageSummary(id: Self.messageID, threadID: nil, from: EmailAddress("sender@example.test"),
                           fromDisplayName: "Sender", subject: Self.subject, preview: "Hello", smartCategory: .personal),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
    }

    /// A store as the apps open one: the core's file beside it, attached read-only.
    public func store(readOnly: Bool = false) throws -> SQLiteMailStore {
        try SQLiteMailStore(path: databaseURL.path, readOnly: readOnly)
    }

    /// The seeded message, read through `store`'s core reads (`ThreadDetail`).
    public func readMessage(through store: SQLiteMailStore) throws -> [MessageSummary] {
        try store.coreReads().threadDetail(messageID: Self.messageID, scope: .all)
    }

    /// The reader the process installed for the world's file (never the test bootstrap's).
    public func installedReader() -> (any CoreMailStoreReading)? {
        CoreMailStoreReaders.installedReader(forCoreFile: coreFile.path)
    }

    public func close() {
        CoreMailStoreReaders.uninstall(forCoreFile: coreFile)
        CoreMailStoreWriters.uninstall(forCoreFile: coreFile)
        writer.close()
        try? FileManager.default.removeItem(at: root)
    }
}
#endif
