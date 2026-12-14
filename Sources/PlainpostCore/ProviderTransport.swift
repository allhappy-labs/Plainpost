import Foundation

// The provider network layer the Go mail core runs for both apps (Spec A phase 3:
// docs/plans/2026-11-07-core-phase3-provider-plan.md): SMTP submission, Graph sendMail and the
// OAuth token, profile and verify calls. PlainpostCore can't import the bridge (A8), so their
// callers (`CoreSMTPClient`, which `MailTransportClientFactory` makes, the core's Graph send (the Swift `MicrosoftGraphMailSender` went in P4-g),
// `GoogleOAuthTokenClient`, `MicrosoftMailOAuthTokenClient`) take a `ProviderTransport`, which
// `PlainpostCoreBridge`'s `PlainpostCore` implements and the composition roots inject
// (`ProviderTransportRuntime`). Provider detection isn't here: it is `PlainpostAccounts.ProviderDetecting`
// (`CoreProviderDetector` in the bridge, `ProviderDetectionRuntime`).
//
// Each call carries its own credential; nothing is cached or stored on this side of it. A call
// that the provider refused or couldn't complete throws a `ProviderFailure` (the facts, pinned by
// Protocol/provider-failure-v1), which `ProviderFailureAdapter` turns into the error today's
// code throws for the same outcome. A cancelled task throws `CancellationError`, and the core
// stops the request. Any other error is the core's own (closed, a bug), never the provider's.

/// The Go core's provider calls (implemented by `PlainpostCoreBridge.PlainpostCore`).
public protocol ProviderTransport: Sendable {
    /// Submits one message; returns when the server accepted it.
    func sendSMTP(_ submission: ProviderSMTPSubmission) async throws -> ProviderSMTPReceipt
    /// Posts one MIME message to Graph `/me/sendMail`. Any HTTP answer returns; the caller
    /// decides on its status (Protocol/graph-send-v1). It throws only
    /// when no answer came (`ProviderFailure` `.unavailable`, `.uncertain`, `.timeout`,
    /// `.cancelled`) or the message is over Graph's cap (`.tooLarge`, never posted).
    func sendGraph(_ submission: ProviderGraphSubmission) async throws -> ProviderGraphAnswer
    /// Redeems an authorization code (PKCE).
    func oauthExchange(_ request: ProviderOAuthExchange) async throws -> ProviderOAuthTokens
    /// Refreshes an access token. A rotated refresh token comes back in the result: store it
    /// before anything else.
    func oauthRefresh(_ request: ProviderOAuthRefresh) async throws -> ProviderOAuthTokens
    /// The Gmail profile's address for the token, as Gmail wrote it (the caller lower-cases it).
    func googleProfile(accessToken: String) async throws -> String
    /// The signed-in Microsoft account's address (Graph `/me`) for a Graph token.
    func microsoftVerify(accessToken: String) async throws -> String
}

/// How an SMTP connection is protected. `MailServerSettings` picks it by today's port rule.
public enum ProviderSMTPSecurity: String, Sendable, Equatable, CaseIterable {
    /// TLS from the first byte (465).
    case implicitTLS
    /// Plaintext, upgraded with STARTTLS before anything else (587). A server that doesn't offer
    /// STARTTLS is refused, never downgraded.
    case startTLS
    /// Plaintext to a loopback server only (Proton Mail Bridge).
    case onThisMac

    /// The apps' rule (`MailTransportClientFactory.smtpClient`): a loopback host is on this Mac,
    /// 465 is implicit TLS, 587 STARTTLS, anything else unsupported (nil).
    public static func forEndpoint(host: String, port: Int) -> ProviderSMTPSecurity? {
        if MailTransportSecurityPolicy.isLoopback(host) { return .onThisMac }
        switch port {
        case 465: return .implicitTLS
        case 587: return .startTLS
        default: return nil
        }
    }
}

public struct ProviderSMTPSubmission: Sendable, Equatable {
    public enum Authentication: Sendable, Equatable {
        case plain(username: String, password: String)
        case xoauth2(username: String, accessToken: String)

        public var mechanism: ProviderFailureAdapter.SMTPMechanism {
            switch self {
            case .plain: .plain
            case .xoauth2: .xoauth2
            }
        }
    }

    public var host: String
    public var port: Int
    public var security: ProviderSMTPSecurity
    public var authentication: Authentication
    public var from: String
    public var recipients: [String]
    /// The RFC 5322 message, as rendered once for the send and the Sent APPEND. Line endings
    /// become CRLF on the wire.
    public var message: Data
    /// Asks for SMTPUTF8 even when the envelope and headers alone don't need it.
    public var smtpUTF8Required: Bool
    /// Each command's reply window and the final reply's (today's 300 s and 600 s).
    public var commandTimeout: Duration
    public var finalReplyTimeout: Duration
    /// The whole submission's bound in the core.
    public var timeout: Duration
    /// DER certificates trusted instead of the system roots: a local test server. Only DEBUG
    /// builds send them (the core refuses them unless its Config allows test anchors).
    public var trustAnchorsDER: [Data]

    public init(
        host: String,
        port: Int,
        security: ProviderSMTPSecurity,
        authentication: Authentication,
        from: String,
        recipients: [String],
        message: Data,
        smtpUTF8Required: Bool = false,
        commandTimeout: Duration = .seconds(300),
        finalReplyTimeout: Duration = .seconds(600),
        timeout: Duration = .seconds(1800),
        trustAnchorsDER: [Data] = []
    ) {
        self.host = host
        self.port = port
        self.security = security
        self.authentication = authentication
        self.from = from
        self.recipients = recipients
        self.message = message
        self.smtpUTF8Required = smtpUTF8Required
        self.commandTimeout = commandTimeout
        self.finalReplyTimeout = finalReplyTimeout
        self.timeout = timeout
        self.trustAnchorsDER = trustAnchorsDER
    }
}

public struct ProviderSMTPReceipt: Sendable, Equatable {
    /// The server's reply to the message.
    public var finalReply: String
    /// Whether the server advertised SMTPUTF8.
    public var smtpUTF8: Bool

    public init(finalReply: String, smtpUTF8: Bool) {
        self.finalReply = finalReply
        self.smtpUTF8 = smtpUTF8
    }
}

public struct ProviderGraphSubmission: Sendable, Equatable {
    public var accessToken: String
    /// The RFC 5322 message, Bcc header included (Graph takes the recipients from the headers).
    public var message: Data
    public var timeout: Duration

    public init(accessToken: String, message: Data, timeout: Duration = .seconds(300)) {
        self.accessToken = accessToken
        self.message = message
        self.timeout = timeout
    }
}

/// Graph's answer to a sendMail.
public struct ProviderGraphAnswer: Sendable, Equatable {
    public var status: Int
    public var requestWritten: Bool
    public var retryAfterSeconds: Int?

    public init(status: Int, requestWritten: Bool, retryAfterSeconds: Int? = nil) {
        self.status = status
        self.requestWritten = requestWritten
        self.retryAfterSeconds = retryAfterSeconds
    }
}

public enum ProviderOAuthIssuer: String, Sendable, Equatable, CaseIterable {
    case google, microsoft
}

/// A Microsoft token is for Exchange (IMAP, SMTP) or for Graph, never both.
public enum ProviderMicrosoftResource: String, Sendable, Equatable, CaseIterable {
    case exchange, graph
}

public struct ProviderOAuthExchange: Sendable, Equatable {
    public var issuer: ProviderOAuthIssuer
    public var code: String
    public var verifier: String
    public var redirectURI: String
    public var clientID: String
    /// Sent when set (Google's Desktop client has one).
    public var clientSecret: String?
    /// nil: Google names no scope (the code carries the consented one), Microsoft its Exchange scopes.
    public var scope: String?
    public var timeout: Duration

    public init(
        issuer: ProviderOAuthIssuer, code: String, verifier: String, redirectURI: String, clientID: String,
        clientSecret: String? = nil, scope: String? = nil, timeout: Duration = .seconds(40)
    ) {
        self.issuer = issuer
        self.code = code
        self.verifier = verifier
        self.redirectURI = redirectURI
        self.clientID = clientID
        self.clientSecret = clientSecret
        self.scope = scope
        self.timeout = timeout
    }
}

public struct ProviderOAuthRefresh: Sendable, Equatable {
    public var issuer: ProviderOAuthIssuer
    public var refreshToken: String
    public var clientID: String
    public var clientSecret: String?
    /// Sent as is when set; otherwise none for Google, Microsoft's `resource` scopes.
    public var scope: String?
    /// Microsoft only; nil is Exchange.
    public var resource: ProviderMicrosoftResource?
    public var timeout: Duration

    public init(
        issuer: ProviderOAuthIssuer, refreshToken: String, clientID: String, clientSecret: String? = nil,
        scope: String? = nil, resource: ProviderMicrosoftResource? = nil, timeout: Duration = .seconds(40)
    ) {
        self.issuer = issuer
        self.refreshToken = refreshToken
        self.clientID = clientID
        self.clientSecret = clientSecret
        self.scope = scope
        self.resource = resource
        self.timeout = timeout
    }
}

public struct ProviderOAuthTokens: Sendable, Equatable {
    public var accessToken: String
    public var tokenType: String
    public var expiresAt: Date
    /// A rotated refresh token (nil: keep the current one).
    public var refreshToken: String?
    /// What the answer says was granted (empty: it named none). The caller checks them.
    public var scopes: [String]

    public init(accessToken: String, tokenType: String, expiresAt: Date, refreshToken: String? = nil, scopes: [String]) {
        self.accessToken = accessToken
        self.tokenType = tokenType
        self.expiresAt = expiresAt
        self.refreshToken = refreshToken
        self.scopes = scopes
    }
}

/// A provider call's failure as the core reports it (core-api-v1 `providerFailure`): plain facts
/// plus a coarse kind. An absent fact is unknown or not applicable.
public struct ProviderFailure: Error, Sendable, Equatable, Codable {
    public enum Kind: String, Sendable, Codable, CaseIterable {
        case authFailed, authDisabled
        case mechanismUnavailable, invalidCredentialCharacters
        case recipientRejected, rejected, tooLarge
        case smtpUTF8Unavailable, resourceLimit
        /// Not reached, or a temporary refusal; nothing was sent.
        case unavailable
        /// The message may have been sent: never resend it.
        case uncertain
        case tls, timeout, cancelled
    }

    public enum Phase: String, Sendable, Codable, CaseIterable {
        case connect, tls, ehlo, auth, mail, rcpt, data, final, http
    }

    public var kind: Kind
    public var phase: Phase?
    public var smtpCode: Int?
    public var enhancedCode: String?
    public var address: String?
    public var httpStatus: Int?
    public var requestWritten: Bool
    public var retryAfterSeconds: Int?
    /// The server's reply text (SMTP, CRLF between lines) or the provider's fixed error code
    /// (OAuth `invalid_grant`, a Gmail 403 reason). Never a credential.
    public var message: String?

    public init(
        kind: Kind, phase: Phase? = nil, smtpCode: Int? = nil, enhancedCode: String? = nil, address: String? = nil,
        httpStatus: Int? = nil, requestWritten: Bool = false, retryAfterSeconds: Int? = nil, message: String? = nil
    ) {
        self.kind = kind
        self.phase = phase
        self.smtpCode = smtpCode
        self.enhancedCode = enhancedCode
        self.address = address
        self.httpStatus = httpStatus
        self.requestWritten = requestWritten
        self.retryAfterSeconds = retryAfterSeconds
        self.message = message
    }

    private enum CodingKeys: String, CodingKey {
        case kind, phase, smtpCode, enhancedCode, address, httpStatus, requestWritten, retryAfterSeconds, message
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        kind = try container.decode(Kind.self, forKey: .kind)
        phase = try container.decodeIfPresent(Phase.self, forKey: .phase)
        smtpCode = try container.decodeIfPresent(Int.self, forKey: .smtpCode)
        enhancedCode = try container.decodeIfPresent(String.self, forKey: .enhancedCode)
        address = try container.decodeIfPresent(String.self, forKey: .address)
        httpStatus = try container.decodeIfPresent(Int.self, forKey: .httpStatus)
        requestWritten = try container.decodeIfPresent(Bool.self, forKey: .requestWritten) ?? false
        retryAfterSeconds = try container.decodeIfPresent(Int.self, forKey: .retryAfterSeconds)
        message = try container.decodeIfPresent(String.self, forKey: .message)
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encode(kind, forKey: .kind)
        try container.encodeIfPresent(phase, forKey: .phase)
        try container.encodeIfPresent(smtpCode, forKey: .smtpCode)
        try container.encodeIfPresent(enhancedCode, forKey: .enhancedCode)
        try container.encodeIfPresent(address, forKey: .address)
        try container.encodeIfPresent(httpStatus, forKey: .httpStatus)
        if requestWritten { try container.encode(true, forKey: .requestWritten) }
        try container.encodeIfPresent(retryAfterSeconds, forKey: .retryAfterSeconds)
        try container.encodeIfPresent(message, forKey: .message)
    }
}

/// Maps a `ProviderFailure` to the error today's Swift code throws for the same outcome, so
/// `retryingRejectedToken`, `LocalOperationFailurePolicy`, `DirectMailDispatchErrors` and the copy
/// don't change (pinned by Protocol/provider-failure-v1). The OAuth mappings are in
/// PlainpostAccounts, next to their error types.
public enum ProviderFailureAdapter {
    public enum SMTPMechanism: String, Sendable, Equatable, Codable {
        case plain, xoauth2
    }

    /// An SMTP submission's failure (`CoreSMTPClient`), as the Swift wire clients before P3-e
    /// threw it.
    public static func smtpError(_ failure: ProviderFailure, mechanism: SMTPMechanism) -> any Error {
        let raw = rawReply(failure.message)
        switch failure.kind {
        case .cancelled:
            return CancellationError()
        case .invalidCredentialCharacters:
            return MailAuthenticationError.invalidCredentialCharacters
        case .mechanismUnavailable:
            return MailAuthenticationError.mechanismUnavailable
        case .authFailed:
            return mechanism == .xoauth2 ? MailAuthenticationError.rejected : SMTPClientError.authenticationFailed
        case .authDisabled:
            // Exchange's 535 5.7.139. Over XOAUTH2 MicrosoftSMTPAuthentication.isDisabled
            // reads it from the refusal; the PLAIN client read any 5xx at AUTH as the password's refusal.
            return mechanism == .xoauth2 ? SMTPClientError.refusedBeforeData(raw) : SMTPClientError.authenticationFailed
        case .unavailable:
            if failure.phase == .auth, let code = failure.smtpCode, (400..<500).contains(code) {
                // A 4xx at AUTH (454 4.7.0 login throttling) is temporary, for both mechanisms.
                return MailAuthenticationError.temporarilyRefused
            }
            if failure.smtpCode != nil { return SMTPClientError.refusedBeforeData(raw) }
            return SMTPClientError.unreachableBeforeData
        case .timeout:
            return SMTPClientError.unreachableBeforeData
        case .tls:
            return SMTPClientError.tlsFailed
        case .resourceLimit:
            return SMTPClientError.resourceLimit
        case .smtpUTF8Unavailable:
            return SMTPClientError.smtpUTF8Unavailable
        case .uncertain:
            return SMTPClientError.deliveryUncertain
        case .recipientRejected:
            // Today's clients: 550 names the recipient; any other RCPT refusal is a plain refusal.
            if failure.smtpCode == 550, let address = failure.address {
                return SMTPClientError.recipientRejected(EmailAddress(address), code: 550, message: replyText(raw))
            }
            return SMTPClientError.refusedBeforeData(raw)
        case .tooLarge:
            // Over the server's SIZE: never offered, so nothing was sent.
            return SMTPClientError.refusedBeforeData(raw.isEmpty ? tooLargeReply : raw)
        case .rejected:
            // A refusal of the message itself, after its content was on the wire, stays
            // ambiguous (never resent); every earlier one is definite.
            if failure.phase == .final { return SMTPClientError.unexpectedResponse(raw) }
            return SMTPClientError.refusedBeforeData(raw)
        }
    }

    /// A Graph sendMail that got no HTTP answer (the core's Graph post). `.tooLarge`
    /// is never posted: the sender goes to SMTP instead, before asking (see its `decision`).
    public static func graphSendError(_ failure: ProviderFailure) -> any Error {
        switch failure.kind {
        case .cancelled where !failure.requestWritten:
            return CancellationError()
        case .uncertain:
            return SMTPClientError.deliveryUncertain
        default:
            // Written with no answer (or cancelled mid-request): Graph may have taken it.
            return failure.requestWritten ? SMTPClientError.deliveryUncertain : SMTPClientError.unreachableBeforeData
        }
    }

    static let tooLargeReply = "552 5.3.4 Message size exceeds the server's limit"

    /// The reply as today's clients keep it (`SMTPResponse.raw`): lines joined with LF.
    static func rawReply(_ message: String?) -> String {
        (message ?? "").replacingOccurrences(of: "\r\n", with: "\n")
    }

    /// The reply without its codes (`SMTPResponse.message`).
    static func replyText(_ raw: String) -> String {
        raw.split(separator: "\n", omittingEmptySubsequences: false)
            .compactMap { line in line.count > 4 ? String(line.dropFirst(4)) : nil }
            .joined(separator: "\n")
    }
}
