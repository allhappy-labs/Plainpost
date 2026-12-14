import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import PlainpostNodeSeeding
import PlainpostTestSupport

/// The Mailboxes row's and the Mac sidebar's Starred count (issue 108): the core's true count, not the rows of
/// the first page. One model and one repository read serve both apps.
@MainActor
final class StarredCountModelTests: XCTestCase {
    func testTheCountIsWhatTheLoadReadsAndItIsReadOnce() async {
        let model = StarredCountModel()
        var reads = 0
        await model.reload { reads += 1; return 220 }
        XCTAssertEqual(model.count, 220, "past one page (200), not capped at it")
        XCTAssertEqual(reads, 1, "one count read, no page walk")
    }

    func testAFailedReloadKeepsTheLastCount() async {
        let model = StarredCountModel()
        await model.reload { 7 }
        await model.reload { throw CocoaError(.fileReadUnknown) }
        XCTAssertEqual(model.count, 7)
        await model.reload { 8 }
        XCTAssertEqual(model.count, 8)
    }

    /// The seed's 220 starred messages (past the 200-row page): the repository's count is 220 from the core's
    /// count read, and the first page still holds 200.
    func testTheRepositoryCountsStarredPastAPage() async throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-starred-count")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(id: AccountID("reader"), displayName: "Reader", email: EmailAddress("reader@example.test"),
                              imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("reader-inbox"), accountID: account.id, name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        try store.cacheMailboxes([
            Mailbox(id: MailboxID("reader-sent"), accountID: account.id, name: "Sent", path: "Sent", specialUse: "\\Sent"),
            Mailbox(id: MailboxID("reader-archive"), accountID: account.id, name: "Archive", path: "Archive", specialUse: "\\Archive"),
            Mailbox(id: MailboxID("reader-trash"), accountID: account.id, name: "Trash", path: "Trash", specialUse: "\\Trash"),
        ])
        try DebugHandCheckCorpus.seed(store: store, account: account, now: Date(timeIntervalSince1970: 1_793_000_000))

        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        let all = try await repository.starredCount()
        XCTAssertEqual(all, DebugHandCheckCorpus.pageRows)
        let scoped = try await repository.starredCount(accountID: account.id)
        XCTAssertEqual(scoped, DebugHandCheckCorpus.pageRows)
        let nobody = try await repository.starredCount(accountID: AccountID("nobody"))
        XCTAssertEqual(nobody, 0)
        let firstPage = try await repository.starredRows(limit: FolderRowsModel.pageSize)
        XCTAssertEqual(firstPage.count, FolderRowsModel.pageSize)

        // The model reads it the way both apps' shells do.
        let model = StarredCountModel()
        await model.reload { try await repository.starredCount() }
        XCTAssertEqual(model.count, 220)
    }
}
