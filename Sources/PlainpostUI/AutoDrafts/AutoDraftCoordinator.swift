import Foundation
import PlainpostAI
import PlainpostCore
import PlainpostDB

/// Queues Auto Draft jobs for what the Smart Inbox pass found needs a reply. The job checks again
/// when it runs; this keeps jobs from being queued at all with AI off, the toggle off, in Low
/// Power Mode, while the iPhone app is in the background, or past a paid provider's daily cap.
@MainActor
public final class AutoDraftCoordinator {
    private nonisolated static let batchSize = 200

    private let store: SQLiteMailStore
    private let settings: () -> AutoDraftSettings
    private let provider: () -> (id: String, isAvailable: Bool)
    private let isLowPowerMode: () -> Bool
    /// The app isn't on screen: the iPhone writes drafts only in the foreground.
    private let isAway: () -> Bool
    private let enqueue: ([MessageID], String) async throws -> Void
    private let now: () -> Date
    private let calendar: Calendar
    private var isRunning = false
    private var runsAgain = false

    public init(
        store: SQLiteMailStore,
        settings: @escaping () -> AutoDraftSettings,
        provider: @escaping () -> (id: String, isAvailable: Bool),
        isLowPowerMode: @escaping () -> Bool,
        isAway: @escaping () -> Bool = { false },
        enqueue: @escaping ([MessageID], String) async throws -> Void,
        now: @escaping () -> Date = Date.init,
        calendar: Calendar = .current
    ) {
        self.store = store
        self.settings = settings
        self.provider = provider
        self.isLowPowerMode = isLowPowerMode
        self.isAway = isAway
        self.enqueue = enqueue
        self.now = now
        self.calendar = calendar
    }

    /// The iPhone app went to the background: jobs not yet started are cancelled, so no new AI
    /// call starts there; one already running finishes. The cancelled weren't attempted, so the
    /// same messages are queued again on the next run.
    public func appWentAway() {
        _ = try? store.cancelQueuedAutoDraftJobs()
    }

    public func requestRun() {
        Task { await run() }
    }

    /// One run at a time, and one more after a change during a run.
    public func run() async {
        guard !isRunning else {
            runsAgain = true
            return
        }
        isRunning = true
        defer { isRunning = false }
        repeat {
            runsAgain = false
            await runOnce()
        } while runsAgain
    }

    private func runOnce() async {
        let settings = settings()
        let provider = provider()
        guard settings.isEnabled, provider.isAvailable, !isLowPowerMode(), !isAway(),
              (try? AIProviderSelection.requireEnabled(provider.id)) != nil else { return }
        let store = store
        let time = now()
        let day = AutoDraftBudget.day(for: time, calendar: calendar)
        let isPaid = AIProviderSelection.isPaid(provider.id)
        let admitted = await Task.detached { () -> (enqueue: [MessageID], skip: [MessageID])? in
            guard let candidates = try? store.autoDraftCandidates(now: time, limit: Self.batchSize),
                  !candidates.isEmpty,
                  let used = try? store.autoDraftUsage(day: day),
                  let unfinished = try? store.unfinishedAutoDraftJobCount() else { return nil }
            // A message already queued is its own job: only the rest compete for the room left.
            let queued = (try? store.queuedAutoDraftMessageIDs()) ?? []
            let fresh = candidates.filter { !queued.contains($0) }
            let admitted = AutoDraftBudget.admit(fresh, isPaid: isPaid, cap: settings.dailyCap, used: used, unfinished: unfinished)
            try? store.skipAutoDrafts(messageIDs: admitted.skip, now: time)
            return admitted
        }.value
        guard let admitted, !admitted.enqueue.isEmpty else { return }
        // The read took a moment: the choice may have changed, and queued jobs name their provider.
        let current = self.provider()
        guard current.id == provider.id, current.isAvailable, self.settings().isEnabled else {
            runsAgain = true
            return
        }
        try? await enqueue(admitted.enqueue, provider.id)
    }
}
