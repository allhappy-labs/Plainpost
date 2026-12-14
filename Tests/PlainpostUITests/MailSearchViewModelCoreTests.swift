import Foundation
import GRDB
import PlainpostCore
import PlainpostCoreTestSupport
import PlainpostDB
@testable import PlainpostUI
import XCTest

/// The search view model over the core's search (P5-S2a), both apps' path: a store reset between pages (the core's
/// file swapped for a new one with its own cursor key) answers STALE_CURSOR, and the view model restarts from page 1
/// quietly, keeping what it showed, instead of failing. Two stores' files stand for the file before and after the
/// reset; the service's reader moves from one to the other as a writer's ResetStore swaps its file.
@MainActor
final class MailSearchViewModelCoreTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    func testAStoreResetBetweenPagesRestartsFromPageOneQuietly() async throws {
        let before = try store(prefix: "old", messages: 55)
        let afterReset = try store(prefix: "new", messages: 55)
        let reset = ResetSwitch()
        let service = CoreMailSearchService(reader: {
            try (reset.isOn ? afterReset : before).coreReads("search").reader
        })
        let model = MailSearchViewModel(accounts: [Self.searchAccount], service: service, queryParser: service, sleep: { _ in })
        model.mode = .messages
        model.query = "project"
        model.submit()
        await waitUntil { model.state == .results(hasMore: true) }
        XCTAssertEqual(model.rows.count, 50)
        XCTAssertTrue(model.rows.allSatisfy { Self.isFrom("old", $0) })

        reset.isOn = true
        let lastShown = try XCTUnwrap(model.rows.last?.id)
        model.loadNextPageIfNeeded(after: lastShown)
        await waitUntil { model.rows.contains { Self.isFrom("new", $0) } && model.state != .searching(retainingResults: true) }

        XCTAssertEqual(model.state, .results(hasMore: true), "no error: the stale cursor restarted the search")
        XCTAssertEqual(model.rows.prefix(50).filter { Self.isFrom("new", $0) }.count, 50, "page 1 of the new file first")
        XCTAssertEqual(model.rows.count, 100, "what was shown stays below it")

        // The restart's cursor pages on in the new file.
        let lastRow = try XCTUnwrap(model.rows.last?.id)
        model.loadNextPageIfNeeded(after: lastRow)
        await waitUntil { model.state == .results(hasMore: false) }
        XCTAssertEqual(model.rows.count, 105)
        XCTAssertEqual(Set(model.rows.map(\.id)).count, 105)
    }

    private static func isFrom(_ prefix: String, _ hit: MailSearchHit) -> Bool {
        guard case .message(let message) = hit else { return false }
        return message.messageID.rawValue.hasPrefix("\(prefix)-")
    }

    private func waitUntil(_ condition: @escaping @MainActor () -> Bool) async {
        let deadline = Date().addingTimeInterval(30)
        while !condition() {
            guard Date() < deadline else { return XCTFail("timed out") }
            try? await Task.sleep(for: .milliseconds(10))
        }
    }

    private static let account = AccountID("acc_view_model_core")
    private static let searchAccount = MailSearchAccount(id: account, displayName: "Me", email: "me@example.com")

    private func store(prefix: String, messages count: Int) throws -> SQLiteMailStore {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("search-view-model-core-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
        // Test core files are copies of one template (one cursor key); a reset file has a key of its own.
        try store.databasePool.write { database in
            try database.execute(sql: """
                UPDATE core.core_store_meta SET value = lower(hex(randomblob(32))) WHERE key = 'search_cursor_key'
                """)
        }
        try store.cacheAccounts([Account(
            id: Self.account, displayName: "Me", email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )])
        try store.cacheMailboxes([Mailbox(
            id: MailboxID("mb-inbox-\(prefix)"), accountID: Self.account, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"
        )])
        for index in 0..<count {
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: MessageID("\(prefix)-\(index)"), threadID: ThreadID("thr-\(prefix)-\(index)"),
                    from: EmailAddress("sender@example.com"), fromDisplayName: "Sender", subject: "Project note \(index)",
                    preview: "Project note", smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX",
                    isDeleted: false, body: "Project note \(index)",
                    sentAt: Date(timeIntervalSince1970: 1_780_000_000 + Double(index))
                ),
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: Self.account, mailboxPath: "INBOX", uidValidity: 1, uid: index + 1, notificationEligible: false
            )
        }
        return store
    }
}

private final class ResetSwitch: @unchecked Sendable {
    private let lock = NSLock()
    private var value = false
    var isOn: Bool {
        get { lock.withLock { value } }
        set { lock.withLock { value = newValue } }
    }
}
