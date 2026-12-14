import Combine
import Foundation
import PlainpostCore
import PlainpostDB

/// One piece of background mail work a surface lists: Smart Inbox sorting, a sync in
/// progress, or a sync that failed.
struct MailActivity: Equatable, Identifiable {
    enum Kind: Equatable { case smartInbox, sync, syncFailure }
    let id: String
    let kind: Kind
    /// "Sorting Smart Inbox", "Syncing mail", "Couldn't sync".
    let title: String
    /// "1,995 left", or the failure's text.
    let detail: String?
    let fraction: Double?
    /// Shows Retry, which calls `retrySync()`.
    let retry: Bool
    /// A sync's counted progress (messages downloaded of the total), when it reports one; the
    /// hint strip's status line sums it (`InboxStatusLine`).
    var progress: MailActivityProgress? = nil
    /// The account a service sync runs for (`serviceSync`); nil for the others.
    var accountID: AccountID? = nil
    /// The account's first sync: the split Inbox shows skeleton rows while it runs.
    var isFirstSync = false
    /// A history backfill: older mail downloading for a mailbox (`SyncActivity.history`).
    var isHistory = false
    /// What the sync does, by mailbox, for the status line: "Downloading Sent Mail · 200 of
    /// 808", "Checking Inbox…" (`SyncStatusPresentation.activityLine`).
    var statusLine: String? = nil
    /// A failure the core's health reports: the fix is in the account's Settings.
    var opensSettings = false
}

/// How far a sync has got: `completed` of `total` messages.
struct MailActivityProgress: Equatable, Sendable {
    let completed: Int
    let total: Int

    /// The counted steps of an account sync (`downloading`, `syncingMailbox`) with a total
    /// above 0; nil for the steps that count nothing.
    init?(_ progress: IMAPSyncProgress?) {
        switch progress {
        case let .downloading(completed, total)?, let .syncingMailbox(_, _, completed, total)?:
            guard total > 0 else { return nil }
            self.init(completed: completed, total: total)
        default:
            return nil
        }
    }

    init(completed: Int, total: Int) {
        self.completed = completed
        self.total = total
    }
}

extension MailActivity {
    static let hostSyncFailureID = "host-sync-failure"
    /// The prefix of a health failure's id (`healthFailure`): "sync-health-<account>".
    static let healthFailureIDPrefix = "sync-health-"

    /// The Activity row's one line: "Sorting Smart Inbox · 1,995 left",
    /// "Syncing me@example.com · INBOX · 10 of 40", "Couldn't sync".
    var line: String {
        detail.map { "\(title) · \($0)" } ?? title
    }

    /// What a mailbox list's failure line says: the failure's own message, else the title.
    var failureMessage: String {
        detail ?? title
    }

    /// The host app's own sync of one account (the iPhone's Direct sync).
    static func hostSync(accountTitle: String, detail: String?, fraction: Double?) -> MailActivity {
        MailActivity(id: "host-sync", kind: .sync, title: "Syncing \(accountTitle)",
                     detail: detail, fraction: fraction, retry: false)
    }

    /// A sync the service runs (the Mac's first sync, a mirror bootstrap), from what it records
    /// in the store (`SQLiteMailStore.accountSyncProgress`).
    static func serviceSync(_ sync: AccountSyncProgress, accountTitle: String?, locale: Locale = .current) -> MailActivity {
        let progress = zip2(sync.completed, sync.total).map { MailActivityProgress(completed: $0, total: $1) }
        let line = SyncStatusPresentation.activityLine(sync, locale: locale)
        return MailActivity(
            id: "service-sync-\(sync.accountID.rawValue)", kind: .sync,
            title: accountTitle.map { "Syncing \($0)" } ?? "Syncing mail",
            detail: line ?? progress.map { "\($0.completed.formatted(.number.locale(locale))) of \($0.total.formatted(.number.locale(locale)))" },
            fraction: progress.map { Double($0.completed) / Double(max($0.total, 1)) }, retry: false,
            progress: progress, accountID: sync.accountID, isFirstSync: sync.isFirstSync,
            isHistory: sync.activity == .history, statusLine: line
        )
    }

    /// A failure the core's sync health reports (`SyncStatusPresentation.problem`): it stays
    /// until the account syncs again, however the sync was started.
    static func healthFailure(_ problem: SyncStatusPresentation.Problem) -> MailActivity {
        MailActivity(
            id: healthFailureIDPrefix + problem.accountID.rawValue, kind: .syncFailure, title: problem.title,
            detail: problem.message, fraction: nil, retry: true, accountID: problem.accountID,
            opensSettings: problem.opensSettings
        )
    }

    private static func zip2(_ a: Int?, _ b: Int?) -> (Int, Int)? {
        guard let a, let b else { return nil }
        return (a, b)
    }

    static func hostSyncFailure(accountTitle: String, message: String) -> MailActivity {
        MailActivity(id: hostSyncFailureID, kind: .syncFailure, title: "Couldn't sync \(accountTitle)",
                     detail: message, fraction: nil, retry: true)
    }

    /// The Retry button's accessibility identifier in `list`: the first retryable row keeps
    /// the plain `mailboxes.activity.retry`; any other adds its id, so two failures shown
    /// together never share one.
    func retryAccessibilityIdentifier(in list: [MailActivity]) -> String {
        list.first(where: \.retry)?.id == id ? "mailboxes.activity.retry" : "mailboxes.activity.retry.\(id)"
    }
}

/// Keeps a mail surface current while it's on screen: the refresh wiring PlainpostRootView
/// used to hold in `.task` and `.onChange` modifiers, and the list of background activity.
/// A view runs `attach()` from a `.task`, so it lives exactly as long as the view.
@MainActor
final class MailActivityCoordinator: ObservableObject {
    @Published private(set) var activities: [MailActivity]
    var smartInboxEnabled = true { didSet { recomputeActivities() } }
    /// Sync work the host app runs itself (the iPhone's Direct sync), listed with this
    /// surface's own activity. Empty on macOS.
    var hostActivities: [MailActivity] = [] {
        didSet {
            // The host's sync (the iPhone's pull) ended.
            if oldValue.contains(where: { $0.kind == .sync }), !hostActivities.contains(where: { $0.kind == .sync }) {
                userRefreshEndedAt = now()
            }
            recomputeActivities()
            // A host sync that ended (or failed) reads the core's health now, so its failure shows
            // with the core's reason at once.
            if hostActivities != oldValue { attachedDirectoryWork?.enqueue(.activity) }
        }
    }
    /// The locale Smart Inbox activity is formatted for. Settable so a view can keep it
    /// matched to its environment.
    var locale: Locale
    /// The last step of `attach()`'s bootstrap. Settable so a view can connect it once its
    /// own state exists.
    var refreshSmartInbox: @MainActor () async -> Void
    /// The service's syncs as it records them (`SQLiteMailStore.accountSyncProgress`), read off
    /// the main thread with each activity refresh; none without a store (previews).
    var serviceSyncProgress: (@Sendable () -> [AccountSyncProgress])? {
        didSet { if serviceSyncProgress == nil { serviceActivities = [] } }
    }
    /// The service syncs `serviceSyncProgress` read last.
    private var serviceActivities: [MailActivity] = [] {
        didSet { if serviceActivities != oldValue { recomputeActivities() } }
    }
    /// Each account's sync health as the core keeps it (`SQLiteMailStore.accountSyncHealth`),
    /// read with the service syncs; nil from it: the read failed (nothing changes); none without a
    /// store (previews).
    var serviceSyncHealth: (@Sendable () -> [AccountSyncHealth]?)? {
        didSet { if serviceSyncHealth == nil { healthActivities = [] } }
    }
    /// The failures `serviceSyncHealth` read last.
    private var healthActivities: [MailActivity] = [] {
        didSet { if healthActivities != oldValue { recomputeActivities() } }
    }
    /// Posts and withdraws the sync-failure notifications from the health read; nil: none
    /// (tests, previews).
    var syncFailureAlerts: SyncFailureAlerts?
    /// The quiet line after the user's own refresh (Sync now, a pull) while the core retries a
    /// transient failure: "Offline · Plainpost will retry". No failure row and no alert for it.
    @Published private(set) var retryNote: String?
    /// When the user's last refresh ended; the retry note shows for `retryNoteWindow` after it.
    private var userRefreshEndedAt: Date?
    static let retryNoteWindow: TimeInterval = 120
    /// Runs in the bootstrap once the approval queue has loaded, before `refreshSmartInbox`.
    var didRefreshApprovals: @MainActor () -> Void = {}
    /// Runs after each snapshot refresh, so what's derived from the same mail (the session's
    /// mailbox directory) follows it.
    var didRefreshSnapshot: @MainActor () async -> Void = {}
    /// Fences an admitted directory read as soon as its source becomes dirty.
    var didInvalidateSnapshot: @MainActor () -> Void = {}

    private var attachedWork: RefreshWork?
    /// The Mailboxes surface's own lane in the same attachment: the folder directory and the
    /// activity list. While the main worker runs a long step (the bootstrap's Smart Inbox
    /// run) a Mailboxes screen still loads its folders, and the run's progress still shows.
    private var attachedDirectoryWork: RefreshWork?
    /// True while the main worker awaits the bootstrap's Smart Inbox run, so its follow-up
    /// directory load would wait for the whole run.
    private var smartInboxRunInProgress = false
    /// True while the lane's directory load runs; a fence during it discards that load.
    private var directoryLoadInFlight = false
    private let refreshBus: MailboxRefreshBus
    private let inboxSnapshot: InboxViewModelSnapshotStore
    private let approvalQueue: ApprovalQueueViewModel
    /// Refreshed with the send queue, on the same signal (agent-actions #71).
    private let heldChanges: HeldChangesModel?
    private let nodeStatus: NodeMailModeStatusModel
    private let accountSetup: AccountSetupViewModel
    private let storeChanges: MailStoreChangeMonitor
    private let smartInbox: SmartInboxActivityCoordinator
    private let maintenance: MailMaintenanceViewModel
    private let selectedMessageID: @MainActor () -> String?
    private let invalidateSnapshot: @MainActor () -> Void
    private let refreshSearchMailboxes: @MainActor (Bool) async -> Void

    init(
        refreshBus: MailboxRefreshBus,
        inboxSnapshot: InboxViewModelSnapshotStore,
        approvalQueue: ApprovalQueueViewModel,
        heldChanges: HeldChangesModel? = nil,
        nodeStatus: NodeMailModeStatusModel,
        accountSetup: AccountSetupViewModel,
        storeChanges: MailStoreChangeMonitor,
        smartInbox: SmartInboxActivityCoordinator,
        maintenance: MailMaintenanceViewModel,
        selectedMessageID: @escaping @MainActor () -> String?,
        invalidateSnapshot: @escaping @MainActor () -> Void,
        refreshSearchMailboxes: @escaping @MainActor (Bool) async -> Void,
        refreshSmartInbox: @escaping @MainActor () async -> Void,
        locale: Locale
    ) {
        self.refreshBus = refreshBus
        self.inboxSnapshot = inboxSnapshot
        self.approvalQueue = approvalQueue
        self.heldChanges = heldChanges
        self.nodeStatus = nodeStatus
        self.accountSetup = accountSetup
        self.storeChanges = storeChanges
        self.smartInbox = smartInbox
        self.maintenance = maintenance
        self.selectedMessageID = selectedMessageID
        self.invalidateSnapshot = invalidateSnapshot
        self.refreshSearchMailboxes = refreshSearchMailboxes
        self.refreshSmartInbox = refreshSmartInbox
        self.locale = locale
        self.activities = Self.activities(
            smartInbox: smartInboxEnabled ? smartInbox.presentation : nil,
            syncState: maintenance.syncState,
            isSyncing: maintenance.isSyncing,
            locale: locale
        )
    }

    /// The calling view task owns the worker and joins every admitted dependency on
    /// cancellation. Synchronous subscriptions merge dirty domains without losing a
    /// final revision while the worker is suspended; the stream is only a bounded wakeup.
    func attach() async {
        // SwiftUI can start a replacement view task before the cancelled task has
        // joined a non-cancellable read. Its successor must wait for that join.
        while let previous = attachedWork {
            await previous.waitUntilFinished()
            guard !Task.isCancelled else { return }
        }
        guard !Task.isCancelled else { return }
        let work = RefreshWork()
        attachedWork = work
        let directoryWork = RefreshWork()
        attachedDirectoryWork = directoryWork
        var subscriptions: Set<AnyCancellable> = []
        func invalidate(_ domains: RefreshDomains) {
            // During the Smart Inbox run the mailbox is read on the lane that doesn't wait for
            // it: a fresh session whose first read was fenced by a sync import would otherwise
            // show no messages until the run ends.
            let rereadsSnapshotNow = smartInboxRunInProgress && domains.contains(.snapshot)
            guard work.enqueue(rereadsSnapshotNow ? domains.subtracting(.snapshot) : domains) else { return }
            if rereadsSnapshotNow { directoryWork.enqueue(.snapshot) }
            invalidateSnapshot()
            didInvalidateSnapshot()
            // The fence discards a directory load in flight, and the main worker's follow-up
            // load waits for its current step: the lane loads again now instead, so the
            // folder list (and its counts) never wait for a long step like the bootstrap's
            // Smart Inbox run.
            if directoryLoadInFlight || smartInboxRunInProgress { directoryWork.enqueue(.directory) }
        }
        refreshBus.$revision.dropFirst().sink { _ in
            invalidate([.search, .snapshot])
        }.store(in: &subscriptions)
        approvalQueue.$items.map { items in
            items.filter { $0.status.caseInsensitiveCompare("pending") == .orderedSame }.count
        }.removeDuplicates().dropFirst().sink { _ in
            invalidate(.snapshot)
        }.store(in: &subscriptions)
        storeChanges.$mailboxRevision.dropFirst().sink { _ in
            // A mirror bootstrap's pages are mail changes: its sync may have ended.
            if self.serviceSyncProgress != nil { directoryWork.enqueue(.activity) }
            guard work.enqueue([]) else { return }
            self.refreshBus.bump()
        }.store(in: &subscriptions)
        storeChanges.$accountRevision.dropFirst().sink { _ in
            guard work.enqueue([.accounts, .nodeStatus]) else { return }
            self.refreshBus.bump()
        }.store(in: &subscriptions)
        storeChanges.$operationRevision.dropFirst().sink { _ in
            directoryWork.enqueue(.activity)
            // The status line's deferrals and send notices are journal rows.
            work.enqueue([.approvals, .syncStatuses, .nodeStatus])
        }.store(in: &subscriptions)
        maintenance.syncCoordinator.$state.dropFirst().sink { state in
            // Sync now ended: the core's health says whether a failure is one to show.
            if case .inProgress = state {} else { self.userRefreshEndedAt = self.now() }
            directoryWork.enqueue(.activity)
        }.store(in: &subscriptions)
        maintenance.$successRevision.dropFirst().sink { _ in
            guard directoryWork.enqueue(.activity) else { return }
            self.refreshBus.bump()
        }.store(in: &subscriptions)

        work.enqueue([.bootstrap, .activity, .snapshot, .approvals, .nodeStatus])
        let stopObservingCoreChanges = observeCoreChanges(work, directoryWork: directoryWork)
        defer {
            stopObservingCoreChanges?()
            deadlineWake?.cancel()
            deadlineWake = nil
            subscriptions.forEach { $0.cancel() }
            work.continuation.finish()
            directoryWork.continuation.finish()
            if attachedDirectoryWork === directoryWork { attachedDirectoryWork = nil }
            if attachedWork === work { attachedWork = nil }
            directoryWork.finish()
            work.finish()
        }
        await withTaskCancellationHandler {
            await withDiscardingTaskGroup { group in
                group.addTask { await self.runRefreshes(work) }
                group.addTask { await self.runDirectoryRefreshes(directoryWork) }
                group.addTask { await self.observeActivities() }
            }
        } onCancel: {
            // Also closes admission from synchronous Combine callbacks while an
            // already admitted, non-cancellable dependency is still being joined.
            work.continuation.finish()
            directoryWork.continuation.finish()
        }
    }

    /// Reads the mailbox again now, invalidating nothing: the list changed (another split
    /// tab), not the mail. It doesn't wait behind the worker's current step.
    func refreshSnapshotNow() {
        guard let work = attachedWork else { return }
        Task { await refreshSnapshot(requeueingOn: work) }
    }

    /// Visibility is only an invalidation; attach remains the lifetime owner of reads.
    func requestDirectoryRefresh() {
        attachedDirectoryWork?.enqueue(.directory)
    }

    /// Account metadata changes share the attach-owned worker with store revisions.
    /// A detached host cannot start reads, and bursts merge while an admitted read runs.
    func requestSearchMailboxRefresh() {
        attachedWork?.enqueue(.search)
    }

    func retrySync() async {
        await maintenance.syncNow()
    }

    /// The activity list, most urgent first: failed syncs (the host's, then this surface's),
    /// syncs in progress (likewise), then Smart Inbox. Counts are formatted for `locale`.
    static func activities(
        smartInbox: SmartInboxActivityPresentation?,
        syncState: MailMaintenanceActionState,
        isSyncing: Bool,
        syncProgress: IMAPSyncProgress? = nil,
        host: [MailActivity] = [],
        service: [MailActivity] = [],
        health: [MailActivity] = [],
        locale: Locale = .current
    ) -> [MailActivity] {
        // The core's health names the failure and its fix: it replaces the generic failure rows
        // (a host's "Couldn't sync", Sync now's), so one failure shows once.
        var activities = health
        if health.isEmpty { activities += host.filter { $0.kind == .syncFailure } }
        if health.isEmpty, case let .failure(message) = syncState {
            activities.append(MailActivity(
                id: "sync-failure", kind: .syncFailure, title: "Couldn't sync",
                detail: message, fraction: nil, retry: true
            ))
        }
        activities += host.filter { $0.kind == .sync }
        activities += service
        if isSyncing {
            activities.append(MailActivity(
                id: "sync", kind: .sync, title: "Syncing mail",
                detail: nil, fraction: nil, retry: false, progress: MailActivityProgress(syncProgress)
            ))
        }
        if let smartInbox {
            activities.append(MailActivity(
                id: smartInbox.id,
                kind: .smartInbox,
                title: smartInbox.title,
                detail: smartInbox.remaining.map { "\($0.formatted(.number.locale(locale))) left" }
                    ?? smartInbox.compactDetail,
                fraction: smartInbox.fraction,
                retry: false
            ))
        }
        return activities
    }

    /// A finished sync or Smart Inbox rerun: the mailbox moves on and the activity reloads.
    static func applyMailMaintenanceSuccess(
        advanceMailbox: () -> Void,
        refreshActivity: () -> Void
    ) {
        MailMaintenanceSuccessPolicy.perform(
            advanceMailbox: advanceMailbox,
            refreshActivity: refreshActivity
        )
    }

    // MARK: - Wiring

    private struct RefreshDomains: OptionSet {
        let rawValue: Int
        static let snapshot = Self(rawValue: 1 << 0)
        static let search = Self(rawValue: 1 << 1)
        static let approvals = Self(rawValue: 1 << 2)
        static let accounts = Self(rawValue: 1 << 3)
        static let syncStatuses = Self(rawValue: 1 << 4)
        static let nodeStatus = Self(rawValue: 1 << 5)
        static let activity = Self(rawValue: 1 << 6)
        static let bootstrap = Self(rawValue: 1 << 7)
        static let directory = Self(rawValue: 1 << 8)
    }

    /// Scoped to one attach call; there is one active set and one merged pending set.
    @MainActor
    private final class RefreshWork {
        let stream: AsyncStream<Void>
        nonisolated let continuation: AsyncStream<Void>.Continuation
        private(set) var pending: RefreshDomains = []
        /// Counts admitted enqueues, so a settling worker can tell whether more arrived.
        private(set) var enqueueCount = 0
        private var finished = false
        private var finishWaiters: [UUID: AsyncStream<Void>.Continuation] = [:]

        init() {
            (stream, continuation) = AsyncStream.makeStream(bufferingPolicy: .bufferingNewest(1))
        }

        @discardableResult
        func enqueue(_ domains: RefreshDomains) -> Bool {
            if case .terminated = continuation.yield(()) { return false }
            pending.formUnion(domains)
            enqueueCount &+= 1
            return true
        }

        /// Whether a wakeup is a mail change that's worth letting settle: a mailbox read with
        /// nothing that has to run at once (the bootstrap).
        var pendingSettles: Bool { pending.contains(.snapshot) && !pending.contains(.bootstrap) }

        /// Takes `domains` out of the pending set; true when they were all pending.
        func removePending(_ domains: RefreshDomains) -> Bool {
            defer { pending.subtract(domains) }
            return pending.isSuperset(of: domains)
        }

        func takePending() -> RefreshDomains {
            defer { pending = [] }
            return pending
        }

        func waitUntilFinished() async {
            guard !finished, !Task.isCancelled else { return }
            let id = UUID()
            let (stream, continuation) = AsyncStream<Void>.makeStream()
            finishWaiters[id] = continuation
            defer { finishWaiters[id] = nil }
            // AsyncStream resumes a cancelled waiter without cancelling the owner.
            for await _ in stream { }
        }

        func finish() {
            finished = true
            finishWaiters.values.forEach { $0.finish() }
            finishWaiters.removeAll()
        }
    }

    private func runRefreshes(_ work: RefreshWork) async {
        for await _ in work.stream {
            guard !Task.isCancelled else { return }
            guard await settle(work) else { return }
            let domains = work.takePending()
            guard !domains.isEmpty else { continue }
            await refresh(domains, work: work)
        }
    }

    /// How long a mail change waits for the next before the mailbox is read again: one Done
    /// changes the mail several times within a moment (the action's commit, its store write,
    /// the Sync Node's echo), and each change read the whole mailbox and its folders again.
    /// Rows the user acted on are already gone from the list (the action's overlay), so the
    /// wait isn't seen. Settable for tests.
    var mailChangeSettle: Duration = .milliseconds(250)
    /// The longest a stream of changes (an import) holds back a read.
    var mailChangeSettleLimit: Duration = .seconds(1)

    /// Waits while mail changes keep arriving, up to `mailChangeSettleLimit`, so they're read
    /// once. False when the worker was cancelled.
    private func settle(_ work: RefreshWork) async -> Bool {
        guard mailChangeSettle > .zero, work.pendingSettles else { return true }
        let clock = ContinuousClock()
        let deadline = clock.now.advanced(by: mailChangeSettleLimit)
        while true {
            let seen = work.enqueueCount
            let wake = min(clock.now.advanced(by: mailChangeSettle), deadline)
            do { try await clock.sleep(until: wake) } catch { return false }
            if work.enqueueCount == seen || clock.now >= deadline || work.pending.contains(.bootstrap) { return true }
        }
    }

    /// Activity reads and directory loads, merged while one runs. They never wait for the
    /// main worker's current step; the directory keeps the newest of overlapping loads.
    private func runDirectoryRefreshes(_ work: RefreshWork) async {
        for await _ in work.stream {
            guard !Task.isCancelled else { return }
            let domains = work.takePending()
            if domains.contains(.activity) {
                smartInbox.refresh(locale: locale)
                await refreshServiceSync()
            }
            if domains.contains(.snapshot) { await refreshSnapshot(requeueingOn: work) }
            // The directory follows a snapshot here too.
            if !domains.isDisjoint(with: [.snapshot, .directory]) {
                directoryLoadInFlight = true
                await didRefreshSnapshot()
                directoryLoadInFlight = false
            }
        }
    }

    /// Reads the service's syncs and the accounts' sync health again. Titled with the account's
    /// address.
    private func refreshServiceSync() async {
        guard let read = serviceSyncProgress else { return }
        let readHealth = serviceSyncHealth
        let (syncs, healths) = await Task.detached(priority: .utility) { (read(), readHealth?()) }.value
        guard !Task.isCancelled else { return }
        let titles = Dictionary(accountSetup.accounts.map { ($0.id, $0.email.rawValue) }, uniquingKeysWith: { first, _ in first })
        if let healths {
            let problems = healths.compactMap { SyncStatusPresentation.problem($0, accountTitle: titles[$0.accountID]) }
            healthActivities = problems.map(MailActivity.healthFailure)
            let recent = userRefreshEndedAt.map { now().timeIntervalSince($0) <= Self.retryNoteWindow } ?? false
            let note = recent ? SyncStatusPresentation.retryNote(healths) : nil
            if note != retryNote { retryNote = note }
            if let alerts = syncFailureAlerts {
                Task { await alerts.reconcile(healths, titles: titles) }
            }
        }
        // A sync whose progress hasn't changed for 10 minutes stopped: it no longer shows as
        // "Updating…", so the account's error or other state shows instead.
        let at = now()
        var seen: [AccountID: (progress: AccountSyncProgress, since: Date)] = [:]
        for sync in syncs {
            if let earlier = serviceSyncSeen[sync.accountID], earlier.progress == sync {
                seen[sync.accountID] = earlier
            } else {
                seen[sync.accountID] = (sync, at)
            }
        }
        serviceSyncSeen = seen
        serviceActivities = syncs
            .filter { at.timeIntervalSince(seen[$0.accountID]?.since ?? at) <= SQLiteMailStore.syncProgressFreshness }
            .map { MailActivity.serviceSync($0, accountTitle: titles[$0.accountID], locale: locale) }
        scheduleDeadlineWake()
    }

    /// When each service sync last reported a change (`refreshServiceSync`).
    private var serviceSyncSeen: [AccountID: (progress: AccountSyncProgress, since: Date)] = [:]
    /// The clock the 10-minute rule reads; settable for tests.
    var now: @MainActor () -> Date = Date.init

    /// The one wake a time-based rule needs (client-runtime B4b; the syncs were read every 10 s): a shown sync
    /// that stops reporting drops after `syncProgressFreshness`, and the retry note after `retryNoteWindow`. A
    /// sync's moves arrive as `SyncState` (`CoreChangeSignal.syncStateChanged`), a mirror's as mail changes and a
    /// quiet retry as the retried pass's `SyncState`, so nothing else waits on a clock.
    private var deadlineWake: Task<Void, Never>?

    private func scheduleDeadlineWake() {
        deadlineWake?.cancel()
        deadlineWake = nil
        var deadlines = serviceActivities.compactMap { activity in
            activity.accountID.flatMap { serviceSyncSeen[$0]?.since.addingTimeInterval(SQLiteMailStore.syncProgressFreshness) }
        }
        if retryNote != nil, let ended = userRefreshEndedAt { deadlines.append(ended.addingTimeInterval(Self.retryNoteWindow)) }
        guard let deadline = deadlines.min(), let work = attachedDirectoryWork else { return }
        // Just past the deadline, so the rule's `<=` has turned.
        let wait = max(0, deadline.timeIntervalSince(now())) + 1
        deadlineWake = Task { [weak work] in
            do { try await Task.sleep(for: .seconds(wait)) } catch { return }
            work?.enqueue(.activity)
        }
    }

    /// Where the writer core's events arrive (`CoreChangeSignal.appCenter`: the Mac service's distributed
    /// notifications, the iPhone engine's own); nil: none are followed (previews). Read when attached.
    var coreChanges: NotificationCenter?

    /// The Node client's status changed (`CoreChangeSignal.nodeStatusChanged`, the core's `NodeClientState`): the
    /// status line reads it again (client-runtime B4a; it was read every 5 s). A sync moved (`syncStateChanged`, the
    /// core's `SyncState`): the activity list reads the syncs and their health again (B4b; every 10 s while one ran).
    /// Bootstrap includes the first reads.
    private func observeCoreChanges(_ work: RefreshWork, directoryWork: RefreshWork) -> (() -> Void)? {
        guard let center = coreChanges else { return nil }
        let token = center.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { notification in
            guard let event = CoreChangeSignal.event(from: notification) else { return }
            Task { @MainActor in
                switch event {
                case .nodeStatusChanged: work.enqueue(.nodeStatus)
                case .syncStateChanged: directoryWork.enqueue(.activity)
                default: break
                }
            }
        }
        return { center.removeObserver(token) }
    }

    private func refresh(_ domains: RefreshDomains, work: RefreshWork) async {
        guard !Task.isCancelled else { return }
        if domains.contains(.activity) {
            smartInbox.refresh(locale: locale)
            await refreshServiceSync()
        }
        if domains.contains(.accounts) { accountSetup.applyAccountStoreChange() }
        if domains.contains(.search) {
            await refreshSearchMailboxes(true)
            guard !Task.isCancelled else { return }
        }
        if domains.contains(.snapshot) {
            await refreshSnapshot(requeueingOn: work)
            guard !Task.isCancelled else { return }
        }
        // The directory follows the snapshot without holding up bootstrap approvals.
        // This child is joined even when its loader does not support cancellation.
        async let directory: Void = refreshDirectory(if: !domains.intersection([.snapshot, .directory]).isEmpty)
        if domains.contains(.approvals), !Task.isCancelled {
            try? await approvalQueue.refresh()
            if !Task.isCancelled { await heldChanges?.refresh() }
        }
        guard !Task.isCancelled else { return }
        if domains.contains(.syncStatuses) { accountSetup.refreshMailboxSyncStatuses() }
        if domains.contains(.bootstrap) {
            didRefreshApprovals()
            smartInboxRunInProgress = true
            // A mail change during this pass already asked for another mailbox read; it
            // must not wait for the run either.
            if work.removePending(.snapshot) { attachedDirectoryWork?.enqueue(.snapshot) }
            await refreshSmartInbox()
            smartInboxRunInProgress = false
        }
        guard !Task.isCancelled else { return }
        if domains.contains(.nodeStatus) {
            let generation = storeChanges.accountRevision
            await nodeStatus.refresh(canPublish: { self.storeChanges.accountRevision == generation })
        }
        await directory
    }

    /// Publishes a fresh mailbox unless the selection, accounts, mail or approvals changed
    /// while it was read; a changed selection is read again on `work`.
    /// Starts the mailbox's first read now, before the views attach (`InboxViewModelSnapshotStore.prefetch`).
    func prefetchSnapshot() {
        inboxSnapshot.prefetch(selectedMessageID: selectedMessageID(), mailState: mailState)
    }

    /// Everything a read's publication is fenced on: a read started in another state is stale.
    private var mailState: AnyHashable {
        AnyHashable("\(storeChanges.mailboxRevision)|\(storeChanges.accountRevision)|\(refreshBus.revision)|\(approvalQueue.pendingItemCount)")
    }

    private func refreshSnapshot(requeueingOn work: RefreshWork) async {
        let selection = selectedMessageID()
        let accountGeneration = storeChanges.accountRevision
        let revision = refreshBus.revision
        let pendingApprovals = approvalQueue.pendingItemCount
        await inboxSnapshot.refresh(selectedMessageID: selection, mailState: mailState, canPublish: {
            self.selectedMessageID() == selection
                && self.storeChanges.accountRevision == accountGeneration
                && self.refreshBus.revision == revision
                && self.approvalQueue.pendingItemCount == pendingApprovals
        }, holdsWhileListScrolls: true)
        guard !Task.isCancelled else { return }
        // Selection can change without a bus revision while the provider is
        // suspended. Source/approval changes already merged their dirty scopes.
        if selectedMessageID() != selection { work.enqueue(.snapshot) }
    }

    private func refreshDirectory(if requested: Bool) async {
        guard requested, !Task.isCancelled else { return }
        await didRefreshSnapshot()
    }

    /// Recomputes `activities` from the current state whenever Smart Inbox or sync changes.
    private func observeActivities() async {
        let changes = Publishers.CombineLatest4(
            smartInbox.$presentation.map { @Sendable _ in () },
            maintenance.syncCoordinator.$state.map { @Sendable _ in () },
            maintenance.accountSetup.$isSyncing.map { @Sendable _ in () },
            maintenance.accountSetup.$status.map { @Sendable _ in () }
        )
        for await _ in changes.values {
            guard !Task.isCancelled else { return }
            recomputeActivities()
        }
    }

    /// The account sync's step while it runs (`AccountSetupViewModel.syncProgressMessage`'s source).
    private static func syncProgress(_ status: AccountSetupStatus) -> IMAPSyncProgress? {
        if case let .syncing(progress) = status { return progress }
        return nil
    }

    private func recomputeActivities() {
        let current = Self.activities(
            smartInbox: smartInboxEnabled ? smartInbox.presentation : nil,
            syncState: maintenance.syncState,
            isSyncing: maintenance.isSyncing,
            syncProgress: Self.syncProgress(maintenance.accountSetup.status),
            host: hostActivities,
            service: serviceActivities,
            health: healthActivities,
            locale: locale
        )
        if current != activities { activities = current }
    }
}
