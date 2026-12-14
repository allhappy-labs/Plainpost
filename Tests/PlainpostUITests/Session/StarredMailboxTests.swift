import XCTest
import PlainpostCore
@testable import PlainpostUI

@MainActor
final class StarredMailboxTests: XCTestCase {
    private func row(_ id: String, flagged: Bool = true) -> MessageRowModel {
        MessageRowModel(id: id, sender: "a@x", subject: id, preview: "", category: .personal, categoryLabel: "",
                        isUnread: false, isPinned: false, dateLabel: "", actions: []).replacing(isFlagged: flagged)
    }

    private func page(_ rows: [MessageRowModel]) -> MailRowsPage {
        MailRowsPage(rows: rows, next: nil)
    }

    /// Done keeps the star (Superhuman's semantics), so the row stays; Unstar, Delete and
    /// Mark as Spam take it off.
    func testStarredKeepsArchivedRowsAndDropsUnstarredOnes() async {
        let model = FolderRowsModel()
        await model.loadStarred { _, _, _ in self.page([self.row("a"), self.row("b"), self.row("c"), self.row("d")]) }
        XCTAssertEqual(model.source, .starred(nil))
        XCTAssertNil(model.folder)
        let overlays = [
            "a": OptimisticMailboxOverlay(rowID: "a", action: .archive),
            "b": OptimisticMailboxOverlay(rowID: "b", action: .unflag),
            "c": OptimisticMailboxOverlay(rowID: "c", action: .delete),
        ]
        XCTAssertEqual(model.visible(hiding: overlays).map(\.id), ["a", "d"])
        model.applyCommitted("a", .archive)
        model.applyCommitted("b", .unflag)
        model.applyCommitted("d", .move(to: "Receipts"))
        XCTAssertEqual(model.rows.map(\.id), ["a", "c", "d"])
        model.applyCommitted("c", .markAsJunk(junkPath: "Junk"))
        XCTAssertEqual(model.rows.map(\.id), ["a", "d"])
    }

    /// The Mac list narrowed to Starred shows Starred's rows, and never a folder's (or the reverse)
    /// while the other selection's rows are still loaded.
    func testMacListShowsStarredRowsOnlyWhileStarredIsSelected() async {
        let model = FolderRowsModel()
        let work = MailFolderRef(accountID: AccountID("work"), path: "Receipts", name: "Receipts")
        await model.loadStarred { _, _, _ in self.page([self.row("s1"), self.row("s2")]) }
        let overlays = ["s2": OptimisticMailboxOverlay(rowID: "s2", action: .unflag)]
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.starred(nil), hiding: overlays).map(\.id), ["s1"])
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.folder(work), hiding: [:]).map(\.id), [])
        XCTAssertEqual(model.listRows(for: work, hiding: [:]).map(\.id), [], "a folder selection doesn't show Starred's rows")
        XCTAssertEqual(model.listRows(for: nil as FolderRowsModel.Source?, hiding: [:]).map(\.id), [])

        await model.load(work) { _, _, _, _, _ in self.page([self.row("f1", flagged: false)]) }
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.starred(nil), hiding: [:]).map(\.id), [],
                       "Starred shows nothing of the folder loaded before it")
        XCTAssertEqual(model.listRows(for: work, hiding: [:]).map(\.id), ["f1"])
    }

    /// Starred pages with the core's cursor (#97): a page more reads only the page after the last one.
    func testStarredLoadsMoreAPageAtATime() async {
        let model = FolderRowsModel()
        var asked: [String?] = []
        var limits: [Int] = []
        let all = (0..<250).map { self.row("m\($0)") }
        let load: (AccountID?, String?, Int) async throws -> MailRowsPage = { _, cursor, limit in
            asked.append(cursor)
            limits.append(limit)
            return MailRowsPage.offset(after: cursor, limit: limit) { Array(all.prefix($0)) }
        }
        await model.loadStarred(using: load)
        XCTAssertTrue(model.hasMore)
        await model.loadMoreStarred(using: load)
        XCTAssertEqual(model.rows.map(\.id), all.map(\.id))
        XCTAssertFalse(model.hasMore)
        // A folder's Load More doesn't ask Starred for anything.
        await model.loadMore { _, _, _, _, _ in XCTFail("not a folder"); return .empty }
        XCTAssertEqual(asked, [nil, "offset:200"])
        XCTAssertEqual(limits, [200, 200])
    }

    /// One account's Starred is its own source: it asks for that account, and its rows never
    /// show for every account's Starred or another account's.
    func testAccountStarredIsItsOwnSource() async {
        let model = FolderRowsModel()
        let home = AccountID("home")
        var asked: [AccountID?] = []
        await model.loadStarred(accountID: home) { accountID, _, _ in
            asked.append(accountID)
            return self.page([self.row("h1")])
        }
        XCTAssertEqual(model.source, .starred(home))
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.starred(home), hiding: [:]).map(\.id), ["h1"])
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.starred(nil), hiding: [:]).map(\.id), [])
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.starred(AccountID("work")), hiding: [:]).map(\.id), [])
        // Every account's Load More doesn't page one account's Starred.
        await model.loadMoreStarred { _, _, _ in XCTFail("not this source"); return .empty }
        model.applyCommitted("h1", .archive)
        XCTAssertEqual(model.rows.map(\.id), ["h1"], "an account's Starred keeps archived rows too")
        XCTAssertEqual(asked, [home])
    }

    func testStarredActsOnTheMessagesOwnCopy() {
        XCTAssertNil(MobileMailbox.starred.shownMailboxPath)
        XCTAssertTrue(MobileMailbox.starred.loadsOwnRows)
        XCTAssertNil(MobileMailbox.starred.unreadCount(in: []))
        XCTAssertEqual(MobileMailbox.starred.emptyState(unreadOnly: false, splitTitle: nil).title, "No Starred Mail")
    }
}
