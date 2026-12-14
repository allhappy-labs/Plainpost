import Foundation
import PlainpostCore
import PlainpostCoreTestSupport
@testable import PlainpostDB
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// The store's whole-mailbox reads never need one core reply the size of the mailbox (core-api-v1 reply_too_large,
/// 256 MiB): an iPhone's core aborted copying a 501 MB `MessagesQuery` (every body of an account) to the app. The
/// rows are read without bodies, then whole by id in batches; Smart Inbox's inputs are read in pages. Shared code: one
/// test for both apps.
final class CoreMessagePagingTests: XCTestCase {
    private var databaseURL: URL!
    private let account = Account(
        id: AccountID("acc_paging_example_test"), displayName: "Paging", email: EmailAddress("paging@example.test"),
        imapHost: "imap.example.test", smtpHost: "smtp.example.test"
    )
    private static let count = 450 // over two body batches (CoreReadClient.bodyRowIDsPerRequest) and two input pages

    override func setUp() {
        databaseURL = SQLiteTestFiles.databaseURL("core-message-paging")
    }

    override func tearDown() {
        FileManager.default.removeSQLiteDatabase(at: databaseURL)
    }

    private func seededStore() throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_paging_inbox"), accountID: account.id, name: "Inbox", path: "INBOX",
                           specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        )
        for index in 0 ..< Self.count {
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: MessageID(String(format: "msg_paging_%04d", index)), threadID: nil,
                    from: EmailAddress("sender\(index % 7)@example.test"), subject: "Message \(index)",
                    preview: "Preview \(index)", body: "Body \(index) " + String(repeating: "x", count: 300),
                    smartCategory: .personal, sentAt: Date(timeIntervalSince1970: 1_700_000_000 + Double(index))
                ),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: index + 1, notificationEligible: false
            )
        }
        return store
    }

    func testWholeMailboxReadsAreBodilessRowsThenBatchesById() throws {
        let store = try seededStore()
        let recorder = try CoreRequestRecorder.install(on: store)
        defer { recorder.uninstall() }

        let reads: [(String, () -> [MessageSummary])] = [
            ("messages", { store.messages }),
            ("messages(accountID:)", { store.messages(accountID: self.account.id) }),
            ("messages(inMailboxPath:)", { store.messages(inMailboxPath: "INBOX", accountID: self.account.id) }),
        ]
        for (name, read) in reads {
            recorder.reset()
            let messages = read()
            XCTAssertEqual(messages.count, Self.count, name)
            XCTAssertEqual(messages.map(\.id.rawValue), messages.map(\.id.rawValue).sorted(), "\(name): by id, as before")
            XCTAssertTrue(messages.allSatisfy { $0.body.hasPrefix("Body ") }, "\(name): every body read")
            XCTAssertEqual(recorder.bodyQueries, [], "\(name) read every body in one reply")
            let batches = recorder.batchSizes
            XCTAssertEqual(batches.reduce(0, +), Self.count, name)
            XCTAssertTrue(batches.allSatisfy { $0 <= CoreReadClient.bodyRowIDsPerRequest }, "\(name): \(batches)")
        }
    }

    /// A batch the core still refuses as over its bound is read again in halves: the read is answered whole.
    func testABatchOverTheReplyBoundIsReadInHalves() throws {
        let store = try seededStore()
        let recorder = try CoreRequestRecorder.install(on: store, refuseBatchesOver: 60)
        defer { recorder.uninstall() }

        let messages = store.messages
        XCTAssertEqual(messages.count, Self.count)
        XCTAssertEqual(Set(messages.map(\.id)).count, Self.count)
        XCTAssertTrue(recorder.lines.contains("refused"), "the scripted bound refused nothing")
    }

    func testSmartInboxInputsAreReadInPages() throws {
        let store = try seededStore()
        let recorder = try CoreRequestRecorder.install(on: store)
        defer { recorder.uninstall() }

        let inputs = try store.smartInboxClassificationInputs(scope: .allAccounts)
        XCTAssertEqual(inputs.count, Self.count)
        XCTAssertEqual(Set(inputs.map(\.message.id)).count, Self.count, "each input once")
        let pages = recorder.lines.filter { $0.hasPrefix("SmartInboxInputs") }
        XCTAssertEqual(pages.count, 3, "450 inputs in pages of 200: \(pages)")
        XCTAssertTrue(pages.allSatisfy { $0.contains("limit 200") }, "an unpaged read: \(pages)")
    }
}
