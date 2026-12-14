import Foundation

/// Runs queued jobs in this process, for an app with no background helper to
/// launch (iOS). Each signal drains every job the runtime may claim that is due;
/// a signal during a drain runs one more pass, so no job waits for the next one.
/// A job queued for later (the Undo window of Block) wakes the worker itself when it
/// falls due; a retry backoff does not.
public final class InProcessOperationWorkerSignal: OperationWorkerSignaling, @unchecked Sendable {
    private let runtime: LocalOperationRuntime
    private let now: @Sendable () -> Date
    private let sleep: @Sendable (Duration) async throws -> Void
    private let lock = NSLock()
    private var isDraining = false
    private var drainAgain = false
    private var wake: Task<Void, Never>?

    public init(
        runtime: LocalOperationRuntime,
        now: @escaping @Sendable () -> Date = { Date() },
        sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
    ) {
        self.runtime = runtime
        self.now = now
        self.sleep = sleep
    }

    deinit {
        wake?.cancel()
    }

    /// Returns at once; the drain runs on its own task.
    public func signalWork() async throws {
        guard claimDrain() else { return }
        Task.detached(priority: .utility) { [self] in
            repeat {
                // A failed job is rescheduled with backoff, so the loop ends at the
                // first pass that finds nothing due.
                while (try? await runtime.processNextJobContinuingAfterFailure()) != nil {}
            } while finishDrain()
            scheduleWake()
        }
    }

    /// Waits for the current drain, for tests.
    package func waitUntilIdle() async {
        while lock.withLock({ isDraining }) {
            try? await Task.sleep(for: .milliseconds(10))
        }
    }

    /// Sleeps until the next job queued for later is due, then drains again. Only jobs deferred
    /// when they were queued count (Block's Undo window): a retry backoff waits for the next
    /// user action or sync signal, so a device that is offline doesn't burn a job's attempts
    /// and lose its write-back. Replaces any earlier wake; the read and the install happen under
    /// the lock, so an older drain can't overwrite a newer wake.
    private func scheduleWake() {
        lock.withLock {
            wake?.cancel()
            wake = nil
            let current = now()
            guard let due = try? runtime.nextDeferredJobAvailability(after: current) else { return }
            wake = Task.detached(priority: .utility) { [weak self, sleep] in
                try? await sleep(.seconds(max(0, due.timeIntervalSince(current)) + 0.05))
                guard !Task.isCancelled, let self else { return }
                try? await self.signalWork()
            }
        }
    }

    private func claimDrain() -> Bool {
        lock.withLock {
            guard !isDraining else {
                drainAgain = true
                return false
            }
            isDraining = true
            return true
        }
    }

    /// True when a signal arrived during the drain and another pass must run.
    private func finishDrain() -> Bool {
        lock.withLock {
            if drainAgain {
                drainAgain = false
                return true
            }
            isDraining = false
            return false
        }
    }
}
