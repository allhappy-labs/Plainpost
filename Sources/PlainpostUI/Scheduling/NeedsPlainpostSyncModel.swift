import Combine
import Foundation
import PlainpostCore

/// What the Needs Plainpost Sync sheet's buttons do. `turnOn` and `finishConnecting` are hosted
/// Sync's flows, nil until they can be offered.
public struct NeedsPlainpostSyncHooks {
    let turnOn: ((RemindMeFeature) -> Void)?
    let finishConnecting: (() -> Void)?
    let openOwnServer: () -> Void
    let openAccountSync: (AccountID) -> Void
}

/// The sheet's words for a route; nil for the routes that show no sheet.
struct NeedsPlainpostSyncCopy: Equatable {
    let title: String
    let body: String?

    /// In the Reminders view no conversation is in front of you.
    static func remindersBody(route: RemindMeRoute) -> String? {
        if case .needsSync(.remindMe) = route { return "It brings conversations back even when your devices are off." }
        return nil
    }

    init?(route: RemindMeRoute) {
        switch route {
        case .picker, .toast, .checkFailed:
            return nil
        case let .serverNeedsUpdate(feature):
            let name = switch feature {
            case .remindMe: "Remind Me"
            case .sendLater: "Send Later"
            case .followUps: "follow-up reminders"
            }
            title = "Your server needs an update for \(name)."
            body = nil
        case .needsSync(.remindMe):
            title = "Remind Me needs Plainpost Sync"
            body = "It brings this conversation back even when your devices are off."
        case .needsSync(.sendLater):
            title = "Send Later needs Plainpost Sync"
            body = "It sends your message at the right time even when your devices are off."
        case .needsSync(.followUps):
            title = "Follow-up reminders need Plainpost Sync"
            body = "It tells you when nobody replied, even when your devices are off."
        case let .accountNotOnSync(feature, email, _):
            title = "\(email) isn't on Plainpost Sync yet"
            let works = switch feature {
            case .remindMe: "Remind Me works"
            case .sendLater: "Send Later works"
            case .followUps: "Follow-up reminders work"
            }
            body = "\(works) once this account syncs with Plainpost Sync."
        }
    }
}

/// The Needs Plainpost Sync sheet's state, one per session, and the toasts of the routes that
/// show none. It never queues work (§12): the request is held in memory only, until the flow a
/// button opened closes, when the picker opens if the account can now run it, and it is dropped
/// either way.
@MainActor
public final class NeedsPlainpostSyncModel: ObservableObject {
    public struct PendingRequest: Equatable {
        let feature: RemindMeFeature
        let messageIDs: [MessageID]
        let accountID: AccountID
        /// What the picker stands beside when it opens.
        var anchors: [RemindMeAnchor] = []
        /// The compose window that asked, whose sheet this is; nil is the mail window's.
        var host: UUID?
    }

    enum Button: Equatable {
        case turnOn, ownServer, finishConnecting, accountSync, notNow, ok

        var title: String {
            switch self {
            case .turnOn: "Turn on Plainpost Sync"
            case .ownServer: "Use my own server"
            case .finishConnecting: "Finish connecting accounts"
            case .accountSync: "Sync this account"
            case .notNow: "Not now"
            case .ok: "OK"
            }
        }

        var identifier: String {
            switch self {
            case .turnOn: "needsSync.turnOn"
            case .ownServer: "needsSync.ownServer"
            case .finishConnecting: "needsSync.finishConnecting"
            case .accountSync: "needsSync.accountSync"
            case .notNow: "needsSync.notNow"
            case .ok: "needsSync.ok"
            }
        }
    }

    struct Toast: Equatable, Identifiable {
        let id = UUID()
        let title: String
        var offersRetry = false
    }

    @Published public private(set) var presented: RemindMeRoute?
    @Published private(set) var toast: Toast?

    /// Hosted Sync's two flows are connected after the session is made (`MailSession.connectHostedSync`).
    var hooks: NeedsPlainpostSyncHooks
    /// What opens instead of the Remind Me picker: compose's own pickers.
    private var resume: (() -> Void)?
    private let routeFor: (PendingRequest) -> RemindMeRoute
    private let openPicker: (PendingRequest) -> Void
    /// Reads the answers again, so a resume or retry doesn't ask a stale cache.
    private let refreshFacts: () -> Void
    /// What the failed check's Retry asks again.
    private var retryRequest: PendingRequest?
    /// The request behind the sheet, or behind the flow one of its buttons opened.
    private var pending: PendingRequest?

    public init(
        hooks: NeedsPlainpostSyncHooks,
        routeFor: @escaping (PendingRequest) -> RemindMeRoute,
        openPicker: @escaping (PendingRequest) -> Void,
        refreshFacts: @escaping () -> Void = {}
    ) {
        self.refreshFacts = refreshFacts
        self.hooks = hooks
        self.routeFor = routeFor
        self.openPicker = openPicker
    }

    /// The sheet's buttons, primary first.
    var buttons: [Button] { buttons(for: presented) }

    func buttons(for route: RemindMeRoute?) -> [Button] {
        switch route {
        case .needsSync:
            (hooks.turnOn == nil ? [] : [.turnOn]) + [.ownServer, .notNow]
        case let .accountNotOnSync(_, _, hosted):
            hosted ? (hooks.finishConnecting == nil ? [] : [.finishConnecting]) + [.notNow] : [.accountSync, .notNow]
        case .serverNeedsUpdate:
            [.ok]
        case .picker, .toast, .checkFailed, nil:
            []
        }
    }

    public func present(_ route: RemindMeRoute, for request: PendingRequest, resume: (() -> Void)? = nil) {
        self.resume = resume
        switch route {
        case .picker:
            openPicker(request)
        case let .toast(title):
            toast = Toast(title: title)
        case .checkFailed:
            retryRequest = request
            toast = Toast(title: RemindMeRoute.checkFailedToast, offersRetry: true)
        case .serverNeedsUpdate, .needsSync, .accountNotOnSync:
            pending = request
            presented = route
        }
    }

    func dismissToast() {
        toast = nil
        retryRequest = nil
    }

    func isPresenting(in host: UUID?) -> Bool { presented != nil && pending?.host == host }

    /// A toast with nothing behind it.
    func say(_ title: String) { toast = Toast(title: title) }

    func retry() {
        guard let request = retryRequest else { return }
        dismissToast()
        refreshFacts()
        present(routeFor(request), for: request)
    }

    public func turnOn() {
        guard let pending, let turnOn = hooks.turnOn else { return notNow() }
        presented = nil
        turnOn(pending.feature)
    }

    public func useOwnServer() {
        guard pending != nil else { return }
        presented = nil
        hooks.openOwnServer()
    }

    public func finishConnecting() {
        guard pending != nil, let finishConnecting = hooks.finishConnecting else { return notNow() }
        presented = nil
        finishConnecting()
    }

    public func syncThisAccount() {
        guard let pending else { return }
        presented = nil
        hooks.openAccountSync(pending.accountID)
    }

    /// Not now, OK, or the sheet closed any other way: the request is gone.
    public func notNow() {
        presented = nil
        pending = nil
        resume = nil
    }

    public func ok() { notNow() }

    /// The sheet went without a button (Esc). A button's own close already let `presented` go
    /// and keeps the request for its flow, so this only acts while the sheet still shows.
    func dismissedBySystem() {
        if presented != nil { notNow() }
    }

    /// The flow a button opened (hosted Sync's, or Settings) closed.
    public func flowDidClose() {
        guard presented == nil, let request = pending else { return }
        let resume = resume
        pending = nil
        self.resume = nil
        refreshFacts()
        guard routeFor(request).canRunNow else { return }
        if let resume { resume() } else { openPicker(request) }
    }

    /// A button of the content the Reminders view shows in place of its list, with no sheet.
    func perform(_ button: Button, for request: PendingRequest) {
        pending = request
        perform(button)
    }

    func perform(_ button: Button) {
        switch button {
        case .turnOn: turnOn()
        case .ownServer: useOwnServer()
        case .finishConnecting: finishConnecting()
        case .accountSync: syncThisAccount()
        case .notNow: notNow()
        case .ok: ok()
        }
    }
}
