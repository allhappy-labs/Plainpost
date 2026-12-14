import Foundation
import os
import PlainpostDB

/// The Mac app's side of its service's change log (phase 4 plan, decision 10; P4-f2).
///
/// The service's writer core owns the log, and its replay (consumer `mac-service`, which pins the log and trims
/// it) runs every durable half of a change in the app DB: the Swift follow-ups and the new-mail alert queue
/// (`mac_new_mail_events`). The app process does only what it must do itself, as a **follower** of the log
/// (consumer `mac-app`: `runsFollowUps: false`, `pinsLog: false`) read through its reader core:
///
/// - `MailboxChanged{seq}` (forwarded by the service as `CoreChangeSignal`, after its own replay): replays from
///   the app's seq, posts what the changes changed in process (`MailChangeSet`, client-runtime design §3.2 item 3:
///   the service's own cross-process signal carries only the seq), and wakes the alert delivery when the changes
///   name new mail, so an alert goes at once rather than at the next 30 s pass.
/// - `NewMail`: wakes the delivery.
/// - `StoreReset`: reattaches the store's core file (`coreStoreDidReset`; the reader core reopens on its own)
///   and replays from 0 (the service set every seq back to 0 before forwarding it).
/// - On start (launch): replays from the app's seq, so whatever happened while the app was closed reloads and
///   wakes the delivery. The alerts themselves never depend on the app's seq: the service queued them.
///
/// A follower that isn't running never holds the trim back; past a trimmed gap it replays what is left.
public final class MacCoreChangeFollower: @unchecked Sendable {
    public static let consumer = "mac-app"

    private let store: SQLiteMailStore
    private let replayer: CoreChangeReplayer
    private let center: NotificationCenter
    private let newMailLogged: @Sendable () async -> Void
    private let postChanges: @Sendable (MailChangeSet) -> Void
    private let queue = DispatchQueue(label: "com.marynavdovenko.Plainpost.core-change-follower", qos: .utility)
    private let lock = NSLock()
    private var token: NSObjectProtocol?
    private static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "core-change-follower")
    private static let following = OSAllocatedUnfairLock(initialState: 0)

    /// Whether a follower in this process is started: the service's cross-process replay hints then bring no set
    /// of their own (`MailStoreChangeMonitor`), since the follower replays to the same seq and posts it.
    public static var isFollowing: Bool { following.withLock { $0 > 0 } }

    /// - Parameters:
    ///   - log: the app's reader core (`CoreReadClient`); it never trims.
    ///   - center: where the service's `CoreChangeSignal` arrives (the distributed center; tests pass their own).
    ///   - postSignal: given alone, receives the scope signals of each replay's set (tests record them).
    ///   - postChanges: receives each replay's set; by default posted in process only
    ///     (`MailStoreChangeSignal.postInProcess(_:)`): the service's own replay already told every process.
    ///   - newMailLogged: wakes the alert delivery (`MacNewMailDelivering.newMailLogged`).
    public init(
        store: SQLiteMailStore,
        log: any CoreChangeLog,
        center: NotificationCenter = CoreChangeSignal.defaultCenter,
        postSignal: (@Sendable (MailStoreChangeScope) -> Void)? = nil,
        postChanges: (@Sendable (MailChangeSet) -> Void)? = nil,
        newMailLogged: @escaping @Sendable () async -> Void
    ) {
        let postChanges: @Sendable (MailChangeSet) -> Void = if let postChanges {
            postChanges
        } else if let postSignal {
            { changes in for scope in changes.signalScopes { postSignal(scope) } }
        } else {
            { MailStoreChangeSignal.postInProcess($0) }
        }
        self.store = store
        self.center = center
        self.newMailLogged = newMailLogged
        self.postChanges = postChanges
        self.replayer = CoreChangeReplayer(
            store: store, log: log, consumer: Self.consumer, trimsLog: false, runsFollowUps: false, pinsLog: false,
            onChanges: { entries in
                guard entries.contains(where: {
                    $0.kind == CoreChangeKind.newMail || $0.kind == CoreChangeKind.newMailSuppressed
                        || $0.kind == CoreChangeKind.mirroredNewMail
                })
                else { return }
                Task { await newMailLogged() }
            },
            postChanges: postChanges
        )
    }

    deinit { stop() }

    /// Observes the service's events and catches up from the app's seq.
    public func start() {
        lock.withLock {
            guard token == nil else { return }
            token = center.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { [weak self] notification in
                guard let self, let event = CoreChangeSignal.event(from: notification) else { return }
                self.queue.async { self.handle(event) }
            }
            Self.following.withLock { $0 += 1 }
        }
        queue.async { [self] in catchUp() }
    }

    public func stop() {
        let token = lock.withLock { () -> NSObjectProtocol? in
            defer { self.token = nil }
            return self.token
        }
        if let token {
            center.removeObserver(token)
            Self.following.withLock { $0 -= 1 }
        }
    }

    /// Waits until every event received so far was handled (tests).
    func settle() {
        queue.sync {}
    }

    func handle(_ event: CoreChangeSignal.Event) {
        do {
            switch event {
            case .mailboxChanged(let seq):
                // Seq 0 names nothing in the log; the service's own signal already reloaded the app.
                guard seq > 0 else { return }
                try replayer.mailboxChanged(seq: seq)
            case .newMail:
                Task { [newMailLogged] in await newMailLogged() }
            case .storeReset:
                try store.coreStoreDidReset()
                postChanges(.everything(throughSeq: 0))
                try replayer.replay()
            case .jobsChanged, .jobDue, .calendarChanged, .nodeStatusChanged, .nodeMirrorCommitted, .syncStateChanged, .mailIntentEnded,
                 .sendAndDoneEnded, .remindersChanged:
                // Undo Send's, the local reminders', the calendar's, the status line's, the feature gate's, the activity
                // list's and "Waiting to sync"'s (each observes its own); nothing in the change log.
                break
            }
        } catch {
            Self.logger.error("Following the core's change log failed: \(String(describing: error), privacy: .public)")
        }
    }

    func catchUp() {
        do { try replayer.replay() } catch {
            Self.logger.error("Following the core's change log failed: \(String(describing: error), privacy: .public)")
        }
    }
}
