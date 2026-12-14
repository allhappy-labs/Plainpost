import Foundation
#if canImport(UIKit)
import UIKit
#endif
import Combine
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostDB

/// One Inbox split tab: Important first, All (unless turned off), then the user's splits in
/// order, each with its unread conversation count.
struct InboxSplitTab: Identifiable, Equatable, Sendable {
    let id: InboxSplitID
    let title: String
    let unreadCount: Int

    /// The count shows only when it is above 0: "Important 162", "Updates".
    var displayCount: Int? { unreadCount > 0 ? unreadCount : nil }
}

/// One account's row in Settings › Inbox › Notifications.
struct InboxNotificationPolicyRow: Identifiable, Equatable, Sendable {
    static let header = "Notify me about"
    #if os(macOS)
    static let footer = "Important means mail in your Important split."
    #else
    @MainActor static var footer: String {
        footer(sortedOn: UIDevice.current.userInterfaceIdiom == .pad ? "this iPad" : "this iPhone")
    }
    #endif

    /// The note under the pickers where the device sorts Sync pushes itself.
    static func footer(sortedOn device: String) -> String {
        "Important means mail in your Important split. Sorted on \(device). Mail only AI would sort may still alert."
    }
    static let choices: [(policy: InboxNotificationPolicy, title: String)] = [
        (.important, "Important"), (.all, "All mail"), (.none, "None"),
    ]

    let accountID: AccountID
    /// The account's name, as the drawer shows it (its address when it has none).
    let title: String
    let address: String
    let policy: InboxNotificationPolicy

    var id: AccountID { accountID }

    /// The address under the name; nil when the title already is the address.
    var subtitle: String? { address == title ? nil : address }

    static func title(displayName: String, address: String) -> String {
        displayName.isEmpty ? address : displayName
    }

    func with(policy: InboxNotificationPolicy) -> InboxNotificationPolicyRow {
        InboxNotificationPolicyRow(accountID: accountID, title: title, address: address, policy: policy)
    }
}

/// A Move to Important / Move to Split: what moved, and the pin its Undo puts back.
struct SenderMove: Equatable {
    let title: String
    let address: String
    /// The sender's pin before the move; nil was no pin (Automatic).
    let previous: SenderSplitTarget?
}

/// The splits model Settings › Inbox edits, published: the Settings window can open before
/// any mail session exists and picks the model up when one does.
@MainActor
public final class InboxSplitsSource: ObservableObject {
    @Published public internal(set) var model: InboxSplitsModel?

    public init(model: InboxSplitsModel? = nil) {
        self.model = model
    }
}

/// The Inbox's split tabs (spec §5.7): the stored splits in order, their unread conversation
/// counts under the current account scope, and the per-sender overrides. Every write goes
/// to the store and then `didWrite` (which syncs it to the Sync Node at once and reloads the
/// mail lists). Without a store (previews) it shows Important alone.
@MainActor
public final class InboxSplitsModel: ObservableObject {
    nonisolated static let importantTitle = "Important"
    nonisolated static let allTitle = "All"
    /// Where this device keeps whether the All tab shows.
    nonisolated static let showsAllTabKey = "inboxSplits.showsAllTab"

    @Published private(set) var splits: [InboxSplit] = []
    @Published private(set) var tabs: [InboxSplitTab] = []
    /// Whether the All tab (the whole Inbox) shows after Important. On unless turned off in
    /// Settings › Inbox › Splits; per device (see `setShowsAllTab`).
    @Published private(set) var showsAllTab: Bool
    /// Senders pinned to Important or a split, by `EmailAddress.normalized` address.
    @Published private(set) var overrides: [String: SenderSplitTarget] = [:]
    /// Every label, read with the splits so a render never reads the store.
    @Published private(set) var cachedLabels: [MailLabelDefinition] = []
    /// Each account's new-mail alert policy (Settings › Inbox › Notifications).
    @Published private(set) var notificationPolicies: [InboxNotificationPolicyRow] = []
    /// The filter splits' `query:` values the core's grammar can't read (they match nothing).
    @Published private(set) var unreadableQueries: Set<String> = []
    /// Given what the notification extension sorts Sync pushes by, each time it changes (the
    /// iPhone saves it for the extension).
    var publishNotificationFilter: (@MainActor (NotificationMailFilterRecord) -> Void)?
    /// The filter the last read made, handed to `publishNotificationFilter` when it changed;
    /// the writer decides when it is saved.
    private var notificationFilter: NotificationMailFilterRecord?
    /// Where a sender move's Undo goes: a host kind on the session's undo ledger, with its toast. The session sets it.
    weak var undoLedger: UndoLedger?
    /// The session connects the store after it is built: a page that opens first (a relaunch
    /// on Choose your splits) waits for this.
    @Published private(set) var isConnected = false
    /// The newest read answered; false after one that failed, so nobody acts on stale splits.
    private(set) var lastReadSucceeded = false
    private var store: SQLiteMailStore?
    private var didWrite: @MainActor () -> Void
    private var lastAccountFilter: MailboxAccountFilter = .all
    private var lastOverlays: [String: OptimisticMailboxOverlay] = [:]
    private var generation = 0
    private var reloadTask: Task<Void, Never>?
    private var reloadCount = 0
    private let now: () -> Date
    private let defaults: UserDefaults
    /// The last read's counts, so turning All on or off redraws the tabs without a read.
    private var counts: [InboxSplitID: Int] = [:]

    init(
        store: SQLiteMailStore? = nil, now: @escaping () -> Date = Date.init, defaults: UserDefaults = .standard,
        didWrite: @escaping @MainActor () -> Void = {}
    ) {
        self.store = store
        self.isConnected = store != nil
        self.now = now
        self.defaults = defaults
        self.didWrite = didWrite
        showsAllTab = defaults.object(forKey: Self.showsAllTabKey) as? Bool ?? true
        tabs = Self.tabs(splits: [], counts: [:], showsAllTab: showsAllTab)
    }

    /// The runtime's store and what follows a write; the session is built before it.
    func connect(store: SQLiteMailStore, didWrite: @escaping @MainActor () -> Void) {
        self.store = store
        self.didWrite = didWrite
        isConnected = true
    }

    /// Reads the splits and their counts again, off the main thread; the newest read wins.
    /// Called after every mail list refresh, so a sync, a remote split edit or a read state
    /// change shows on the tabs too.
    func reload(accountFilter: MailboxAccountFilter, overlays: [String: OptimisticMailboxOverlay] = [:]) {
        reloadCount += 1
        reloadTask = Task { await load(accountFilter: accountFilter, overlays: overlays) }
    }

    /// Waits for the newest `reload` to land, including one started while waiting.
    func settled() async {
        while true {
            let count = reloadCount
            await reloadTask?.value
            if count == reloadCount { return }
        }
    }

    /// `overlays` are the pending optimistic changes (an Undo window): the counts follow them
    /// per conversation, as the drawer's count does.
    func load(accountFilter: MailboxAccountFilter, overlays: [String: OptimisticMailboxOverlay] = [:]) async {
        lastAccountFilter = accountFilter
        lastOverlays = overlays
        var overlay = InboxSplitCountOverlay()
        for (id, change) in overlays {
            if change.hidesRow {
                overlay.hidden.insert(MessageID(id))
            } else if let unread = change.unreadOverride {
                overlay.seen[MessageID(id)] = !unread
            }
        }
        guard let store else { return }
        generation += 1
        let current = generation
        let read = await Task.detached(priority: .userInitiated) { () -> Loaded? in
            guard let splits = try? store.inboxSplits(),
                  let counts = try? store.inboxSplitUnreadConversationCounts(accountFilter: accountFilter, query: "", overlay: overlay),
                  let overrides = try? store.senderSplitOverrides()
            else { return nil }
            let labels = (try? store.mailLabels(effectiveFor: nil)) ?? []
            let policies = store.accounts.map { account in
                InboxNotificationPolicyRow(
                    accountID: account.id,
                    title: InboxNotificationPolicyRow.title(displayName: account.displayName, address: account.email.rawValue),
                    address: account.email.rawValue,
                    policy: (try? store.inboxNotificationPolicy(accountID: account.id)) ?? .default
                )
            }
            // The extension's record from the core (P5-T2a); a failed read keeps the last one.
            let filter = try? NotificationMailFilterRecord.current(
                store: store, policies: policies.map { (address: $0.address, policy: $0.policy) }
            )
            // A query criterion the core's grammar can't read matches nothing; Settings says so.
            let queries = Set(splits.flatMap { split -> [String] in
                guard case .filter(let criteria) = split.source else { return [] }
                return criteria.filter { $0.field == .query }.map(\.value)
            })
            let unreadable = Set(queries.filter { !((try? store.searchQueryParses($0)) ?? true) })
            return Loaded(
                splits: splits, counts: counts, overrides: overrides, labels: labels, policies: policies,
                notificationFilter: filter, unreadableQueries: unreadable
            )
        }.value
        guard current == generation else { return }
        lastReadSucceeded = read != nil
        guard let read else { return }
        publish(read)
    }

    // MARK: - Writes

    func save(_ split: InboxSplit) throws {
        try requireStore().saveInboxSplit(split)
        wrote()
    }

    func delete(_ id: InboxSplitID) throws {
        try requireStore().deleteInboxSplit(id: id)
        wrote()
    }

    /// Moves a split to `toIndex` among the splits (Important isn't one; it stays first).
    func move(_ id: InboxSplitID, toIndex: Int) throws {
        try requireStore().moveInboxSplit(id: id, toIndex: toIndex, now: now())
        wrote()
    }

    /// The split library's choices (onboarding, Settings): `InboxSplitCatalog.splits(applying:…)`.
    func apply(choices: Set<InboxSplitID>) throws {
        try requireStore().applyInboxSplitChoices(choices, now: now())
        wrote()
    }

    /// The sender's override, if its target still exists: one naming a removed split is
    /// ignored by the plan, so it shows none.
    func override(for address: String) -> SenderSplitTarget? {
        guard let target = overrides[EmailAddress.normalized(address)] else { return nil }
        if case .split(let id) = target, !splits.contains(where: { $0.id == id }) { return nil }
        return target
    }

    /// Pins the sender to Important or a split; nil clears the pin.
    func setOverride(_ target: SenderSplitTarget?, for address: String) throws {
        let store = try requireStore()
        if let target {
            try store.setSenderSplitOverride(address: address, target: target, now: now())
        } else {
            try store.clearSenderSplitOverride(address: address)
        }
        wrote()
    }

    /// Hands the current filter in again (the app came to the foreground): a save that failed,
    /// or a keychain another runtime wrote, gets it once more.
    func republishNotificationFilter() {
        guard let notificationFilter else { return }
        publishNotificationFilter?(notificationFilter)
    }

    /// Which of the account's new mail alerts on this device. Local to the device: it's about
    /// this device's alerts, so it doesn't sync.
    func setNotificationPolicy(_ policy: InboxNotificationPolicy, accountID: AccountID) throws {
        try requireStore().setInboxNotificationPolicy(policy, accountID: accountID)
        notificationPolicies = notificationPolicies.map { row in
            row.accountID == accountID ? row.with(policy: policy) : row
        }
        reload(accountFilter: lastAccountFilter, overlays: lastOverlays)
    }

    /// Onboarding's one choice for every account on this Mac.
    func setNotificationPolicyForEveryAccount(_ policy: InboxNotificationPolicy) throws {
        let store = try requireStore()
        for account in store.accounts {
            try store.setInboxNotificationPolicy(policy, accountID: account.id)
        }
        notificationPolicies = notificationPolicies.map { $0.with(policy: policy) }
        reload(accountFilter: lastAccountFilter, overlays: lastOverlays)
    }

    /// The policy every account shares; nil when they differ or there is no account.
    func sharedNotificationPolicy() -> InboxNotificationPolicy? {
        guard let store else { return nil }
        let policies = Set(store.accounts.map { (try? store.inboxNotificationPolicy(accountID: $0.id)) ?? .default })
        return policies.count == 1 ? policies.first : nil
    }

    /// Move to Important / Move to Split (⌘K, "…", the contact pane): pins the sender (nil
    /// clears the pin) and puts its Undo on the ledger, with the toast, whose title it returns.
    @discardableResult
    func moveSender(_ address: String, to target: SenderSplitTarget?) throws -> String {
        // The stored pin, not the published one: that trails a write by a reload.
        let store = try requireStore()
        let previous = try store.senderSplitOverride(address: address)?.target
        try setOverride(target, for: address)
        let title = target.flatMap { target in
            target == .important ? nil : (tabs.first { $0.id == target.splitID }?.title
                ?? splits.first { $0.id == target.splitID }?.title)
        }
        let toast = SenderSplitMoves.toast(address: EmailAddress.normalized(address), target: target, title: title)
        let move = SenderMove(title: toast, address: address, previous: previous)
        // Undo needs only the move, so it stays on the stack its ten minutes.
        undoLedger?.registerHost(UndoLedger.HostAction(kind: .splitMove) { [weak self] in
            guard let self else { return false }
            do {
                try self.undoMove(move)
                return true
            } catch {
                self.undoLedger?.reportFailure(SplitLibraryModel.message(for: error))
                return false
            }
        }, title: toast, toast: MailUndoToastModel(title: toast))
        return toast
    }

    /// A move's Undo (its toast, or Z while it is the newest entry): puts the sender's previous pin back.
    func undoMove(_ move: SenderMove) throws {
        try setOverride(move.previous, for: move.address)
    }

    /// Shows or hides the All tab. A display choice on this device, kept in its defaults: the
    /// splits sync one record per split, with nowhere for a setting about every split.
    func setShowsAllTab(_ isOn: Bool) {
        defaults.set(isOn, forKey: Self.showsAllTabKey)
        guard showsAllTab != isOn else { return }
        showsAllTab = isOn
        let tabs = Self.tabs(splits: splits, counts: counts, showsAllTab: isOn)
        if self.tabs != tabs { self.tabs = tabs }
    }

    // MARK: - Library

    /// The stored splits now; the published ones trail a write by a reload. The library
    /// places a new split among these.
    func currentSplits() -> [InboxSplit] {
        guard let store, let stored = try? store.inboxSplits() else { return splits }
        return stored
    }

    /// Every label: a filter's Label condition can name any; the library offers the Smart
    /// Inbox ones. The cached read from the last reload (every write reloads).
    func labels() -> [MailLabelDefinition] {
        cachedLabels
    }

    /// A new Smart Inbox label for every account, from the library's "New label…". It syncs
    /// (`mail_label.v1`) along with the split saved after it.
    func createSmartLabel(title: String, description: String) throws -> MailLabelDefinition {
        let date = now()
        let label = try MailLabelDefinition.validated(
            id: "label_\(UUID().uuidString.lowercased())", title: title, description: description,
            isSmartInboxEnabled: true, scope: .allAccounts, createdAt: date, updatedAt: date
        )
        try requireStore().saveMailLabel(label)
        wrote()
        return label
    }

    var currentDate: Date { now() }

    // MARK: - Tabs

    /// The tab `offset` places from `id` (Tab +1, ⇧Tab −1), wrapping at both ends. A tab no
    /// longer listed counts as Important.
    func tab(after id: InboxSplitID, offset: Int) -> InboxSplitID {
        let ids = tabs.map(\.id)
        guard !ids.isEmpty else { return .important }
        let index = ids.firstIndex(of: id) ?? 0
        let count = ids.count
        return ids[((index + offset) % count + count) % count]
    }

    /// Whether `id` is still one of the tabs.
    func hasTab(_ id: InboxSplitID) -> Bool {
        id == .important || (id == .all && showsAllTab) || splits.contains { $0.id == id }
    }

    /// The tabs a sender can be pinned to (Move to Important, Move to Split): every tab but All,
    /// which shows every split's mail.
    var pinTargets: [InboxSplitTab] {
        tabs.filter { $0.id != .all }
    }

    /// The tab bar: Important, All while it shows, then the splits in order, with their counts.
    nonisolated static func tabs(
        splits: [InboxSplit], counts: [InboxSplitID: Int], showsAllTab: Bool
    ) -> [InboxSplitTab] {
        [InboxSplitTab(id: .important, title: importantTitle, unreadCount: counts[.important] ?? 0)]
            + (showsAllTab ? [InboxSplitTab(id: .all, title: allTitle, unreadCount: counts[.all] ?? 0)] : [])
            + splits.map { InboxSplitTab(id: $0.id, title: $0.title, unreadCount: counts[$0.id] ?? 0) }
    }

    func title(of id: InboxSplitID) -> String? {
        tabs.first { $0.id == id }?.title
    }

    // MARK: - Private

    private struct Loaded: Sendable {
        let splits: [InboxSplit]
        let counts: [InboxSplitID: Int]
        let overrides: [SenderSplitOverride]
        let labels: [MailLabelDefinition]
        let policies: [InboxNotificationPolicyRow]
        let notificationFilter: NotificationMailFilterRecord?
        let unreadableQueries: Set<String>
    }

    private func publish(_ read: Loaded) {
        counts = read.counts
        let tabs = Self.tabs(splits: read.splits, counts: read.counts, showsAllTab: showsAllTab)
        if splits != read.splits { splits = read.splits }
        if self.tabs != tabs { self.tabs = tabs }
        let overrides = Dictionary(read.overrides.map { ($0.address, $0.target) }, uniquingKeysWith: { _, last in last })
        if self.overrides != overrides { self.overrides = overrides }
        if cachedLabels != read.labels {
            // The labels' hues first, so the views redrawn for the new labels read them.
            MailLabelTint.assign(
                primary: read.labels.filter(\.isSmartInboxEnabled).map(\.title),
                others: read.labels.map(\.title)
            )
            cachedLabels = read.labels
        }
        if notificationPolicies != read.policies { notificationPolicies = read.policies }
        if unreadableQueries != read.unreadableQueries { unreadableQueries = read.unreadableQueries }
        if let filter = read.notificationFilter, filter != notificationFilter {
            notificationFilter = filter
            publishNotificationFilter?(filter)
        }
    }

    /// The split as it is saved, or why the core refuses it (`ValidateInboxSplit`).
    func validated(_ split: InboxSplit) throws -> InboxSplit {
        try requireStore().validatedInboxSplit(split, now: now())
    }

    private func requireStore() throws -> SQLiteMailStore {
        guard let store else { throw PlainpostError.validationFailed("Splits aren't available here.") }
        return store
    }

    /// A write shows at once: the tabs reload here, and `didWrite` syncs it and reloads the
    /// mail lists.
    private func wrote() {
        reload(accountFilter: lastAccountFilter, overlays: lastOverlays)
        didWrite()
    }
}
