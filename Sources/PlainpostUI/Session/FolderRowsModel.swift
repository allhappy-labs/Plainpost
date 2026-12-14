import Combine
import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// One account folder: its account, path, name and role. The iPhone's Mailboxes screen and
/// the Mac sidebar list them; choosing one shows only that folder.
struct MailFolderRef: Hashable, Sendable {
    let accountID: AccountID
    let path: String
    let name: String
    var role: MailboxFolder.Role = .other
}

/// One account folder's rows for a folder list (the iPhone's, or the Mac mail list narrowed to
/// a folder), loaded when the folder opens and again whenever the mailbox changes. The newest
/// load wins. The list shows one page and grows by a page when it scrolls to its last row; a
/// reload keeps the pages it has.
///
/// Every list pages with the core's cursor (`MailboxRows`, client-runtime B3; an account folder,
/// its split tab and Starred since #97): a page more reads only the rows after the last one, and
/// a reload or a cursor the mail moved past (`stale_cursor`) reads the window again from page 1.
/// A Sync Node snapshot's rows page by offset.
///
/// A folder-backed list (a folder, an account's Inbox and its tabs, Done) is read for Unread only when the iPhone's
/// filter is on (`unreadOnly`, `mailboxQuery.unreadOnly`): the same rows, which the host filters, but another list
/// for its older mail. Turning it on or off reads the list again and keeps its rows and window meanwhile. Starred,
/// Muted and labels read the same either way (the core ignores the filter there).
@MainActor
final class FolderRowsModel: ObservableObject {
    /// What the rows are of: one account folder, or the Starred mailbox, the Done view or the Muted view
    /// across accounts (nil) or of one account.
    enum Source: Hashable, Sendable {
        case folder(MailFolderRef)
        case starred(AccountID?)
        case done(AccountID?)
        case muted(AccountID?)
        /// One label's conversations.
        case label(String, AccountID?)
    }

    @Published private(set) var rows: [MessageRowModel] = []
    @Published private(set) var source: Source?
    /// The split tab an account's Inbox folder was read with (`loadInbox`); nil for a whole folder.
    @Published private(set) var split: InboxSplitID?
    /// Whether the list is read for Unread only (a folder-backed list's query says so); false for the views that
    /// ignore it.
    private(set) var unreadOnly = false
    @Published private(set) var isLoaded = false
    /// Set when the latest load failed; the rows are those of the last load that worked.
    @Published private(set) var failure: String?
    /// True while the last load filled every row it asked for, so the folder may hold more.
    @Published private(set) var hasMore = false
    /// The rows the list shows: one page, grown by a page each time it scrolls to its end.
    private(set) var limit = FolderRowsModel.pageSize
    /// The cursor of the page after `rows`, for a list read through `MailboxRows`.
    private var next: String?
    /// The list's older mail (scroll past the window), on its last page; nil while it has a next page or is whole.
    @Published private(set) var older: ListOlderMail?
    /// Whether a `LoadOlderMail` call runs for the list, and which list's last call brought nothing.
    @Published private(set) var olderPaging = OlderMailPaging()
    /// How the shown list reads its pages, to read it again after older mail loads.
    private var reread: ((String?, Int) async throws -> MailRowsPage)?
    private var isLoadingMore = false
    private var generation = 0

    static let pageSize = InboxProjectionRepository.pageSize

    static let failureMessage = "Plainpost couldn't read this folder."

    /// The loaded account folder; nil for Starred, Done and Muted.
    var folder: MailFolderRef? {
        if case let .folder(folder) = source { return folder }
        return nil
    }

    /// Loads an account folder's rows, one per message (its Inbox's one per conversation, #120), read for Unread only
    /// when `unreadOnly`.
    func load(
        _ folder: MailFolderRef, unreadOnly: Bool = false,
        using load: @escaping (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage
    ) async {
        await loadPages(.folder(folder), unreadOnly: unreadOnly) {
            try await load(folder.accountID, folder.path, unreadOnly, $0, $1)
        }
    }

    /// Loads an account's Inbox folder narrowed to a split tab (the Mac list under an account
    /// scope). Another split is another list: its rows start over.
    func loadInbox(
        _ folder: MailFolderRef, split: InboxSplitID, unreadOnly: Bool = false,
        using load: @escaping (AccountID, InboxSplitID, Bool, String?, Int) async throws -> MailRowsPage
    ) async {
        await loadPages(.folder(folder), split: split, unreadOnly: unreadOnly) {
            try await load(folder.accountID, split, unreadOnly, $0, $1)
        }
    }

    /// Asks for the page after the split-narrowed Inbox folder's loaded rows.
    func loadMoreInbox(using load: @escaping (AccountID, InboxSplitID, Bool, String?, Int) async throws -> MailRowsPage) async {
        guard let folder, let split else { return }
        let unreadOnly = unreadOnly
        await loadMorePages(.folder(folder), split: split) { try await load(folder.accountID, split, unreadOnly, $0, $1) }
    }

    /// Loads the Starred mailbox's rows, across accounts or of `accountID`'s.
    func loadStarred(
        accountID: AccountID? = nil, using load: @escaping (AccountID?, String?, Int) async throws -> MailRowsPage
    ) async {
        await loadPages(.starred(accountID)) { try await load(accountID, $0, $1) }
    }

    /// Loads the Done view's rows (`DoneMailbox`), across accounts or of `accountID`'s, paged with
    /// the core's cursor (#32); read for Unread only when `unreadOnly`.
    func loadDone(
        accountID: AccountID? = nil, unreadOnly: Bool = false,
        using load: @escaping (AccountID?, Bool, String?, Int) async throws -> MailRowsPage
    ) async {
        await loadPages(.done(accountID), unreadOnly: unreadOnly) { try await load(accountID, unreadOnly, $0, $1) }
    }

    /// Loads the Muted view's rows, across accounts or of `accountID`'s.
    func loadMuted(
        accountID: AccountID? = nil, using load: @escaping (AccountID?, String?, Int) async throws -> MailRowsPage
    ) async {
        await loadPages(.muted(accountID)) { try await load(accountID, $0, $1) }
    }

    /// Loads a label's rows, across accounts or of `accountID`'s.
    func loadLabel(
        _ id: String, accountID: AccountID? = nil, using load: @escaping (String, AccountID?, String?, Int) async throws -> MailRowsPage
    ) async {
        await loadPages(.label(id, accountID)) { try await load(id, accountID, $0, $1) }
    }

    /// Reads a cursor-paged list's window from page 1 (a new list starts at one page). The same list read with
    /// Unread only turned on or off keeps its rows and window; its older mail was answered for the other query, so it
    /// goes until this read answers it.
    private func loadPages(
        _ source: Source, split: InboxSplitID? = nil, unreadOnly: Bool = false,
        using read: @escaping (String?, Int) async throws -> MailRowsPage
    ) async {
        generation += 1
        let current = generation
        resetIfShowing(source, split: split)
        if self.unreadOnly != unreadOnly {
            self.unreadOnly = unreadOnly
            older = nil
        }
        reread = read
        do {
            let page = try await MailRowsPage.first(window: limit, read: read)
            guard current == generation else { return }
            show(page)
        } catch {
            guard current == generation, !(error is CancellationError) else { return }
            failure = Self.failureMessage
        }
        isLoaded = true
    }

    /// Reads the page after the loaded rows of a cursor-paged list.
    private func loadMorePages(
        _ source: Source, split: InboxSplitID? = nil, using read: @escaping (String?, Int) async throws -> MailRowsPage
    ) async {
        guard self.source == source, self.split == split, hasMore, !isLoadingMore else { return }
        isLoadingMore = true
        defer { isLoadingMore = false }
        generation += 1
        let current = generation
        limit += Self.pageSize
        do {
            let page = try await MailRowsPage(rows: rows, next: next).extended(by: Self.pageSize, read: read)
            guard current == generation else { return }
            show(page)
        } catch {
            guard current == generation, !(error is CancellationError) else { return }
            failure = Self.failureMessage
        }
    }

    private func show(_ page: MailRowsPage) {
        rows = page.rows
        next = page.next
        hasMore = page.next != nil
        older = page.next == nil ? page.older : nil
        failure = nil
    }

    // MARK: Older mail (scroll past the window)

    /// The footer under the list's last row: loading, failed, offline or Load Older Mail; nil while the list has a
    /// next page or is whole.
    func olderMailFooter(isOffline: Bool) -> OlderMailFooter? {
        olderPaging.footer(older, hasMoreRows: hasMore, isOffline: isOffline)
    }

    /// The list's last row showed (`force` false) or Try Again was tapped (`force` true): asks the core for the
    /// next page of older mail (`OlderMailPaging.shouldLoad` decides whether a scroll asks), then reads the list's
    /// window again, grown by a page, so the mail the call brought shows under the rows already listed.
    func loadOlderMail(force: Bool, isOffline: Bool, now: Date = Date(), using load: OlderMailLoad) async {
        guard olderPaging.shouldLoad(older, hasMoreRows: hasMore, force: force, isOffline: isOffline, now: now),
              let older, let reread else { return }
        let source = source
        let split = split
        let unreadOnly = unreadOnly
        // The list's rows before the host's filter: the core's step paged the list (`OlderMailPaging.finished`).
        let before = rows.count
        olderPaging.started()
        let answer = (try? await load(older.query, force)) ?? nil
        let loaded = answer?.loaded
        // Another list now, or the same one read for Unread only turned on or off: that list's own read shows it.
        guard self.source == source, self.split == split, self.unreadOnly == unreadOnly else {
            olderPaging.finished(older.list, loaded: loaded, shown: answer?.shown, listGrew: false, after: nil)
            return
        }
        generation += 1
        let current = generation
        limit = max(limit, rows.count + Self.pageSize)
        do {
            let page = try await MailRowsPage.first(window: limit, read: reread)
            if current == generation { show(page) }
        } catch {
            if current == generation, !(error is CancellationError) { failure = Self.failureMessage }
        }
        // A newer read (a mailbox-change refresh) dropped this one: it reads at the grown `limit` and shows the rows,
        // so the core's answer decides whether the call brought any.
        let listGrew = current == generation ? rows.count > before : nil
        olderPaging.finished(older.list, loaded: loaded, shown: answer?.shown, listGrew: listGrew, after: self.older)
    }

    /// What makes the footer ask again while it stays on screen: the list's rows before the host's filter (Unread
    /// only) and the calls that ended.
    var olderMailTrigger: OlderMailFooterTrigger {
        OlderMailFooterTrigger(listRows: rows.count, endedCalls: olderPaging.endedCalls)
    }

    /// Another list (or split) starts over: no rows, one page.
    private func resetIfShowing(_ source: Source, split: InboxSplitID?) {
        guard self.source != source || self.split != split else { return }
        self.source = source
        self.split = split
        rows = []
        next = nil
        older = nil
        isLoaded = false
        failure = nil
        hasMore = false
        limit = Self.pageSize
    }

    /// Asks for the page after the loaded folder's rows, while there is one, read as the list was (Unread only).
    func loadMore(using load: @escaping (AccountID, String, Bool, String?, Int) async throws -> MailRowsPage) async {
        guard let folder else { return }
        let unreadOnly = unreadOnly
        await loadMorePages(.folder(folder)) { try await load(folder.accountID, folder.path, unreadOnly, $0, $1) }
    }

    /// Asks for the page after Starred's loaded rows, while there is one.
    func loadMoreStarred(
        accountID: AccountID? = nil, using load: @escaping (AccountID?, String?, Int) async throws -> MailRowsPage
    ) async {
        await loadMorePages(.starred(accountID)) { try await load(accountID, $0, $1) }
    }

    /// Asks for the page after Done's loaded rows, while there is one, read as the list was (Unread only).
    func loadMoreDone(
        accountID: AccountID? = nil, using load: @escaping (AccountID?, Bool, String?, Int) async throws -> MailRowsPage
    ) async {
        let unreadOnly = unreadOnly
        await loadMorePages(.done(accountID)) { try await load(accountID, unreadOnly, $0, $1) }
    }

    /// Asks for the page after a label's loaded rows, while there is one.
    func loadMoreLabel(
        _ id: String, accountID: AccountID? = nil, using load: @escaping (String, AccountID?, String?, Int) async throws -> MailRowsPage
    ) async {
        await loadMorePages(.label(id, accountID)) { try await load(id, accountID, $0, $1) }
    }

    /// Asks for the page after Muted's loaded rows, while there is one.
    func loadMoreMuted(
        accountID: AccountID? = nil, using load: @escaping (AccountID?, String?, Int) async throws -> MailRowsPage
    ) async {
        await loadMorePages(.muted(accountID)) { try await load(accountID, $0, $1) }
    }

    /// Applies an action that reached the backend to the loaded rows, so the row stays as
    /// the action left it once its overlay clears; the reload that follows confirms it.
    /// A load already running read the folder before the commit, so its rows are dropped.
    func applyCommitted(_ messageID: String, _ action: InboxMailAction) {
        generation += 1
        guard let index = rows.firstIndex(where: { $0.id == messageID }) else { return }
        if hidesRow(after: action) {
            rows.remove(at: index)
            return
        }
        switch action {
        case .markRead: rows[index] = rows[index].replacing(isUnread: false)
        case .markUnread: rows[index] = rows[index].replacing(isUnread: true)
        case .flag: rows[index] = rows[index].replacing(isFlagged: true)
        case .unflag: rows[index] = rows[index].replacing(isFlagged: false)
        case .archive, .delete, .deletePermanently, .move, .markAsJunk, .markNotJunk: break
        }
    }

    /// A folder (and Done and Muted) loses a row its message leaves; Starred loses a row its star leaves
    /// (`StarredMailbox.hidesRow`), and keeps one that's archived or moved.
    private func hidesRow(after action: InboxMailAction) -> Bool {
        if case .starred = source { return StarredMailbox.hidesRow(after: action) }
        // A muted conversation stays muted, so Done or a move doesn't take it off the list.
        if case .muted = source { return Self.mutedHidesRow(after: action) }
        // A label's list holds Done mail too.
        if case .label = source { return Self.mutedHidesRow(after: action) }
        return action.removesMessage
    }

    /// Muted keeps a row that is archived or moved (the mute stays); a deleted or junked one goes.
    static func mutedHidesRow(after action: InboxMailAction) -> Bool {
        switch action {
        case .delete, .deletePermanently, .markAsJunk: true
        case .archive, .move, .markNotJunk, .markRead, .markUnread, .flag, .unflag: false
        }
    }

    /// The rows with pending archives and deletes hidden and pending read changes shown, as
    /// the inbox projection does.
    /// The rows a list shows for `folder`: its rows with pending actions applied, or none while
    /// another folder's rows are still loaded.
    func listRows(for folder: MailFolderRef?, hiding overlays: [String: OptimisticMailboxOverlay]) -> [MessageRowModel] {
        listRows(for: folder.map(Source.folder), hiding: overlays)
    }

    /// The same for any source: a folder's rows, Starred's or Done's; `split` for an account's
    /// Inbox read as a split tab.
    func listRows(
        for source: Source?, split: InboxSplitID? = nil, hiding overlays: [String: OptimisticMailboxOverlay]
    ) -> [MessageRowModel] {
        guard let source, source == self.source, split == self.split else { return [] }
        return visible(hiding: overlays)
    }

    func visible(hiding overlays: [String: OptimisticMailboxOverlay]) -> [MessageRowModel] {
        rows.compactMap { row in
            guard let overlay = overlays[row.id] else { return row }
            guard !hidesRow(after: overlay.action) else { return nil }
            return row.replacing(isUnread: overlay.unreadOverride ?? row.isUnread)
                .replacing(isFlagged: overlay.action.flaggedChange ?? row.isFlagged)
        }
    }
}
