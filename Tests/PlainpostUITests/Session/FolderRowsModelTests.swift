import XCTest
import PlainpostCore
import PlainpostDB
@testable import PlainpostUI

@MainActor
final class FolderRowsModelTests: XCTestCase {
    private let sent = MailFolderRef(accountID: AccountID("a"), path: "Sent", name: "Sent")
    private let trash = MailFolderRef(accountID: AccountID("a"), path: "Trash", name: "Trash")

    private func row(_ id: String) -> MessageRowModel {
        MessageRowModel(id: id, sender: "a@x", subject: id, preview: "", category: .personal, categoryLabel: "",
                        isUnread: false, isPinned: false, dateLabel: "", actions: [])
    }

    /// A list of `total` rows paged as the core's `MailboxRows` pages it, recording each read's cursor and size.
    @MainActor private final class PagedList {
        let total: Int
        let prefix: String
        var reads: [(after: String?, limit: Int)] = []
        var stale = false
        init(_ total: Int, prefix: String) { self.total = total; self.prefix = prefix }

        func read(after cursor: String?, limit: Int) throws -> MailRowsPage {
            reads.append((cursor, limit))
            if stale, cursor != nil { throw CoreReadClient.ReadError.failed(code: "stale_cursor", message: "stale") }
            return MailRowsPage.offset(after: cursor, limit: limit) { n in
                (0..<min(n, self.total)).map { FolderRowsModelTests.row("\(self.prefix)\($0)") }
            }
        }
    }

    private static func row(_ id: String) -> MessageRowModel {
        MessageRowModel(id: id, sender: "a@x", subject: id, preview: "", category: .personal, categoryLabel: "",
                        isUnread: false, isPinned: false, dateLabel: "", actions: [])
    }

    private func onePage(_ rows: [MessageRowModel]) -> MailRowsPage { MailRowsPage(rows: rows, next: nil) }

    /// A folder read whole in one page: the tests of a folder's state rather than its paging.
    private func load(
        _ model: FolderRowsModel, _ folder: MailFolderRef,
        rows read: @escaping (AccountID, String, Int) async throws -> [MessageRowModel]
    ) async {
        await model.load(folder) { accountID, path, _, _, limit in MailRowsPage(rows: try await read(accountID, path, limit), next: nil) }
    }

    /// Muted is its own source, per account or across them, and pages with the core's cursor (B3, #32): a page
    /// more reads only the rows after the last one.
    func testMutedSourcePages() async {
        let model = FolderRowsModel()
        let home = AccountID("home")
        let list = PagedList(250, prefix: "m")
        let load: (AccountID?, String?, Int) async throws -> MailRowsPage = { try list.read(after: $1, limit: $2) }
        await model.loadMuted(accountID: home, using: load)
        XCTAssertEqual(model.source, .muted(home))
        XCTAssertNil(model.folder)
        XCTAssertTrue(model.hasMore)
        await model.loadMoreMuted { _, _, _ in XCTFail("not this source"); return .empty }
        await model.loadMoreDone(accountID: home) { _, _, _, _ in XCTFail("not Done"); return .empty }
        await model.loadMoreMuted(accountID: home, using: load)
        XCTAssertEqual(model.rows.map(\.id), (0..<250).map { "m\($0)" })
        XCTAssertFalse(model.hasMore)
        XCTAssertEqual(list.reads.map(\.limit), [200, 200])
        XCTAssertNil(list.reads[0].after)
        XCTAssertEqual(list.reads[1].after, "offset:200", "the second page reads after the first page's cursor")
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.muted(nil), hiding: [:]), [])
        XCTAssertFalse(NotDone.listsDoneRows(rowsSource: .muted(home)), "Unmute, not Not done")
    }

    /// Done or a move keeps a muted row (the conversation stays muted); Trash and Spam remove it.
    /// A failed read shows the failure instead of an empty list.
    func testMutedRowsKeepArchivedAndSurfaceFailure() async {
        let model = FolderRowsModel()
        await model.loadMuted { _, _, _ in self.onePage([self.row("m1")]) }
        let archived = ["m1": OptimisticMailboxOverlay(rowID: "m1", action: .archive)]
        XCTAssertEqual(model.visible(hiding: archived).map(\.id), ["m1"])
        XCTAssertEqual(model.visible(hiding: ["m1": OptimisticMailboxOverlay(rowID: "m1", action: .delete)]).map(\.id), [])
        model.applyCommitted("m1", .archive)
        XCTAssertEqual(model.rows.map(\.id), ["m1"])
        struct Boom: Error {}
        await model.loadMuted { _, _, _ in throw Boom() }
        XCTAssertEqual(model.failure, FolderRowsModel.failureMessage)
    }

    /// A label's list pages with the cursor too; a reload reads the window again from page 1, and a cursor the
    /// mail moved past (`stale_cursor`) reads the grown window from page 1.
    func testLabelPagesAndAStaleCursorReloadsFromPageOne() async {
        let model = FolderRowsModel()
        let list = PagedList(900, prefix: "l")
        let load: (String, AccountID?, String?, Int) async throws -> MailRowsPage = { try list.read(after: $2, limit: $3) }
        await model.loadLabel("receipts", using: load)
        await model.loadMoreLabel("receipts", using: load)
        XCTAssertEqual(model.rows.count, 400)
        XCTAssertEqual(model.source, .label("receipts", nil))

        await model.loadLabel("receipts", using: load)
        XCTAssertEqual(model.rows.count, 400, "a reload keeps the pages already shown")
        XCTAssertEqual(list.reads.last?.limit, 400)
        XCTAssertNil(list.reads.last?.after)

        list.stale = true
        list.reads = []
        await model.loadMoreLabel("receipts", using: load)
        XCTAssertEqual(model.rows.map(\.id), (0..<600).map { "l\($0)" })
        XCTAssertEqual(list.reads.map(\.limit), [200, 600])
        XCTAssertEqual(list.reads.map { $0.after == nil }, [false, true])
        XCTAssertNil(model.failure)

        await model.loadLabel("other", using: load)
        XCTAssertEqual(model.rows.count, 200, "another label starts at one page")
    }

    /// Done is its own source, per account or across them, and pages with the core's cursor (#32): a page more
    /// reads only the rows after the last one. A row leaves when its message leaves (Not done, Trash, Spam, Move);
    /// Star keeps it.
    func testDonePagesWithTheCursor() async {
        let model = FolderRowsModel()
        let home = AccountID("home")
        var asked: [AccountID?] = []
        let list = PagedList(250, prefix: "d")
        let load: (AccountID?, Bool, String?, Int) async throws -> MailRowsPage = { accountID, _, cursor, limit in
            asked.append(accountID)
            return try list.read(after: cursor, limit: limit)
        }
        await model.loadDone(accountID: home, using: load)
        XCTAssertEqual(model.source, .done(home))
        XCTAssertNil(model.folder)
        XCTAssertTrue(model.hasMore)
        // Another account's Done, Starred or a folder doesn't page this one.
        await model.loadMoreDone { _, _, _, _ in XCTFail("not this source"); return .empty }
        await model.loadMoreStarred(accountID: home) { _, _, _ in XCTFail("not Starred"); return .empty }
        await model.loadMore { _, _, _, _, _ in XCTFail("not a folder"); return .empty }
        await model.loadMoreDone(accountID: home, using: load)
        XCTAssertEqual(model.rows.map(\.id), (0..<250).map { "d\($0)" })
        XCTAssertFalse(model.hasMore)
        XCTAssertEqual(list.reads.map(\.limit), [200, 200], "the second read is one page, not the grown window")
        XCTAssertNil(list.reads[0].after)
        XCTAssertEqual(list.reads[1].after, "offset:200")
        XCTAssertEqual(asked, [home, home])
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.done(home), hiding: [:]).count, 250)
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.done(nil), hiding: [:]), [])
        XCTAssertEqual(model.listRows(for: FolderRowsModel.Source.starred(home), hiding: [:]), [])

        model.applyCommitted("d0", .flag)
        XCTAssertTrue(model.rows.contains { $0.id == "d0" }, "Star keeps a Done row")
        model.applyCommitted("d0", .move(to: "INBOX"))
        XCTAssertFalse(model.rows.contains { $0.id == "d0" }, "Not done takes it off the list")
        model.applyCommitted("d1", .delete)
        XCTAssertFalse(model.rows.contains { $0.id == "d1" })

        await model.loadDone(using: load)
        XCTAssertEqual(model.source, .done(nil))
        XCTAssertEqual(asked.last, .some(nil))

        // A cursor the mail moved past (`stale_cursor`) reads the grown window again from page 1.
        let stale = PagedList(900, prefix: "s")
        let staleLoad: (AccountID?, Bool, String?, Int) async throws -> MailRowsPage = { try stale.read(after: $2, limit: $3) }
        await model.loadDone(accountID: home, using: staleLoad)
        stale.stale = true
        stale.reads = []
        await model.loadMoreDone(accountID: home, using: staleLoad)
        XCTAssertEqual(model.rows.map(\.id), (0..<400).map { "s\($0)" })
        XCTAssertEqual(stale.reads.map(\.limit), [200, 400])
        XCTAssertEqual(stale.reads.map { $0.after == nil }, [false, true])
        XCTAssertNil(model.failure)
    }

    func testLoadsTheFolderAndMarksItLoaded() async {
        let model = FolderRowsModel()
        XCTAssertFalse(model.isLoaded)
        await load(model, sent) { _, path, _ in path == "Sent" ? [self.row("s1")] : [] }
        XCTAssertEqual(model.rows.map(\.id), ["s1"])
        XCTAssertEqual(model.folder, sent)
        XCTAssertTrue(model.isLoaded)
    }

    private struct ReadFailure: Error {}

    func testAFailedLoadIsAFailureNotAnEmptyFolder() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in throw ReadFailure() }
        XCTAssertTrue(model.isLoaded, "the placeholder rows go")
        XCTAssertEqual(model.rows, [])
        XCTAssertEqual(model.failure, FolderRowsModel.failureMessage)

        await load(model, sent) { _, _, _ in [self.row("s1")] }
        XCTAssertNil(model.failure, "Retry that works clears the failure")
        XCTAssertEqual(model.rows.map(\.id), ["s1"])
    }

    func testAFailedReloadKeepsTheRowsItHas() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("s1")] }
        await load(model, sent) { _, _, _ in throw ReadFailure() }
        XCTAssertEqual(model.rows.map(\.id), ["s1"])
        XCTAssertEqual(model.failure, FolderRowsModel.failureMessage)
    }

    func testAnotherFolderStartsWithoutTheOldFailure() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in throw ReadFailure() }
        var failureDuringLoad: String? = "unset"
        await load(model, trash) { _, _, _ in
            failureDuringLoad = model.failure
            return []
        }
        XCTAssertNil(failureDuringLoad, "Trash never shows Sent's failure")
        XCTAssertNil(model.failure)
    }

    func testSwitchingFoldersClearsTheOldRowsFirst() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("s1")] }
        var rowsDuringLoad: [String] = []
        await load(model, trash) { _, _, _ in
            rowsDuringLoad = model.rows.map(\.id)
            return [self.row("t1")]
        }
        XCTAssertEqual(rowsDuringLoad, [], "Trash never shows Sent's rows")
        XCTAssertEqual(model.rows.map(\.id), ["t1"])
    }

    func testPendingArchiveAndDeleteAreHidden() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("a"), self.row("b"), self.row("c")] }
        let overlays = [
            "a": OptimisticMailboxOverlay(rowID: "a", action: .archive),
            "b": OptimisticMailboxOverlay(rowID: "b", action: .markRead),
        ]
        XCTAssertEqual(model.visible(hiding: overlays).map(\.id), ["b", "c"])
    }

    /// The Mac list for the open folder: that folder's rows with pending actions applied, and
    /// nothing while another folder's rows are still loaded.
    func testListRowsAreTheOpenFoldersWithPendingActionsApplied() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("a"), self.row("b")] }
        let overlays = ["a": OptimisticMailboxOverlay(rowID: "a", action: .archive)]
        XCTAssertEqual(model.listRows(for: sent, hiding: overlays).map(\.id), ["b"])
        XCTAssertEqual(model.listRows(for: trash, hiding: overlays).map(\.id), [], "Trash never shows Sent's rows")
    }

    func testPendingReadStateShowsBeforeTheFolderReloads() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("a"), self.row("b")] }
        let overlays = ["a": OptimisticMailboxOverlay(rowID: "a", action: .markUnread)]
        XCTAssertEqual(model.visible(hiding: overlays).map(\.isUnread), [true, false])
    }

    func testCommittedArchiveAndDeleteLeaveTheLoadedRows() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("a"), self.row("b"), self.row("c")] }
        model.applyCommitted("a", .archive)
        model.applyCommitted("c", .delete)
        XCTAssertEqual(model.rows.map(\.id), ["b"], "a committed removal never flashes back before the reload")
    }

    func testCommittedReadChangesUpdateTheLoadedRows() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("a"), self.row("b")] }
        model.applyCommitted("a", .markUnread)
        XCTAssertEqual(model.rows.map(\.isUnread), [true, false])
        model.applyCommitted("a", .markRead)
        XCTAssertEqual(model.rows.map(\.isUnread), [false, false])
    }

    func testAReloadStartedBeforeACommitNeverRestoresTheRow() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("a"), self.row("b")] }
        var release: CheckedContinuation<Void, Never>?
        let started = expectation(description: "the reload has read the folder")
        let reload = Task {
            await load(model, sent) { _, _, _ in
                // The folder as read before the archive of "a" committed.
                await withCheckedContinuation { release = $0; started.fulfill() }
                return [self.row("a"), self.row("b")]
            }
        }
        await fulfillment(of: [started], timeout: 5)
        model.applyCommitted("a", .archive)
        release?.resume()
        await reload.value
        XCTAssertEqual(model.rows.map(\.id), ["b"], "the stale reload is dropped, not shown")
        await load(model, sent) { _, _, _ in [self.row("b")] }
        XCTAssertEqual(model.rows.map(\.id), ["b"], "the reload after the commit still lands")
    }

    /// An account folder pages with the core's cursor (#97): a page more reads only the page after the last row, a
    /// reload reads the window again from page 1, and the list ends where the last page has no cursor.
    func testAFullFolderLoadsMoreAPageAtATime() async {
        let model = FolderRowsModel()
        let list = PagedList(450, prefix: "m")
        let folder: (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage = { try list.read(after: $3, limit: $4) }
        await model.load(sent, using: folder)
        XCTAssertEqual(model.rows.count, 200)
        XCTAssertTrue(model.hasMore)

        await model.loadMore(using: folder)
        XCTAssertEqual(model.rows.count, 400)
        XCTAssertTrue(model.hasMore)

        await model.load(sent, using: folder)
        XCTAssertEqual(model.rows.count, 400, "a reload keeps the pages already shown")

        await model.loadMore(using: folder)
        XCTAssertEqual(model.rows.map(\.id), (0..<450).map { "m\($0)" })
        XCTAssertFalse(model.hasMore, "the last page has no cursor")

        await model.loadMore(using: folder)
        XCTAssertEqual(list.reads.map(\.after), [nil, "offset:200", nil, "offset:400"],
                       "a page more reads the page after the cursor; nothing once the folder is exhausted")
        XCTAssertEqual(list.reads.map(\.limit), [200, 200, 400, 200])
    }

    /// A folder's cursor the mail moved past (`stale_cursor`) reads the grown window again from page 1.
    func testAFolderWithAStaleCursorReadsPageOneAgain() async {
        let model = FolderRowsModel()
        let list = PagedList(450, prefix: "f")
        let folder: (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage = { try list.read(after: $3, limit: $4) }
        await model.load(sent, using: folder)
        list.stale = true
        await model.loadMore(using: folder)
        XCTAssertEqual(model.rows.map(\.id), (0..<400).map { "f\($0)" })
        XCTAssertEqual(list.reads.map(\.after), [nil, "offset:200", nil])
        XCTAssertEqual(list.reads.map(\.limit), [200, 200, 400])
        XCTAssertNil(model.failure)
    }

    func testAShortFolderHasNoMore() async {
        let model = FolderRowsModel()
        var calls = 0
        await model.load(sent) { _, _, _, _, _ in
            calls += 1
            return self.onePage([self.row("a"), self.row("b"), self.row("c")])
        }
        XCTAssertFalse(model.hasMore)
        await model.loadMore { _, _, _, _, _ in
            calls += 1
            return .empty
        }
        XCTAssertEqual(calls, 1)
    }

    func testAnotherFolderStartsAtOnePage() async {
        let model = FolderRowsModel()
        let list = PagedList(900, prefix: "m")
        let folder: (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage = { try list.read(after: $3, limit: $4) }
        await model.load(sent, using: folder)
        await model.loadMore(using: folder)
        var trashRead: (after: String?, limit: Int)?
        await model.load(trash) { _, _, _, cursor, limit in
            trashRead = (cursor, limit)
            return try list.read(after: cursor, limit: limit)
        }
        XCTAssertNil(trashRead?.after)
        XCTAssertEqual(trashRead?.limit, 200)
        XCTAssertEqual(model.rows.count, 200)
    }

    /// An account's Inbox read as a split tab pages with the cursor too (the Mac list under an account scope); another
    /// split is another list and starts at one page, and a page more of one split never reads another's.
    func testASplitTabPagesWithTheCursorAndAnotherSplitStartsOver() async {
        let model = FolderRowsModel()
        let inbox = MailFolderRef(accountID: AccountID("a"), path: "INBOX", name: "Inbox", role: .inbox)
        let important = PagedList(300, prefix: "i")
        let other = PagedList(300, prefix: "o")
        var asked: [InboxSplitID] = []
        let load: (AccountID, InboxSplitID, Bool, String?, Int) async throws -> MailRowsPage = { _, split, _, cursor, limit in
            asked.append(split)
            return try (split == .important ? important : other).read(after: cursor, limit: limit)
        }
        await model.loadInbox(inbox, split: .important, using: load)
        await model.loadMoreInbox(using: load)
        XCTAssertEqual(model.rows.map(\.id), (0..<300).map { "i\($0)" })
        XCTAssertEqual(model.split, .important)
        XCTAssertEqual(important.reads.map(\.after), [nil, "offset:200"])
        // The whole folder's Load More doesn't page the split.
        await model.loadMore { _, _, _, _, _ in XCTFail("not the whole folder"); return .empty }

        await model.loadInbox(inbox, split: InboxSplitID("news"), using: load)
        XCTAssertEqual(model.rows.count, 200, "another split starts at one page")
        XCTAssertEqual(other.reads.map(\.after), [nil])
        XCTAssertEqual(model.listRows(for: .folder(inbox), split: .important, hiding: [:]), [])
        XCTAssertEqual(model.listRows(for: .folder(inbox), split: InboxSplitID("news"), hiding: [:]).count, 200)
        XCTAssertEqual(asked, [.important, .important, InboxSplitID("news")])
    }

    func testCommittedSpamActionsLeaveTheLoadedRows() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("a"), self.row("b"), self.row("c")] }
        model.applyCommitted("a", .markAsJunk(junkPath: "Junk"))
        model.applyCommitted("c", .markNotJunk(inboxPath: "INBOX"))
        XCTAssertEqual(model.rows.map(\.id), ["b"])
    }

    func testCommittedFlagsAndMovesApplyToTheLoadedRows() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("a"), self.row("b")] }
        model.applyCommitted("a", .flag)
        XCTAssertEqual(model.rows.map(\.isFlagged), [true, false])
        model.applyCommitted("a", .unflag)
        XCTAssertEqual(model.rows.map(\.isFlagged), [false, false])
        model.applyCommitted("b", .move(to: "Receipts"))
        XCTAssertEqual(model.rows.map(\.id), ["a"], "a moved message leaves the folder")
        let overlays = ["a": OptimisticMailboxOverlay(rowID: "a", action: .flag)]
        XCTAssertEqual(model.visible(hiding: overlays).map(\.isFlagged), [true], "a pending flag shows")
    }

    func testACommitForAnotherRowChangesNothing() async {
        let model = FolderRowsModel()
        await load(model, sent) { _, _, _ in [self.row("a")] }
        model.applyCommitted("zzz", .archive)
        XCTAssertEqual(model.rows.map(\.id), ["a"])
    }

    /// A Sync Node folder reads the cached snapshot page, which is replaced only when the
    /// snapshot refresh a bump starts has finished. The folder must reload again then.
    func testANodeFolderReloadsOnceTheSnapshotLands() async {
        var cachedPage = [row("a"), row("b")]
        let snapshot = InboxViewModelSnapshotStore(initialModel: .preview(), provider: { _ in
            cachedPage = [self.row("b")]
            return .preview()
        })
        let bus = MailboxRefreshBus()
        let model = FolderRowsModel()
        var lastKey: MobileFolderLoadKey?
        func reloadIfTheKeyChanged() async {
            let key = MobileFolderLoadKey(kind: .folder(sent), scope: .all, refreshRevision: bus.revision,
                                          completedSnapshotRefreshes: snapshot.completedRefreshes)
            guard key != lastKey else { return }
            lastKey = key
            await load(model, sent) { _, _, _ in cachedPage }
        }

        await reloadIfTheKeyChanged()
        bus.bump()
        await reloadIfTheKeyChanged()
        XCTAssertEqual(model.rows.map(\.id), ["a", "b"], "the bump's reload still reads the old page")

        await snapshot.refresh(selectedMessageID: nil)
        await reloadIfTheKeyChanged()
        XCTAssertEqual(model.rows.map(\.id), ["b"], "the landed snapshot reloads the folder")
    }
}
