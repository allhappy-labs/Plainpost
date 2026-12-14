import Observation
import PlainpostCore

/// The top rows of the splits beside the one the iPhone's Inbox shows (the previous and the next),
/// loaded before any drag on the split pill, so a drag shows the neighbour's real rows from its
/// first frame (`InboxSplitLiveSwipe`). They load when a split settles and again whenever the
/// splits, their counts or the mail change (a new `Key`); a load for an older key never lands.
@MainActor @Observable
final class InboxSplitPreviews {
    /// About one screenful.
    static let rowLimit = 15

    enum Page: Equatable, Sendable {
        /// Not read yet (or the read failed): a plain placeholder page.
        case loading
        /// The split's top rows; none shows the list's empty state.
        case rows([MessageRowModel])
    }

    /// What the previews were read for: another split shown, another set of tabs or counts, another
    /// account scope, Unread only turned on or off, or a mail change reads them again.
    struct Key: Hashable, Sendable {
        let shown: InboxSplitID
        let neighbours: [InboxSplitID]
        let account: AccountID?
        /// The tabs' unread counts, in tab order.
        let counts: [Int]
        /// The mail's revisions (the refresh bus, the snapshot's refreshes).
        let revision: [Int]
        /// The list is read for Unread only, as the split's own list would be (`mailboxQuery.unreadOnly`).
        let unreadOnly: Bool

        init(shown: InboxSplitID, tabs: [InboxSplitTab], account: AccountID?, revision: [Int], unreadOnly: Bool = false) {
            self.shown = shown
            let ids = tabs.map(\.id)
            neighbours = [-1, 1].compactMap { InboxSplitSwipe.neighbour(of: shown, step: $0, in: ids) }
            self.account = account
            counts = tabs.map(\.unreadCount)
            self.revision = revision
            self.unreadOnly = unreadOnly
        }
    }

    private(set) var pages: [InboxSplitID: Page] = [:]
    @ObservationIgnored private(set) var key: Key?
    @ObservationIgnored private var task: Task<Void, Never>?
    /// How long a read for the same split waits for the mail to settle: a sync can change the counts several times
    /// a second, and the rows shown meanwhile are a moment old at most.
    @ObservationIgnored var settleDelay: Duration = .milliseconds(300)

    func page(_ id: InboxSplitID) -> Page { pages[id] ?? .loading }

    /// Reads `key`'s neighbours' top rows with `read` (a split's first `rowLimit` rows), unless they
    /// were read for this key. The rows already shown for a split still beside the list stay until
    /// fresh ones land; another account's never do.
    func refresh(_ key: Key, read: @escaping @MainActor (InboxSplitID) async throws -> [MessageRowModel]) {
        guard key != self.key else { return }
        let accountChanged = self.key.map { $0.account != key.account } ?? false
        // Only the mail changed under the same split: the read waits a moment for it to settle.
        let delay = self.key.map { $0.shown == key.shown && !accountChanged } == true ? settleDelay : nil
        self.key = key
        task?.cancel()
        // The split just chosen keeps its page too: the list shows it until that split's own rows are in.
        let kept = accountChanged ? [:] : pages.filter { key.neighbours.contains($0.key) || $0.key == key.shown }
        if kept != pages { pages = kept }
        task = Task { [weak self] in
            if let delay {
                do { try await Task.sleep(for: delay) } catch { return }
            }
            for id in key.neighbours {
                let rows: [MessageRowModel]
                do {
                    rows = try await read(id)
                } catch {
                    continue
                }
                guard !Task.isCancelled, let self, self.key == key else { return }
                if pages[id] != .rows(rows) { pages[id] = .rows(rows) }
            }
        }
    }

    /// `rows` as the list would show them: without those an action in flight takes out of the Inbox, with the read and
    /// star changes it makes, and only the unread under Unread Only.
    static func visible(
        _ rows: [MessageRowModel], hiding overlays: [String: OptimisticMailboxOverlay], unreadOnly: Bool
    ) -> [MessageRowModel] {
        rows.compactMap { row in
            var row = row
            if let overlay = overlays[row.id] {
                guard !overlay.hidesRow else { return nil }
                row = row.replacing(isUnread: overlay.unreadOverride ?? row.isUnread)
                    .replacing(isFlagged: overlay.action.flaggedChange ?? row.isFlagged)
            }
            return !unreadOnly || row.isUnread ? row : nil
        }
    }

    /// What the Inbox list shows.
    struct ShownList: Equatable {
        let rows: [MessageRowModel]
        let isLoaded: Bool
    }

    /// What the Inbox list shows when its own `rows` are of `listShows` (nil: still reading) and the split chosen is
    /// `selected` (nil: no splits). Its own rows once they're the chosen split's; until then that split's `page`, read
    /// ahead for the drag, so a switch shows no blink of the last split's rows; with no page read, placeholders.
    static func listShowing(
        _ rows: [MessageRowModel], isLoaded: Bool, listShows: InboxSplitID?, selected: InboxSplitID?, page: Page?
    ) -> ShownList {
        guard let selected, listShows != selected else { return ShownList(rows: rows, isLoaded: isLoaded) }
        if case let .rows(pageRows) = page { return ShownList(rows: pageRows, isLoaded: true) }
        return ShownList(rows: [], isLoaded: false)
    }

    /// The pill isn't showing: nothing to preview.
    func clear() {
        task?.cancel()
        task = nil
        key = nil
        if !pages.isEmpty { pages = [:] }
    }
}
