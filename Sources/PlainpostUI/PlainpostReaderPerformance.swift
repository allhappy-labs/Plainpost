import Combine
import Foundation
import os
import PlainpostCore
import PlainpostProtocolTypes

@MainActor
final class InboxViewModelSnapshotStore: ObservableObject {
    @Published private(set) var model: InboxViewModel
    private var canonicalModel: InboxViewModel
    private let provider: (String?) async -> InboxViewModel
    private let loadMoreProvider: ((String?) async -> InboxViewModel)?
    /// Reads just the conversation holding a message, without rebuilding the mailbox, so an
    /// opened message shows before mark-read and the list refresh finish. Nil when the
    /// runtime can't read a thread on its own.
    private let threadProvider: ((String) async -> ThreadDetailModel?)?
    private let projector: (InboxViewModel) -> InboxViewModel
    /// The last conversations shown, newest last: reopening one shows it at once while the
    /// fresh copy loads.
    private var recentThreads: [ThreadDetailModel] = []
    private static let recentThreadCapacity = 24
    /// The list the session shows now (an Inbox split tab and its accounts), nil for one that
    /// isn't kept. Set before the read for it starts.
    var listKey: AnyHashable? {
        willSet {
            if newValue != listKey { objectWillChange.send() }
        }
    }
    /// The kept list whose rows `model` shows now (`listKey` when they're the list's own); nil for rows not of a kept list.
    @Published private(set) var shownListKey: AnyHashable?
    /// The last mailbox each kept list showed: choosing it again shows those rows at once,
    /// while the fresh read runs.
    private var listModels: [AnyHashable: InboxViewModel] = [:]
    @Published private(set) var isLoadingMore = false
    /// True after the first finished refresh, so a fresh list can show placeholders
    /// instead of an empty state before any data has arrived.
    @Published private(set) var hasRefreshed = false
    /// How many refreshes have landed; a superseded one never counts. Lists that derive from
    /// the refreshed mail (a Sync Node folder reads its snapshot page) reload when it changes.
    @Published private(set) var completedRefreshes = 0
    private var refreshGeneration: UInt64 = 0
    /// The first read, started as the session was made (`prefetch`), and the state of the
    /// mail it started at. The first refresh adopts it only from that same state.
    private var prefetched: (read: Task<InboxViewModel, Never>, selectedMessageID: String?, mailState: AnyHashable)?
    /// `afterNextRefresh` callers, each with the newest read started when it asked.
    private var refreshWaiters: [(startedBefore: UInt64, run: @MainActor () -> Void)] = []
    /// True while the mail list scrolls. A background read that lands then waits, newest
    /// only, until the list stops: publishing rebuilds the whole list, and a sync can land
    /// five reads a second, which makes scrolling stutter.
    private var isListScrolling = false
    private var heldRefresh: HeldRefresh?
    private var heldRefreshDeadline: Task<Void, Never>?
    /// The longest a held read waits, in case the list never reports that it stopped.
    var maximumScrollHold: Duration = .seconds(2)

    private struct HeldRefresh {
        let model: InboxViewModel
        let listKey: AnyHashable?
        let selectedMessageID: String?
        let generation: UInt64
        let canPublish: () -> Bool
    }

    init(
        initialModel: InboxViewModel,
        provider: @escaping (String?) async -> InboxViewModel,
        loadMoreProvider: ((String?) async -> InboxViewModel)? = nil,
        threadProvider: ((String) async -> ThreadDetailModel?)? = nil,
        projector: @escaping (InboxViewModel) -> InboxViewModel = { $0 }
    ) {
        self.canonicalModel = initialModel
        self.model = projector(initialModel)
        self.provider = provider
        self.loadMoreProvider = loadMoreProvider
        self.threadProvider = threadProvider
        self.projector = projector
    }

    func reproject() {
        model = projector(canonicalModel)
        InteractionSignposts.modelPublished(model) { [weak self] in self?.model }
    }

    /// Runs `run` once a read that starts after now has shown. A read already in flight may
    /// have read the mail from before a change, so it doesn't count.
    func afterNextRefresh(_ run: @escaping @MainActor () -> Void) {
        refreshWaiters.append((refreshGeneration, run))
    }

    /// Starts the first read before the session's views attach, so the mail list's rows are
    /// read while its first frame draws. `mailState` names the state of the mail now; a
    /// refresh from any other state reads again.
    func prefetch(selectedMessageID: String?, mailState: AnyHashable) {
        guard !hasRefreshed, refreshGeneration == 0, prefetched == nil else { return }
        let provider = provider
        prefetched = (Task { await provider(selectedMessageID) }, selectedMessageID, mailState)
    }

    /// `holdsWhileListScrolls` marks a background read: one the user didn't ask for, so it
    /// can wait for the list to stop scrolling. A refresh from the `mailState` a `prefetch`
    /// started in adopts that read.
    func refresh(
        selectedMessageID: String?,
        mailState: AnyHashable? = nil,
        canPublish: @escaping () -> Bool = { true },
        holdsWhileListScrolls: Bool = false
    ) async {
        guard !Task.isCancelled else { return }
        refreshGeneration &+= 1
        let generation = refreshGeneration
        let listKey = listKey
        let refreshedModel: InboxViewModel
        let prefetched = takePrefetched()
        if let prefetched, prefetched.selectedMessageID == selectedMessageID,
           let mailState, prefetched.mailState == mailState {
            refreshedModel = await prefetched.read.value
        } else {
            prefetched?.read.cancel()
            refreshedModel = await provider(selectedMessageID)
        }
        guard !Task.isCancelled, refreshGeneration == generation, canPublish() else {
            return
        }
        if holdsWhileListScrolls, isListScrolling, hasRefreshed {
            hold(HeldRefresh(
                model: refreshedModel,
                listKey: listKey,
                selectedMessageID: selectedMessageID,
                generation: generation,
                canPublish: canPublish
            ))
            return
        }
        publishRefreshed(refreshedModel, selectedMessageID: selectedMessageID, generation: generation, listKey: listKey)
    }

    /// Shows the rows `listKey`'s list showed last, if it has shown, at once; the read for it
    /// follows. A read still in flight is for the list before, so it never lands.
    @discardableResult
    func showKeptList() -> Bool {
        guard let listKey, let kept = listModels[listKey] else { return false }
        refreshGeneration &+= 1
        dropHeldRefresh()
        canonicalModel = kept
        reproject()
        showsList(listKey)
        return true
    }

    /// Unread only turned on or off (`listKey` names the list with it now): the same rows, another list for the core.
    /// Shows the rows that list showed last, if it has shown, as `showKeptList`; else keeps the rows shown now as its
    /// own, without their older mail, which was answered for the other query, until the read for it lands. A read
    /// still in flight is for the list before, so it never lands.
    func showRefilteredList() {
        guard !showKeptList() else { return }
        refreshGeneration &+= 1
        dropHeldRefresh()
        canonicalModel.olderMail = nil
        canonicalModel.sentOlderMail = nil
        reproject()
        showsList(listKey)
    }

    private func showsList(_ key: AnyHashable?) {
        if shownListKey != key { shownListKey = key }
    }

    private func takePrefetched() -> (read: Task<InboxViewModel, Never>, selectedMessageID: String?, mailState: AnyHashable)? {
        defer { prefetched = nil }
        return prefetched
    }

    /// The mail list reports when it starts and stops scrolling; stopping shows a held read.
    func setListScrolling(_ scrolling: Bool) {
        guard isListScrolling != scrolling else { return }
        isListScrolling = scrolling
        if !scrolling { publishHeldRefresh() }
    }

    /// A newer read replaces the held one; the deadline still runs from the first.
    private func hold(_ refresh: HeldRefresh) {
        heldRefresh = refresh
        guard heldRefreshDeadline == nil else { return }
        let hold = maximumScrollHold
        heldRefreshDeadline = Task { [weak self] in
            try? await Task.sleep(for: hold)
            guard !Task.isCancelled else { return }
            self?.publishHeldRefresh()
        }
    }

    private func publishHeldRefresh() {
        let held = heldRefresh
        dropHeldRefresh()
        guard let held, refreshGeneration == held.generation, held.canPublish() else { return }
        publishRefreshed(held.model, selectedMessageID: held.selectedMessageID, generation: held.generation, listKey: held.listKey)
    }

    private func dropHeldRefresh() {
        heldRefresh = nil
        heldRefreshDeadline?.cancel()
        heldRefreshDeadline = nil
    }

    private func publishRefreshed(_ refreshedModel: InboxViewModel, selectedMessageID: String?, generation: UInt64, listKey: AnyHashable? = nil) {
        dropHeldRefresh()
        if !hasRefreshed {
            launchTimingLogger.info("mail_list_first_rows rows=\(refreshedModel.classicRows.count, privacy: .public)")
        }
        hasRefreshed = true
        canonicalModel = retainingCachedRows(on: refreshedModel, selectedMessageID: selectedMessageID)
        reproject()
        if let listKey { listModels[listKey] = canonicalModel }
        showsList(listKey)
        remember(canonicalModel.selectedThread)
        completedRefreshes &+= 1
        let ready = refreshWaiters.filter { $0.startedBefore < generation }
        refreshWaiters.removeAll { $0.startedBefore < generation }
        for waiter in ready { waiter.run() }
    }

    /// Shows `thread` until its conversation loads, unless that conversation already shows.
    func showProvisionalThread(_ thread: ThreadDetailModel) {
        guard let id = thread.messages.first?.id, !canonicalModel.selectedThread.contains(messageID: id) else { return }
        publish(selectedThread: thread)
    }

    /// Shows the last copy of `messageID`'s conversation, if it was shown recently and isn't
    /// already the selected thread. Synchronous, so a reopened message never shows a spinner.
    func showRecentThread(containing messageID: String) {
        guard !canonicalModel.selectedThread.contains(messageID: messageID),
              let thread = recentThreads.last(where: { $0.contains(messageID: messageID) }) else { return }
        publish(selectedThread: thread)
    }

    /// Loads and shows `messageID`'s conversation alone, leaving the rows as they are. A
    /// refresh still in flight is superseded, so it can't replace the thread with an older
    /// selection; the caller refreshes the mailbox afterwards.
    func loadThread(messageID: String, canPublish: () -> Bool = { true }) async {
        guard let threadProvider, !Task.isCancelled else { return }
        refreshGeneration &+= 1
        let generation = refreshGeneration
        guard let thread = await threadProvider(messageID) else { return }
        guard !Task.isCancelled, refreshGeneration == generation, canPublish(),
              thread.contains(messageID: messageID) else { return }
        publish(selectedThread: thread)
    }

    /// Reads the large body of a shown message whose open left it unread (`ThreadMessageModel.awaitsBody`, client-runtime
    /// C3, P4). The runtime sets it; nil leaves such a message as it is.
    var messageBodyProvider: ((ThreadMessageModel) async -> ThreadMessageModel?)?
    private var bodyReads: Set<String> = []

    /// Reads `messageID`'s large body, once the reader shows it, and swaps the whole message into the shown conversation
    /// (and the remembered copies). A read already running for it isn't started again.
    func loadBody(ofMessage messageID: String) async {
        guard let messageBodyProvider, !bodyReads.contains(messageID),
              let message = canonicalModel.selectedThread.messages.first(where: { $0.id == messageID && $0.awaitsBody })
        else { return }
        bodyReads.insert(messageID)
        defer { bodyReads.remove(messageID) }
        guard let whole = await messageBodyProvider(message), !whole.awaitsBody else { return }
        recentThreads = recentThreads.map { $0.replacing(whole) }
        let shown = canonicalModel.selectedThread
        guard shown.messages.contains(where: { $0.id == messageID && $0.awaitsBody }) else { return }
        canonicalModel = canonicalModel.withMailboxLoadFailure(
            canonicalModel.mailboxLoadFailure, selectedThread: shown.replacing(whole)
        )
        reproject()
    }

    /// Drops the remembered conversations, when the accounts they came from changed.
    func forgetRecentThreads() {
        recentThreads.removeAll()
        listModels.removeAll()
    }

    private func publish(selectedThread thread: ThreadDetailModel) {
        dropHeldRefresh()
        canonicalModel = canonicalModel.withMailboxLoadFailure(
            canonicalModel.mailboxLoadFailure, selectedThread: thread
        )
        reproject()
        remember(thread)
    }

    private func remember(_ thread: ThreadDetailModel) {
        guard !thread.messages.isEmpty else { return }
        let ids = Set(thread.messages.map(\.id))
        recentThreads.removeAll { $0.messages.contains { ids.contains($0.id) } }
        recentThreads.append(thread)
        if recentThreads.count > Self.recentThreadCapacity {
            recentThreads.removeFirst(recentThreads.count - Self.recentThreadCapacity)
        }
    }

    func loadMore(selectedMessageID: String?, destination: PlainpostDestination = .allInboxes) async {
        let hasMore = destination == .sent ? model.hasMoreSentRows : model.hasMoreRows
        guard hasMore, !isLoadingMore, let loadMoreProvider else { return }
        // §7.1 item 6: load more until the page's rows show; page N should take as long as page 1.
        let loadedRows = destination == .sent ? model.sentRows.count : model.classicRows.count
        let page = InteractionSignposts.begin(.loadMorePage, "page=\(loadedRows / InboxProjectionRepository.pageSize + 1)")
        isLoadingMore = true
        defer { isLoadingMore = false }
        refreshGeneration &+= 1
        let generation = refreshGeneration
        dropHeldRefresh()
        let refreshedModel = await loadMoreProvider(selectedMessageID)
        guard !Task.isCancelled, refreshGeneration == generation else {
            InteractionSignposts.cancel(page)
            return
        }
        canonicalModel = retainingCachedRows(on: refreshedModel, selectedMessageID: selectedMessageID)
        reproject()
        let rows = destination == .sent ? model.sentRows.count : model.classicRows.count
        InteractionSignposts.endAfterCommit(page, "rows=\(rows)")
        remember(canonicalModel.selectedThread)
    }

    // MARK: Older mail (scroll past the window)

    /// Whether a `LoadOlderMail` call runs for the Inbox or Sent, and which list's last call brought nothing.
    @Published private(set) var olderPaging = OlderMailPaging()
    /// Loads the next page of a list's older mail (`force` for a tap) and reads the mailbox again with its window
    /// grown by a page; `answer` is the core's (`LoadOlderMailResult`: loaded, and shown when its pages weren't the
    /// list's filter's), nil when the call got none. The runtime sets it; nil loads nothing.
    var olderMailProvider: ((_ older: ListOlderMail, _ force: Bool, _ selectedMessageID: String?) async
        -> (model: InboxViewModel, answer: CoreAPIV1.LoadOlderMailResult?))?

    /// Whether `model`'s Inbox rows and older mail belong to the currently selected `listKey`.
    /// When a split tab switches to an uncached list, `listKey` changes at once while `shownListKey`
    /// stays on the previous list until its refresh lands.
    var showsCurrentInboxList: Bool {
        if listKey != nil || shownListKey != nil {
            return hasRefreshed && shownListKey == listKey
        }
        return true
    }

    /// The footer under the Inbox's (or Sent's) last row; nil while the list has a next page, is whole,
    /// or `model` still holds another split tab's rows while the newly chosen one loads.
    func olderMailFooter(destination: PlainpostDestination, isOffline: Bool) -> OlderMailFooter? {
        if destination != .sent, !showsCurrentInboxList { return nil }
        let hasMore = destination == .sent ? model.hasMoreSentRows : model.hasMoreRows
        return olderPaging.footer(model.olderMail(for: destination), hasMoreRows: hasMore, isOffline: isOffline)
    }

    /// What makes the footer ask again while it stays on screen: the list's rows before the host's filter (Unread
    /// only) and the calls that ended.
    func olderMailTrigger(destination: PlainpostDestination) -> OlderMailFooterTrigger {
        OlderMailFooterTrigger(
            listRows: destination == .sent ? model.sentRows.count : model.classicRows.count,
            endedCalls: olderPaging.endedCalls
        )
    }

    /// The list's last row showed (`force` false) or Try Again was tapped (`force` true): `OlderMailPaging` decides
    /// whether to ask the core; the mailbox read after the call shows what it brought.
    func loadOlderMail(
        force: Bool, isOffline: Bool, selectedMessageID: String?, destination: PlainpostDestination = .allInboxes,
        now: Date = Date()
    ) async {
        if destination != .sent, !showsCurrentInboxList { return }
        let hasMore = destination == .sent ? model.hasMoreSentRows : model.hasMoreRows
        let older = model.olderMail(for: destination)
        guard olderPaging.shouldLoad(older, hasMoreRows: hasMore, force: force, isOffline: isOffline, now: now),
              let older, let olderMailProvider else { return }
        // The list's rows before the host's filter: the core's step paged the list (`OlderMailPaging.finished`).
        let count = { [unowned self] in destination == .sent ? model.sentRows.count : model.classicRows.count }
        let before = count()
        let listKey = listKey
        olderPaging.started()
        refreshGeneration &+= 1
        let generation = refreshGeneration
        dropHeldRefresh()
        let (refreshedModel, answer) = await olderMailProvider(older, force, selectedMessageID)
        // A newer read (a mailbox-change refresh) supersedes this one and shows what the call brought, so the core's
        // answer alone decides whether it brought any.
        let current = !Task.isCancelled && refreshGeneration == generation && self.listKey == listKey
        if current {
            canonicalModel = retainingCachedRows(on: refreshedModel, selectedMessageID: selectedMessageID)
            reproject()
            if let listKey { listModels[listKey] = canonicalModel }
            showsList(listKey)
            remember(canonicalModel.selectedThread)
        }
        let after = self.listKey == listKey ? model.olderMail(for: destination) : nil
        olderPaging.finished(
            older.list, loaded: answer?.loaded, shown: answer?.shown, listGrew: current ? count() > before : nil,
            after: after
        )
    }

    private func retainingCachedRows(
        on refreshedModel: InboxViewModel, selectedMessageID: String?
    ) -> InboxViewModel {
        guard let failure = refreshedModel.mailboxLoadFailure,
              !canonicalModel.classicRows.isEmpty || !canonicalModel.sentRows.isEmpty else {
            return refreshedModel
        }
        let keepsSelectedThread = selectedMessageID.map { id in
            canonicalModel.selectedThread.messages.contains { $0.id == id }
        } ?? false
        return canonicalModel.withMailboxLoadFailure(
            failure,
            selectedThread: keepsSelectedThread
                ? canonicalModel.selectedThread
                : refreshedModel.selectedThread
        )
    }
}

private extension ThreadDetailModel {
    func contains(messageID: String) -> Bool {
        messages.contains { $0.id == messageID }
    }
}

extension ThreadDetailModel {
    /// The conversation with `message` in place of the copy that waits for its body.
    func replacing(_ message: ThreadMessageModel) -> ThreadDetailModel {
        guard let index = messages.firstIndex(where: { $0.id == message.id && $0.awaitsBody }) else { return self }
        var copy = self
        copy.messages[index] = message
        return copy
    }
}

final class EmailBodyRenderCache {
    typealias Renderer = (EmailBodyInput) -> RenderedEmailBody

    private struct Entry {
        let input: EmailBodyInput
        let renderedBody: RenderedEmailBody
    }

    private var entries: [String: Entry] = [:]
    private let renderer: Renderer

    init(renderer: @escaping Renderer = EmailBodyRenderer.render) {
        self.renderer = renderer
    }

    func renderedBody(messageID: String, input: EmailBodyInput) -> RenderedEmailBody {
        if let entry = entries[messageID], entry.input == input {
            return entry.renderedBody
        }

        let renderedBody = renderer(input)
        entries[messageID] = Entry(input: input, renderedBody: renderedBody)
        return renderedBody
    }

    func retain(messageIDs: Set<String>) {
        entries = entries.filter { messageIDs.contains($0.key) }
    }
}

actor DeferredEmailBodyRenderStore {
    static let shared = DeferredEmailBodyRenderStore()

    private let cache: RenderedBodyCache

    init(capacity: Int = 64) {
        cache = RenderedBodyCache(capacity: capacity)
    }

    /// The body already rendered for this exact input, read without waiting on the actor, so
    /// a message opened again shows its HTML on the first frame.
    nonisolated func cachedBody(messageID: String, input: EmailBodyInput) -> RenderedEmailBody? {
        cache.body(messageID: messageID, input: input)
    }

    func render(messageID: String, input: EmailBodyInput) -> RenderedEmailBody {
        if let body = cache.body(messageID: messageID, input: input) {
            return body
        }
        let body = EmailBodyRenderer.render(input)
        cache.insert(body, messageID: messageID, input: input)
        return body
    }
}

/// A small least-recently-used map of rendered bodies, safe to read from any thread.
final class RenderedBodyCache: @unchecked Sendable {
    private struct Entry {
        let input: EmailBodyInput
        let body: RenderedEmailBody
    }

    private let capacity: Int
    private let lock = NSLock()
    private var entries: [String: Entry] = [:]
    private var recency: [String] = []

    init(capacity: Int) {
        self.capacity = max(capacity, 1)
    }

    func body(messageID: String, input: EmailBodyInput) -> RenderedEmailBody? {
        lock.withLock {
            guard let entry = entries[messageID], entry.input == input else { return nil }
            touch(messageID)
            return entry.body
        }
    }

    func insert(_ body: RenderedEmailBody, messageID: String, input: EmailBodyInput) {
        lock.withLock {
            entries[messageID] = Entry(input: input, body: body)
            touch(messageID)
            while entries.count > capacity, let oldest = recency.first {
                recency.removeFirst()
                entries[oldest] = nil
            }
        }
    }

    private func touch(_ messageID: String) {
        recency.removeAll { $0 == messageID }
        recency.append(messageID)
    }
}

/// The last measured height of each message's HTML, so a message opened again lays out at
/// its size instead of growing from the placeholder height.
@MainActor
enum HTMLMessageHeightCache {
    private static var heights: [String: CGFloat] = [:]
    private static var recency: [String] = []
    private static let capacity = 128

    static func height(for messageID: String) -> CGFloat? {
        heights[messageID]
    }

    static func record(_ height: CGFloat, for messageID: String) {
        if heights.updateValue(height, forKey: messageID) == nil {
            recency.append(messageID)
            if recency.count > capacity {
                heights[recency.removeFirst()] = nil
            }
        }
    }
}
