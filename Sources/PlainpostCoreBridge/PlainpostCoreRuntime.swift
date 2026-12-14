import Foundation
import os
import PlainpostAccounts
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostSecrets
import Synchronization

/// The process's one core, opened at composition, with its rule evaluator installed
/// (`MailRuleEvaluation.install`) and, for a writer, its provider transport
/// (`ProviderTransportRuntime.install`: SMTP, Graph and OAuth go through it), and, for either role,
/// its provider detection (`ProviderDetectionRuntime.install`: the email-first setup's lookup). Each executable starts it once: the Mac service as the
/// writer, the Mac app (and its seeded mode) as a reader of the same directory, the iPhone app
/// as the writer. (The background agent evaluates no rules and starts none.)
public enum PlainpostCoreRuntime {
    private static let shared = Mutex<PlainpostCore?>(nil)

    /// The core's directory beside an app database: `<database folder>/Core`.
    public static func dataDirectory(besideDatabase databaseURL: URL) -> URL {
        databaseURL.deletingLastPathComponent().appendingPathComponent("Core", isDirectory: true)
    }

    /// The iPhone's reply bound (`Config.maxReplyBytes`, issue 91, AR-13 P3): the largest reply its core answers a
    /// call or a submit with. The body readers ask for byte budgets (`CoreReadClient.bodyPageBytes`, 4 MiB) and the
    /// rest stay well under it (`CoreReplyBoundTests`), so a reply never takes the phone's memory past this.
    public static let iPhoneMaxReplyBytes = 32 << 20

    /// The reply bound this platform's core runs with: `iPhoneMaxReplyBytes` on the iPhone; nil (the core's default,
    /// 256 MiB) on the Mac, whose service and app keep it.
    public static var platformMaxReplyBytes: Int? {
        #if os(iOS)
        iPhoneMaxReplyBytes
        #else
        nil
        #endif
    }

    /// Opens the core (or returns the one already open) and installs its rule evaluator and, for a
    /// writer, its provider transport. A reader (the Mac app) may submit only setup's stateless
    /// calls, so it's installed for those alone (`ProviderTransportRuntime.setup`); the process
    /// keeps the unavailable transport for everything else (the service sends).
    ///
    /// `allowTestAnchors` (DEBUG only: a Release bridge never sets it) lets SMTP trust a local
    /// test server's certificate, for the iPhone's mail fixture and the tests.
    ///
    /// A process has one core: a second start with another directory or role is a bug. It gets
    /// the core already open, logs the mismatch, and stops a DEBUG build.
    @discardableResult
    public static func start(
        dataDirectory: URL, role: CoreAPIV1.CoreRole, memoryLimitBytes: Int? = nil, allowTestAnchors: Bool = false,
        newMailWindow: Duration? = nil, debugHooks: Bool = false, syncIdle: Bool = false, resetStore: Bool = false,
        centralOrigin: String? = nil
    ) throws -> PlainpostCore {
        try shared.withLock { current in
            if let current {
                let open = current.configuration
                if open.dataDirectory.standardizedFileURL != dataDirectory.standardizedFileURL || open.role != role {
                    let mismatch = "PlainpostCoreRuntime.start(\(dataDirectory.path), \(role.rawValue)) after the core opened as (\(open.dataDirectory.path), \(open.role.rawValue)): a process has one core; the open one is kept."
                    CoreDiagnostics.logger.fault("\(mismatch, privacy: .public)")
                    assertionFailure(mismatch)
                }
                return current
            }
            #if DEBUG
            // Seeded-app and test seam: an unusable core directory, as a broken install would have. Reset Mail
            // Storage's open gets through, so the seeded app can show the way out working.
            if ProcessInfo.processInfo.environment["PLAINPOST_DEBUG_CORE_OPEN_FAILURE"] == "1", !resetStore {
                throw PlainpostCore.CoreError.openFailed(-3)
            }
            #endif
            #if DEBUG
            let testAnchors = allowTestAnchors
            let debug = debugHooks
            #else
            let testAnchors = false
            let debug = false
            #endif
            // Host requests go to the families installed in `CoreHostRequests`: the SecretStore port
            // once the composition has its vault (`installCredentialVault`), the Node host ports once the
            // Node client's host installs them.
            // Before the open: a writer resumes recorded deletions at once, and their secrets wait for the vault.
            if role == .writer { CoreHostRequests.writerCoreOpened() }
            let core = try PlainpostCore(configuration: .init(
                dataDirectory: dataDirectory, role: role, memoryLimitBytes: memoryLimitBytes,
                debugHooks: debug, allowTestAnchors: testAnchors, syncIdle: syncIdle, newMailWindow: newMailWindow,
                resetStore: resetStore, maxReplyBytes: platformMaxReplyBytes,
                // CR-6: the writer refreshes the accounts it loads from its store with the build's clients.
                oauthClients: role == .writer ? PlainpostCore.oauthClients(from: .main) : nil,
                centralOrigin: centralOrigin
            ), hostHandler: { request in try await CoreHostRequests.answer(request) })
            MailRuleEvaluation.install(PlainpostCoreMailRuleEvaluator(core: core))
            switch role {
            case .writer: ProviderTransportRuntime.install(core)
            case .reader: ProviderTransportRuntime.installSetup(core)
            }
            ProviderDetectionRuntime.install(CoreProviderDetector(core: core))
            // The account bootstrap manifest the core holds (#87): the apps' Central link verification and their
            // "Update Plainpost" notice read it (`BootstrapKeyManifestStore.fromCore`).
            BootstrapManifestStatusRuntime.install { try core.bootstrapManifestStatus() }
            current = core
            return core
        }
    }

    /// `start`, for an app or the service: a core that doesn't open never stops the process or
    /// its mail. Rules pause instead (`MailRuleEvaluation.availability`: no rule applies, nothing
    /// is silenced, Settings › Rules & Labels says so), the failure goes to the unified log and
    /// the core directory's fault log, and the next launch tries again. The provider transport
    /// stays `UnavailableProviderTransport`: a send fails as "couldn't reach the mail server,
    /// nothing was sent" (`SMTPClientError.unreachableBeforeData`), which the outbox holds and
    /// retries, and a token refresh as "Google/Microsoft unreachable"; nothing crashes or is lost.
    @discardableResult
    public static func startOrPauseRules(
        dataDirectory: URL, role: CoreAPIV1.CoreRole, memoryLimitBytes: Int? = nil, allowTestAnchors: Bool = false,
        newMailWindow: Duration? = nil, syncIdle: Bool = false, centralOrigin: String? = nil
    ) -> PlainpostCore? {
        do {
            return try start(
                dataDirectory: dataDirectory, role: role, memoryLimitBytes: memoryLimitBytes, allowTestAnchors: allowTestAnchors,
                newMailWindow: newMailWindow, syncIdle: syncIdle, centralOrigin: centralOrigin
            )
        } catch {
            pauseRules(afterOpenFailure: error, dataDirectory: dataDirectory, role: role)
            return nil
        }
    }

    /// `startOrPauseRules`, returning the open failure too: the apps' writer core opens before the
    /// app DB (P4-f0), and a failure is the "Mail can't start" screen (decision 13), with its text.
    public static func startReportingFailure(
        dataDirectory: URL, role: CoreAPIV1.CoreRole, memoryLimitBytes: Int? = nil, allowTestAnchors: Bool = false,
        newMailWindow: Duration? = nil, debugHooks: Bool = false, syncIdle: Bool = false, resetStore: Bool = false,
        centralOrigin: String? = nil
    ) -> Result<PlainpostCore, any Error> {
        do {
            return .success(try start(
                dataDirectory: dataDirectory, role: role, memoryLimitBytes: memoryLimitBytes, allowTestAnchors: allowTestAnchors,
                newMailWindow: newMailWindow, debugHooks: debugHooks, syncIdle: syncIdle, resetStore: resetStore,
                centralOrigin: centralOrigin
            ))
        } catch {
            pauseRules(afterOpenFailure: error, dataDirectory: dataDirectory, role: role)
            return .failure(error)
        }
    }

    static func pauseRules(afterOpenFailure error: any Error, dataDirectory: URL, role: CoreAPIV1.CoreRole) {
        CoreDiagnostics.recordOpenFailure(error, dataDirectory: dataDirectory, role: role)
        MailRuleEvaluation.markCoreDidNotStart(error.localizedDescription)
    }

    /// Answers the core's SecretStore host requests (`secretGet`/`secretPut`/`secretDelete`, spec A4)
    /// from `vault`: the Mac service's vault (its writer core) and the iPhone app's. Installed at
    /// composition; nothing sends through it until the apps switch their send paths to the core's
    /// account forms (phase 4, P4-f). Nil uninstalls it.
    public static func installCredentialVault(_ vault: (any CredentialVault)?) {
        CoreSecretHost.install(vault.map { CoreSecretHost(vault: $0) })
    }

    /// The core started by `start`, if any.
    public static var current: PlainpostCore? { shared.withLock { $0 } }

    #if DEBUG
    /// `startForTesting()`'s data directory: `<TestProcessFolder>/core/`.
    static var testDataDirectory: URL {
        TestProcessFolder.directory.appendingPathComponent("core", isDirectory: true)
    }

    /// DEBUG only (R5): it opens a writer core that trusts test anchors and runs debug hooks, so a release build
    /// must not contain it. For test bundles that evaluate rules or send mail: a writer core in `<TestProcessFolder>/core/` (removed
    /// when the process exits, or by the next test process when this one died first), started once per process,
    /// with test anchors allowed (a local TLS fixture's certificate). It installs the rule evaluator and the provider transport
    /// again each call, in case a test replaced either.
    @discardableResult
    public static func startForTesting() -> PlainpostCore {
        if let current {
            MailRuleEvaluation.install(PlainpostCoreMailRuleEvaluator(core: current))
            if current.configuration.role == .writer { ProviderTransportRuntime.install(current) }
            ProviderDetectionRuntime.install(CoreProviderDetector(core: current))
            return current
        }
        let directory = testDataDirectory
        do {
            // Debug hooks too: a test may trust a local TLS fixture's certificate (DebugTrustCertificate).
            return try start(dataDirectory: directory, role: .writer, allowTestAnchors: true, debugHooks: true)
        } catch {
            preconditionFailure("The Plainpost core didn't open for tests: \(error)")
        }
    }
    #endif
}
