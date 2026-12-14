@preconcurrency import Foundation
import PlainpostDB

/// Keeps the app icon's badge at the app's own count of unread inbox mail, so reading,
/// deleting or archiving mail here lowers it at once. Before, only a Sync Node push set the
/// badge (its Notification Service Extension), so it stayed put until the next new mail.
///
/// The count is the one the Mailboxes list shows for All Inboxes and the Inbox's All tab
/// shows (`inboxUnreadCount(in:)`): unread inbox conversations. An account the device keeps
/// only a window of counts the server's (the Sync Node's, or a Direct Inbox's STATUS UNSEEN):
/// its Inbox scrolls to all of that mail, so every unread the badge counts is one the app lists.
/// A push shows the Node's number for its accounts meanwhile (`NotificationBadgeLedger`) until
/// the app counts again.
///
/// It reads after every mailbox or account change (`MailStoreChangeSignal`, after a short pause, so a
/// burst of changes is one read — on macOS, on both `NotificationCenter.default` and
/// `DistributedNotificationCenter.default()`, matching `MailStoreChangeMonitor` so cross-process
/// `PlainpostService` signals refresh the Dock badge too) and whenever the app asks (`refresh`),
/// off the main thread. It sets the badge only when the number changed, never past 999 (the Node's
/// cap), and never without badge permission. Platform-neutral: the app supplies the setter.
@MainActor
public final class AppIconBadgeController {
    /// The Sync Node caps its badge here too.
    public nonisolated static let maximum = 999

    private let count: @Sendable () async -> Int?
    private let isAuthorized: @MainActor () async -> Bool
    private let setBadge: @MainActor (Int) async -> Bool
    private let debounce: Duration
    private let centers: [NotificationCenter]
    private var observers: [(center: NotificationCenter, token: NSObjectProtocol)] = []
    private var pendingChange: Task<Void, Never>?
    private var latest: Task<Void, Never>?
    private var stopped = false
    private var generation: UInt64 = 0
    /// The number this controller last set; nil until it sets one.
    private var shown: Int?

    /// The notification centers this controller follows (tests).
    var observedCenters: [NotificationCenter] { centers }

    /// `count` reads the unread total (nil when it can't, such as before the database
    /// exists); `setBadge` returns whether the badge was set.
    ///
    /// On macOS, when `center` is `.default` and `observeDistributedNotifications` is true (and
    /// `MailStoreChangeSignal.debugKeepsChangesInProcess` is false), the controller also observes
    /// `DistributedNotificationCenter.default()` unless a `distributedCenter` stand-in is given.
    public init(
        count: @escaping @Sendable () async -> Int?,
        isAuthorized: @escaping @MainActor () async -> Bool,
        setBadge: @escaping @MainActor (Int) async -> Bool,
        debounce: Duration = .milliseconds(400),
        center: NotificationCenter = .default,
        observeDistributedNotifications: Bool = true,
        distributedCenter: NotificationCenter? = nil
    ) {
        self.count = count
        self.isAuthorized = isAuthorized
        self.setBadge = setBadge
        self.debounce = debounce
        var centers = [center]
        if observeDistributedNotifications {
            if let distributedCenter {
                if distributedCenter !== center {
                    centers.append(distributedCenter)
                }
            } else if center === NotificationCenter.default {
#if os(macOS)
#if DEBUG
                if !MailStoreChangeSignal.debugKeepsChangesInProcess {
                    centers.append(DistributedNotificationCenter.default())
                }
#else
                centers.append(DistributedNotificationCenter.default())
#endif
#endif
            }
        }
        self.centers = centers
    }

    /// Starts following mailbox and account changes. Calling it again does nothing.
    public func start() {
        guard observers.isEmpty else { return }
        stopped = false
        for center in centers {
            let token = center.addObserver(forName: MailStoreChangeSignal.notificationName, object: nil, queue: nil) { [weak self] notification in
                let scope = MailStoreChangeSignal.scope(from: notification)
                guard scope == .mailbox || scope == .accounts || scope == .all else { return }
                Task { @MainActor in self?.mailboxChanged() }
            }
            observers.append((center, token))
        }
    }

    public func stop() {
        stopped = true
        generation &+= 1
        for observation in observers {
            observation.center.removeObserver(observation.token)
        }
        observers.removeAll()
        pendingChange?.cancel()
        pendingChange = nil
        latest?.cancel()
        latest = nil
    }

    deinit {
        pendingChange?.cancel()
        latest?.cancel()
        for observation in observers {
            observation.center.removeObserver(observation.token)
        }
    }

    /// Reads the count and sets the badge if it changed. `force` sets it even when it
    /// didn't: a push may have set the badge to another number since (the app's foreground
    /// and background transitions). Refreshes run one after another, newest last.
    public func refresh(force: Bool = false) async {
        guard !stopped else { return }
        let generation = self.generation
        let previous = latest
        let next = Task { @MainActor [weak self] in
            await previous?.value
            guard let self, !self.stopped, self.generation == generation, !Task.isCancelled else { return }
            await self.apply(force: force, generation: generation)
        }
        latest = next
        await next.value
    }

    private func mailboxChanged() {
        guard !stopped else { return }
        pendingChange?.cancel()
        let debounce = debounce
        pendingChange = Task { @MainActor [weak self] in
            try? await Task.sleep(for: debounce)
            guard !Task.isCancelled else { return }
            await self?.refresh()
        }
    }

    private func apply(force: Bool, generation: UInt64) async {
        let count = count
        guard let total = await Task.detached(priority: .utility, operation: { await count() }).value else { return }
        guard !stopped, self.generation == generation, !Task.isCancelled else { return }
        let badge = min(max(total, 0), Self.maximum)
        guard force || badge != shown else { return }
        guard await isAuthorized(), !stopped, self.generation == generation, !Task.isCancelled else { return }
        if await setBadge(badge), self.generation == generation { shown = badge }
    }

    /// The badge's number with each Sync Node's part of it (`InboxBadgeCount`): what a push from
    /// that Node can stand for (`NotificationBadgeLedger`).
    public nonisolated static func inboxBadge(in store: SQLiteMailStore) throws -> InboxBadgeCount {
        let source = CoreInboxProjectionSource(store: store, scope: .deviceDirect)
        let total = MailboxDirectoryModel.inboxUnreadCount(in: try source.mailboxDirectory())
        return InboxBadgeCount(total: total, nodeParts: try source.inboxNodeParts())
    }

    /// The badge's number: unread conversations across every inbox of the device's accounts,
    /// as the Mailboxes list and the All tab count them (`MailboxDirectoryModel.inboxUnreadCount`).
    public nonisolated static func inboxUnreadCount(in store: SQLiteMailStore) throws -> Int {
        MailboxDirectoryModel.inboxUnreadCount(
            in: try CoreInboxProjectionSource(store: store, scope: .deviceDirect).mailboxDirectory()
        )
    }
}

/// The badge's number and each Sync Node's part of it: the unread conversations of that Node's
/// accounts, the number its push badges (a Node all of whose accounts here count its server
/// conversations), by lowercase Node ID. The rest is the other accounts'.
public struct InboxBadgeCount: Equatable, Sendable {
    public let total: Int
    public let nodeParts: [String: Int]

    public init(total: Int, nodeParts: [String: Int] = [:]) {
        self.total = total
        self.nodeParts = nodeParts
    }
}
