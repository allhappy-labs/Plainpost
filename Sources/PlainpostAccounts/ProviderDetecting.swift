import Foundation
import PlainpostCore
import Synchronization

/// Turns an address into a setup route. Detection runs in the Go mail core
/// (`core/provider/autoconfig`, Protocol/autoconfig-v1: the catalog, MX, ISPDB,
/// `autoconfig.<domain>`, `.well-known` and SRV, 8 s overall and 3 s per
/// stage), which `PlainpostCoreBridge.CoreProviderDetector` calls as
/// `DetectProvider`. Only the domain leaves the device. A fixed answer in tests.
public protocol ProviderDetecting: Sendable {
    /// Never fails: when nothing knew the domain, or detection couldn't run,
    /// the route is the open Server settings form with `MailSetupRoute.guess`.
    func route(for email: EmailAddress) async -> MailSetupRoute
}

/// The process's detector: the core's, installed with the core at composition
/// (`PlainpostCoreRuntime.start`: the Mac app's reader core, the iPhone's writer).
/// PlainpostUI can't import the bridge, so it uses `ProcessProviderDetector`,
/// which looks this up on each call.
///
/// Until a core is installed (it didn't open), every address routes to the Server
/// settings guess: setup still works by hand, nothing crashes.
public enum ProviderDetectionRuntime {
    private static let current = Mutex<(any ProviderDetecting)?>(nil)

    public static func install(_ detector: any ProviderDetecting) {
        current.withLock { $0 = detector }
    }

    /// The installed detector, or `UnavailableProviderDetector`.
    public static var installed: any ProviderDetecting {
        current.withLock { $0 } ?? UnavailableProviderDetector()
    }

    public static var isInstalled: Bool { current.withLock { $0 != nil } }

    #if DEBUG
    /// Tests: forget the installed detector.
    public static func uninstallForTesting() {
        current.withLock { $0 = nil }
    }
    #endif
}

/// The detector of a process whose core didn't open: the Server settings guess.
public struct UnavailableProviderDetector: ProviderDetecting {
    public init() {}

    public func route(for email: EmailAddress) async -> MailSetupRoute {
        .guess(for: email)
    }
}

/// The process's detector, looked up on each call, so a setup screen made
/// before the core opened still detects once it has.
public struct ProcessProviderDetector: ProviderDetecting {
    public init() {}

    public func route(for email: EmailAddress) async -> MailSetupRoute {
        await ProviderDetectionRuntime.installed.route(for: email)
    }
}

public extension MailSetupRoute {
    /// The open Server settings form prefilled with `imap.<domain>:993` SSL and
    /// `smtp.<domain>:587` STARTTLS for whatever follows the address's last "@"
    /// (trimmed, lowercased, without trailing dots): detection's "not found".
    static func guess(for email: EmailAddress) -> MailSetupRoute {
        let raw = email.rawValue
        let typed = raw.lastIndex(of: "@").map { String(raw[raw.index(after: $0)...]) } ?? ""
        return .serverSettings(prefill: .guess(domain: MailProviderCatalog.normalizedHost(typed)), note: nil)
    }
}
