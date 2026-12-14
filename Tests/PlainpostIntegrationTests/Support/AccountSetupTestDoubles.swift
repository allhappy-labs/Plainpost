import Foundation
@testable import PlainpostCoreNodeStore
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostProtocolTypes

/// Account setup's IMAP check through the process's real core (`VerifyIMAP`), against a plaintext
/// loopback test server on `port` whatever host the request names: the production verifier
/// (`CoreMailEngine.verifyIMAP`) with the test server's endpoint.
func coreIMAPVerifier(port: UInt16) -> AccountSetupIMAPVerifier {
    { _, _, username, authentication in
        let core = PlainpostCoreRuntime.startForTesting()
        let auth: CoreAPIV1.SubmitAuth = switch authentication {
        case .password(let password): .plain(.init(username: username, password: password))
        case .xoauth2(let token): .xoauth2(.init(username: username, accessToken: token))
        }
        do {
            return try await core.verifyIMAP(.init(
                endpoint: .init(host: "127.0.0.1", port: Int(port), security: .onThisMac),
                auth: auth, timeoutSeconds: 15
            )).baselineUID
        } catch let failure as ProviderFailure {
            // As the apps' verifier (`CoreMailEngine.verifyIMAP`) hands it to setup.
            throw CoreMailEngine.setupError(failure, authentication: authentication)
        }
    }
}

/// A setup IMAP check that records what setup asked and answers `baselineUID` (or throws `failure`).
final class RecordingSetupIMAPVerifier: @unchecked Sendable {
    struct Call: Equatable, Sendable {
        let host: String
        let port: UInt16
        let username: String
        let authentication: MailAuthentication
    }

    private let lock = NSLock()
    private var storage: [Call] = []
    private let baselineUID: Int?
    private let failure: (any Error)?

    init(baselineUID: Int? = 7, failure: (any Error)? = nil) {
        self.baselineUID = baselineUID
        self.failure = failure
    }

    var calls: [Call] { lock.withLock { storage } }

    var verifier: AccountSetupIMAPVerifier {
        { [self] host, port, username, authentication in
            lock.withLock { storage.append(Call(host: host, port: port, username: username, authentication: authentication)) }
            if let failure { throw failure }
            return baselineUID
        }
    }
}

/// The first sync setup runs, answering an empty pass and recording each reason.
final class RecordingSetupInboxSyncer: AccountInboxSyncOrchestrating, @unchecked Sendable {
    private let lock = NSLock()
    private var storage: [AccountInboxSyncReason] = []
    private let failure: (any Error)?

    init(failure: (any Error)? = nil) {
        self.failure = failure
    }

    var reasons: [AccountInboxSyncReason] { lock.withLock { storage } }

    func syncInbox(for account: Account, reason: AccountInboxSyncReason) async throws -> IMAPSyncResult {
        lock.withLock { storage.append(reason) }
        if let failure { throw failure }
        return IMAPSyncResult(syncedMessageCount: 0)
    }
}
