import Foundation
import GRDB
import PlainpostCore
import PlainpostCoreBridge
@testable import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

/// `CoreInboxProjectionSource` (phase 4 plan, "InboxProjectionSource in phase 4"; P4-e1) against a
/// real core in a temp dir, on macOS and the iOS simulator.
///
/// - Sync: mail the core's own sync wrote, read through `InboxProjectionRepository`.
/// - Mapping: core rows ↔ app models round-trip without loss.
/// - A reader core opened before its writer made the file reads once it exists (the Mac app).
final class CoreInboxProjectionSourceTests: XCTestCase {
    private var worlds: [CoreStoreTestWorld] = []
    private var directories: [URL] = []

    override func tearDown() {
        for world in worlds { world.removeFiles() }
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        worlds = []
        directories = []
    }

    private func world(role: CoreAPIV1.CoreRole = .writer, directory: URL? = nil) throws -> CoreStoreTestWorld {
        let world = try CoreStoreTestWorld(role: role, directory: directory)
        worlds.append(world)
        return world
    }

    private func appStore(coreStorePath: String? = nil) throws -> SQLiteMailStore {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-source-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("app.sqlite").path, coreStorePath: coreStorePath)
        try store.migrate()
        return store
    }

    /// The query fixture in both files: the app DB (accounts and mail) and the core (mail).
    private func fixture() throws -> (SQLiteMailStore, CoreStoreTestWorld) {
        let world = try world()
        let store = try appStore(coreStorePath: world.corePath)
        let seed = try CoreStoreTestWorld.queryFixture("query-fixture-seed.sql")
        try CoreStoreTestWorld.execute(try CoreStoreTestWorld.queryFixture("query-fixture-accounts.sql") + seed,
                                       path: store.databasePool.path)
        try world.execute(seed)
        return (store, world)
    }

    /// The reminder chip comes from the core: the list sends the unseen returns, over a host's reader as over the store's.
    func testReturnedRemindersAreMarkedOnTheCoreRows() throws {
        let (store, world) = try fixture()
        let rfc = try XCTUnwrap(store.messageSummary(id: MessageID("a1"))?.rfcMessageID)
        // The returns are the core's definitions (P6-u3).
        try world.execute("""
            INSERT INTO core_reminder_returns(job_id, account_id, rfc_message_ids_json, subject, sender, returned_at)
            VALUES ('job-1', 'acc-a', '["\(rfc)"]', 's', 'x', 1700000000);
            INSERT INTO core_reminder_return_messages(job_id, account_id, rfc_message_id) VALUES ('job-1', 'acc-a', '\(rfc)');
            """)
        let grdb = CoreInboxProjectionSource(store: store)
        let core = CoreInboxProjectionSource(store: store, core: world.client)
        let rows = try core.mailboxRows(query: "", split: nil, unreadOnly: false, after: nil, limit: 50).rows
        XCTAssertNotNil(rows.first { $0.id == "a1" }?.returnedReminderAt)
        XCTAssertEqual(rows, try grdb.mailboxRows(query: "", split: nil, unreadOnly: false, after: nil, limit: 50).rows)
    }

    /// Mail the core's sync wrote, through the repository the apps read with.
    func testTheRepositoryReadsMailTheCoreSynced() async throws {
        let world = try world()
        try await world.sync(messages: 60)
        let store = try appStore(coreStorePath: world.corePath)
        try CoreStoreTestWorld.execute("""
            INSERT INTO accounts (id, display_name, email, username, sent_mailbox, imap_host, imap_port, smtp_host, smtp_port)
            VALUES ('\(CoreStoreTestWorld.accountID.rawValue)', 'Core', '\(CoreStoreTestWorld.email)', '\(CoreStoreTestWorld.email)', 'Sent', '127.0.0.1', 993, '127.0.0.1', 465)
            """, path: store.databasePool.path)
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store, accountID: CoreStoreTestWorld.accountID, core: world.client))
        let page = try await repository.mailboxPage(limit: 50, query: "", forceReload: true)
        XCTAssertEqual(page.totalRowCount, 60)
        XCTAssertFalse(page.rows.isEmpty)
        let first = try XCTUnwrap(page.rows.first)
        let detail = try await repository.threadDetail(messageID: first.id)
        XCTAssertFalse(detail.messages.isEmpty)
        XCTAssertTrue(detail.messages.contains { $0.id == first.id })
        // One in twenty of the corpus carries a PDF: the reader lists it with its Direct attachment ID.
        let withPDF = try world.client.mailboxPage(.init(
            list: .folder, path: "INBOX", accountID: CoreStoreTestWorld.accountID.rawValue,
            accounts: .init(all: false, ids: []), limit: 60
        )).first { try !world.client.attachments(messageID: $0.id).isEmpty }
        let pdf = try XCTUnwrap(withPDF)
        let attachments = try await repository.threadDetail(messageID: pdf.id.rawValue).messages
            .first { $0.id == pdf.id.rawValue }?.attachments ?? []
        XCTAssertFalse(attachments.isEmpty)
        XCTAssertNotNil(DirectIncomingAttachmentID.decode(try XCTUnwrap(attachments.first?.id)))
        let folders = try await repository.mailboxDirectory()
        XCTAssertEqual(folders.first?.folders.contains { $0.path == "INBOX" }, true)
    }

    /// A reply saved to the server (Drafts) is stored as a message of its conversation: the reader never shows it as
    /// one (it read as sent mail), and the conversation carries it as its draft, for the reply to offer. Opened
    /// from Drafts itself, it is shown.
    func testTheConversationLeavesItsDraftOutAndCarriesIt() async throws {
        let (store, world) = try fixture()
        try world.execute("""
            INSERT INTO mailboxes (id, account_id, name, path, special_use, is_selectable)
                VALUES ('mbx-a-drafts', 'acc-a', 'Drafts', 'Drafts', '\\Drafts', 1);
            INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview, smart_category,
                is_seen, mailbox_path, sent_at, rfc_message_id, in_reply_to, to_emails, cc_emails, bcc_emails)
                VALUES ('a1d', 'thr_t1', 'acc-a', 'a@example.com', 'Re: Project plan', 'Guten Tag',
                    'personal', 1, 'Drafts', 1700000300, '<web@mail.example>', '<a1@x>', 'alice@example.com', '', 'boss@example.com');
            INSERT INTO message_bodies (message_id, body_text) VALUES ('a1d', 'Guten Tag Frau Laski');
            INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
                VALUES ('acc-a', 'Drafts', 9, 77, 'a1d', '\\Seen \\Draft');
            """)
        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store, core: world.client))
        let detail = try await repository.threadDetail(messageID: "a1")
        XCTAssertEqual(detail.messages.map(\.id), ["a1", "a2"])
        XCTAssertEqual(detail.drafts, [ThreadDraftModel(
            id: "a1d", accountID: AccountID("acc-a"), to: ["alice@example.com"], bcc: ["boss@example.com"],
            subject: "Re: Project plan", bodyText: "Guten Tag Frau Laski", inReplyTo: "<a1@x>",
            sentAt: Date(timeIntervalSince1970: 1_700_000_300), serverCopy: ServerDraftCopy(mailboxPath: "Drafts", uid: 77)
        )])
        let unread = try await repository.unreadConversationMessageIDs(containing: MessageID("a1"))
        XCTAssertFalse(unread.contains(MessageID("a1d")))

        let opened = try await repository.threadDetail(messageID: "a1d")
        XCTAssertEqual(opened.messages.map(\.id), ["a1", "a2", "a1d"])
        XCTAssertEqual(opened.drafts, [])
    }

    /// The Mac app's reader core: opened before the service's writer made the file, it answers
    /// store_unavailable, then reads once the writer has opened (and while it has the file open).
    func testAReaderOpenedBeforeItsWriterReadsOnceTheFileExists() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-reader-\(UUID().uuidString)", isDirectory: true)
        let reader = try world(role: .reader, directory: directory)
        XCTAssertThrowsError(try reader.client.mailSources()) { error in
            guard case CoreReadClient.ReadError.failed(let code, _) = error else { return XCTFail("\(error)") }
            XCTAssertEqual(code, "store_unavailable")
        }
        let writer = try world(directory: directory)
        try await writer.sync(messages: 12)
        let rows = try reader.client.mailboxPage(.init(list: .mailbox, path: "INBOX", accounts: .init(all: true, ids: []), limit: 50))
        XCTAssertEqual(rows.count, 12)
        XCTAssertEqual(try reader.client.changes(since: 0, limit: 10_000).last?.seq, try writer.client.changes(since: 0, limit: 10_000).last?.seq)
        XCTAssertThrowsError(try reader.client.trimChangeLog(below: 1), "only the writer trims")
    }

    func testCoreRowsAndAppModelsRoundTrip() throws {
        let full = MailboxListMessage(
            id: MessageID("m1"), threadID: ThreadID("t1"), from: EmailAddress("a@example.com"), fromDisplayName: "A",
            subject: "S", preview: "P", smartCategory: .personal, smartPriority: .high, smartRequiresAction: true,
            smartConfidence: 0.25, labels: ["x", "y"], isSeen: true, mailboxPath: "Archive", isDeleted: true,
            sentAt: Date(timeIntervalSince1970: 1_700_000_000.5), accountID: AccountID("acc"), isFlagged: true
        )
        let bare = MailboxListMessage(id: MessageID("m2"), threadID: nil, from: EmailAddress("b@example.com"),
                                      subject: "", preview: "", smartCategory: .unknown)
        for message in [full, bare] {
            XCTAssertEqual(CoreReadMapping.listMessage(CoreReadMapping.toCore(message)), message)
            XCTAssertEqual(try Self.jsonRoundTrip(CoreReadMapping.toCore(message)), CoreReadMapping.toCore(message))
        }

        let summary = MessageSummary(
            id: MessageID("m1"), threadID: ThreadID("t1"), from: EmailAddress("a@example.com"), fromDisplayName: "A",
            subject: "S", preview: "P", smartCategory: .personal, labels: ["l"], isSeen: true, mailboxPath: "INBOX",
            isDeleted: false, body: "Body", bodyHTML: "<p>Body</p>", sentAt: Date(timeIntervalSince1970: 1_700_000_001),
            rfcMessageID: "<1@x>", inReplyTo: "<0@x>", references: ["<0@x>"], replyTo: EmailAddress("r@example.com"),
            to: [EmailAddress("t@example.com")], cc: [EmailAddress("c@example.com")]
        ).flagged(true).withBcc([EmailAddress("bcc@example.com")])
            .withListUnsubscribe(ListUnsubscribe(httpsURL: URL(string: "https://example.com/u?a=1"),
                                                 mailto: URL(string: "mailto:u@example.com"), oneClick: true))
        let plain = MessageSummary(id: MessageID("m2"), threadID: nil, from: EmailAddress("b@example.com"),
                                   subject: "", preview: "p", smartCategory: .unknown)
        for message in [summary, plain] {
            let back = CoreReadMapping.summary(CoreReadMapping.toCore(message))
            XCTAssertEqual(back, message)
            // Members Equatable on MessageSummary may skip: compare them too.
            XCTAssertEqual(back.isFlagged, message.isFlagged)
            XCTAssertEqual(back.bcc, message.bcc)
            XCTAssertEqual(back.listUnsubscribe, message.listUnsubscribe)
            XCTAssertEqual(try Self.jsonRoundTrip(CoreReadMapping.toCore(message)), CoreReadMapping.toCore(message))
        }

        let thread = MailThread(id: ThreadID("t"), accountID: AccountID("a"), subjectNormalized: "s",
                                participantEmails: [EmailAddress("x@example.com"), EmailAddress("y@example.com")])
        XCTAssertEqual(CoreReadMapping.thread(CoreReadMapping.toCore(thread)), thread)
        for attachment in [
            SQLiteIncomingAttachmentMetadata(partPath: "2.1", filename: "a.pdf", mimeType: "application/pdf", byteCount: 12,
                                             sha256: String(repeating: "ab", count: 32), contentID: "<c@x>"),
            SQLiteIncomingAttachmentMetadata(partPath: "3", filename: "b", mimeType: nil, byteCount: 0, sha256: "00"),
        ] {
            XCTAssertEqual(CoreReadMapping.attachment(CoreReadMapping.toCore(attachment)), attachment)
        }
        for mailbox in [
            Mailbox(id: MailboxID("m"), accountID: AccountID("a"), name: "Sent", path: "Sent", specialUse: "\\Sent"),
            Mailbox(id: MailboxID("g"), accountID: AccountID("a"), name: "[Gmail]", path: "[Gmail]", specialUse: nil, isSelectable: false),
        ] {
            XCTAssertEqual(CoreReadMapping.mailbox(CoreReadMapping.toCore(mailbox)), mailbox)
        }
        for source in [
            AccountMailSource.direct(AccountID("a")),
            try AccountMailSource(accountID: AccountID("n"), kind: .nodeBacked, mode: .node,
                                  nodeID: "30000000-0000-4000-8000-000000000801", logicalMailboxID: String(repeating: "A", count: 43),
                                  providerIdentity: "imap:n@example.com", generation: 7),
        ] {
            XCTAssertEqual(try CoreReadMapping.mailSource(CoreReadMapping.toCore(source)), source)
        }
        XCTAssertThrowsError(try CoreReadMapping.mailSource(.init(accountID: "x", source: "carrier_pigeon", generation: 0)))
        let change = CoreAPIV1.CoreChange(seq: 9, change: "softDeleted", ids: ["m1"], created: 1_700_000_000.25)
        let entry = CoreReadMapping.change(change)
        XCTAssertEqual(entry, CoreChangeEntry(seq: 9, kind: "softDeleted", ids: ["m1"], created: Date(timeIntervalSince1970: 1_700_000_000.25)))
        XCTAssertEqual(CoreReadMapping.filter(.accounts([AccountID("b"), AccountID("a")])), .init(all: false, ids: ["a", "b"]))
        XCTAssertEqual(CoreReadMapping.filter(.all), .init(all: true, ids: []))
    }

    /// The JSON cost of a 50-row page through the C archive and the Swift decode, against the
    /// query alone (Spec A2: ≤ 2 ms on the Mac).
    func testA50RowPageThroughTheBridge() async throws {
        let world = try world()
        #if os(macOS)
        let count = 2_000
        #else
        let count = 300
        #endif
        try await world.sync(messages: count)
        let client = world.client
        let query = CoreAPIV1.MailboxQuery(list: .mailbox, path: "INBOX", accounts: .init(all: false, ids: [CoreStoreTestWorld.accountID.rawValue]), limit: 50)
        let request = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .mailboxPage(.init(query: query))))
        var readOnly = Configuration()
        readOnly.readonly = true
        let coreFile = try DatabaseQueue(path: world.corePath, configuration: readOnly)
        defer { try? coreFile.close() }
        var abi: [Duration] = [], decode: [Duration] = [], typed: [Duration] = [], sqlOnly: [Duration] = []
        for _ in 0 ..< 100 {
            var start = ContinuousClock.now
            let raw = try world.core.callRaw(request) // the C ABI: the core's query, Go JSON, the bytes back
            abi.append(ContinuousClock.now - start)
            start = ContinuousClock.now
            let response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
            decode.append(ContinuousClock.now - start)
            guard case .mailboxPageResult(let page)? = response.result else { return XCTFail("no page") }
            XCTAssertEqual(page.messages.count, 50)
            start = ContinuousClock.now
            XCTAssertEqual(try client.mailboxPage(query).count, 50) // all of it, mapped to MailboxListMessage
            typed.append(ContinuousClock.now - start)
            // The same list's SQL alone, through GRDB on the core's file (a production store attaches nothing, P6-f).
            start = ContinuousClock.now
            _ = try Self.strings(coreFile, """
                SELECT m.id || m.subject || m.preview || m.from_email FROM messages m WHERE m.is_deleted = 0 AND EXISTS (SELECT 1 FROM mailbox_messages mm
                WHERE mm.message_id = m.id AND mm.mailbox_path = 'INBOX') ORDER BY m.sent_at DESC, m.id DESC LIMIT 50
                """)
            sqlOnly.append(ContinuousClock.now - start)
        }
        let median = { (samples: [Duration]) in samples.sorted()[samples.count / 2] }
        print("P4-E1-BRIDGE 50-row MailboxPage: pp_core_call \(median(abi)), Swift decode \(median(decode)), CoreReadClient end to end \(median(typed)); the SQL alone through GRDB \(median(sqlOnly))")
        // Spec A2's budget (2 ms) is the JSON cost across the ABI. The Go side (encode, the ABI) is
        // pinned beside the same query by core/ffi TestReadPageJSONCost; this is the Swift side.
        #if os(macOS)
        XCTAssertLessThan(median(decode), .milliseconds(2))
        #endif
        XCTAssertLessThan(median(typed), .milliseconds(50), "a page read stays interactive even on a loaded machine")
    }

    /// A synchronous read for the async test (GRDB's async overloads want Sendable results).
    private static func strings(_ queue: DatabaseQueue, _ sql: String) throws -> [String] {
        try queue.read { try String.fetchAll($0, sql: sql) }
    }

    private static func jsonRoundTrip<T: Codable>(_ value: T) throws -> T {
        try JSONDecoder().decode(T.self, from: JSONEncoder().encode(value))
    }

}
