import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostDB

/// The device's mail engine when mail runs in the Go core (phase 4 plan, P4-f1): sync, the
/// background window and the core's lifecycle. The iPhone's is its in-process writer core
/// (`IOSCoreMailEngine`, PlainpostIOSRuntime); the Mac gets one in P4-f2. PlainpostUI doesn't
/// link the core's bridge (A8), so the runtime sees only this.
///
/// Mail the core syncs reaches the app through its change log (`CoreChangeReplayer`): the list
/// reloads on `MailStoreChangeSignal`, and new Inbox mail queues the device's new-mail alerts
/// (`mac_new_mail_events`), which `MacNewMailDelivery` delivers as before.
public protocol DeviceMailEngine: AnyObject, Sendable {
    /// Points the engine at a runtime's store and brings the core up to date with it: every
    /// account this device syncs itself is registered (the same account IDs, secrets read from
    /// the vault through the core's SecretStore port) and the change log is replayed. The core's
    /// sync reads its own mail rules (CR-9). Called when a read-write device-wide runtime opens; cheap to repeat.
    func prepare(store: SQLiteMailStore) async

    /// Registers the accounts this device syncs itself again, and forgets the others (an account
    /// added, removed, or moved to or from a Sync Node).
    func accountsChanged(store: SQLiteMailStore)

    /// One pass for one account: `background` is the periodic monitor's pass, which raises
    /// new-mail alerts; otherwise the user's (launch, foreground, pull to refresh), which doesn't.
    func syncNow(accountID: AccountID, background: Bool) async throws

    /// The account's complete history (`HistoricalSync`).
    func historicalSync(accountID: AccountID) async throws

    /// A background window (an iPhone BGTask): every account's pass until `deadline`.
    func runFor(deadline: Duration) async throws

    /// The app's state, as its scene phase changes: `foreground` resumes the core's mail jobs,
    /// `suspending` checkpoints within a second (spec A5). A background window open meanwhile keeps
    /// the core running until it ends (`DeviceMailLifecycleGate`).
    func lifecycle(_ state: DeviceMailLifecycle)

    /// A background window (an iPhone BGTask's `runFor`) starts: the core runs its jobs.
    func beginBackgroundWindow()

    /// The window ended: the core checkpoints again, unless the app came to the foreground
    /// meanwhile (R4 M1: a foreground pass and the journal's write-back keep running), and waits
    /// for that checkpoint as `settleCheckpoint` does.
    func endBackgroundWindow() async

    /// While the app is away, waits (up to a second, off the caller's thread: the core's
    /// `Checkpoint{waitMs}`) for the passes and IDLE the checkpoint stopped, so iOS suspends a
    /// quiet process. Nothing when the app is back in the foreground; one that came back while it
    /// waited is resumed.
    func settleCheckpoint() async

    /// The core's read calls (`pp_core_call`): the list, thread and reader reads
    /// (`CoreInboxProjectionSource`, P4-e1).
    var readTransport: CoreReadClient.Transport { get }
}

public enum DeviceMailLifecycle: Sendable {
    case foreground, background, suspending
}

/// What the core's lifecycle should be, from the app's scene phase and the background windows open
/// now (R4 M1). A window started while the app was away and ending after the user opened it must
/// not checkpoint the core under the foreground: that cancels the foreground pass and pauses the
/// mutation journal while the app is in use. Each call answers the state to tell the core, or nil
/// when it stays as it is. One per process, beside its core (`IOSCoreMailEngine`).
public final class DeviceMailLifecycleGate: @unchecked Sendable {
    private let lock = NSLock()
    private var appActive = false
    private var windows = 0

    public init() {}

    /// Runs `apply` with the state to send, under the gate's lock, so the core sees the changes
    /// in the order they happened.
    public func scene(_ state: DeviceMailLifecycle, apply: (DeviceMailLifecycle) -> Void) {
        lock.withLock {
            switch state {
            case .foreground:
                appActive = true
                apply(.foreground)
            case .background, .suspending:
                appActive = false
                // A window still running keeps the core up; its end checkpoints.
                if windows == 0 { apply(state) }
            }
        }
    }

    public func beginWindow(apply: (DeviceMailLifecycle) -> Void) {
        lock.withLock {
            windows += 1
            if windows == 1, !appActive { apply(.foreground) }
        }
    }

    /// The app isn't in the foreground and no window runs: the core should be checkpointed.
    public var isAway: Bool { lock.withLock { !appActive && windows == 0 } }

    public func endWindow(apply: (DeviceMailLifecycle) -> Void) {
        lock.withLock {
            guard windows > 0 else { return }
            windows -= 1
            if windows == 0, !appActive { apply(.suspending) }
        }
    }
}

/// The device-wide runtime's inbox sync through the engine: one pass, then what a Swift sync's
/// terminal effects did (the sync notification and the post-sync work: search upkeep, write-back
/// retries, Smart Inbox).
final class DeviceMailEngineInboxSyncer: AccountInboxSyncOrchestrating, @unchecked Sendable {
    private let engine: any DeviceMailEngine
    private let notificationScheduler: any LocalNotificationScheduling
    private let didCompleteSync: @Sendable () async -> Void

    init(
        engine: any DeviceMailEngine,
        notificationScheduler: any LocalNotificationScheduling,
        didCompleteSync: @escaping @Sendable () async -> Void
    ) {
        self.engine = engine
        self.notificationScheduler = notificationScheduler
        self.didCompleteSync = didCompleteSync
    }

    func syncInbox(for account: Account, reason: AccountInboxSyncReason) async throws -> IMAPSyncResult {
        // A failed pass raises no notification of its own: the core answers a transient failure it
        // retries quietly as a success, and a failure to show reaches the user through the
        // account's sync health (`SyncFailureAlerts`: one alert per failure, withdrawn on recovery).
        try await engine.syncNow(accountID: account.id, background: reason == .background)
        // The core reports no counts: the list follows its change log instead.
        if reason != .accountSetup {
            try? await notificationScheduler.schedule(.syncCompleted(account: account, newMessageCount: 0))
        }
        await didCompleteSync()
        return IMAPSyncResult(syncedMessageCount: 0)
    }
}

public extension SQLiteMailStore {
    /// The accounts a device-wide runtime syncs with their providers itself: every Direct
    /// account, and every Sync Node account in fallback (`DeviceMailScope`). The engine
    /// registers exactly these with the core.
    func deviceDirectSyncAccounts() -> [Account] {
        let ids = DeviceMailScope.current(in: self).directSyncAccountIDs
        return accounts.filter { ids.contains($0.id) }.sorted { $0.id.rawValue < $1.id.rawValue }
    }

    /// `deviceDirectSyncAccounts`, throwing when the accounts or their sources can't be read:
    /// the engine's registry keeps its registrations on a failed read instead of reading it as
    /// "no accounts" and unregistering every one.
    func readDeviceDirectSyncAccounts() throws -> [Account] {
        let ids = try DeviceMailScope.read(in: self).directSyncAccountIDs
        return try readAccounts().filter { ids.contains($0.id) }.sorted { $0.id.rawValue < $1.id.rawValue }
    }
}
