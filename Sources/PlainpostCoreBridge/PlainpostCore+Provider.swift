import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The Go core's provider requests (Spec A phase 3), typed: SMTP submission, Graph sendMail, the
/// OAuth calls and provider detection. They're `submit`s: each runs in the core, bounded there by
/// its timeout, and the bridge waits at most `providerCushion` longer before it gives up on the
/// core. Cancelling the calling task cancels the request in the core.
///
/// A provider's refusal throws a `ProviderFailure` (`ProviderFailureAdapter` maps it to today's
/// errors); a cancelled task throws `CancellationError`; anything else is a `CoreError`.
///
/// A message over `inlineMessageLimit` bytes doesn't cross the ABI: it's written to
/// `<data dir>/tmp/<role>-<uuid>.eml`, which the core reads and this deletes when the call
/// returns (the core sweeps leftovers older than an hour at open).
///
/// Roles: a reader core submits only `detectProvider`, `oauthExchange` and `googleProfile`; the
/// core answers every other one `forbidden` there.
extension PlainpostCore: ProviderTransport {
    /// The most message bytes sent inline (core-api-v1 `messageBytes`).
    public static let inlineMessageLimit = 64 * 1024
    /// How much longer than the core's own timeout the bridge waits for its answer.
    public static let providerCushion: Duration = .seconds(10)

    public func sendSMTP(_ submission: ProviderSMTPSubmission) async throws -> ProviderSMTPReceipt {
        let (message, file) = try messageBytes(submission.message)
        defer { Self.remove(file) }
        let auth: CoreAPIV1.SubmitAuth = switch submission.authentication {
        case .plain(let username, let password): .plain(.init(username: username, password: password))
        case .xoauth2(let username, let accessToken): .xoauth2(.init(username: username, accessToken: accessToken))
        }
        let timeout = Self.seconds(submission.timeout)
        let request = CoreAPIV1.SendSMTP(
            endpoint: .init(host: submission.host, port: submission.port, security: Self.security(submission.security)),
            auth: auth,
            envelope: .init(from: submission.from, to: submission.recipients),
            message: message,
            smtpUTF8Required: submission.smtpUTF8Required ? true : nil,
            timeouts: .init(commandSeconds: Self.seconds(submission.commandTimeout), finalReplySeconds: Self.seconds(submission.finalReplyTimeout)),
            trustAnchorsDER: Self.trustAnchors(submission.trustAnchorsDER),
            timeoutSeconds: timeout
        )
        // Past the core's own deadline the send may still be on the wire: never "not sent".
        let result = try await submitProvider(.sendSMTP(request), coreTimeoutSeconds: timeout, lateFailure: .uncertain)
        guard case .sendSMTPResult(let receipt) = result else { throw Self.unexpected(result) }
        return ProviderSMTPReceipt(finalReply: receipt.finalReply, smtpUTF8: receipt.smtpUTF8)
    }

    public func sendGraph(_ submission: ProviderGraphSubmission) async throws -> ProviderGraphAnswer {
        let (message, file) = try messageBytes(submission.message)
        defer { Self.remove(file) }
        let timeout = Self.seconds(submission.timeout)
        let request = CoreAPIV1.SendGraph(accessToken: submission.accessToken, message: message, saveToSentItems: true, timeoutSeconds: timeout)
        let result = try await submitProvider(.sendGraph(request), coreTimeoutSeconds: timeout, lateFailure: .uncertain)
        guard case .sendGraphResult(let answer) = result else { throw Self.unexpected(result) }
        return ProviderGraphAnswer(status: answer.status, requestWritten: answer.requestWritten, retryAfterSeconds: answer.retryAfterSeconds)
    }

    public func oauthExchange(_ request: ProviderOAuthExchange) async throws -> ProviderOAuthTokens {
        let timeout = Self.seconds(request.timeout)
        let result = try await submitProvider(.oAuthExchange(.init(
            provider: Self.issuer(request.issuer), code: request.code, verifier: request.verifier,
            redirectURI: request.redirectURI, clientID: request.clientID, clientSecret: request.clientSecret,
            scope: request.scope, timeoutSeconds: timeout
        )), coreTimeoutSeconds: timeout, lateFailure: .timeout)
        return try Self.tokens(result)
    }

    public func oauthRefresh(_ request: ProviderOAuthRefresh) async throws -> ProviderOAuthTokens {
        let timeout = Self.seconds(request.timeout)
        let result = try await submitProvider(.oAuthRefresh(.init(
            provider: Self.issuer(request.issuer), refreshToken: request.refreshToken, clientID: request.clientID,
            clientSecret: request.clientSecret, scope: request.scope,
            resource: request.resource.map { $0 == .graph ? .graph : .exchange }, timeoutSeconds: timeout
        )), coreTimeoutSeconds: timeout, lateFailure: .timeout)
        return try Self.tokens(result)
    }

    public func googleProfile(accessToken: String) async throws -> String {
        try await googleProfile(accessToken: accessToken, timeout: .seconds(40))
    }

    public func googleProfile(accessToken: String, timeout: Duration) async throws -> String {
        let seconds = Self.seconds(timeout)
        let result = try await submitProvider(.googleProfile(.init(accessToken: accessToken, timeoutSeconds: seconds)), coreTimeoutSeconds: seconds, lateFailure: .timeout)
        guard case .googleProfileResult(let profile) = result else { throw Self.unexpected(result) }
        return profile.emailAddress
    }

    public func microsoftVerify(accessToken: String) async throws -> String {
        try await microsoftVerify(accessToken: accessToken, timeout: .seconds(40))
    }

    public func microsoftVerify(accessToken: String, timeout: Duration) async throws -> String {
        let seconds = Self.seconds(timeout)
        let result = try await submitProvider(.microsoftVerify(.init(accessToken: accessToken, timeoutSeconds: seconds)), coreTimeoutSeconds: seconds, lateFailure: .timeout)
        guard case .microsoftVerifyResult(let verified) = result else { throw Self.unexpected(result) }
        return verified.emailAddress
    }

    /// Routes an address to a setup profile (the catalog, MX, ISPDB, autoconfig, .well-known, SRV:
    /// `core/provider/autoconfig`). `found` is false when nothing knew the domain; the profile is
    /// then the server-settings guess. `CoreProviderDetector` maps it onto `MailSetupRoute`.
    public func detectProvider(email: String, timeout: Duration = .seconds(15)) async throws -> CoreAPIV1.DetectProviderResult {
        let seconds = Self.seconds(timeout)
        let result = try await submitProvider(.detectProvider(.init(email: email, timeoutSeconds: seconds)), coreTimeoutSeconds: seconds, lateFailure: .timeout)
        guard case .detectProviderResult(let detected) = result else { throw Self.unexpected(result) }
        return detected
    }

    // MARK: - Plumbing

    /// Submits a provider request and waits for its answer at most `providerCushion` past the
    /// core's own timeout. Past that the bridge cancels the request and throws a `lateFailure`
    /// `ProviderFailure` (`.uncertain` for a send, which may have gone out).
    func submitProvider(
        _ request: CoreAPIV1.Request, coreTimeoutSeconds: Int, lateFailure: ProviderFailure.Kind
    ) async throws -> CoreAPIV1.Result {
        let envelope = try JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request))
        let deadline = Duration.seconds(coreTimeoutSeconds) + Self.providerCushion
        let response = try await withThrowingTaskGroup(of: CoreAPIV1.ResponseEnvelope?.self) { group in
            group.addTask { try await self.submitRaw(envelope) }
            group.addTask {
                try await Task.sleep(for: deadline)
                return nil
            }
            defer { group.cancelAll() }
            guard let first = try await group.next(), let answered = first else {
                throw ProviderFailure(kind: lateFailure, message: "the core didn't answer within \(deadline)")
            }
            return answered
        }
        if response.ok, let result = response.result { return result }
        if let error = response.error {
            if let failure = error.providerFailure { throw Self.providerFailure(failure) }
            throw CoreError.failed(code: error.code, message: error.message)
        }
        throw CoreError.undecodable("a response with neither a result nor an error")
    }

    /// The message inline, or in a tmp file the caller removes.
    private nonisolated func messageBytes(_ message: Data) throws -> (CoreAPIV1.MessageBytes, URL?) {
        if message.count <= Self.inlineMessageLimit {
            return (.init(inlineBase64: message.base64EncodedString()), nil)
        }
        let directory = configuration.dataDirectory.appendingPathComponent("tmp", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let name = "\(configuration.role.rawValue)-\(UUID().uuidString).eml"
        let file = directory.appendingPathComponent(name, isDirectory: false)
        try message.write(to: file, options: [.withoutOverwriting])
        // The core compares the path with <Config.dataDir>/tmp, as Config.dataDir was written.
        let path = (configuration.dataDirectory.path as NSString).appendingPathComponent("tmp/\(name)")
        return (.init(path: path), file)
    }

    private static func remove(_ file: URL?) {
        if let file { try? FileManager.default.removeItem(at: file) }
    }

    /// Debug hooks (the Debug* requests: fixtures, a provider's servers pointed at one) go only to a core a
    /// DEBUG bridge opens: a Release bridge never asks for them, whatever its caller set (R4-F4).
    nonisolated static func debugHooksAllowed(_ configuration: Configuration) -> Bool {
        #if DEBUG
        configuration.debugHooks
        #else
        false
        #endif
    }

    /// Test anchors go only to a core that allows them, which only a DEBUG bridge opens.
    nonisolated static func testAnchorsAllowed(_ configuration: Configuration) -> Bool {
        #if DEBUG
        configuration.allowTestAnchors
        #else
        false
        #endif
    }

    private static func trustAnchors(_ anchors: [Data]) -> [String]? {
        #if DEBUG
        anchors.isEmpty ? nil : anchors.map { $0.base64EncodedString() }
        #else
        nil
        #endif
    }

    /// Whole seconds within the schema's 1…3600, rounded up.
    static func seconds(_ duration: Duration) -> Int {
        let seconds = (duration / .seconds(1)).rounded(.up)
        guard seconds.isFinite else { return 3600 }
        return Int(min(max(seconds, 1), 3600))
    }

    private static func security(_ security: ProviderSMTPSecurity) -> CoreAPIV1.SubmitSecurity {
        switch security {
        case .implicitTLS: .implicitTLS
        case .startTLS: .startTLS
        case .onThisMac: .onThisMac
        }
    }

    private static func issuer(_ issuer: ProviderOAuthIssuer) -> CoreAPIV1.OAuthProvider {
        switch issuer {
        case .google: .google
        case .microsoft: .microsoft
        }
    }

    private static func tokens(_ result: CoreAPIV1.Result) throws -> ProviderOAuthTokens {
        guard case .oAuthTokens(let tokens) = result else { throw unexpected(result) }
        return ProviderOAuthTokens(
            accessToken: tokens.accessToken, tokenType: tokens.tokenType,
            expiresAt: Date(timeIntervalSince1970: TimeInterval(tokens.expiresAtUnixSeconds)),
            // Sorted and unique: the granted scopes as the credential keeps them (Protocol/oauth-v1).
            refreshToken: tokens.refreshToken, scopes: Array(Set(tokens.scopes)).sorted()
        )
    }

    /// The core's ProviderFailure as the shared type. A kind or phase this bridge doesn't know
    /// can't arrive (the generated decoder rejects it), so the mapping is total.
    static func providerFailure(_ failure: CoreAPIV1.ProviderFailure) -> ProviderFailure {
        ProviderFailure(
            kind: ProviderFailure.Kind(rawValue: failure.kind.rawValue) ?? .rejected,
            phase: failure.phase.flatMap { ProviderFailure.Phase(rawValue: $0.rawValue) },
            smtpCode: failure.smtpCode,
            enhancedCode: failure.enhancedCode,
            address: failure.address,
            httpStatus: failure.httpStatus,
            requestWritten: failure.requestWritten ?? false,
            retryAfterSeconds: failure.retryAfterSeconds,
            message: failure.message
        )
    }

    static func unexpected(_ result: CoreAPIV1.Result) -> CoreError {
        CoreError.undecodable("the core answered \(result)")
    }
}

extension PlainpostCore {
    /// Makes the core's provider connections (sync IMAP, account SMTP, account setup's IMAP check,
    /// and this core's provider HTTP: OAuth and Graph) trust `der`, a DER certificate (a local TLS
    /// fixture's certificate authority or self-signed leaf), for the rest of the process. Test
    /// builds only: the core answers `forbidden` unless it was opened with `debugHooks` and
    /// `allowTestAnchors` (`debug_disabled` without `debugHooks`). A bounded `call`.
    public nonisolated func debugTrustCertificate(der: Data) throws {
        let result = try call(.debugTrustCertificate(.init(certificateDER: der.base64EncodedString())))
        guard case .accepted = result else { throw Self.unexpected(result) }
    }
}
