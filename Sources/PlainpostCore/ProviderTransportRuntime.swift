import Foundation
import Synchronization

/// The process's provider transport: the writer core, installed at composition by
/// `PlainpostCoreRuntime.start` (the Mac service and the iPhone app). It is what
/// `MailTransportClientFactory` and the composition roots hand to every SMTP, Graph and OAuth
/// caller that isn't given one explicitly. PlainpostCore can't import the bridge (A8), so the
/// bridge installs it here, as it installs the rule evaluator (`MailRuleEvaluation.install`).
///
/// Until a core is installed (it didn't open, or the process never starts one, like the Mac app,
/// whose reader core may not send), every call fails with `UnavailableProviderTransport`'s
/// `unavailable` failure: a send is "nothing was sent, try again" (`unreachableBeforeData`, which
/// the failure policy holds and retries), and a token call is "Google/Microsoft unreachable".
/// Nothing crashes and nothing is dropped.
public enum ProviderTransportRuntime {
    private static let current = Mutex<(any ProviderTransport)?>(nil)
    private static let setupOnly = Mutex<(any ProviderTransport)?>(nil)

    /// Installs `transport` for the process.
    public static func install(_ transport: any ProviderTransport) {
        current.withLock { $0 = transport }
    }

    /// The installed transport, or the unavailable one.
    public static var installed: any ProviderTransport {
        current.withLock { $0 } ?? UnavailableProviderTransport()
    }

    /// Whether a transport is installed.
    public static var isInstalled: Bool { current.withLock { $0 != nil } }

    /// Installs the transport for setup's stateless calls alone (`oauthExchange`, `googleProfile`):
    /// the Mac app's reader core, whose role allows only those (and `DetectProvider`). The app
    /// sends nothing itself; the service does.
    public static func installSetup(_ transport: any ProviderTransport) {
        setupOnly.withLock { $0 = transport }
    }

    /// The transport for setup's code exchange and identity check: the setup-only one where a
    /// process installed it (the Mac app), else `installed`.
    public static var setup: any ProviderTransport {
        setupOnly.withLock { $0 } ?? installed
    }

    #if DEBUG
    /// Tests: forget the installed transport.
    public static func uninstallForTesting() {
        current.withLock { $0 = nil }
        setupOnly.withLock { $0 = nil }
    }
    #endif
}

/// The transport of a process whose core didn't start: every call fails before any I/O with a
/// `ProviderFailure` of kind `unavailable`, which the adapters read as "not reached, nothing was
/// sent" (`SMTPClientError.unreachableBeforeData`, `GoogleOAuthError.unavailable`,
/// `MicrosoftOAuthError.unavailable`, Graph's `unreachableBeforeData`).
public struct UnavailableProviderTransport: ProviderTransport {
    public static let message = "The Plainpost mail core isn't running."

    public init() {}

    private func fail() -> ProviderFailure {
        ProviderFailure(kind: .unavailable, phase: .connect, message: Self.message)
    }

    public func sendSMTP(_ submission: ProviderSMTPSubmission) async throws -> ProviderSMTPReceipt { throw fail() }
    public func sendGraph(_ submission: ProviderGraphSubmission) async throws -> ProviderGraphAnswer { throw fail() }
    public func oauthExchange(_ request: ProviderOAuthExchange) async throws -> ProviderOAuthTokens { throw fail() }
    public func oauthRefresh(_ request: ProviderOAuthRefresh) async throws -> ProviderOAuthTokens { throw fail() }
    public func googleProfile(accessToken: String) async throws -> String { throw fail() }
    public func microsoftVerify(accessToken: String) async throws -> String { throw fail() }
}

/// The process's transport, looked up on each call (`ProviderTransportRuntime.installed`, or
/// `.setup`), so a client made before the core opened still uses it once it has.
public struct ProcessProviderTransport: ProviderTransport {
    public enum Slot: Sendable { case writer, setup }

    public let slot: Slot

    public init(_ slot: Slot = .writer) {
        self.slot = slot
    }

    private var current: any ProviderTransport {
        switch slot {
        case .writer: ProviderTransportRuntime.installed
        case .setup: ProviderTransportRuntime.setup
        }
    }

    public func sendSMTP(_ submission: ProviderSMTPSubmission) async throws -> ProviderSMTPReceipt {
        try await current.sendSMTP(submission)
    }
    public func sendGraph(_ submission: ProviderGraphSubmission) async throws -> ProviderGraphAnswer {
        try await current.sendGraph(submission)
    }
    public func oauthExchange(_ request: ProviderOAuthExchange) async throws -> ProviderOAuthTokens {
        try await current.oauthExchange(request)
    }
    public func oauthRefresh(_ request: ProviderOAuthRefresh) async throws -> ProviderOAuthTokens {
        try await current.oauthRefresh(request)
    }
    public func googleProfile(accessToken: String) async throws -> String {
        try await current.googleProfile(accessToken: accessToken)
    }
    public func microsoftVerify(accessToken: String) async throws -> String {
        try await current.microsoftVerify(accessToken: accessToken)
    }
}
