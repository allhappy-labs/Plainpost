import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

@MainActor
public protocol SyncNodeFeatureGating: AnyObject {
    func availability(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAvailability

    /// The core's whole answer: where the feature runs, or why not (`SyncNodeFeatureHiddenReason`) and whether
    /// that is certain. Entry points route on it (`RemindMeRoute`).
    func answer(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAnswer

    /// True only when `.hidden` is certain: the account is known not to be able to run it here, or the Node's
    /// feature list was read and lacks it. A source or list that couldn't be read is `.hidden` for the UI but not
    /// definite. Callers that move user data on a hide (held scheduled messages) ask this, so a transient read
    /// failure moves nothing.
    func isDefinitelyHidden(_ feature: SyncNodeFeature, for accountID: AccountID) -> Bool

    /// Asks again and announces on `changes` if any answer moved. Called from a task, a timer or a change signal,
    /// never from a view body: `availability` itself never publishes, so a body can ask it freely.
    func refresh()

    /// Fires when an answer may have changed (the Node went to fallback or came back, its feature list changed),
    /// so a screen showing a Node-only entry point redraws.
    var changes: AnyPublisher<Void, Never> { get }
}

extension SyncNodeFeatureGating {
    public func refresh() {}

    public var changes: AnyPublisher<Void, Never> { Empty(completeImmediately: false).eraseToAnyPublisher() }

    /// A gate that knows only availability (a fixture): hidden reads as a Direct account offered Plainpost Sync.
    public func answer(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAnswer {
        let availability = availability(of: feature, for: accountID)
        return availability == .hidden ? .hidden(.needsSync, definite: true) : SyncNodeFeatureAnswer(availability: availability)
    }

    public func isDefinitelyHidden(_ feature: SyncNodeFeature, for accountID: AccountID) -> Bool {
        let answer = answer(of: feature, for: accountID)
        return answer.availability == .hidden && answer.definite
    }
}

/// The live gate, both apps: it asks the core (`FeatureAvailability`, core-account-registry design §3), which answers
/// over the account's source, its Node's last read capabilities and the platform's device jobs. Swift decides
/// nothing here. Answers are kept for `reloadInterval` (a view body asks often; the Mac service writes the mode from
/// another process), and asked again when the Node client's state or mirror moves: a Node's changed feature list
/// emits no event of its own, so those signals and the store's are when an answer may have moved.
@MainActor
public final class SyncNodeFeatureGate: ObservableObject, SyncNodeFeatureGating {
    /// One account's answers for every feature, from the core; a throw is a read that failed.
    public typealias Answers = @MainActor (AccountID, CoreAPIV1.FeatureMembership?) throws -> [CoreAPIV1.FeatureAnswer]

    private let answers: Answers
    private let membership: @MainActor () -> CoreAPIV1.FeatureMembership?
    private let reloadInterval: TimeInterval
    private let now: () -> Date
    private var cache: [AccountID: (answers: [SyncNodeFeature: SyncNodeFeatureAnswer], at: Date)] = [:]
    private let changeSubject = PassthroughSubject<Void, Never>()
    private var signalObservers: [(NSObjectProtocol, NotificationCenter)] = []

    public var changes: AnyPublisher<Void, Never> { changeSubject.eraseToAnyPublisher() }

    /// - Parameters:
    ///   - answers: the core's `FeatureAvailability` for one account and every feature.
    ///   - membership: whether this device belongs to a Sync Node (nil: let the core infer it from the sources); it
    ///     picks a Direct account's offer (needs Sync, or not on Sync yet).
    public init(
        answers: @escaping Answers,
        membership: @escaping @MainActor () -> CoreAPIV1.FeatureMembership? = { nil },
        reloadInterval: TimeInterval = 5,
        now: @escaping () -> Date = Date.init
    ) {
        self.answers = answers
        self.membership = membership
        self.reloadInterval = reloadInterval
        self.now = now
    }

    isolated deinit {
        for (observer, center) in signalObservers { center.removeObserver(observer) }
    }

    /// Asks again when the core says the Node client's state moved (`NodeClientState`), a mirror pass committed
    /// (`NodeMirrorCommitted`: the pass read the Node's features) or the store started over, as `center` hears the
    /// writer core's events (`CoreChangeSignal`; the Mac app hears the service's).
    public func reloadOnCoreSignals(center: NotificationCenter) {
        observe(CoreChangeSignal.notificationName, on: center) { notification in
            switch CoreChangeSignal.event(from: notification) {
            case .nodeStatusChanged?, .nodeMirrorCommitted?, .storeReset?: true
            default: false
            }
        }
    }

    /// Asks again when the accounts change (an account added, removed, or moved to or from a Node).
    public func reloadOnAccountChanges(center: NotificationCenter = .default) {
        observe(MailStoreChangeSignal.notificationName, on: center) { MailStoreChangeSignal.scope(from: $0) == .accounts }
    }

    private func observe(_ name: Notification.Name, on center: NotificationCenter, when matches: @escaping @Sendable (Notification) -> Bool) {
        let observer = center.addObserver(forName: name, object: nil, queue: .main) { [weak self] notification in
            guard matches(notification) else { return }
            MainActor.assumeIsolated { self?.reload() }
        }
        signalObservers.append((observer, center))
    }

    /// Asks the core again for every account it was asked about, and announces when any answer moved. Never call it
    /// from a view body.
    public func reload() {
        let before = cache.mapValues(\.answers)
        cache = [:]
        var changed = false
        for (accountID, old) in before where load(accountID) != old { changed = true }
        guard changed else { return }
        objectWillChange.send()
        changeSubject.send()
    }

    public func refresh() { reload() }

    public func availability(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAvailability {
        answer(of: feature, for: accountID).availability
    }

    public func answer(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAnswer {
        let answers: [SyncNodeFeature: SyncNodeFeatureAnswer]
        if let cached = cache[accountID], now().timeIntervalSince(cached.at) < reloadInterval {
            answers = cached.answers
        } else {
            answers = load(accountID)
        }
        return answers[feature] ?? .checkFailed
    }

    public func isDefinitelyHidden(_ feature: SyncNodeFeature, for accountID: AccountID) -> Bool {
        let answer = answer(of: feature, for: accountID)
        return answer.availability == .hidden && answer.definite
    }

    /// Reads one account's answers without announcing, so answering from a view body stays side-effect free. A
    /// failed read is a failed check for every feature: hidden, never definite.
    @discardableResult
    private func load(_ accountID: AccountID) -> [SyncNodeFeature: SyncNodeFeatureAnswer] {
        var loaded: [SyncNodeFeature: SyncNodeFeatureAnswer] = [:]
        if let listed = try? answers(accountID, membership()) {
            for answer in listed where answer.accountID == accountID.rawValue {
                for feature in SyncNodeFeature.allCases where feature.coreFeature == answer.feature {
                    loaded[feature] = SyncNodeFeatureAnswer(answer)
                }
            }
        }
        cache[accountID] = (loaded, now())
        return loaded
    }

    /// The core's answers for one account, every feature, from `store`'s reader core (both apps: the Mac app's
    /// reader answers from the service's store).
    public static func coreAnswers(store: SQLiteMailStore) -> Answers {
        { accountID, membership in
            try store.coreReads().featureAvailability(
                accountIDs: [accountID], features: SyncNodeFeature.allCases.map(\.coreFeature), membership: membership)
        }
    }
}

/// For sessions without a store or a Sync Node: every Node-only feature is hidden.
@MainActor
public final class HiddenSyncNodeFeatureGate: SyncNodeFeatureGating {
    public init() {}
    public func availability(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAvailability { .hidden }
}
