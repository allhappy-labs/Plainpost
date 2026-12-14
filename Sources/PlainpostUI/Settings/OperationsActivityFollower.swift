import Combine
import Foundation
import PlainpostDB

/// When Settings › Advanced reads its activity again while the page is open, on both apps (client-runtime B4c; it
/// read everything every 2 s): job writes (`.operations` store changes: a job queued, claimed, moved on, paused or
/// ended; its progress, `.jobProgress`, at most once a second), mail changes (a sync's new mail, Smart Inbox's moves, the last sync) and the core's sync and job events
/// (`CoreChangeSignal.syncStateChanged`, `jobsChanged`). Never on a timer.
@MainActor
final class OperationsActivityFollower {
    private let storeChanges: MailStoreChangeMonitor
    private let coreChanges: NotificationCenter?

    /// `storeChanges`: the page's own store-change observer (a surface of its own); `coreChanges`: where the writer
    /// core's events arrive (nil: none are followed). Tests pass private centers for both.
    init(storeChanges: MailStoreChangeMonitor = MailStoreChangeMonitor(), coreChanges: NotificationCenter? = CoreChangeSignal.appCenter) {
        self.storeChanges = storeChanges
        self.coreChanges = coreChanges
    }

    /// Runs `refresh` now, then after each signal (signals during a refresh run it once more), until the calling
    /// task is cancelled (the page went away).
    func follow(_ refresh: @escaping @MainActor () async -> Void) async {
        let (stream, continuation) = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
        var subscriptions: Set<AnyCancellable> = []
        storeChanges.$operationRevision.dropFirst().sink { _ in continuation.yield() }.store(in: &subscriptions)
        // A running job's progress (at most once a second): the page's progress bar.
        storeChanges.$jobProgressRevision.dropFirst().sink { _ in continuation.yield() }.store(in: &subscriptions)
        storeChanges.$mailboxRevision.dropFirst().sink { _ in continuation.yield() }.store(in: &subscriptions)
        let token = coreChanges?.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { notification in
            switch CoreChangeSignal.event(from: notification) {
            case .syncStateChanged?, .jobsChanged?: continuation.yield()
            default: break
            }
        }
        defer {
            if let token { coreChanges?.removeObserver(token) }
            subscriptions.forEach { $0.cancel() }
        }
        continuation.yield()
        await withTaskCancellationHandler {
            for await _ in stream {
                guard !Task.isCancelled else { return }
                await refresh()
            }
        } onCancel: {
            continuation.finish()
        }
    }
}
