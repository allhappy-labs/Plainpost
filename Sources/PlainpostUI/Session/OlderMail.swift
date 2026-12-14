import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// A list's older mail (scroll past the window): what the core answered on the list's last page
/// (`MailboxRowsResult.older`) and the query `LoadOlderMail` loads it with. Nil on a list that is whole. The core
/// holds the paging state (decision 2); a list only carries its answer. Folders, the Inbox and its tabs, Sent and Done
/// answer it, and so do Starred and Muted (their views page too); labels and the Contact pane never do. Under Unread
/// only the query says so (`unreadOnly`): another list, whose older mail is the folders' unread mail.
struct ListOlderMail: Equatable, Sendable {
    var state: CoreAPIV1.OlderMailState
    /// When a scroll may ask again after a failure (`retryAfter`); nil when the mail is available.
    var retryAfter: Date?
    /// The list's `MailboxRows` query, which `LoadOlderMail` takes as it is.
    var query: CoreAPIV1.MailboxQuery

    init(state: CoreAPIV1.OlderMailState, retryAfter: Date? = nil, query: CoreAPIV1.MailboxQuery) {
        self.state = state
        self.retryAfter = retryAfter
        self.query = query
    }

    /// The core's answer for `query`'s page; nil when it answered none (the list is whole).
    init?(_ older: CoreAPIV1.OlderMail?, query: CoreAPIV1.MailboxQuery) {
        guard let older else { return nil }
        self.init(
            state: older.state, retryAfter: older.retryAfter.map { Date(timeIntervalSince1970: $0) }, query: query
        )
    }

    /// The list `query` names, whatever page size it was read at: a later page's query is the same list.
    var list: CoreAPIV1.MailboxQuery {
        var list = query
        list.limit = 0
        return list
    }
}

/// What makes a footer still on screen ask again (`OlderMailFooterView`): the list's rows before any filter and the
/// calls that ended. Unread only filters the rows where they show, so a page can grow the list and add no row the
/// user sees; the footer asks again all the same while the core pages the filter's own view (`OlderMailPaging`
/// decides whether that calls the core; a call whose pages weren't the filter's and showed nothing holds for a tap).
/// A call that ends after a refresh already showed its rows changes it too.
struct OlderMailFooterTrigger: Hashable, Sendable {
    var listRows = 0
    var endedCalls = 0
}

/// What a list shows under its last row about older mail. One footer for both apps (`OlderMailFooterView`).
enum OlderMailFooter: Hashable, Sendable {
    /// "Loading older mail…": a load runs, or is about to (it starts when the row shows).
    case loading
    /// "Load Older Mail": a load brought this list no row (a rare split tab, or Unread only paging a whole folder),
    /// so the next waits for a tap.
    case loadMore
    /// "Couldn't load older mail." with Try Again.
    case failed
    /// "Older mail loads when you're online."
    case offline

    static let loadingText = "Loading older mail…"
    static let loadMoreTitle = "Load Older Mail"
    static let failedText = "Couldn't load older mail."
    static let tryAgainTitle = "Try Again"
    static let offlineText = "Older mail loads when you're online"
}

/// How a list loads its older mail, shared by every list model (`FolderRowsModel`, the Inbox's
/// `InboxViewModelSnapshotStore`): when the last row shows and the list has no next page, a scroll asks the core
/// (`LoadOlderMail`, force false); a tap asks with force. Swift holds only that a call is in flight, and which list's
/// last call brought it nothing (a quiet page or a call that threw), so a scroll doesn't ask again unasked. Retry
/// timing, the cursor and exhaustion stay in the core.
struct OlderMailPaging: Equatable, Sendable {
    /// A call is in flight: the footer shows the loading row.
    private(set) var isLoading = false
    /// The list (`ListOlderMail.list`) whose last call brought it no row, and whether that call threw; its next load
    /// waits for a tap.
    private(set) var held: (list: CoreAPIV1.MailboxQuery, threw: Bool)?
    /// How many calls ended (`OlderMailFooterTrigger`).
    private(set) var endedCalls = 0

    static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.isLoading == rhs.isLoading && lhs.held?.list == rhs.held?.list && lhs.held?.threw == rhs.held?.threw
            && lhs.endedCalls == rhs.endedCalls
    }

    /// The footer under a list's last row: none while the list has a next page or is whole.
    func footer(_ older: ListOlderMail?, hasMoreRows: Bool, isOffline: Bool) -> OlderMailFooter? {
        guard let older, !hasMoreRows else { return nil }
        if isLoading { return .loading }
        if isOffline { return .offline }
        if let held, held.list == older.list {
            return held.threw ? .failed : (older.state == .available ? .loadMore : .failed)
        }
        return older.state == .available ? .loading : .failed
    }

    /// Whether the list asks the core now. A scroll (`force` false) asks while the mail is available, or after a
    /// failure once `retryAfter` has passed, never offline or for a list held for a tap; a tap always asks.
    func shouldLoad(
        _ older: ListOlderMail?, hasMoreRows: Bool, force: Bool, isOffline: Bool, now: Date
    ) -> Bool {
        guard let older, !hasMoreRows, !isLoading else { return false }
        if force { return true }
        if isOffline { return false }
        if let held, held.list == older.list { return false }
        switch older.state {
        case .available: return true
        case .failed: return older.retryAfter.map { now >= $0 } ?? true
        }
    }

    mutating func started() {
        isLoading = true
    }

    /// The call for `list` ended. `loaded` is the core's answer (`LoadOlderMailResult.loaded`, the messages the call
    /// brought the device), nil when the call got none (it threw, or there was no writer). `listGrew` says whether the
    /// list's own read after the call lists more rows than before (a page of mail the device held already can still
    /// grow it: the edge moved past rows that waited below it); nil when a newer read (a mailbox-change refresh)
    /// superseded it, which shows what the call brought, so the core's answer decides. It counts the list's rows
    /// before any filter: when the core's step paged the filter's own view, under Unread only a page that grew the
    /// list keeps it loading though the rows shown may not change (read mail the edge moved past is filtered out where
    /// the rows show). `shown` is the core's answer when its pages weren't the filter's (`LoadOlderMailResult.shown`:
    /// Unread only paging a whole folder), whether the call brought a row the filter shows; it decides then, so such
    /// a list never downloads its folder unasked. A call that brought no row of this list (a split tab's rare mail)
    /// holds the list for a tap. `after` is the list's older mail now.
    mutating func finished(
        _ list: CoreAPIV1.MailboxQuery, loaded: Int?, shown: Bool? = nil, listGrew: Bool?, after: ListOlderMail?
    ) {
        isLoading = false
        endedCalls &+= 1
        guard let loaded else {
            held = (list, true)
            return
        }
        let brought = shown ?? listGrew ?? (loaded > 0)
        held = !brought && after?.state == .available ? (list, false) : nil
    }
}

/// `LoadOlderMail` for a list's query (`MailSession.loadOlderMail`): `force` for a tap. Nil when there is no writer
/// to load from.
typealias OlderMailLoad = (_ query: CoreAPIV1.MailboxQuery, _ force: Bool) async throws -> CoreAPIV1.LoadOlderMailResult?

/// One list's older-mail routing, shared by the Mac (`PlainpostRootView`) and iPhone (`MobileMailboxListScreen`)
/// shells: resolves the footer, trigger and load action from either `FolderRowsModel` (an account folder, account
/// Inbox split, Starred, Muted or Done) or `InboxViewModelSnapshotStore` (the all-accounts Inbox and Sent), and
/// suppresses the footer and load while the shown rows belong to another source or split tab.
@MainActor
struct MailListOlderMail {
    enum Backing: Equatable {
        case folder(source: FolderRowsModel.Source?, split: InboxSplitID?)
        case snapshot(destination: PlainpostDestination, suppressed: Bool = false)
    }

    let backing: Backing
    let folderRows: FolderRowsModel
    let inboxSnapshot: InboxViewModelSnapshotStore
    let isOffline: Bool

    var footer: OlderMailFooter? {
        switch backing {
        case let .folder(source, split):
            guard let source, folderRows.source == source, folderRows.split == split, folderRows.isLoaded else {
                return nil
            }
            return folderRows.olderMailFooter(isOffline: isOffline)
        case let .snapshot(destination, suppressed):
            guard !suppressed else { return nil }
            return inboxSnapshot.olderMailFooter(destination: destination, isOffline: isOffline)
        }
    }

    var trigger: OlderMailFooterTrigger {
        switch backing {
        case .folder:
            folderRows.olderMailTrigger
        case let .snapshot(destination, _):
            inboxSnapshot.olderMailTrigger(destination: destination)
        }
    }

    func load(force: Bool, selectedMessageID: String?, using loadFolder: @escaping OlderMailLoad) {
        let router = self
        Task { await router.loadNow(force: force, selectedMessageID: selectedMessageID, using: loadFolder) }
    }

    func loadNow(
        force: Bool, selectedMessageID: String?, now: Date = Date(), using loadFolder: @escaping OlderMailLoad
    ) async {
        switch backing {
        case let .folder(source, split):
            guard let source, folderRows.source == source, folderRows.split == split, folderRows.isLoaded else { return }
            await folderRows.loadOlderMail(force: force, isOffline: isOffline, now: now, using: loadFolder)
        case let .snapshot(destination, suppressed):
            guard !suppressed else { return }
            await inboxSnapshot.loadOlderMail(
                force: force, isOffline: isOffline, selectedMessageID: selectedMessageID, destination: destination, now: now
            )
        }
    }
}
