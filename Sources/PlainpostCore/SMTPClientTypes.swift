import Foundation

// The SMTP types every send path shares. The wire client itself runs in the Go mail core
// (Spec A phase 3, P3-e): `CoreSMTPClient` submits through a `ProviderTransport`.

public protocol SMTPClientProtocol: Sendable {
    func send(
        username: String,
        password: String,
        from: EmailAddress,
        to recipients: [EmailAddress],
        data: String
    ) async throws

    /// Sends with a password (`AUTH PLAIN`) or an OAuth access token
    /// (`AUTH XOAUTH2`). XOAUTH2 failures surface as `MailAuthenticationError`.
    func send(
        username: String,
        authentication: MailAuthentication,
        from: EmailAddress,
        to recipients: [EmailAddress],
        data: String
    ) async throws
}

public extension SMTPClientProtocol {
    /// Password-only default for test doubles: XOAUTH2 is unavailable.
    func send(
        username: String,
        authentication: MailAuthentication,
        from: EmailAddress,
        to recipients: [EmailAddress],
        data: String
    ) async throws {
        switch authentication {
        case .password(let password):
            try await send(username: username, password: password, from: from, to: recipients, data: data)
        case .xoauth2:
            throw MailAuthenticationError.mechanismUnavailable
        }
    }
}

public enum SMTPClientError: Error, Equatable, Sendable {
    case connectionFailed
    case tlsFailed
    case authenticationFailed
    /// A server response exceeded the bounded SMTP framing budget.
    case resourceLimit
    /// An address or header requires SMTPUTF8 but the authenticated server
    /// capability snapshot did not advertise it. No envelope bytes were sent.
    case smtpUTF8Unavailable
    /// The server may have accepted DATA, but the final reply was lost. This
    /// is deliberately not retryable by the client because resubmission can
    /// duplicate a delivered message.
    case deliveryUncertain
    case recipientRejected(EmailAddress, code: Int, message: String)
    /// An unexpected server reply. Out of `send`, the SMTP client reports it
    /// only for the final reply after the message content was transmitted
    /// (every earlier reply becomes `.refusedBeforeData`), so the server may
    /// have accepted the message.
    case unexpectedResponse(String)
    /// The server refused (greeting, EHLO, STARTTLS, AUTH, MAIL FROM, RCPT
    /// or the DATA command) before any message content was on the wire:
    /// nothing can have been delivered.
    case refusedBeforeData(String)
    /// The connection could not be made or dropped before any message
    /// content was on the wire: nothing can have been delivered.
    case unreachableBeforeData
}


/// The SMTP client for an endpoint, by today's port rule (`ProviderSMTPSecurity.forEndpoint`): a
/// loopback host is on this Mac (Proton Mail Bridge), 465 implicit TLS, 587 STARTTLS. Every client
/// it makes submits through the Go core (`transport`); an endpoint the rule doesn't cover gets a
/// client that refuses to send.
public enum MailTransportClientFactory {
    public static func smtpClient(
        host: String, port: Int, transport: any ProviderTransport = ProcessProviderTransport()
    ) -> SMTPClientProtocol {
        guard ProviderSMTPSecurity.forEndpoint(host: host, port: port) != nil else {
            return UnsupportedSMTPSecurityClient()
        }
        return CoreSMTPClient(host: host, port: port, transport: transport)
    }
}

public struct UnsupportedSMTPSecurityClient: SMTPClientProtocol {
    public init() {}

    public func send(
        username: String,
        password: String,
        from: EmailAddress,
        to recipients: [EmailAddress],
        data: String
    ) async throws {
        throw PlainpostError.validationFailed("Secure SMTP transport is not implemented for this port.")
    }

    public func send(
        username: String,
        authentication: MailAuthentication,
        from: EmailAddress,
        to recipients: [EmailAddress],
        data: String
    ) async throws {
        throw PlainpostError.validationFailed("Secure SMTP transport is not implemented for this port.")
    }
}

/// How long each SMTP reply may take, from the greeting on (RFC 5321 4.5.3.2 suggests 5 minutes).
/// Past it, before DATA nothing was sent (`unreachableBeforeData`); after it the delivery is
/// uncertain.
public let smtpReadTimeout: TimeInterval = 300
/// RFC 5321 suggests 10 minutes for the reply to the message content.
public let smtpFinalReplyTimeout: TimeInterval = 600

/// What a failed TLS stream read or write means, by its error (the IMAP client's stream sockets
/// use it). A POSIX or CFNetwork host/connect error (refused, unreachable, DNS) is the network,
/// and an SSL error (or anything unknown) is TLS. After the handshake completed, an abortive close
/// of the TLS session is the network too: the peer or a middlebox dropped an established
/// connection.
func smtpStreamErrorClass(domain: String, code: Int, handshakeCompleted: Bool = false) -> SMTPClientError {
    let sslStatus = (-9899)...(-9800)
    // `errSSLClosedGraceful`, `errSSLClosedAbort` and `errSSLClosedNoNotify`.
    let smtpTLSClosedStatuses: Set<Int> = [-9805, -9806, -9816]
    if handshakeCompleted, smtpTLSClosedStatuses.contains(code),
       domain == NSOSStatusErrorDomain || domain == (kCFErrorDomainCFNetwork as String) {
        // Certificate and handshake failures cannot happen here any more.
        return .connectionFailed
    }
    if domain == NSPOSIXErrorDomain {
        return .connectionFailed
    }
    if domain == (kCFErrorDomainCFNetwork as String) || domain == NSURLErrorDomain {
        // CFNetwork host lookup and socket errors; its TLS errors are the
        // secure-connection range (-1206 … -1200) or SSL statuses.
        if sslStatus.contains(code) || (-1206...(-1200)).contains(code) { return .tlsFailed }
        return .connectionFailed
    }
    if domain == NSOSStatusErrorDomain {
        // SSL and trust statuses (and any unknown OSStatus) are TLS.
        return .tlsFailed
    }
    return .tlsFailed
}