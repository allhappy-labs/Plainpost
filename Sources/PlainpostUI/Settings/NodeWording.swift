import Combine
import Foundation
import Observation
import Synchronization

import PlainpostCore

/// What the apps call this device's Node (`PlainpostNodeWording`, below the apps so lower layers
/// share its phrases).
///
/// Views and copy that know their Node take a wording; everywhere else reads `current`, which the
/// app sets once it knows whether this device is in a hosted Node (`follow(_:)`). `current` is
/// observable, so a view that read it redraws when it changes.
public typealias NodeWording = PlainpostNodeWording

public extension NodeWording {
    /// Calendar can't open without a Node.
    var calendarUnavailable: String {
        isHosted ? PlainpostSyncCopy.calendarNeedsSync : "Connect your server to set up Google Calendar or CalDAV."
    }

    /// This device's wording now: hosted once the app knows its Node is Plainpost Sync's.
    static var current: NodeWording { NodeWordingStore.shared.wording }

    /// Keeps `current` in step with whether this device is in a hosted Node, and remembers it in
    /// `defaults` so the next launch's first frame already has it. The app calls it once with the
    /// model it made; tests never do, so `current` stays `.selfHost` there and nothing is read or
    /// written in `defaults`.
    @MainActor
    static func follow(_ sync: PlainpostSyncModel, persistingIn defaults: UserDefaults? = .standard) {
        NodeWordingStore.shared.follow(sync, persistingIn: defaults)
    }
}

/// Where `NodeWording.current` lives: readable from any isolation, and observable.
public final class NodeWordingStore: Observable, Sendable {
    public static let shared = NodeWordingStore()
    /// The last-known "this device is in a hosted Node", one Bool (P1-owned key).
    public static let hostedKey = "plainpost.hostedSync.wordingHosted.v1"

    private let registrar = ObservationRegistrar()
    private let value = Mutex(NodeWording.selfHost)
    @MainActor private var subscriptions: [AnyCancellable] = []
    @MainActor private var defaults: UserDefaults?

    public init() {}

    public var wording: NodeWording {
        get {
            registrar.access(self, keyPath: \.wording)
            return value.withLock { $0 }
        }
        set {
            // Check and set in one lock; observers hear only a real change. The shared store
            // speaks for this process, so the words made below the views follow it, in the same
            // lock.
            let shared = self === Self.shared
            let changed = value.withLock { current in
                guard current != newValue else { return false }
                current = newValue
                if shared { NodeWording.process = newValue }
                return true
            }
            guard changed else { return }
            registrar.withMutation(of: self, keyPath: \.wording) {}
        }
    }

    /// Seeds the wording from `defaults` (when given), then follows `sync`: its hosted reading,
    /// and the end of its hosted membership (an erase that finished). A second call replaces the
    /// first: the earlier model's observations are cancelled before the new ones start, so only
    /// the last model followed moves the wording.
    @MainActor
    public func follow(_ sync: PlainpostSyncModel, persistingIn defaults: UserDefaults? = nil) {
        subscriptions.forEach { $0.cancel() }
        subscriptions = []
        self.defaults = defaults
        if let defaults { wording = defaults.bool(forKey: Self.hostedKey) ? .hosted : .selfHost }
        // The model starts out not knowing (false); only what it reads afterwards counts, so the
        // seeded wording stands until then (and when the Node's status can't be read).
        subscriptions.append(sync.$memberOfHostedNode.dropFirst().sink { [weak self] hosted in
            MainActor.assumeIsolated { self?.setHosted(hosted) }
        })
        subscriptions.append(sync.hostedMembershipEnded.sink { [weak self] in
            MainActor.assumeIsolated { self?.setHosted(false) }
        })
    }

    @MainActor
    private func setHosted(_ hosted: Bool) {
        wording = hosted ? .hosted : .selfHost
        if hosted { defaults?.set(true, forKey: Self.hostedKey) } else { defaults?.removeObject(forKey: Self.hostedKey) }
    }
}
