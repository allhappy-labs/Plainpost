import Combine
import Foundation
import PlainpostDB

/// Keeps the Sync Node page's pending switches in step with the core's switcher on both apps (client-runtime B4f):
/// checks once, again on each accounts change (a switch's `sourceChanged`, the core's `AccountsChanged`
/// re-read, an attach or release), and every `recheckInterval` (a minute) only while a switch still
/// waits, since a waiting switch that turns into a problem changes nothing else the app hears. With no switch
/// waiting, nothing runs on a timer (the iPhone read the switcher's diagnosis every minute).
@MainActor
public final class NodePendingSwitchFollower {
    /// How often a waiting switch is checked (one turning into a problem raises no change of its own).
    public static let recheckInterval: Duration = .seconds(60)
    private let storeChanges: MailStoreChangeMonitor
    private let recheckInterval: Duration

    public convenience init() { self.init(storeChanges: MailStoreChangeMonitor()) }

    init(storeChanges: MailStoreChangeMonitor, recheckInterval: Duration = NodePendingSwitchFollower.recheckInterval) {
        self.storeChanges = storeChanges
        self.recheckInterval = recheckInterval
    }

    /// Runs `check` (true while a switch waits) until the calling task is cancelled.
    public func follow(_ check: @escaping @MainActor () async -> Bool) async {
        let (stream, continuation) = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
        let subscription = storeChanges.$accountRevision.dropFirst().sink { _ in continuation.yield() }
        var recheck: Task<Void, Never>?
        defer {
            subscription.cancel()
            recheck?.cancel()
        }
        continuation.yield()
        let interval = recheckInterval
        await withTaskCancellationHandler {
            for await _ in stream {
                guard !Task.isCancelled else { return }
                recheck?.cancel()
                recheck = nil
                guard await check(), !Task.isCancelled else { continue }
                recheck = Task {
                    do { try await Task.sleep(for: interval) } catch { return }
                    continuation.yield()
                }
            }
        } onCancel: {
            continuation.finish()
        }
    }
}

extension SyncNodeAccountMoveModel {
    /// A pending switch is still on its way (waiting for the Node's copy, or switching); a problem has stopped.
    var hasWaitingSwitch: Bool {
        pendingSwitches.values.contains { if case .problem = $0 { return false }; return true }
    }
}
