import XCTest
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI

/// Scroll past the window (phase 3): a list whose last page says the server has older mail asks the core for it when
/// its last row shows (`LoadOlderMail`, force false), or on a tap (force true), and reads its window again. One shared
/// model (`OlderMailPaging`, used by `FolderRowsModel` and the Inbox's `InboxViewModelSnapshotStore`) and one footer
/// for both apps.
@MainActor
final class OlderMailTests: XCTestCase {
    private let folder = MailFolderRef(accountID: AccountID("a"), path: "Archive", name: "Archive")
    private let now = Date(timeIntervalSince1970: 2_000_000_000)

    private static func query(limit: Int = 200) -> CoreAPIV1.MailboxQuery {
        CoreAPIV1.MailboxQuery(list: .folder, path: "Archive", accountID: "a", accounts: .init(all: false, ids: ["a"]), limit: limit)
    }

    private static func row(_ id: String) -> MessageRowModel {
        MessageRowModel(id: id, sender: "a@x", subject: id, preview: "", category: .personal, categoryLabel: "",
                        isUnread: false, isPinned: false, dateLabel: "", actions: [])
    }

    /// An account folder of `rows` on the device, its older mail on the server: each load brings `perLoad` rows (the
    /// core commits them, so the list reads them on its next read) until the server has none, then the list is whole.
    @MainActor private final class WindowedFolder {
        var rows: Int
        var server: Int
        var perLoad = 50
        var older: CoreAPIV1.OlderMail? = .init(state: .available)
        /// The list's query, which the core answers `older` with (an account folder's; Starred's, Muted's).
        var list = OlderMailTests.query()
        var loads: [(query: CoreAPIV1.MailboxQuery, force: Bool)] = []
        var reads: [String?] = []
        /// Whether each read was for Unread only.
        var unreadReads: [Bool] = []
        var throwsOnLoad = false
        /// False for mail a load brings the device but not this list (a split tab's rare mail): the core still
        /// answers it as loaded.
        var addsToList = true
        /// The core's `shown` for each load: nil while its pages are the list's own (a folder, a view); false or true
        /// when they weren't the filter's (Unread only paging a whole folder) and brought no row it shows, or one.
        var shown: Bool?

        init(rows: Int, server: Int) {
            self.rows = rows
            self.server = server
        }

        /// One page; `unreadOnly` as the core reads it: the same rows, the query says the filter.
        func read(after cursor: String?, limit: Int, unreadOnly: Bool = false) -> MailRowsPage {
            reads.append(cursor)
            unreadReads.append(unreadOnly)
            var page = MailRowsPage.offset(after: cursor, limit: limit) { n in
                (0..<min(n, self.rows)).map { OlderMailTests.row("r\($0)") }
            }
            var query = list
            query.limit = limit
            query.unreadOnly = unreadOnly ? true : nil
            if page.next == nil { page.older = ListOlderMail(older, query: query) }
            return page
        }

        func load(_ query: CoreAPIV1.MailboxQuery, force: Bool) throws -> CoreAPIV1.LoadOlderMailResult? {
            loads.append((query, force))
            struct Unreachable: Error {}
            if throwsOnLoad { throw Unreachable() }
            let brought = min(perLoad, server)
            if addsToList { rows += brought }
            server -= brought
            if server == 0, older?.state == .available { older = nil }
            return .init(loaded: brought, older: older, shown: shown)
        }
    }

    /// Holds reads while armed, in the order they arrive, until the test releases them: lets a refresh land while a
    /// load's own read is still in flight.
    @MainActor private final class ReadGate {
        var isArmed = false
        private var waiting: [CheckedContinuation<Void, Never>] = []

        func pass() async {
            guard isArmed else { return }
            await withCheckedContinuation { waiting.append($0) }
        }

        func releaseFirst() {
            waiting.removeFirst().resume()
        }

        func until(waiting count: Int) async {
            var turns = 0
            while waiting.count < count, turns < 10_000 {
                turns += 1
                await Task.yield()
            }
            precondition(waiting.count >= count, "reads never reached the gate")
        }
    }

    private func loaded(_ list: WindowedFolder) async -> FolderRowsModel {
        let model = FolderRowsModel()
        await model.load(folder) { _, _, _, cursor, limit in list.read(after: cursor, limit: limit) }
        return model
    }

    private func loadOlder(
        _ model: FolderRowsModel, _ list: WindowedFolder, force: Bool = false, isOffline: Bool = false, at time: Date? = nil
    ) async {
        await model.loadOlderMail(force: force, isOffline: isOffline, now: time ?? now) { try list.load($0, force: $1) }
    }

    // MARK: The footer and when a list asks (`OlderMailPaging`)

    func testFooterStates() {
        let available = ListOlderMail(state: .available, query: Self.query())
        let failed = ListOlderMail(state: .failed, retryAfter: now, query: Self.query())
        let paging = OlderMailPaging()
        XCTAssertNil(paging.footer(nil, hasMoreRows: false, isOffline: false), "a whole list shows nothing")
        XCTAssertNil(paging.footer(available, hasMoreRows: true, isOffline: false), "a next page comes first")
        XCTAssertEqual(paging.footer(available, hasMoreRows: false, isOffline: false), .loading)
        XCTAssertEqual(paging.footer(failed, hasMoreRows: false, isOffline: false), .failed)
        XCTAssertEqual(paging.footer(available, hasMoreRows: false, isOffline: true), .offline)
        XCTAssertEqual(paging.footer(failed, hasMoreRows: false, isOffline: true), .offline)
        XCTAssertNil(paging.footer(nil, hasMoreRows: false, isOffline: true), "offline, a whole list still shows nothing")

        var running = OlderMailPaging()
        running.started()
        XCTAssertEqual(running.footer(failed, hasMoreRows: false, isOffline: true), .loading, "a call in flight shows loading")

        var quiet = OlderMailPaging()
        quiet.started()
        quiet.finished(available.list, loaded: 0, listGrew: false, after: available)
        XCTAssertEqual(quiet.footer(available, hasMoreRows: false, isOffline: false), .loadMore)
        XCTAssertEqual(
            quiet.footer(ListOlderMail(state: .available, query: Self.query(limit: 37)), hasMoreRows: false, isOffline: false),
            .loadMore, "the same list read at another page size"
        )
        var other = Self.query()
        other.path = "INBOX"
        XCTAssertEqual(
            quiet.footer(ListOlderMail(state: .available, query: other), hasMoreRows: false, isOffline: false), .loading,
            "another list isn't held"
        )

        var threw = OlderMailPaging()
        threw.finished(available.list, loaded: nil, listGrew: false, after: available)
        XCTAssertEqual(threw.footer(available, hasMoreRows: false, isOffline: false), .failed)

        var brought = OlderMailPaging()
        brought.finished(available.list, loaded: 20, listGrew: true, after: available)
        XCTAssertEqual(brought.footer(available, hasMoreRows: false, isOffline: false), .loading)
        var superseded = OlderMailPaging()
        superseded.finished(available.list, loaded: 20, listGrew: nil, after: available)
        XCTAssertEqual(
            superseded.footer(available, hasMoreRows: false, isOffline: false), .loading,
            "a newer read shows what the call brought: the core's answer decides"
        )
        var notThisList = OlderMailPaging()
        notThisList.finished(available.list, loaded: 20, listGrew: false, after: available)
        XCTAssertEqual(
            notThisList.footer(available, hasMoreRows: false, isOffline: false), .loadMore,
            "mail the list doesn't show (a split tab's rare mail) waits for a tap"
        )
        var heldMailPage = OlderMailPaging()
        heldMailPage.finished(available.list, loaded: 0, listGrew: true, after: available)
        XCTAssertEqual(
            heldMailPage.footer(available, hasMoreRows: false, isOffline: false), .loading,
            "a page of mail the device held moves the edge past rows that waited: the list grew, keep loading"
        )
        var shownNothing = OlderMailPaging()
        shownNothing.finished(available.list, loaded: 50, shown: false, listGrew: true, after: available)
        XCTAssertEqual(
            shownNothing.footer(available, hasMoreRows: false, isOffline: false), .loadMore,
            "pages that weren't the filter's and showed no row wait for a tap, though the list grew"
        )
        var shownARow = OlderMailPaging()
        shownARow.finished(available.list, loaded: 50, shown: true, listGrew: nil, after: available)
        XCTAssertEqual(shownARow.footer(available, hasMoreRows: false, isOffline: false), .loading)
        var supersededQuiet = OlderMailPaging()
        supersededQuiet.finished(available.list, loaded: 0, listGrew: nil, after: available)
        XCTAssertEqual(
            supersededQuiet.footer(available, hasMoreRows: false, isOffline: false), .loadMore,
            "a superseded read of a call that brought nothing waits for a tap"
        )

        XCTAssertEqual(OlderMailFooter.loadingText, "Loading older mail…")
        XCTAssertEqual(OlderMailFooter.failedText, "Couldn't load older mail.")
        XCTAssertEqual(OlderMailFooter.tryAgainTitle, "Try Again")
        XCTAssertEqual(OlderMailFooter.offlineText, "Older mail loads when you're online")
    }

    func testAScrollAsksWhileAvailableAndAfterRetryAfterATapAlways() {
        let paging = OlderMailPaging()
        let available = ListOlderMail(state: .available, query: Self.query())
        let failed = ListOlderMail(state: .failed, retryAfter: now, query: Self.query())
        XCTAssertTrue(paging.shouldLoad(available, hasMoreRows: false, force: false, isOffline: false, now: now))
        XCTAssertFalse(paging.shouldLoad(available, hasMoreRows: true, force: false, isOffline: false, now: now))
        XCTAssertFalse(paging.shouldLoad(nil, hasMoreRows: false, force: true, isOffline: false, now: now), "a whole list")
        XCTAssertFalse(paging.shouldLoad(available, hasMoreRows: false, force: false, isOffline: true, now: now))
        XCTAssertTrue(paging.shouldLoad(available, hasMoreRows: false, force: true, isOffline: true, now: now))
        XCTAssertFalse(paging.shouldLoad(failed, hasMoreRows: false, force: false, isOffline: false, now: now - 1))
        XCTAssertTrue(paging.shouldLoad(failed, hasMoreRows: false, force: false, isOffline: false, now: now))
        XCTAssertTrue(paging.shouldLoad(failed, hasMoreRows: false, force: true, isOffline: false, now: now - 29))
        var running = paging
        running.started()
        XCTAssertFalse(running.shouldLoad(available, hasMoreRows: false, force: true, isOffline: false, now: now), "one call at a time")
    }

    // MARK: FolderRowsModel

    /// The last row shows: the folder asks without force, reads its window again from page 1 grown by a page, and
    /// lists what the call brought under the rows it had; once the server has none the list is whole.
    func testAScrollLoadsOlderMailAndTheListReadsItsWindowAgain() async throws {
        let list = WindowedFolder(rows: 30, server: 60)
        let model = await loaded(list)
        XCTAssertEqual(model.rows.count, 30)
        XCTAssertFalse(model.hasMore)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading)

        list.reads = []
        await loadOlder(model, list)
        XCTAssertEqual(list.loads.count, 1)
        XCTAssertEqual(list.loads.first?.force, false)
        XCTAssertEqual(list.loads.first?.query.path, "Archive", "the list's own query")
        XCTAssertEqual(list.reads.first ?? "x", nil, "the window is read again from page 1")
        XCTAssertEqual(model.rows.map(\.id), (0..<80).map { "r\($0)" })
        XCTAssertFalse(model.olderPaging.isLoading)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading, "more on the server: the next scroll asks")

        await loadOlder(model, list)
        XCTAssertEqual(model.rows.count, 90)
        XCTAssertNil(model.older)
        XCTAssertNil(model.olderMailFooter(isOffline: false), "whole: nothing under the last row")
        await loadOlder(model, list, force: true)
        XCTAssertEqual(list.loads.count, 2, "a whole list never asks")
    }

    /// A list that's whole shows no footer and never asks.
    func testAWholeListShowsNothing() async {
        let list = WindowedFolder(rows: 12, server: 0)
        list.older = nil
        let model = await loaded(list)
        XCTAssertNil(model.olderMailFooter(isOffline: false))
        XCTAssertNil(model.olderMailFooter(isOffline: true))
        await loadOlder(model, list)
        await loadOlder(model, list, force: true)
        XCTAssertTrue(list.loads.isEmpty)
    }

    /// A list with a next page pages first: older mail waits for its last page.
    func testANextPageComesBeforeOlderMail() async {
        let list = WindowedFolder(rows: 450, server: 50)
        let model = await loaded(list)
        XCTAssertTrue(model.hasMore)
        XCTAssertNil(model.older)
        XCTAssertNil(model.olderMailFooter(isOffline: false))
        await loadOlder(model, list)
        XCTAssertTrue(list.loads.isEmpty)
    }

    /// A failed load: a scroll asks again only once `retryAfter` has passed; Try Again asks at once, with force.
    func testFailedWaitsForRetryAfterAndTryAgainForces() async {
        let list = WindowedFolder(rows: 10, server: 50)
        list.older = .init(state: .failed, retryAfter: now.timeIntervalSince1970 + 30)
        let model = await loaded(list)
        XCTAssertEqual(model.older?.retryAfter, now + 30)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .failed)

        await loadOlder(model, list, at: now + 29)
        XCTAssertTrue(list.loads.isEmpty, "inside the core's backoff a scroll doesn't ask")

        list.older = .init(state: .available)
        await loadOlder(model, list, force: true, at: now + 1)
        XCTAssertEqual(list.loads.map(\.force), [true])
        XCTAssertEqual(model.rows.count, 60)
        XCTAssertNil(model.olderMailFooter(isOffline: false))

        let later = WindowedFolder(rows: 10, server: 50)
        later.older = .init(state: .failed, retryAfter: now.timeIntervalSince1970 + 30)
        let retried = await loaded(later)
        await loadOlder(retried, later, at: now + 30)
        XCTAssertEqual(later.loads.map(\.force), [false], "past retryAfter a scroll asks again")
    }

    /// Offline: the footer says older mail loads when online, and a scroll doesn't ask.
    func testOfflineShowsItsLineAndDoesNotAsk() async {
        let list = WindowedFolder(rows: 10, server: 50)
        let model = await loaded(list)
        XCTAssertEqual(model.olderMailFooter(isOffline: true), .offline)
        await loadOlder(model, list, isOffline: true)
        XCTAssertTrue(list.loads.isEmpty)
    }

    /// A load that brings the list no row (a split tab's rare mail) holds the list for a tap: Load Older Mail, so a
    /// scroll never pages the whole folder unasked.
    func testALoadThatBringsNoRowWaitsForATap() async {
        let list = WindowedFolder(rows: 10, server: 500)
        list.perLoad = 0
        let model = await loaded(list)
        await loadOlder(model, list)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loadMore)
        await loadOlder(model, list)
        XCTAssertEqual(list.loads.count, 1, "held: a scroll doesn't ask again")
        list.perLoad = 50
        await loadOlder(model, list, force: true)
        XCTAssertEqual(list.loads.map(\.force), [false, true])
        XCTAssertEqual(model.rows.count, 60)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading, "it grew: scrolling asks again")

        let split = WindowedFolder(rows: 10, server: 500)
        split.addsToList = false
        let tab = await loaded(split)
        await loadOlder(tab, split)
        XCTAssertEqual(
            tab.olderMailFooter(isOffline: false), .loadMore, "the call brought mail, none of it this list's: held"
        )
    }

    /// A mailbox-change refresh lands while the load's own read runs: that read is dropped (a newer one is in flight),
    /// and when the call ends the list still shows the rows it had. The core's answer says the call brought mail, so
    /// the list isn't held for a tap: the refresh shows the rows and the next scroll asks again on its own.
    func testARefreshRacingTheLoadKeepsTheFooterLoading() async {
        let list = WindowedFolder(rows: 30, server: 120)
        let gate = ReadGate()
        let read: (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage = { _, _, _, cursor, limit in
            if cursor == nil { await gate.pass() }
            return list.read(after: cursor, limit: limit)
        }
        let model = FolderRowsModel()
        await model.load(folder, using: read)
        XCTAssertEqual(model.rows.count, 30)

        gate.isArmed = true
        let load = Task { await loadOlder(model, list) }
        await gate.until(waiting: 1)
        let refresh = Task { await model.load(folder, using: read) }
        await gate.until(waiting: 2)
        gate.releaseFirst()
        await load.value
        XCTAssertEqual(list.loads.count, 1)
        XCTAssertEqual(model.rows.count, 30, "the load's read was dropped; the refresh hasn't landed yet")
        gate.isArmed = false
        gate.releaseFirst()
        await refresh.value
        XCTAssertEqual(model.rows.count, 80, "the refresh shows what the call brought")
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading, "not held for a tap: the call brought mail")
        await loadOlder(model, list)
        XCTAssertEqual(list.loads.map(\.force), [false, false], "the next scroll asks on its own")
        XCTAssertEqual(model.rows.count, 130)
    }

    /// A call that gets no answer from the core shows the failed row; Try Again asks again.
    func testACallThatThrowsShowsFailed() async {
        let list = WindowedFolder(rows: 10, server: 50)
        list.throwsOnLoad = true
        let model = await loaded(list)
        await loadOlder(model, list)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .failed)
        await loadOlder(model, list)
        XCTAssertEqual(list.loads.count, 1)
        list.throwsOnLoad = false
        await loadOlder(model, list, force: true)
        XCTAssertEqual(model.rows.count, 60)

        let noWriter = WindowedFolder(rows: 10, server: 50)
        let other = await loaded(noWriter)
        await other.loadOlderMail(force: false, isOffline: false, now: now) { _, _ in nil }
        XCTAssertEqual(other.olderMailFooter(isOffline: false), .failed, "no writer to load from")
    }

    // MARK: Device views and Unread only

    /// Starred and Muted page their views as a folder pages (the core answers `older` on a `flagged` or `muted` list):
    /// the footer shows from the core's answer, a scroll loads with the view's own query, and the list reads its
    /// window again, grown by what the call brought.
    func testStarredAndMutedLoadTheirOlderMailAsAFolderDoes() async {
        let starred = WindowedFolder(rows: 30, server: 60)
        starred.list = CoreAPIV1.MailboxQuery(list: .flagged, accounts: .init(all: true, ids: []), limit: 200)
        let model = FolderRowsModel()
        await model.loadStarred { _, cursor, limit in starred.read(after: cursor, limit: limit) }
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading)
        starred.reads = []
        await loadOlder(model, starred)
        XCTAssertEqual(starred.loads.map(\.query.list), [.flagged], "Starred's own query")
        XCTAssertEqual(starred.reads.first ?? "x", nil, "the window is read again from page 1")
        XCTAssertEqual(model.rows.count, 80)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading, "more on the server: the next scroll asks")
        await loadOlder(model, starred)
        XCTAssertEqual(model.rows.count, 90)
        XCTAssertNil(model.olderMailFooter(isOffline: false), "whole")

        let muted = WindowedFolder(rows: 5, server: 10)
        muted.list = CoreAPIV1.MailboxQuery(list: .muted, accounts: .init(all: false, ids: ["a"]), limit: 200)
        await model.loadMuted(accountID: AccountID("a")) { _, cursor, limit in muted.read(after: cursor, limit: limit) }
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading, "another list: Starred's state is gone")
        await loadOlder(model, muted, force: true)
        XCTAssertEqual(muted.loads.map(\.query.list), [.muted])
        XCTAssertEqual(model.rows.count, 15)
    }

    /// Unread only reaches the core: the list's reads and its `LoadOlderMail` say the filter (`unreadOnly`), so the
    /// core pages the folder's unread mail. Turning the filter on or off reads the list again: the rows and window
    /// stay while it reads, the older mail answered for the other query goes, and the other list's held state
    /// doesn't hold this one. A page more is read as the list was.
    func testUnreadOnlyIsInTheListsQueryAndTurningItOnReadsTheListAgain() async {
        let list = WindowedFolder(rows: 30, server: 500)
        let gate = ReadGate()
        let read: (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage = { _, _, unreadOnly, cursor, limit in
            await gate.pass()
            return list.read(after: cursor, limit: limit, unreadOnly: unreadOnly)
        }
        let model = FolderRowsModel()
        await model.load(folder, using: read)
        XCTAssertNil(model.older?.query.unreadOnly, "off: the query is as it always was")
        list.perLoad = 0
        await loadOlder(model, list)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loadMore, "the whole folder brought nothing: held")

        gate.isArmed = true
        let toggle = Task { await model.load(folder, unreadOnly: true, using: read) }
        await gate.until(waiting: 1)
        XCTAssertEqual(model.rows.count, 30, "the rows stay while the list reads again")
        XCTAssertNil(model.olderMailFooter(isOffline: false), "no footer for the other query's older mail")
        await loadOlder(model, list, force: true)
        XCTAssertEqual(list.loads.count, 1, "nothing to load until the read answers")
        gate.isArmed = false
        gate.releaseFirst()
        await toggle.value
        XCTAssertEqual(list.unreadReads.last, true)
        XCTAssertEqual(model.rows.count, 30)
        XCTAssertEqual(model.older?.query.unreadOnly, true)
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading, "another list: the held whole folder doesn't hold it")
        list.perLoad = 50
        await loadOlder(model, list)
        XCTAssertEqual(list.loads.last?.query.unreadOnly, true, "LoadOlderMail loads the folder's unread mail")
        XCTAssertEqual(list.unreadReads.last, true, "the list reads itself again for Unread only")
        XCTAssertEqual(model.rows.count, 80)

        await model.load(folder, using: read)
        XCTAssertEqual(list.unreadReads.last, false, "off again: read without the filter")
        XCTAssertEqual(model.rows.count, 80, "the window stays")
        XCTAssertNil(model.older?.query.unreadOnly)

        let long = WindowedFolder(rows: 450, server: 0)
        let paged = FolderRowsModel()
        await paged.load(folder, unreadOnly: true) { _, _, unreadOnly, cursor, limit in
            long.read(after: cursor, limit: limit, unreadOnly: unreadOnly)
        }
        await paged.loadMore { _, _, unreadOnly, cursor, limit in long.read(after: cursor, limit: limit, unreadOnly: unreadOnly) }
        XCTAssertEqual(long.unreadReads, [true, true], "a page more is read as the list was")
    }

    /// Under Unread only the host filters the rows where they show, so a page that grows the list may add no row the
    /// filter shows (mail read since, or read mail the edge moved past). The footer's trigger follows the list's own
    /// rows and the calls that ended, so a footer still on screen asks again; a call that grew the list keeps it
    /// loading (`listGrew` counts the rows before the filter).
    func testUnderUnreadOnlyTheFooterAsksAgainWhenTheListGrowsUnseen() async {
        let list = WindowedFolder(rows: 10, server: 200)
        let model = FolderRowsModel()
        await model.load(folder, unreadOnly: true) { _, _, unreadOnly, cursor, limit in
            list.read(after: cursor, limit: limit, unreadOnly: unreadOnly)
        }
        let mailbox = MailboxController(
            destination: .allInboxes, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        mailbox.setUnreadOnly(true)
        XCTAssertEqual(mailbox.visibleRows(model.visible(hiding: [:])), [], "every row is read: none shows")
        let before = model.olderMailTrigger
        await loadOlder(model, list)
        XCTAssertEqual(model.rows.count, 60)
        XCTAssertEqual(mailbox.visibleRows(model.visible(hiding: [:])), [], "still none shows")
        XCTAssertNotEqual(model.olderMailTrigger, before, "the footer asks again")
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading, "the list grew: not held for a tap")
        await loadOlder(model, list)
        XCTAssertEqual(list.loads.count, 2)

        list.perLoad = 0
        let quiet = model.olderMailTrigger
        await loadOlder(model, list)
        XCTAssertNotEqual(model.olderMailTrigger, quiet, "a call that ended changes it too")
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loadMore, "a call that brought nothing waits for a tap")
        await loadOlder(model, list)
        XCTAssertEqual(list.loads.count, 3, "so asking again doesn't call the core")
    }

    /// Unread only whose core pages the folder whole (a Node without view pages): a page can grow the list and add no
    /// unread row, page after page. The core says so (`shown` false), and the footer then holds for a tap instead of
    /// asking again, so a scroll never downloads the folder; a tap asks, and a call that shows a row keeps it loading.
    func testUnderUnreadOnlyPagesThatShowNoRowWaitForATap() async {
        let list = WindowedFolder(rows: 10, server: 200)
        list.shown = false
        let model = FolderRowsModel()
        await model.load(folder, unreadOnly: true) { _, _, unreadOnly, cursor, limit in
            list.read(after: cursor, limit: limit, unreadOnly: unreadOnly)
        }
        await loadOlder(model, list)
        XCTAssertEqual(model.rows.count, 60, "the list grew by a page of read mail")
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loadMore, "no unread row: held for a tap")
        await loadOlder(model, list)
        XCTAssertEqual(list.loads.count, 1, "a scroll (the footer asking again) doesn't call the core")

        list.shown = true
        await loadOlder(model, list, force: true)
        XCTAssertEqual(list.loads.map(\.force), [false, true])
        XCTAssertEqual(model.olderMailFooter(isOffline: false), .loading, "a call that showed a row keeps loading")
        await loadOlder(model, list)
        XCTAssertEqual(list.loads.count, 3)
    }

    /// The Inbox's twin: the runtime hands the store the core's answer, `shown` included.
    func testTheInboxUnderUnreadOnlyHoldsWhenTheCoreShowedNoRow() async {
        let available = ListOlderMail(state: .available, query: Self.query())
        var mailboxRows = 5
        let store = InboxViewModelSnapshotStore(
            initialModel: inboxModel(rows: 5, older: available),
            provider: { _ in self.inboxModel(rows: mailboxRows, older: available) }
        )
        await store.refresh(selectedMessageID: nil)
        var calls = 0
        store.olderMailProvider = { _, _, _ in
            calls += 1
            mailboxRows += 50
            return (self.inboxModel(rows: mailboxRows, older: available), .init(loaded: 50, shown: false))
        }
        await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, now: now)
        XCTAssertEqual(store.model.classicRows.count, 55)
        XCTAssertEqual(store.olderMailFooter(destination: .allInboxes, isOffline: false), .loadMore)
        await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, now: now)
        XCTAssertEqual(calls, 1, "held: a scroll doesn't ask")
    }

    /// The Inbox's Unread only turned on or off (`MailSession` names the list with it and reads it again): the rows
    /// stay, shown as that list's, without the older mail answered for the other query until its read lands; a list
    /// that has shown under the filter shows its own rows at once.
    func testTheInboxRefilteredKeepsItsRowsAndDropsTheOtherQuerysOlderMail() async {
        let whole = ListOlderMail(state: .available, query: Self.query())
        var unreadQuery = Self.query()
        unreadQuery.unreadOnly = true
        let unread = ListOlderMail(state: .available, query: unreadQuery)
        var older = whole
        let store = InboxViewModelSnapshotStore(
            initialModel: inboxModel(rows: 5, older: whole),
            provider: { _ in self.inboxModel(rows: 5, older: older) }
        )
        let split = MailSession.listKey(split: .important, accounts: .all)
        let splitUnread = MailSession.listKey(split: .important, accounts: .all, unreadOnly: true)
        XCTAssertNotEqual(split, splitUnread, "Unread only names another list")
        store.listKey = split
        await store.refresh(selectedMessageID: nil)
        XCTAssertEqual(store.shownListKey, split)

        store.listKey = splitUnread
        store.showRefilteredList()
        XCTAssertEqual(store.shownListKey, splitUnread, "the rows shown are the list's: no placeholders while it reads")
        XCTAssertEqual(store.model.classicRows.count, 5)
        XCTAssertNil(store.olderMailFooter(destination: .allInboxes, isOffline: false))
        older = unread
        await store.refresh(selectedMessageID: nil)
        XCTAssertEqual(store.model.olderMail, unread)
        XCTAssertEqual(store.olderMailFooter(destination: .allInboxes, isOffline: false), .loading)

        store.listKey = split
        store.showRefilteredList()
        XCTAssertEqual(store.model.olderMail, whole, "the list shown before shows its own older mail at once")
    }

    /// Switching to an uncached split tab (or from a split to the whole Inbox) moves `listKey` before the refresh
    /// lands: both apps suppress the previous split's footer and refuse to load it until the new list is shown.
    /// Sent has its own older mail and stays unaffected.
    func testTheInboxSuppressesStaleFooterDuringAnUncachedSplitSwitch() async {
        let importantOlder = ListOlderMail(state: .available, query: Self.query())
        let sentOlder = ListOlderMail(state: .available, query: Self.query())
        var newslettersQuery = Self.query()
        newslettersQuery.path = "Newsletters"
        let newslettersOlder = ListOlderMail(state: .available, query: newslettersQuery)
        var currentOlder: ListOlderMail? = importantOlder
        let store = InboxViewModelSnapshotStore(
            initialModel: inboxModel(rows: 5, older: importantOlder, sentOlder: sentOlder),
            provider: { _ in self.inboxModel(rows: 5, older: currentOlder, sentOlder: sentOlder) }
        )
        let newslettersSplit = InboxSplitID("newsletters")
        let important = MailSession.listKey(split: .important, accounts: .all)
        let newsletters = MailSession.listKey(split: newslettersSplit, accounts: .all)
        store.listKey = important
        XCTAssertNil(
            store.olderMailFooter(destination: .smartInbox, isOffline: false),
            "before the first refresh lands, no split footer shows"
        )
        await store.refresh(selectedMessageID: nil)
        XCTAssertEqual(store.olderMailFooter(destination: .smartInbox, isOffline: false), .loading)

        // Switch to an uncached split: `showKeptList()` returns false, so `shownListKey` stays on Important.
        var calls = 0
        store.olderMailProvider = { _, _, _ in
            calls += 1
            return (self.inboxModel(rows: 10, older: nil), .init(loaded: 5))
        }
        store.listKey = newsletters
        XCTAssertFalse(store.showKeptList())
        XCTAssertNil(
            store.olderMailFooter(destination: .smartInbox, isOffline: false),
            "stale Important footer must not show while uncached Newsletters loads"
        )
        await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, destination: .smartInbox, now: now)
        XCTAssertEqual(calls, 0, "stale split must not trigger LoadOlderMail")
        XCTAssertEqual(
            store.olderMailFooter(destination: .sent, isOffline: false), .loading,
            "Sent is independent of the Inbox split tab"
        )

        // Once Newsletters lands, its own footer shows.
        currentOlder = newslettersOlder
        await store.refresh(selectedMessageID: nil)
        XCTAssertEqual(store.olderMailFooter(destination: .smartInbox, isOffline: false), .loading)

        // Switching back to cached Important updates `shownListKey` immediately so its footer shows at once.
        store.listKey = important
        XCTAssertTrue(store.showKeptList())
        XCTAssertEqual(store.olderMailFooter(destination: .smartInbox, isOffline: false), .loading)

        // Switching from a split tab to the whole Inbox (`listKey == nil`) suppresses the split's footer until refresh.
        store.listKey = nil
        XCTAssertNil(store.olderMailFooter(destination: .allInboxes, isOffline: false))
        await store.refresh(selectedMessageID: nil)
        XCTAssertEqual(store.olderMailFooter(destination: .allInboxes, isOffline: false), .loading)

        // Switching from the whole Inbox (`listKey == nil`) to an uncached split suppresses the whole Inbox's footer.
        let other = MailSession.listKey(split: InboxSplitID("receipts"), accounts: .all)
        store.listKey = other
        XCTAssertFalse(store.showKeptList())
        XCTAssertNil(store.olderMailFooter(destination: .smartInbox, isOffline: false))
    }

    /// `loadOlderMail` updates `shownListKey` and the cached split entry, and ignores a new split's `olderMail`
    /// if the user switched splits mid-flight.
    func testInboxLoadOlderMailUpdatesShownAndKeptListAndHandlesMidFlightSwitch() async {
        let importantOlder = ListOlderMail(state: .available, query: Self.query())
        var sentQuery = Self.query()
        sentQuery.path = "Sent"
        let sentOlder = ListOlderMail(state: .available, query: sentQuery)
        var newslettersQuery = Self.query()
        newslettersQuery.path = "Newsletters"
        let newslettersOlder = ListOlderMail(state: .available, query: newslettersQuery)

        let important = MailSession.listKey(split: .important, accounts: .all)
        let newsletters = MailSession.listKey(split: InboxSplitID("newsletters"), accounts: .all)

        // 1. Persists loaded rows into `listModels[listKey]` so switching away and back keeps them.
        var modelForProvider = inboxModel(rows: 5, older: importantOlder, sentOlder: sentOlder)
        let store = InboxViewModelSnapshotStore(
            initialModel: modelForProvider,
            provider: { _ in modelForProvider }
        )
        store.listKey = important
        await store.refresh(selectedMessageID: nil)
        store.olderMailProvider = { _, _, _ in
            (self.inboxModel(rows: 20, older: nil, sentOlder: sentOlder), .init(loaded: 15))
        }
        await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, destination: .smartInbox, now: now)
        XCTAssertEqual(store.model.classicRows.count, 20)

        modelForProvider = inboxModel(rows: 3, older: newslettersOlder, sentOlder: sentOlder)
        store.listKey = newsletters
        await store.refresh(selectedMessageID: nil)
        XCTAssertEqual(store.model.classicRows.count, 3)

        store.listKey = important
        XCTAssertTrue(store.showKeptList())
        XCTAssertEqual(store.model.classicRows.count, 20, "loaded rows survive a split switch")
        XCTAssertNil(store.olderMailFooter(destination: .smartInbox, isOffline: false))

        // 2. Switching split -> Sent (loading Sent before refresh lands) -> All Inboxes updates `shownListKey` to nil.
        store.listKey = nil
        store.olderMailProvider = { _, _, _ in
            (self.inboxModel(rows: 8, older: importantOlder, sentOlder: nil), .init(loaded: 5))
        }
        await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, destination: .sent, now: now)
        XCTAssertNil(store.shownListKey)
        XCTAssertEqual(
            store.olderMailFooter(destination: .allInboxes, isOffline: false), .loading,
            "All Inboxes is not stuck suppressed after Sent's loadOlderMail superseded the split switch refresh"
        )

        // 3. Mid-flight switch to another cached split doesn't read the new split's `olderMail` as `after:`.
        modelForProvider = inboxModel(rows: 5, older: importantOlder)
        store.listKey = important
        await store.refresh(selectedMessageID: nil)
        let gate = ReadGate()
        gate.isArmed = true
        store.olderMailProvider = { _, _, _ in
            await gate.pass()
            return (self.inboxModel(rows: 5, older: importantOlder), .init(loaded: 0))
        }
        let inFlight = Task {
            await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, destination: .smartInbox, now: now)
        }
        await gate.until(waiting: 1)
        store.listKey = newsletters
        XCTAssertTrue(store.showKeptList())
        gate.isArmed = false
        gate.releaseFirst()
        await inFlight.value

        store.listKey = important
        XCTAssertTrue(store.showKeptList())
        XCTAssertEqual(
            store.olderMailFooter(destination: .smartInbox, isOffline: false), .loading,
            "a mid-flight split switch must not falsely hold the old list using the new split's olderMail"
        )
    }

    /// Both shells route folder-backed and snapshot-backed lists through `MailListOlderMail`.
    func testMailListOlderMailRoutesFolderAndSnapshotListsConsistently() async {
        let folderA = MailFolderRef(accountID: AccountID("a"), path: "INBOX", name: "Inbox", role: .inbox)
        let folderB = MailFolderRef(accountID: AccountID("b"), path: "Archive", name: "Archive", role: .archive)
        let folderOlder = ListOlderMail(state: .available, query: Self.query())
        let folderRows = FolderRowsModel()
        let snapshotOlder = ListOlderMail(state: .available, query: Self.query())
        let snapshot = InboxViewModelSnapshotStore(
            initialModel: inboxModel(rows: 5, older: snapshotOlder),
            provider: { _ in self.inboxModel(rows: 5, older: snapshotOlder) }
        )

        var folderCalls = 0
        let loadFolder: OlderMailLoad = { _, _ in
            folderCalls += 1
            return .init(loaded: 10)
        }
        var snapshotCalls = 0
        snapshot.olderMailProvider = { _, _, _ in
            snapshotCalls += 1
            return (self.inboxModel(rows: 15, older: nil), .init(loaded: 10))
        }

        // Folder backing: unloaded or mismatched source/split suppresses footer and load.
        let newslettersSplit = InboxSplitID("newsletters")
        let unloadedRouter = MailListOlderMail(
            backing: .folder(source: .folder(folderA), split: .important),
            folderRows: folderRows, inboxSnapshot: snapshot, isOffline: false
        )
        XCTAssertNil(unloadedRouter.footer)

        await folderRows.loadInbox(folderA, split: .important) { _, _, _, _, _ in
            MailRowsPage(rows: [Self.row("f1")], next: nil, older: folderOlder)
        }
        XCTAssertEqual(unloadedRouter.footer, .loading)
        XCTAssertEqual(unloadedRouter.trigger, folderRows.olderMailTrigger)

        let wrongSplit = MailListOlderMail(
            backing: .folder(source: .folder(folderA), split: newslettersSplit),
            folderRows: folderRows, inboxSnapshot: snapshot, isOffline: false
        )
        XCTAssertNil(wrongSplit.footer)
        await wrongSplit.loadNow(force: false, selectedMessageID: nil, now: now, using: loadFolder)
        XCTAssertEqual(folderCalls, 0)

        let wrongSource = MailListOlderMail(
            backing: .folder(source: .folder(folderB), split: nil),
            folderRows: folderRows, inboxSnapshot: snapshot, isOffline: false
        )
        XCTAssertNil(wrongSource.footer)
        await wrongSource.loadNow(force: false, selectedMessageID: nil, now: now, using: loadFolder)
        XCTAssertEqual(folderCalls, 0)

        await unloadedRouter.loadNow(force: false, selectedMessageID: nil, now: now, using: loadFolder)
        XCTAssertEqual(folderCalls, 1)

        // Snapshot backing: suppressed (e.g. Mac notification account scope) or uncached split switch blocks footer and load.
        let important = MailSession.listKey(split: .important, accounts: .all)
        let newsletters = MailSession.listKey(split: newslettersSplit, accounts: .all)
        snapshot.listKey = important
        await snapshot.refresh(selectedMessageID: nil)

        let suppressed = MailListOlderMail(
            backing: .snapshot(destination: .smartInbox, suppressed: true),
            folderRows: folderRows, inboxSnapshot: snapshot, isOffline: false
        )
        XCTAssertNil(suppressed.footer)
        await suppressed.loadNow(force: false, selectedMessageID: nil, now: now, using: loadFolder)
        XCTAssertEqual(snapshotCalls, 0)

        snapshot.listKey = newsletters
        let switching = MailListOlderMail(
            backing: .snapshot(destination: .smartInbox),
            folderRows: folderRows, inboxSnapshot: snapshot, isOffline: false
        )
        XCTAssertNil(switching.footer)
        await switching.loadNow(force: false, selectedMessageID: nil, now: now, using: loadFolder)
        XCTAssertEqual(snapshotCalls, 0)

        snapshot.listKey = important
        XCTAssertTrue(snapshot.showKeptList())
        let active = MailListOlderMail(
            backing: .snapshot(destination: .smartInbox),
            folderRows: folderRows, inboxSnapshot: snapshot, isOffline: false
        )
        XCTAssertEqual(active.footer, .loading)
        XCTAssertEqual(active.trigger, snapshot.olderMailTrigger(destination: .smartInbox))
        await active.loadNow(force: false, selectedMessageID: nil, now: now, using: loadFolder)
        XCTAssertEqual(snapshotCalls, 1)

        // Offline: both folder and snapshot backings show `.offline` and suppress non-forced loads.
        await folderRows.loadInbox(folderA, split: .important) { _, _, _, _, _ in
            MailRowsPage(rows: [Self.row("f1")], next: nil, older: folderOlder)
        }
        let offlineFolder = MailListOlderMail(
            backing: .folder(source: .folder(folderA), split: .important),
            folderRows: folderRows, inboxSnapshot: snapshot, isOffline: true
        )
        XCTAssertEqual(offlineFolder.footer, .offline)
        await offlineFolder.loadNow(force: false, selectedMessageID: nil, now: now, using: loadFolder)
        XCTAssertEqual(folderCalls, 1)

        await snapshot.refresh(selectedMessageID: nil)
        let offlineSnapshot = MailListOlderMail(
            backing: .snapshot(destination: .smartInbox),
            folderRows: folderRows, inboxSnapshot: snapshot, isOffline: true
        )
        XCTAssertEqual(offlineSnapshot.footer, .offline)
        await offlineSnapshot.loadNow(force: false, selectedMessageID: nil, now: now, using: loadFolder)
        XCTAssertEqual(snapshotCalls, 1)
    }

    /// The folder-backed lists' queries carry Unread only, absent when off so an unfiltered query is as it always was;
    /// Starred, Muted and labels never do (the core ignores it there).
    func testTheFolderBackedQueriesSayUnreadOnly() throws {
        let account = AccountID("a")
        XCTAssertNil(CoreReadClient.folderQuery(accountID: account, path: "Archive", limit: 50).unreadOnly)
        XCTAssertEqual(CoreReadClient.folderQuery(accountID: account, path: "Archive", limit: 50, unreadOnly: true).unreadOnly, true)
        XCTAssertNil(CoreReadClient.inboxQuery(accounts: .all, query: "", limit: 50, unreadOnly: false).unreadOnly)
        XCTAssertEqual(CoreReadClient.inboxQuery(accounts: .all, query: "", limit: 50, unreadOnly: true).unreadOnly, true)
        XCTAssertEqual(CoreReadClient.sentQuery(accounts: .all, sentMailboxes: [], query: "", limit: 50, unreadOnly: true).unreadOnly, true)
        let done = DoneMailboxPaths(accountID: account, archive: "Archive", excluded: [], sent: nil)
        XCTAssertEqual(try XCTUnwrap(CoreReadClient.doneQuery(paths: [done], limit: 50, unreadOnly: true)).unreadOnly, true)
        XCTAssertNil(try XCTUnwrap(CoreReadClient.doneQuery(paths: [done], limit: 50)).unreadOnly)
        XCTAssertNil(CoreReadClient.starredQuery(accounts: .all, excludedPaths: [:], limit: 50).unreadOnly)
    }

    /// The session tells the runtime when Unread only turns on or off, and names the Inbox's list with it.
    func testTheSessionPointsTheInboxReadsAtUnreadOnly() {
        let session = MailSession.preview()
        var applied: [Bool] = []
        session.applyInboxUnreadOnly = { applied.append($0) }
        session.mailbox.setUnreadOnly(true)
        session.mailbox.setUnreadOnly(true)
        XCTAssertEqual(applied, [true])
        session.mailbox.resetFilters()
        XCTAssertEqual(applied, [true, false])
    }

    // MARK: The Inbox (InboxViewModelSnapshotStore)

    private func inboxModel(rows: Int, older: ListOlderMail?, sentOlder: ListOlderMail? = nil) -> InboxViewModel {
        let base = InboxViewModel.preview()
        var model = InboxViewModel(
            chrome: .default, sidebarItems: [], classicRows: (0..<rows).map { Self.row("i\($0)") },
            selectedThread: base.selectedThread, aiIndexStatus: base.aiIndexStatus, mailboxRevision: UInt64(rows)
        )
        model.olderMail = older
        model.sentOlderMail = sentOlder
        return model
    }

    /// The Inbox's last row shows: the store asks the runtime (which loads and reads the mailbox again) and shows
    /// the mailbox it read; a tap forces. Overlays (the projector) keep the list's older mail.
    func testTheInboxLoadsOlderMailThroughItsProvider() async {
        let available = ListOlderMail(state: .available, query: Self.query())
        let store = InboxViewModelSnapshotStore(
            initialModel: inboxModel(rows: 5, older: available),
            provider: { _ in self.inboxModel(rows: 5, older: available) },
            projector: { OptimisticMailboxProjection.project($0, overlays: [:], projectionRevision: 1) }
        )
        await store.refresh(selectedMessageID: nil)
        XCTAssertEqual(store.olderMailFooter(destination: .allInboxes, isOffline: false), .loading)
        XCTAssertNil(store.olderMailFooter(destination: .sent, isOffline: false), "Sent is whole")

        var calls: [(ListOlderMail, Bool)] = []
        store.olderMailProvider = { older, force, _ in
            calls.append((older, force))
            return (self.inboxModel(rows: 25, older: nil), .init(loaded: 20))
        }
        await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, now: now)
        XCTAssertEqual(calls.map(\.1), [false])
        XCTAssertEqual(calls.first?.0, available)
        XCTAssertEqual(store.model.classicRows.count, 25)
        XCTAssertNil(store.olderMailFooter(destination: .allInboxes, isOffline: false))
        await store.loadOlderMail(force: true, isOffline: false, selectedMessageID: nil, now: now)
        XCTAssertEqual(calls.count, 1, "whole: nothing to ask")
    }

    /// Sent has its own older mail; a failed load inside the backoff waits for Try Again.
    func testSentPagesItsOwnOlderMail() async {
        let failed = ListOlderMail(state: .failed, retryAfter: now + 30, query: Self.query())
        let store = InboxViewModelSnapshotStore(
            initialModel: inboxModel(rows: 5, older: nil, sentOlder: failed),
            provider: { _ in self.inboxModel(rows: 5, older: nil, sentOlder: failed) }
        )
        await store.refresh(selectedMessageID: nil)
        XCTAssertNil(store.olderMailFooter(destination: .allInboxes, isOffline: false))
        XCTAssertEqual(store.olderMailFooter(destination: .sent, isOffline: false), .failed)
        var forces: [Bool] = []
        store.olderMailProvider = { _, force, _ in
            forces.append(force)
            return (self.inboxModel(rows: 5, older: nil, sentOlder: nil), .init(loaded: 0))
        }
        await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, destination: .sent, now: now)
        XCTAssertTrue(forces.isEmpty)
        await store.loadOlderMail(force: true, isOffline: false, selectedMessageID: nil, destination: .sent, now: now)
        XCTAssertEqual(forces, [true])
        XCTAssertNil(store.olderMailFooter(destination: .sent, isOffline: false))
    }

    /// The Inbox's twin of `testARefreshRacingTheLoadKeepsTheFooterLoading`: a mailbox-change refresh starts while the
    /// runtime loads and reads the mailbox, so the load's read is dropped; the call brought mail (the core's answer),
    /// so the refresh's rows show under a footer that keeps asking, not Load Older Mail.
    func testTheInboxRefreshRacingTheLoadKeepsTheFooterLoading() async {
        let available = ListOlderMail(state: .available, query: Self.query())
        let gate = ReadGate()
        var mailboxRows = 5
        let store = InboxViewModelSnapshotStore(
            initialModel: inboxModel(rows: 5, older: available),
            provider: { _ in
                await gate.pass()
                return self.inboxModel(rows: mailboxRows, older: available)
            },
            projector: { OptimisticMailboxProjection.project($0, overlays: [:], projectionRevision: 1) }
        )
        await store.refresh(selectedMessageID: nil)
        var calls = 0
        store.olderMailProvider = { _, _, _ in
            calls += 1
            mailboxRows += 20
            await gate.pass()
            return (self.inboxModel(rows: mailboxRows, older: available), .init(loaded: 20))
        }

        gate.isArmed = true
        let load = Task { await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, now: now) }
        await gate.until(waiting: 1)
        let refresh = Task { await store.refresh(selectedMessageID: nil) }
        await gate.until(waiting: 2)
        gate.releaseFirst()
        await load.value
        XCTAssertEqual(store.model.classicRows.count, 5, "the load's read was dropped; the refresh hasn't landed yet")
        gate.isArmed = false
        gate.releaseFirst()
        await refresh.value
        XCTAssertEqual(store.model.classicRows.count, 25, "the refresh shows what the call brought")
        XCTAssertEqual(
            store.olderMailFooter(destination: .allInboxes, isOffline: false), .loading,
            "not held for a tap: the call brought mail"
        )
        await store.loadOlderMail(force: false, isOffline: false, selectedMessageID: nil, now: now)
        XCTAssertEqual(calls, 2, "the next scroll asks on its own")
    }

    /// `MailRowsPage` keeps the last page's older mail as it walks pages; an in-memory page has none.
    func testMailRowsPageCarriesTheLastPagesOlderMail() throws {
        let list = WindowedFolder(rows: 450, server: 50)
        let page = try MailRowsPage.first(window: 450) { list.read(after: $0, limit: $1) }
        XCTAssertEqual(page.rows.count, 450)
        XCTAssertEqual(page.older?.state, .available)
        XCTAssertNil(MailRowsPage.offset(after: nil, limit: 10) { _ in [] }.older)
    }
}
