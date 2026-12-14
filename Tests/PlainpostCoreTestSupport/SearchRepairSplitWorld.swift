#if DEBUG
import Foundation
import GRDB
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

/// An app database from before the store split, laid out as the apps keep their files, with a writer core beside it
/// (`Core/core-mail.sqlite`, made before the split as the apps make it): the fixture for the search repair pass after
/// the split, on each app's path (phase 5 plan, decision 9; P5-S2a).
///
/// The old database's search documents are Swift's projection, with one gap the repair must close: the "gap"
/// message's document lost its body text (the shape of the HTML bodies the Swift backfill hadn't reached), so the
/// word only its body holds isn't searchable until the core recomputes the document. The "fine" message's document
/// is already what the core would write, so the pass leaves it.
public final class SearchRepairSplitWorld: @unchecked Sendable {
    public static let accountID = AccountID("acc_search_repair_split")
    /// Only the gap message's body holds it.
    public static let gapWord = "zanzibar"
    /// The fine message's body holds it.
    public static let fineWord = "harbour"

    public let root: URL
    public let databaseURL: URL
    public let coreDirectory: URL
    /// The app's writer core (the iPhone's, the Mac service's), open before the split as theirs are.
    public let writer: PlainpostCore
    public var coreFile: URL { coreDirectory.appendingPathComponent("core-mail.sqlite") }

    public init() throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("search-repair-split-\(UUID().uuidString.prefix(8))", isDirectory: true)
        coreDirectory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: coreDirectory, withIntermediateDirectories: true)
        databaseURL = root.appendingPathComponent("Plainpost.sqlite")

        let legacy = try SQLiteMailStore(path: databaseURL.path, coreStore: .none)
        try legacy.migrate()
        try legacy.cacheAccounts([Account(
            id: Self.accountID, displayName: "Repair", email: EmailAddress("me@example.test"),
            imapHost: "imap.example.test", smtpHost: "smtp.example.test"
        )])
        try legacy.cacheMailboxes([Mailbox(
            id: MailboxID("mbx_repair_inbox"), accountID: Self.accountID, name: "Inbox", path: "INBOX",
            specialUse: "\\Inbox"
        )])
        for (uid, id, word) in [(1, "gap", Self.gapWord), (2, "fine", Self.fineWord)] {
            _ = try legacy.commitIncomingMessage(
                MessageSummary(
                    id: MessageID(id), threadID: ThreadID("thr_\(id)"), from: EmailAddress("sender@example.test"),
                    fromDisplayName: "Sender", subject: "Weekly note \(uid)", preview: "Weekly note",
                    smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false,
                    body: "The ferry to \(word) leaves at nine.", sentAt: Date(timeIntervalSince1970: 1_780_000_000 + Double(uid))
                ),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: Self.accountID, mailboxPath: "INBOX", uidValidity: 1, uid: uid, notificationEligible: false
            )
        }
        try legacy.databasePool.write { database in
            try database.execute(sql: "UPDATE mail_search_documents SET body_text = '' WHERE message_id = 'gap'")
        }
        try legacy.databasePool.close()

        writer = try PlainpostCore(configuration: .init(dataDirectory: coreDirectory, role: .writer))
    }

    /// The writer's store as the apps open it: the core's file beside it, which its migrate splits into.
    public func writerStore() throws -> SQLiteMailStore {
        try SQLiteMailStore(path: databaseURL.path)
    }

    /// The core file's `search_repair` marker, read on `store`'s attach (nil: absent, the pass is due).
    public func repairMarker(on store: SQLiteMailStore) throws -> String? {
        // The core's own file (a production store attaches nothing, P6-f).
        var configuration = Configuration()
        configuration.readonly = true
        let core = try DatabaseQueue(path: try requireCorePath(store.coreStorePath), configuration: configuration)
        defer { try? core.close() }
        return try core.read { database in
            try String.fetchOne(database, sql: "SELECT value FROM core_store_meta WHERE key = 'search_repair'")
        }
    }

    private func requireCorePath(_ path: String?) throws -> String {
        guard let path else { throw CocoaError(.fileNoSuchFile) }
        return path
    }

    /// The message IDs a search for `word` finds through the core.
    public func search(_ word: String, on store: SQLiteMailStore) async throws -> [String] {
        let response = try await CoreMailSearchService(store: store)
            .search(MailSearchRequest(query: word, mode: .messages))
        return response.hits.map { hit in
            if case .message(let message) = hit { return message.messageID.rawValue }
            return hit.id
        }
    }

    public func close() {
        CoreMailStoreReaders.uninstall(forCoreFile: coreFile)
        CoreMailStoreWriters.uninstall(forCoreFile: coreFile)
        writer.close()
        try? FileManager.default.removeItem(at: root)
    }
}
#endif
