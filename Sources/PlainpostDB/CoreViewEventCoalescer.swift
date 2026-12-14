import Foundation
import PlainpostProtocolTypes
import Synchronization

/// The writer core's events as the views hear them (`CoreChangeSignal.viewEvent`), with an account's `SyncState`s
/// thinned out, on both apps: the Mac service forwards these across processes (`ServiceCoreEventForwarding`) and the
/// iPhone's engine posts them in process (`IOSCoreMailEngine`). The core reports a sync's state once per page, so a
/// big first sync would wake every following view many times a second; the hint names only the account (the views
/// read the progress from the core), so fewer hints lose nothing.
///
/// Per account: a phase change, or a pass that ended (`done`, `failed`, `stopped`), is posted at once; a state in the
/// same phase is posted at once when the last hint is `interval` old, and otherwise as one trailing hint `interval`
/// after the last, so the views always read the latest state. Every other view event goes straight through, one hint
/// each: `MailIntentEnded` above all is never folded, since each change's end matters to "Waiting to sync".
public final class CoreViewEventCoalescer: Sendable {
    public typealias Schedule = @Sendable (_ after: TimeInterval, _ work: @escaping @Sendable () -> Void) -> Void

    private struct Account {
        var phase: CoreAPIV1.SyncStatePhase?
        var lastPost: TimeInterval = -.infinity
        /// The pending trailing hint's token, if one is due; a newer hint (or a newer trailing one) replaces it.
        var trailing: UInt64?
    }

    private struct State {
        var accounts: [String: Account] = [:]
        var nextToken: UInt64 = 0
    }

    private enum Decision {
        case post
        case trail(after: TimeInterval, token: UInt64)
        case none
    }

    private let interval: TimeInterval
    private let now: @Sendable () -> TimeInterval
    private let schedule: Schedule
    private let post: @Sendable (CoreChangeSignal.Event) -> Void
    private let state = Mutex(State())

    /// `now`, `schedule`: the clock (seconds, monotonic) and the trailing hint's timer; tests pass a manual pair.
    public init(
        interval: TimeInterval = 1,
        now: @escaping @Sendable () -> TimeInterval = { ProcessInfo.processInfo.systemUptime },
        schedule: @escaping Schedule = { after, work in DispatchQueue.global(qos: .utility).asyncAfter(deadline: .now() + after, execute: work) },
        post: @escaping @Sendable (CoreChangeSignal.Event) -> Void
    ) {
        self.interval = interval
        self.now = now
        self.schedule = schedule
        self.post = post
    }

    /// One of the writer core's events: its view hint now, later, or folded into one that is already due.
    public func handle(_ event: CoreAPIV1.CoreEvent) {
        guard case .syncState(let sync) = event else {
            if let hint = CoreChangeSignal.viewEvent(event) { post(hint) }
            return
        }
        let accountID = sync.accountID
        let at = now()
        let decision = state.withLock { state -> Decision in
            var account = state.accounts[accountID] ?? Account()
            defer { state.accounts[accountID] = account }
            let ended = [.done, .failed, .stopped].contains(sync.phase)
            let changed = account.phase != sync.phase
            account.phase = sync.phase
            if changed || ended || at - account.lastPost >= interval {
                account.lastPost = at
                account.trailing = nil
                return .post
            }
            if account.trailing != nil { return .none }
            state.nextToken &+= 1
            account.trailing = state.nextToken
            return .trail(after: account.lastPost + interval - at, token: state.nextToken)
        }
        switch decision {
        case .post: post(.syncStateChanged(accountID: accountID))
        case .trail(let after, let token):
            schedule(after) { [weak self] in self?.postTrailing(accountID, token: token) }
        case .none: break
        }
    }

    private func postTrailing(_ accountID: String, token: UInt64) {
        let at = now()
        let due = state.withLock { state -> Bool in
            guard state.accounts[accountID]?.trailing == token else { return false }
            state.accounts[accountID]?.trailing = nil
            state.accounts[accountID]?.lastPost = at
            return true
        }
        if due { post(.syncStateChanged(accountID: accountID)) }
    }
}
