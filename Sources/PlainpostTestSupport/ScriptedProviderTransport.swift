import Foundation
import PlainpostCore

/// A scripted provider HTTP endpoint (Google's token and Gmail profile endpoints, Microsoft's token
/// endpoint, Graph `/me` and `/me/sendMail`). Tests answer each request with a status and a body;
/// nothing in the test suite reaches a provider.
public protocol ProviderHTTPScript: Sendable {
    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse)
}

/// A `ProviderTransport` for tests whose provider answers are scripted as HTTP: it turns each
/// OAuth, profile, verify or Graph call into the request the Go core sends (`core/provider`:
/// `stateless_oauth.go`, `oauth_http.go`, `microsoft_graph.go`) and the scripted answer into the
/// facts the core reports for it (`ProviderOAuthTokens`, `ProviderGraphAnswer`, or a
/// `ProviderFailure`, Protocol/provider-failure-v1). The core's own HTTP is tested in Go; this
/// lets the Swift tests keep scripting the answers the app's code then reads.
///
/// SMTP goes to `smtp` (the real core for a loopback fixture, or another fake); without one it
/// fails as unreachable.
public struct ScriptedProviderTransport: ProviderTransport {
    public static let googleTokenEndpoint = URL(string: "https://oauth2.googleapis.com/token")!
    public static let googleProfileEndpoint = URL(string: "https://gmail.googleapis.com/gmail/v1/users/me/profile")!
    public static let microsoftTokenEndpoint = URL(string: "https://login.microsoftonline.com/common/oauth2/v2.0/token")!
    public static let microsoftProfileEndpoint = URL(string: "https://graph.microsoft.com/v1.0/me?$select=mail,userPrincipalName")!
    public static let graphSendEndpoint = URL(string: "https://graph.microsoft.com/v1.0/me/sendMail")!

    private let google: (any ProviderHTTPScript)?
    private let microsoft: (any ProviderHTTPScript)?
    private let smtp: (any ProviderTransport)?
    private let now: @Sendable () -> Date

    /// One script for every provider.
    public init(_ http: any ProviderHTTPScript, smtp: (any ProviderTransport)? = nil, now: @escaping @Sendable () -> Date = { Date() }) {
        self.init(google: http, microsoft: http, smtp: smtp, now: now)
    }

    public init(
        google: (any ProviderHTTPScript)? = nil, microsoft: (any ProviderHTTPScript)? = nil,
        smtp: (any ProviderTransport)? = nil, now: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.google = google
        self.microsoft = microsoft
        self.smtp = smtp
        self.now = now
    }

    // MARK: SMTP

    public func sendSMTP(_ submission: ProviderSMTPSubmission) async throws -> ProviderSMTPReceipt {
        guard let smtp else { throw ProviderFailure(kind: .unavailable, phase: .connect, message: "no SMTP in this test") }
        return try await smtp.sendSMTP(submission)
    }

    // MARK: OAuth

    public func oauthExchange(_ request: ProviderOAuthExchange) async throws -> ProviderOAuthTokens {
        var form = [
            ("client_id", request.clientID),
            ("code", request.code),
            ("code_verifier", request.verifier),
            ("grant_type", "authorization_code"),
            ("redirect_uri", request.redirectURI),
        ]
        if let scope = request.scope ?? Self.defaultScope(request.issuer, resource: nil) { form.append(("scope", scope)) }
        if let secret = request.clientSecret { form.append(("client_secret", secret)) }
        return try await token(request.issuer, form: form)
    }

    public func oauthRefresh(_ request: ProviderOAuthRefresh) async throws -> ProviderOAuthTokens {
        var form = [
            ("client_id", request.clientID),
            ("grant_type", "refresh_token"),
            ("refresh_token", request.refreshToken),
        ]
        if let scope = request.scope ?? Self.defaultScope(request.issuer, resource: request.resource) { form.append(("scope", scope)) }
        if let secret = request.clientSecret { form.append(("client_secret", secret)) }
        return try await token(request.issuer, form: form)
    }

    public func googleProfile(accessToken: String) async throws -> String {
        let data = try await bearerGET(google, Self.googleProfileEndpoint, accessToken: accessToken)
        guard let profile = try? JSONDecoder().decode(GmailProfile.self, from: data),
              profile.emailAddress.contains("@"), profile.emailAddress.utf8.count <= 320
        else { throw Self.invalidAnswer() }
        return profile.emailAddress
    }

    public func microsoftVerify(accessToken: String) async throws -> String {
        let data = try await bearerGET(microsoft, Self.microsoftProfileEndpoint, accessToken: accessToken)
        guard let profile = try? JSONDecoder().decode(GraphProfile.self, from: data),
              let address = [profile.mail, profile.userPrincipalName].compactMap({ $0 }).first(where: Self.isAddress)
        else { throw Self.invalidAnswer() }
        return address
    }

    // MARK: Graph

    public func sendGraph(_ submission: ProviderGraphSubmission) async throws -> ProviderGraphAnswer {
        let body = submission.message.base64EncodedData()
        guard body.count <= 4 * 1024 * 1024 - 64 * 1024 else { throw ProviderFailure(kind: .tooLarge, phase: .http) }
        var request = URLRequest(url: Self.graphSendEndpoint)
        request.httpMethod = "POST"
        request.timeoutInterval = TimeInterval(submission.timeout.components.seconds)
        request.setValue("Bearer \(submission.accessToken)", forHTTPHeaderField: "Authorization")
        request.setValue("text/plain", forHTTPHeaderField: "Content-Type")
        request.httpBody = body
        guard let microsoft else { throw ProviderFailure(kind: .unavailable, phase: .http) }
        let response: HTTPURLResponse
        do {
            (_, response) = try await microsoft.send(request)
        } catch is CancellationError {
            throw ProviderFailure(kind: .cancelled, phase: .http)
        } catch let error as URLError where Self.failedBeforeSending(error) {
            throw ProviderFailure(kind: .unavailable, phase: .http)
        } catch {
            // No answer once the request may have been written.
            throw ProviderFailure(kind: .uncertain, phase: .http, requestWritten: true)
        }
        return ProviderGraphAnswer(
            status: response.statusCode, requestWritten: true,
            retryAfterSeconds: response.value(forHTTPHeaderField: "Retry-After").flatMap(Int.init)
        )
    }

    // MARK: - Plumbing

    private func token(_ issuer: ProviderOAuthIssuer, form: [(String, String)]) async throws -> ProviderOAuthTokens {
        var request = URLRequest(url: issuer == .google ? Self.googleTokenEndpoint : Self.microsoftTokenEndpoint)
        request.httpMethod = "POST"
        request.setValue("application/x-www-form-urlencoded", forHTTPHeaderField: "Content-Type")
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        request.httpBody = Data(form.map { "\(Self.formEncode($0.0))=\(Self.formEncode($0.1))" }.joined(separator: "&").utf8)
        let data = try await answer(issuer == .google ? google : microsoft, request)
        // `statelessToken`: at most a day, Bearer (Google's may omit it, as the apps' client took it).
        let tokenType = decodeTokenAnswer(data).flatMap { $0.tokenType ?? (issuer == .google ? "Bearer" : nil) }
        guard let token = decodeTokenAnswer(data),
              let expiresIn = token.expiresIn, expiresIn > 0, expiresIn <= 24 * 3600,
              tokenType?.caseInsensitiveCompare("Bearer") == .orderedSame,
              Self.validToken(token.accessToken),
              token.refreshToken.map(Self.validToken) ?? true
        else { throw Self.invalidAnswer() }
        return ProviderOAuthTokens(
            accessToken: token.accessToken ?? "", tokenType: tokenType ?? "",
            expiresAt: now().addingTimeInterval(TimeInterval(expiresIn)),
            refreshToken: token.refreshToken.flatMap { $0.isEmpty ? nil : $0 },
            scopes: (token.scope ?? "").split(separator: " ").map(String.init)
        )
    }

    private func decodeTokenAnswer(_ data: Data) -> TokenAnswer? {
        try? JSONDecoder().decode(TokenAnswer.self, from: data)
    }

    private func bearerGET(_ http: (any ProviderHTTPScript)?, _ url: URL, accessToken: String) async throws -> Data {
        var request = URLRequest(url: url)
        request.httpMethod = "GET"
        request.setValue("Bearer \(accessToken)", forHTTPHeaderField: "Authorization")
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        return try await answer(http, request)
    }

    /// A 200 body, or the core's failure for the answer.
    private func answer(_ http: (any ProviderHTTPScript)?, _ request: URLRequest) async throws -> Data {
        guard let http else { throw ProviderFailure(kind: .unavailable, phase: .http) }
        let data: Data
        let response: HTTPURLResponse
        do {
            (data, response) = try await http.send(request)
        } catch is CancellationError {
            throw ProviderFailure(kind: .cancelled, phase: .http)
        } catch {
            throw ProviderFailure(kind: .unavailable, phase: .http)
        }
        let status = response.statusCode
        guard status == 200 else {
            let (code, quota) = Self.errorFacts(data)
            throw ProviderFailure(
                kind: Self.statusKind(status, quota: status == 403 && quota), phase: .http, httpStatus: status,
                requestWritten: true,
                retryAfterSeconds: response.value(forHTTPHeaderField: "Retry-After").flatMap(Int.init),
                message: code.isEmpty ? nil : code
            )
        }
        guard data.count <= 64 * 1024 else { throw Self.invalidAnswer() }
        return data
    }

    /// `failure.HTTPStatusKind`.
    static func statusKind(_ status: Int, quota: Bool) -> ProviderFailure.Kind {
        switch status {
        case 408, 429, 500...: .unavailable
        case 403 where quota: .unavailable
        case 400, 401, 403: .authFailed
        default: .rejected
        }
    }

    /// `errorBodyFacts`: an OAuth `error` code, or Gmail's reason, and whether it's a quota.
    static func errorFacts(_ data: Data) -> (code: String, quota: Bool) {
        guard data.count <= 64 * 1024,
              let root = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
              let error = root["error"]
        else { return ("", false) }
        if let text = error as? String { return (fixedCode(text), false) }
        guard let detail = error as? [String: Any] else { return ("", false) }
        var quota = (detail["status"] as? String) == "RESOURCE_EXHAUSTED"
        var reasons: [String] = []
        for item in detail["errors"] as? [[String: Any]] ?? [] {
            let reason = item["reason"] as? String ?? ""
            if reason == "rateLimitExceeded" || reason == "userRateLimitExceeded" { quota = true }
            reasons.append(reason)
        }
        reasons += (detail["details"] as? [[String: Any]] ?? []).map { $0["reason"] as? String ?? "" }
        let read: Set = ["accessNotConfigured", "SERVICE_DISABLED", "insufficientPermissions", "rateLimitExceeded",
                         "userRateLimitExceeded", "dailyLimitExceeded"]
        if let reason = reasons.first(where: read.contains) { return (reason, quota) }
        if let reason = reasons.map(fixedCode).first(where: { !$0.isEmpty }) { return (reason, quota) }
        return (fixedCode(detail["status"] as? String ?? ""), quota)
    }

    static func fixedCode(_ code: String) -> String {
        guard !code.isEmpty, code.count <= 64,
              code.unicodeScalars.allSatisfy({ CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_").contains($0) })
        else { return "" }
        return code
    }

    private static func invalidAnswer() -> ProviderFailure {
        ProviderFailure(kind: .rejected, phase: .http, httpStatus: 200, requestWritten: true, message: "invalid_response")
    }

    /// `oauthEndpointAndScope`: Google names none of its own.
    private static func defaultScope(_ issuer: ProviderOAuthIssuer, resource: ProviderMicrosoftResource?) -> String? {
        switch issuer {
        case .google: nil
        case .microsoft:
            resource == .graph
                ? "https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send"
                : "https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send"
        }
    }

    private static func validToken(_ value: String?) -> Bool {
        guard let value, !value.isEmpty, value.utf8.count <= 16 * 1024 else { return false }
        return !value.unicodeScalars.contains { $0.properties.isWhitespace || $0.properties.generalCategory == .control }
    }

    private static func isAddress(_ value: String) -> Bool {
        let parts = value.split(separator: "@", omittingEmptySubsequences: false)
        return value.utf8.count <= 320 && parts.count == 2 && !parts[0].isEmpty && !parts[1].isEmpty
            && !value.unicodeScalars.contains { $0.properties.isWhitespace || $0.properties.generalCategory == .control }
    }

    /// Failures before any request byte can reach the host.
    static func failedBeforeSending(_ error: URLError) -> Bool {
        switch error.code {
        case .cannotFindHost, .dnsLookupFailed, .cannotConnectToHost, .notConnectedToInternet,
             .internationalRoamingOff, .dataNotAllowed, .callIsActive,
             .secureConnectionFailed, .serverCertificateUntrusted, .serverCertificateHasBadDate,
             .serverCertificateNotYetValid, .serverCertificateHasUnknownRoot, .clientCertificateRejected,
             .clientCertificateRequired, .appTransportSecurityRequiresSecureConnection:
            true
        default:
            false
        }
    }

    private static func formEncode(_ value: String) -> String {
        var allowed = CharacterSet.alphanumerics
        allowed.insert(charactersIn: "-._~")
        return value.addingPercentEncoding(withAllowedCharacters: allowed) ?? ""
    }

    private struct TokenAnswer: Decodable {
        let accessToken: String?
        let expiresIn: Int?
        let refreshToken: String?
        let scope: String?
        let tokenType: String?
        enum CodingKeys: String, CodingKey {
            case accessToken = "access_token", expiresIn = "expires_in", refreshToken = "refresh_token"
            case scope, tokenType = "token_type"
        }
    }

    private struct GmailProfile: Decodable { let emailAddress: String }
    private struct GraphProfile: Decodable { let mail: String?; let userPrincipalName: String? }
}

/// A `ProviderTransport` that records each SMTP submission and answers it with `answer` (accept
/// by default). OAuth and Graph calls fail as unreachable.
public actor RecordingSMTPTransport: ProviderTransport {
    public private(set) var submissions: [ProviderSMTPSubmission] = []
    private let answer: @Sendable (ProviderSMTPSubmission) throws -> ProviderSMTPReceipt

    public init(answer: @escaping @Sendable (ProviderSMTPSubmission) throws -> ProviderSMTPReceipt = { _ in
        ProviderSMTPReceipt(finalReply: "250 2.0.0 OK", smtpUTF8: false)
    }) {
        self.answer = answer
    }

    public func sendSMTP(_ submission: ProviderSMTPSubmission) async throws -> ProviderSMTPReceipt {
        submissions.append(submission)
        return try answer(submission)
    }

    private nonisolated func unreachable() -> ProviderFailure { ProviderFailure(kind: .unavailable, phase: .http) }
    public nonisolated func sendGraph(_ submission: ProviderGraphSubmission) async throws -> ProviderGraphAnswer { throw unreachable() }
    public nonisolated func oauthExchange(_ request: ProviderOAuthExchange) async throws -> ProviderOAuthTokens { throw unreachable() }
    public nonisolated func oauthRefresh(_ request: ProviderOAuthRefresh) async throws -> ProviderOAuthTokens { throw unreachable() }
    public nonisolated func googleProfile(accessToken: String) async throws -> String { throw unreachable() }
    public nonisolated func microsoftVerify(accessToken: String) async throws -> String { throw unreachable() }
}
