import Foundation
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// The service's writer core's events, to the Mac app (P4-f2): `MailboxChanged{seq}`, `StoreReset` and
/// `NewMail` (and `JobLate`/`JobFailed`, P6-j2; `NodeClientState` and `SyncState`, B4a-b; `MailIntentEnded`, #48) become `CoreChangeSignal`s (a distributed notification). The engine hands an event to its
/// observers after handling it, so by the time the app hears of a change the service's replay has run the
/// Swift follow-ups and queued its new-mail alerts, and after a reset the service has reattached and set every
/// consumer back to 0. The app follows the log from there (`MacCoreChangeFollower`).
enum ServiceCoreEventForwarding {
    static func install(
        on engine: CoreMailEngine,
        post: @escaping @Sendable (CoreChangeSignal.Event) -> Void = { CoreChangeSignal.post($0) },
        mailCommitted: @escaping @Sendable () -> Void = PlainpostNodeMirrorSignal.postMailCommitted
    ) {
        // The view events go through the coalescer: a sync's states arrive once per page, and each hint wakes the
        // app's views across processes.
        let views = CoreViewEventCoalescer(post: post)
        engine.observeEvents { event in
            if let hint = changeLogHint(event) { post(hint) } else { views.handle(event) }
            // A finished Direct pass (the monitor's, IDLE's, a refresh) gets the app's post-sync work (Smart
            // Inbox, search upkeep) as a Node mirror commit does: the same hint, `PlainpostNodeMirrorSignal`.
            if passFinished(event) { mailCommitted() }
        }
    }

    /// Whether the event ends a sync pass that may have committed mail.
    static func passFinished(_ event: CoreAPIV1.CoreEvent) -> Bool {
        if case .syncState(let state) = event, state.phase == .done { return true }
        return false
    }

    /// What the app hears of one core event; nil for the ones it doesn't (logs, faults). The change log's hints
    /// are the service's own; the rest are what both apps' views hear (`CoreChangeSignal.viewEvent`, posted through
    /// `CoreViewEventCoalescer`).
    static func forwarded(_ event: CoreAPIV1.CoreEvent) -> CoreChangeSignal.Event? {
        changeLogHint(event) ?? CoreChangeSignal.viewEvent(event)
    }

    /// The change log's hints, posted as they come: each names the seq the app follows to.
    static func changeLogHint(_ event: CoreAPIV1.CoreEvent) -> CoreChangeSignal.Event? {
        switch event {
        case .mailboxChanged(let changed): .mailboxChanged(seq: Int64(changed.seq))
        case .newMail: .newMail
        default: nil
        }
    }
}
