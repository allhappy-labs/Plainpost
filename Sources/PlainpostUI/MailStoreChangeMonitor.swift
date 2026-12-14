import Combine
@preconcurrency import Foundation
import PlainpostDB

@MainActor
final class MailStoreChangeMonitor: ObservableObject {
    @Published private(set) var mailboxRevision: UInt64 = 0
    @Published private(set) var accountRevision: UInt64 = 0
    @Published private(set) var operationRevision: UInt64 = 0
    /// A running job reported progress (`.jobProgress`), at most once per `jobProgressInterval`: what a view showing
    /// it (Settings › Advanced) follows besides `operationRevision`. No other revision moves with it.
    @Published private(set) var jobProgressRevision: UInt64 = 0
    /// The changes the monitor published last, by ID (client-runtime design §3.2 item 3; B2). A mailbox or account
    /// revision bump publishes with the set it stands for, so a reader of the revision can read what changed here.
    private(set) var lastChanges = MailChangeSet()
    /// Every coalesced set, at most once per frame (`frameInterval`). Readers converted to change sets (B3) patch
    /// from it; a set that `reloads` a scope means reload that scope in full.
    let changes = PassthroughSubject<MailChangeSet, Never>()

    private var observations: [(center: NotificationCenter, token: NSObjectProtocol)] = []
    private var pendingScopes: Set<MailStoreChangeScope> = []
    private var pendingChanges = MailChangeSet()
    private var flushTask: Task<Void, Never>?
    private var lastFlush: ContinuousClock.Instant?
    private var operationDebounceTask: Task<Void, Never>?
    private var jobProgressTask: Task<Void, Never>?
    private var lastJobProgress: ContinuousClock.Instant?
    private let frameInterval: Duration
    private let jobProgressInterval: Duration
    private let followsChangeLog: @MainActor () -> Bool

    /// The single store-change observer of a Plainpost surface. Both centers
    /// `MailStoreChangeSignal.post` writes to are observed, so an in-process
    /// signal arrives twice; coalescing collapses the pair into one
    /// revision, and every reader must go through this monitor rather than
    /// add an observer of its own.
    ///
    /// Mailbox and account changes publish on the next main-actor turn after the first one, and at most once per
    /// `frameInterval` (design §3.2 item 4; it was a fixed 200 ms window): a change lands in the frame after it,
    /// and an import committing faster than frames still publishes once a frame, each with every commit since the
    /// last. Operations keep their 500 ms window: nothing on screen moves with them at once, and each reload reads
    /// every pending approval. A job's progress (`.jobProgress`) moves only `jobProgressRevision`, at once and then
    /// at most once per `jobProgressInterval` with the last one always published: a job reports every step, and
    /// nothing but its own progress changed.
    ///
    /// `distributedNotificationCenter` is the cross-process center; tests pass
    /// a private stand-in so they never broadcast to the whole machine, and
    /// `observeDistributedNotifications: false` drops that half entirely.
    /// `followsChangeLog`: whether this process replays the change log itself (`MacCoreChangeFollower`), so another
    /// process's replay hint (a signal with a seq) brings no set of its own: the follower posts it.
    init(
        notificationCenter: NotificationCenter = .default,
        observeDistributedNotifications: Bool = true,
        distributedNotificationCenter: NotificationCenter? = nil,
        frameInterval: Duration = .milliseconds(16),
        jobProgressInterval: Duration = .seconds(1),
        followsChangeLog: @escaping @MainActor () -> Bool = { MacCoreChangeFollower.isFollowing }
    ) {
        self.frameInterval = frameInterval
        self.jobProgressInterval = jobProgressInterval
        self.followsChangeLog = followsChangeLog
        observe(notificationCenter, crossProcess: false)
        guard observeDistributedNotifications else { return }
#if DEBUG
        // The seeded-store app's store is its own: another process's changes aren't its news.
        if MailStoreChangeSignal.debugKeepsChangesInProcess { return }
#endif
        if let distributedNotificationCenter {
            observe(distributedNotificationCenter, crossProcess: true)
            return
        }
#if os(macOS)
        observe(DistributedNotificationCenter.default(), crossProcess: true)
#endif
    }

    /// Observed on the posting thread (`queue: nil`), then hopped to the main actor. A `.main`
    /// queue makes `post` from a background writer wait until the main thread runs the block,
    /// so a busy main thread stalled every store write (a Smart Inbox job claim among them).
    private func observe(_ center: NotificationCenter, crossProcess: Bool) {
        let token = center.addObserver(
            forName: MailStoreChangeSignal.notificationName,
            object: nil,
            queue: nil
        ) { [weak self] notification in
            let scope = MailStoreChangeSignal.scope(from: notification)
            // A set only travels in process; across processes a replay sends its seq.
            let changes = crossProcess ? nil : MailStoreChangeSignal.changes(from: notification)
            let isReplayHint = changes == nil && MailStoreChangeSignal.seq(from: notification) != nil
            Task { @MainActor in self?.receiveChange(scope, changes: changes, isReplayHint: isReplayHint) }
        }
        observations.append((center, token))
    }

    deinit {
        flushTask?.cancel()
        operationDebounceTask?.cancel()
        jobProgressTask?.cancel()
        for observation in observations {
            observation.center.removeObserver(observation.token)
        }
    }

    private func receiveChange(_ scope: MailStoreChangeScope, changes: MailChangeSet?, isReplayHint: Bool) {
        if scope == .jobProgress { return throttleJobProgress() }
        if scope == .operations || scope == .all { debounceOperations() }
        let changes: MailChangeSet? = if let changes {
            changes
        } else if isReplayHint, followsChangeLog() {
            // The service replayed through a seq; this process's follower replays it too and posts the set, so the
            // hint only moves the revisions (as a backstop) and names nothing.
            nil
        } else {
            .unnamed(scope)
        }
        if let changes { pendingChanges.formUnion(changes) }
        // A set's own scopes, or the signal's: a replay posts its set once per scope.
        pendingScopes.insert(scope)
        scheduleFlush()
    }

    private func scheduleFlush() {
        guard flushTask == nil else { return }
        let clock = ContinuousClock()
        let wait = lastFlush.map { frameInterval - $0.duration(to: clock.now) } ?? .zero
        flushTask = Task { [weak self] in
            if wait > .zero { try? await Task.sleep(for: wait) }
            guard !Task.isCancelled else { return }
            self?.flush()
        }
    }

    private func flush() {
        flushTask = nil
        lastFlush = ContinuousClock.now
        let scopes = pendingScopes
        let changes = pendingChanges
        pendingScopes = []
        pendingChanges = MailChangeSet()
        let touchesAll = scopes.contains(.all)
        if !changes.isEmpty {
            lastChanges = changes
        }
        if touchesAll || scopes.contains(.mailbox) { mailboxRevision &+= 1 }
        if touchesAll || scopes.contains(.accounts) { accountRevision &+= 1 }
        if !changes.isEmpty { self.changes.send(changes) }
    }

    private func throttleJobProgress() {
        guard jobProgressTask == nil else { return }
        let wait = lastJobProgress.map { jobProgressInterval - $0.duration(to: ContinuousClock.now) } ?? .zero
        jobProgressTask = Task { [weak self] in
            if wait > .zero { try? await Task.sleep(for: wait) }
            guard !Task.isCancelled, let self else { return }
            jobProgressTask = nil
            lastJobProgress = ContinuousClock.now
            jobProgressRevision &+= 1
        }
    }

    private func debounceOperations() {
        operationDebounceTask?.cancel()
        operationDebounceTask = Task { [weak self] in
            try? await Task.sleep(for: .milliseconds(500))
            guard !Task.isCancelled else { return }
            self?.operationRevision &+= 1
        }
    }
}
