import Foundation

/// The one SMTP client: each send is a `SendSMTP` in the Go mail core (Spec A phase 3), through the
/// injected `ProviderTransport`. The security comes from today's port rule
/// (`ProviderSMTPSecurity.forEndpoint`: loopback is Proton Mail Bridge on this Mac, 465 implicit
/// TLS, 587 STARTTLS); the timeouts are today's 300 s per reply and 600 s for the final one.
///
/// A failure comes back as the error the Swift wire clients threw for the same outcome
/// (`ProviderFailureAdapter.smtpError`, pinned by Protocol/provider-failure-v1), so
/// `retryingRejectedToken`, `LocalOperationFailurePolicy`, `DirectMailDispatchErrors` and the copy
/// read it unchanged. An error that isn't the provider's (the core itself failed mid-call) is
/// `deliveryUncertain`: the message may have gone out, so it's never resent.
public struct CoreSMTPClient: SMTPClientProtocol {
    public let host: String
    public let port: Int
    public let transport: any ProviderTransport
    /// The connection's protection; nil is today's port rule. Only a local TLS test server (with
    /// `trustAnchorsDER`) sets it: a loopback host is otherwise plaintext on this Mac.
    public var security: ProviderSMTPSecurity?
    /// How long each reply may take, and the final reply after the message content.
    public var commandTimeout: TimeInterval = smtpReadTimeout
    public var finalReplyTimeout: TimeInterval = smtpFinalReplyTimeout
    /// DER certificates trusted instead of the system roots: a local test server. The bridge sends
    /// them only from a DEBUG build, to a core opened with test anchors allowed.
    public var trustAnchorsDER: [Data] = []

    public init(
        host: String, port: Int, transport: any ProviderTransport,
        security: ProviderSMTPSecurity? = nil, trustAnchorsDER: [Data] = []
    ) {
        self.host = host
        self.port = port
        self.transport = transport
        self.security = security
        self.trustAnchorsDER = trustAnchorsDER
    }

    public func send(
        username: String,
        password: String,
        from: EmailAddress,
        to recipients: [EmailAddress],
        data: String
    ) async throws {
        try await send(username: username, authentication: .password(password), from: from, to: recipients, data: data)
    }

    public func send(
        username: String,
        authentication: MailAuthentication,
        from: EmailAddress,
        to recipients: [EmailAddress],
        data: String
    ) async throws {
        // One normalised host for the security rule and the connection (`localhost.`, `[::1]`, padding).
        let host = MailTransportSecurityPolicy.normalizedHost(host)
        guard let security = security ?? ProviderSMTPSecurity.forEndpoint(host: host, port: port) else {
            throw PlainpostError.validationFailed("Secure SMTP transport is not implemented for this port.")
        }
        let submission = ProviderSMTPSubmission(
            host: host,
            port: port,
            security: security,
            authentication: Self.authentication(username: username, authentication),
            from: from.rawValue,
            recipients: recipients.map(\.rawValue),
            message: Data(data.utf8),
            commandTimeout: .seconds(commandTimeout),
            finalReplyTimeout: .seconds(finalReplyTimeout),
            // Connect, TLS and every reply, the final one's longer window included, with room to spare.
            timeout: .seconds(min(3600, commandTimeout * Double(recipients.count + 8) + finalReplyTimeout)),
            trustAnchorsDER: trustAnchorsDER
        )
        // Once the submission starts it runs to its own end, as the Swift wire client did: a
        // cancelled caller never cancels a send that may already be past DATA (that would read as
        // "not sent" and could send it twice). The core's own timeouts still bound it.
        let transport = transport
        do {
            _ = try await Task.detached { try await transport.sendSMTP(submission) }.value
        } catch let failure as ProviderFailure {
            throw ProviderFailureAdapter.smtpError(failure, mechanism: submission.authentication.mechanism)
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            throw SMTPClientError.deliveryUncertain
        }
    }

    static func authentication(username: String, _ authentication: MailAuthentication) -> ProviderSMTPSubmission.Authentication {
        switch authentication {
        case .password(let password): .plain(username: username, password: password)
        case .xoauth2(let accessToken): .xoauth2(username: username, accessToken: accessToken)
        }
    }
}
