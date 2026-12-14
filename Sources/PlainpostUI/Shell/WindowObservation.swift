import Combine
import PlainpostCore
import SwiftUI

// The Mac window (`PlainpostRootView`) observes only what it draws (#47). Each `@Published` write of an object it
// observes re-runs the whole window, 12-25 ms with 2,000 rows; an archive set off four such passes after the one that
// showed it (split counts, the Contact pane's mail, the store's change signal, the label menus' reset), and every
// keystroke in search one more. The objects below let the window keep a model without observing it, or observe just
// the part it draws; the views that show the rest observe it themselves.

/// Keeps `value` for the view's life without observing it: a `@StateObject` that never publishes, so the object is
/// made once (lazily, on install) and its own changes re-run only the views that observe it.
@MainActor
final class Unobserved<Value: AnyObject>: ObservableObject {
    let value: Value
    init(_ value: Value) { self.value = value }
}

/// What the window draws from the splits: their ids and titles, the sender pins, the labels, whether a store is
/// connected. Not the unread counts, which only the split tabs show (`SplitTabsObserver`), so a
/// count change after an archive doesn't re-run the window.
@MainActor
final class InboxSplitsWindowObservation: ObservableObject {
    private var subscriptions: Set<AnyCancellable> = []

    init(_ splits: InboxSplitsModel) {
        let titles = splits.$tabs.map { $0.map(SplitTabTitle.init) }.removeDuplicates().dropFirst()
        Publishers.MergeMany(
            titles.map { _ in () }.eraseToAnyPublisher(),
            splits.$splits.removeDuplicates().dropFirst().map { _ in () }.eraseToAnyPublisher(),
            splits.$overrides.removeDuplicates().dropFirst().map { _ in () }.eraseToAnyPublisher(),
            splits.$cachedLabels.removeDuplicates().dropFirst().map { _ in () }.eraseToAnyPublisher(),
            splits.$isConnected.removeDuplicates().dropFirst().map { _ in () }.eraseToAnyPublisher()
        )
        .sink { [weak self] in self?.objectWillChange.send() }
        .store(in: &subscriptions)
    }

    private struct SplitTabTitle: Equatable {
        let id: InboxSplitID
        let title: String
        init(_ tab: InboxSplitTab) { id = tab.id; title = tab.title }
    }
}

/// What the window draws from search: whether its results show (the context column and the Contact slot follow them)
/// and the selected result's message (the Contact pane's sender). Not the query, rows or suggestions, which change on
/// every keystroke and only search's own views show.
@MainActor
final class MailSearchWindowObservation: ObservableObject {
    @Published private(set) var showsResults: Bool
    @Published private(set) var selectedMessageID: MessageID?
    private var subscriptions: Set<AnyCancellable> = []

    init(_ search: MailSearchViewModel) {
        showsResults = MailContextColumn.searchShowsResults(search.state)
        selectedMessageID = search.selectedMessageID
        // `$x` sends the new value before it is stored, so each read here uses the sent values, not `search`'s.
        search.$state.map(MailContextColumn.searchShowsResults).removeDuplicates().dropFirst()
            .sink { [weak self] in self?.showsResults = $0 }
            .store(in: &subscriptions)
        search.$selectedHitID.combineLatest(search.$rows)
            .map { [weak search] id, rows -> MessageID? in
                guard let search, let id, let hit = rows.first(where: { $0.id == id }) else { return nil }
                return search.messageToOpen(for: hit)
            }
            .removeDuplicates().dropFirst()
            .sink { [weak self] in self?.selectedMessageID = $0 }
            .store(in: &subscriptions)
    }
}

/// The split tabs' counts, observed here rather than by the window: `content` gets the tabs as they are now.
struct SplitTabsObserver<Content: View>: View {
    @ObservedObject var splits: InboxSplitsModel
    @ViewBuilder let content: ([InboxSplitTab]) -> Content

    var body: some View { content(splits.tabs) }
}

/// The window's reactions to the store's change signal and the refresh bus, observed here rather than by the
/// window: a signal re-runs this modifier (its `onChange` and `task(id:)`), not the window around it.
struct MailRefreshObservers: ViewModifier {
    @ObservedObject var storeChanges: MailStoreChangeMonitor
    @ObservedObject var refreshBus: MailboxRefreshBus
    /// The open folder's (or Starred's, Done's…) rows load for this, and again on every bus move.
    let rowsSource: FolderRowsModel.Source?
    let accountInboxSplit: InboxSplitID?
    let mailboxChanged: () -> Void
    let refreshed: () -> Void
    let reloadStarredCount: () async -> Void
    let loadRows: () async -> Void

    func body(content: Content) -> some View {
        content
            .onChange(of: storeChanges.mailboxRevision) { _, _ in mailboxChanged() }
            .onChange(of: refreshBus.revision) { _, _ in refreshed() }
            // Starred's sidebar count, fresh on every mailbox change.
            .task(id: refreshBus.revision) { await reloadStarredCount() }
            .task(id: FolderListLoadKey(
                source: rowsSource, split: accountInboxSplit, refreshRevision: refreshBus.revision
            )) { await loadRows() }
    }
}

/// When the open folder's list reloads: on choosing it and on every mailbox change.
struct FolderListLoadKey: Equatable {
    var source: FolderRowsModel.Source?
    /// An account's Inbox read as a split tab: another tab reloads it.
    var split: InboxSplitID?
    var refreshRevision: Int
}

/// Reports a model's one-shot event (an id that changes when a new one arrives) without the window observing the
/// model: only this modifier re-runs when the model publishes.
struct ObservedEventReader<Model: ObservableObject, Event: Equatable>: ViewModifier {
    @ObservedObject var model: Model
    let event: (Model) -> Event
    let changed: () -> Void

    func body(content: Content) -> some View {
        content.onChange(of: event(model)) { _, _ in changed() }
    }
}

#if os(macOS)
/// The Contact pane's conversations and attachments, for the sender and scope they were read for. The window keeps it
/// without observing it; `ContactActivityLoader` observes it, so a load that lands re-runs only the right panel.
@MainActor
final class ContactActivityStore: ObservableObject {
    @Published fileprivate(set) var loaded: (key: ContactActivityKey, activity: ContactActivity)?
}

/// Loads the Contact pane's mail for `key` into `store`, again when the sender, the scope or the mailbox changes,
/// and hands `content` what was last read.
struct ContactActivityLoader<Content: View>: View {
    let key: ContactActivityKey?
    @ObservedObject var store: ContactActivityStore
    @ObservedObject var refreshBus: MailboxRefreshBus
    let load: (ContactActivityKey) async -> ContactActivity
    @ViewBuilder let content: ((key: ContactActivityKey, activity: ContactActivity)?) -> Content

    var body: some View {
        content(store.loaded)
            .task(id: key.map { ContactActivityLoad(key: $0, refreshRevision: refreshBus.revision) }) {
                guard let key else { return }
                let activity = await load(key)
                guard !Task.isCancelled else { return }
                store.loaded = (key, activity)
            }
    }
}
#endif

/// What the window draws from the held changes (agent-actions #71): their waiting count, on the rail's Agent
/// Approvals badge and the Pending tab. Not the cards, outcomes or progress, which only the approvals work area shows.
@MainActor
final class HeldChangesWindowObservation: ObservableObject {
    @Published private(set) var pendingCount: Int
    private var subscriptions: Set<AnyCancellable> = []

    init(_ model: HeldChangesModel) {
        pendingCount = model.pendingCount
        // `$rows` sends the new rows before they are stored: the count is read from what it sent.
        model.$rows.map { HeldChangesModel.pendingCount($0, now: Date()) }
            .removeDuplicates().dropFirst()
            .sink { [weak self] in self?.pendingCount = $0 }
            .store(in: &subscriptions)
    }
}
