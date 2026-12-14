import Foundation
#if os(iOS)
import UIKit
#endif

/// Whether the app is in front of the user. iOS suspends an app in the background and its
/// open network requests die, so a chat needs to know when that happened and when it is over.
/// On the Mac the app is never suspended: it always counts as active.
@MainActor
final class AgentAppActivity {
    private(set) var isActive: Bool
    /// Called with the new value on every change. The chat that owns this sets it.
    var onChange: ((Bool) -> Void)?

    init(isActive: Bool = true) { self.isActive = isActive }

    func set(active: Bool) {
        guard active != isActive else { return }
        isActive = active
        onChange?(active)
    }

    /// Follows the app: inactive from entering the background until it is active again. It
    /// starts as active, which is where a chat the user can type into is.
    static func system() -> AgentAppActivity {
        let activity = AgentAppActivity()
        #if os(iOS)
        let center = NotificationCenter.default
        _ = center.addObserver(forName: UIApplication.didEnterBackgroundNotification, object: nil, queue: .main) { [weak activity] _ in
            MainActor.assumeIsolated { activity?.set(active: false) }
        }
        _ = center.addObserver(forName: UIApplication.didBecomeActiveNotification, object: nil, queue: .main) { [weak activity] _ in
            MainActor.assumeIsolated { activity?.set(active: true) }
        }
        #endif
        return activity
    }
}

/// The background-execution assertion a running turn holds, so iOS gives a reply a little
/// time to finish after the app leaves the foreground. `begin` returns the assertion's ID and
/// takes what to run if the time runs out; `end` releases it.
struct AgentTurnBackgroundTask {
    typealias Begin = @MainActor (_ name: String, _ expiry: @escaping @MainActor @Sendable () -> Void) -> Int
    typealias End = @MainActor (_ id: Int) -> Void

    let begin: Begin
    let end: End

    /// Holds nothing: the Mac, and tests.
    static let none = AgentTurnBackgroundTask(begin: { _, _ in 0 }, end: { _ in })

    #if os(iOS)
    /// `UIApplication`'s background-task assertion.
    static let system = AgentTurnBackgroundTask(
        begin: { name, expiry in
            UIApplication.shared.beginBackgroundTask(withName: name, expirationHandler: expiry).rawValue
        },
        end: { id in
            let task = UIBackgroundTaskIdentifier(rawValue: id)
            guard task != .invalid else { return }
            UIApplication.shared.endBackgroundTask(task)
        }
    )
    #else
    static let system = none
    #endif
}
