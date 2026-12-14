import Foundation
import os
import PlainpostAccountProtocol
import PlainpostNodeTransport

private let nodeAccountMonitorLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-account-trust")

/// Whether a trust monitor that can't be made says so (both apps' Node clients): once per run of failures, not on
/// every Node answer that asks for the monitor while the device identity doesn't read. A monitor made ends the run.
public final class NodeAccountTrustMonitorFailures: @unchecked Sendable {
    private let lock = NSLock()
    private var failing = false

    public init() {}

    /// A try failed: true for the first of a run.
    public func failed() -> Bool {
        lock.withLock {
            defer { failing = true }
            return !failing
        }
    }

    /// A monitor was made: the next failure is logged again.
    public func succeeded() {
        lock.withLock { failing = false }
    }
}

/// Runs a Node-account device's trust sync when its session says the trust
/// may have changed (§4.3): when the session starts, when a held mail delta
/// request answers `trustHeadChanged`, when the status head differs from
/// the device's, after a 401, and when the Node answers `403
/// device-removed`. Only a verified chain ends the session (§6.3): a
/// removal claim the chain doesn't show changes nothing.
public final class NodeAccountTrustMonitor: @unchecked Sendable {
    public typealias Outcome = NodeAccountTrustSync.Outcome

    private let membership: NodeAccountMembership
    private let trust: AccountTrustCoordinator
    private let nodeAccounts: NodeAccountStore
    private let endpointStore: SyncNodeEndpointStore
    private let onOutcome: (@Sendable (Outcome) -> Void)?
    private let lock = NSLock()
    private var sync: NodeAccountTrustSync?
    private var running = false
    private var again = false
    private var lastOutcome: Outcome?
    private var ended = false
    /// The monitor's own sync is running: answers to its requests, and to any
    /// sent meanwhile, don't signal again (a 401 or an unverifiable removal
    /// answer would otherwise loop).
    private var syncing = false
    /// Failed syncs in a row, and when the next may start: 1 s, doubling, at
    /// most 5 minutes.
    private var failures = 0
    private var notBefore: ContinuousClock.Instant?
    private var deferred = false
    static let maximumBackoff: Duration = .seconds(300)

    public init(membership: NodeAccountMembership, trust: AccountTrustCoordinator, nodeAccounts: NodeAccountStore, endpointStore: SyncNodeEndpointStore, onOutcome: (@Sendable (Outcome) -> Void)? = nil) {
        self.membership = membership; self.trust = trust; self.nodeAccounts = nodeAccounts; self.endpointStore = endpointStore; self.onOutcome = onOutcome
    }

    /// Connects the monitor to the session's signed sender. Until then
    /// signals wait.
    public func attach(_ sender: any NodeSignedRequestCapturing) {
        let client = NodeTrustClient(sender: sender, accountID: membership.accountID, nodeID: membership.nodeID)
        lock.withLock { sync = NodeAccountTrustSync(trust: trust, client: client, membership: membership, nodeAccounts: nodeAccounts) }
    }

    /// The last sync's outcome, for the Sync Node page.
    public var outcome: Outcome? { lock.withLock { lastOutcome } }

    /// Whether this device's verified chain removed it; the session is over.
    public var hasEnded: Bool { lock.withLock { ended } }

    /// The session's response observer: it only schedules a sync.
    public var responseObserver: NodeSessionTransport.ResponseObserver {
        { [weak self] method, path, response in self?.observe(method: method, path: path, response: response) }
    }

    func observe(method: String, path: String, response: NodeHTTPResponse) {
        guard !lock.withLock({ syncing }) else { return }
        switch response.statusCode {
        case 401:
            signal()
        case 403:
            if let problem = try? NodeTrustProblemV1.decode(response.body), problem.code == .deviceRemoved { signal() }
        case 200 where method == "POST" && path == "/v1/mail/deltas":
            if (try? NodeSyncMailModeCodec.decodeMailDeltaPage(response.body))?.trustHeadChanged == true { signal() }
        case 200 where method == "GET" && path == "/v1/status":
            guard let head = (try? NodeSyncCodec.decodeStatusResult(response.body))?.trustHead else { return }
            compare(head)
        default:
            return
        }
    }

    /// An answer the core's lane saw (P6-h2: the lane is in Go, so the core's `NodeTrustSignal` event carries what
    /// `observe` read from the session's answers). `statusHead` is a status answer's trust head (a sync runs when it
    /// differs from this device's); nil is an answer that asks for one (a 401, a `403 device-removed`, a delta page's
    /// `trustHeadChanged`). Ignored while the monitor's own sync runs, as `observe` is.
    public func observeLaneAnswer(statusHead: NodeSyncTrustHead?) {
        guard !lock.withLock({ syncing }) else { return }
        guard let statusHead else { return signal() }
        compare(statusHead)
    }

    /// A sync when the Node's head isn't this device's.
    private func compare(_ head: NodeSyncTrustHead) {
        Task { [weak self] in
            guard let self, let local = try? await self.trust.currentState() else { return }
            let checkpoint = NodeTrustCheckpointV1(local)
            if head.commitDigest != AccountWireCodec.encodeBase64URL(checkpoint.commitDigest) || head.revision != checkpoint.revision.wireValue || head.epoch != checkpoint.epoch.wireValue {
                self.signal()
            }
        }
    }

    /// Schedules a sync; signals during a running sync run it once more.
    /// After failed syncs the next waits out its backoff (one deferred run).
    public func signal() {
        enum Step { case none, start, defer_(Duration) }
        let step: Step = lock.withLock {
            guard !ended else { return .none }
            if running { again = true; return .none }
            if let notBefore, ContinuousClock.now < notBefore {
                guard !deferred else { return .none }
                deferred = true
                return .defer_(notBefore - ContinuousClock.now)
            }
            running = true
            return .start
        }
        switch step {
        case .none:
            return
        case .defer_(let wait):
            Task.detached(priority: .utility) { [weak self] in
                try? await Task.sleep(for: wait)
                guard let self else { return }
                self.lock.withLock { self.deferred = false }
                self.signal()
            }
        case .start:
            Task.detached(priority: .utility) { [self] in
                while true {
                    let succeeded = (try? await self.synchronize()) != nil
                    let rerun: Bool = self.lock.withLock {
                        if succeeded {
                            self.failures = 0
                            self.notBefore = nil
                        } else {
                            self.failures += 1
                            let backoff = min(Duration.seconds(1 << min(self.failures - 1, 9)), Self.maximumBackoff)
                            self.notBefore = ContinuousClock.now + backoff
                        }
                        if self.again && !self.ended && succeeded { self.again = false; return true }
                        self.running = false
                        return false
                    }
                    guard rerun else { break }
                }
                // A signal that came in during a failed sync waits for the backoff.
                if self.lock.withLock({ () -> Bool in let pending = self.again; self.again = false; return pending }) { self.signal() }
            }
        }
    }

    /// One sync now. A verified removal ends this device's session: the
    /// stored session goes and the membership is marked removed.
    @discardableResult
    public func synchronize() async throws -> Outcome {
        guard let sync = lock.withLock({ self.sync }) else { throw NodeTrustClientError.unavailable }
        lock.withLock { syncing = true }
        defer { lock.withLock { syncing = false } }
        let outcome: Outcome
        do {
            outcome = try await sync.synchronize()
        } catch {
            nodeAccountMonitorLogger.error("node_account_trust_sync_failed error=\(String(reflecting: error), privacy: .public)")
            throw error
        }
        if case .removed = outcome {
            nodeAccountMonitorLogger.notice("node_account_removed_by_verified_chain")
            try NodeAccountSession.remove(membership: membership, store: endpointStore)
            try nodeAccounts.markRemoved(accountID: membership.accountID, deviceID: membership.deviceID)
            lock.withLock { ended = true }
        }
        lock.withLock { lastOutcome = outcome }
        onOutcome?(outcome)
        return outcome
    }
}
