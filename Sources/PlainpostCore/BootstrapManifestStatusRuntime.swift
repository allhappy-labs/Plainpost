import Foundation
import PlainpostProtocolTypes
import Synchronization

/// The process core's `BootstrapManifestStatus` read (#87, design §6): the account bootstrap manifest the core holds,
/// bundled or refreshed from Central, and whether the app needs an update. `PlainpostCoreRuntime.start` installs it
/// with the core (the iPhone's writer, the Mac app's reader). PlainpostUI and PlainpostAccountRuntime can't import
/// the bridge, so they read it here.
///
/// Until a core is installed (it didn't open, or a test process), `read()` is nil: the apps verify with the bundled
/// manifest and show no update notice.
public enum BootstrapManifestStatusRuntime {
    public typealias Read = @Sendable () throws -> CoreAPIV1.BootstrapManifestStatusResult

    private static let current = Mutex<Read?>(nil)

    public static func install(_ read: @escaping Read) {
        current.withLock { $0 = read }
    }

    public static var isInstalled: Bool { current.withLock { $0 != nil } }

    /// The core's answer, or nil when no core is installed or the read failed (logged by the caller's core).
    public static func read() -> CoreAPIV1.BootstrapManifestStatusResult? {
        guard let read = current.withLock({ $0 }) else { return nil }
        return try? read()
    }

    #if DEBUG
    /// Tests: forget the installed read.
    public static func uninstallForTesting() {
        current.withLock { $0 = nil }
    }
    #endif
}
