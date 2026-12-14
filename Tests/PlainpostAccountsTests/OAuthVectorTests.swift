import Foundation
import PlainpostCore
import PlainpostTestSupport
import XCTest
@testable import PlainpostAccounts

/// The apps' readers of the shared OAuth vectors (Protocol/oauth-v1): the scopes the token clients and
/// consent ask for, the redirect URIs the apps' own Microsoft and Google clients accept, and how a failed
/// refresh is classed. The Go twin is `Services/PlainpostGo/core/provider/oauth_vector_test.go`;
/// `Tests/PlainpostNodeTransportTests/OAuthNodeVectorTests.swift` reads what the apps check before a code
/// goes to the Node. Every call goes through a fake transport; nothing reaches Google or Microsoft.
final class OAuthVectorTests: XCTestCase {
    private static let microsoftClientID = "00000000-1111-4222-8333-444444444444"
    private static let microsoftLoopback = "http://127.0.0.1:53682/oauth/mail/microsoft"
    private static let verifier = "synthetic-verifier-0123456789-0123456789-0123456789"
    private static let refreshToken = "synthetic-refresh-token"

    // MARK: scopes-v1

    private struct ScopesInput: Decodable {
        let provider: String
        let request: String
        let consent: String?
    }

    private struct ScopesExpect: Decodable {
        let scopes: [String]
        let appScopes: [String]?
        let includeGrantedScopes: Bool?
    }

    func testVectorOAuthScopes() async throws {
        var requested: [String: [String]] = [:]
        for vector in try ProtocolVectors.runnableCases(family: "oauth-v1", file: "scopes-v1.json") {
            requested[vector.id] = try await Self.requestedScopes(try vector.decodeInput(ScopesInput.self))
        }
        let run = try ProtocolVectors.forEachCase(family: "oauth-v1", file: "scopes-v1.json") { vector in
            let expect = try vector.decodeExpect(ScopesExpect.self)
            try vector.expectEqual(requested[vector.id], expect.appScopes ?? expect.scopes, "scopes")
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 9, skipped: 0, pendingIDs: []))
    }

    /// The Google consent cases' `include_granted_scopes`, read from the page both apps open.
    func testVectorGoogleConsentIncludesGrantedScopes() throws {
        var checked = 0
        let run = try ProtocolVectors.forEachCase(family: "oauth-v1", file: "scopes-v1.json") { vector in
            let input = try vector.decodeInput(ScopesInput.self)
            guard input.provider == "google", input.request == "consent" else { return }
            checked += 1
            let consent = try XCTUnwrap(GoogleOAuthConsent(rawValue: input.consent ?? ""))
            let page = consent.queryItems
            let include = page.first { $0.name == "include_granted_scopes" }?.value
            try vector.expectEqual(include == "true", try vector.decodeExpect(ScopesExpect.self).includeGrantedScopes ?? false, "includeGrantedScopes")
            try vector.expectEqual(page.filter { $0.name == "include_granted_scopes" }.count <= 1, true, "one include_granted_scopes")
        }
        XCTAssertEqual(run.ran, 9)
        XCTAssertEqual(checked, 3)
    }


    /// The sorted scopes the apps ask for: the consent page's `scope`, or the one token request's.
    private static func requestedScopes(_ input: ScopesInput) async throws -> [String] {
        let http = VectorHTTP(answer: .response(status: 500, contentType: "application/json", body: "{}"))
        switch (input.provider, input.request) {
        case ("google", "consent"):
            // The page the apps open: the Mac's GmailOAuthAuthorizer and the iPhone's IOSMailOAuthSession both
            // send `GoogleOAuthConsent.queryItems` (GmailOAuthAuthorizerTests and the iPhone's session tests check
            // that their pages carry them).
            guard let consent = GoogleOAuthConsent(rawValue: input.consent ?? "") else {
                throw VectorFailure(description: "unknown Google consent \(input.consent ?? "-")")
            }
            let scope = try XCTUnwrap(consent.queryItems.first { $0.name == "scope" }?.value)
            return scope.split(separator: " ").map(String.init).sorted()
        case ("google", "code-exchange"), ("google", "refresh"):
            let client = try XCTUnwrap(GoogleOAuthDesktopClient(clientID: "synthetic-client-id", clientSecret: "synthetic-secret"))
            let tokens = GoogleOAuthTokenClient(client: client, transport: ScriptedProviderTransport(http))
            if input.request == "refresh" {
                await assertThrowsAsync(try await tokens.refresh(refreshToken: refreshToken))
            } else {
                await assertThrowsAsync(try await tokens.exchange(GmailAuthorizationCode(
                    code: "synthetic-code", verifier: verifier, redirectURI: "http://127.0.0.1:53682/oauth/mail/google")))
            }
        case ("microsoft", "consent"):
            let provider = MicrosoftMailOAuthProvider(client: try macMicrosoftClient(), transport: ScriptedProviderTransport(http))
            let url = try provider.authorizationURL(
                state: "synthetic-state", codeChallenge: String(repeating: "c", count: 43),
                loginHint: "someone@example.com", redirectURI: microsoftLoopback)
            let scope = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems?.first { $0.name == "scope" }?.value
            return try XCTUnwrap(scope).split(separator: " ").map(String.init).sorted()
        case ("microsoft", "code-exchange"), ("microsoft", "refresh"), ("microsoft", "graph-refresh"):
            let provider = MicrosoftMailOAuthProvider(client: try macMicrosoftClient(), transport: ScriptedProviderTransport(http))
            switch input.request {
            case "code-exchange":
                await assertThrowsAsync(try await provider.exchangeAndVerify(
                    MicrosoftAuthorizationCode(code: "synthetic-code", verifier: verifier, redirectURI: microsoftLoopback),
                    expectedEmail: "someone@example.com"))
            case "refresh":
                await assertThrowsAsync(try await provider.refreshExchangeToken(refreshToken: refreshToken))
            default:
                await assertThrowsAsync(try await provider.refreshGraphToken(refreshToken: refreshToken))
            }
        default:
            throw VectorFailure(description: "no \(input.request) request for \(input.provider)")
        }
        let forms = http.requests.map(Self.form)
        guard forms.count == 1 else { throw VectorFailure(description: "\(forms.count) token requests, want 1") }
        return (forms[0]["scope"] ?? "").split(separator: " ").map(String.init).sorted()
    }

    // MARK: redirect-uri-v1

    private struct RedirectInput: Decodable {
        let check: String
        let uri: String?
        let clientID: String?
        let registeredSchemes: [String]?
    }

    private struct RedirectExpect: Decodable {
        let accepted: Bool
        let redirectURI: String?
    }

    func testVectorOAuthRedirectURIs() throws {
        let mac = try Self.macMicrosoftClient()
        var checked: [String: Int] = [:]
        let run = try ProtocolVectors.forEachCase(family: "oauth-v1", file: "redirect-uri-v1.json") { vector in
            let input = try vector.decodeInput(RedirectInput.self)
            let expect = try vector.decodeExpect(RedirectExpect.self)
            switch input.check {
            case "microsoft":
                // The apps' own Microsoft client: the Mac's loopback, or the iPhone's msauth form.
                let uri = input.uri ?? ""
                try vector.expectEqual(mac.accepts(redirectURI: uri) || MicrosoftOAuthPublicClient.customRedirectScheme(uri) != nil,
                                       expect.accepted, "accepted")
            case "microsoft-ios-client":
                let client = MicrosoftOAuthPublicClient(
                    clientID: Self.microsoftClientID, redirectURI: input.uri ?? "", registeredSchemes: input.registeredSchemes ?? [],
                    supportsPersonalAccounts: true)
                try vector.expectEqual(client != nil, expect.accepted, "accepted")
                if let client { try vector.expectEqual(client.accepts(redirectURI: input.uri ?? ""), true, "accepts its own redirect") }
            case "google-ios-client":
                let client = GoogleOAuthPublicClient(clientID: input.clientID ?? "", registeredSchemes: input.registeredSchemes ?? [])
                try vector.expectEqual(client != nil, expect.accepted, "accepted")
                try vector.expectEqual(client?.redirectURI, expect.redirectURI, "redirectURI")
            case "google-loopback":
                // The Node's rule; the apps check it in Tests/PlainpostNodeTransportTests/OAuthNodeVectorTests.swift.
                checked["elsewhere", default: 0] += 1
                return
            default:
                throw VectorFailure(description: "unknown check \(input.check)")
            }
            checked[input.check, default: 0] += 1
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 64, skipped: 0, pendingIDs: []))
        XCTAssertEqual(checked, ["microsoft": 37, "microsoft-ios-client": 5, "google-ios-client": 4, "elsewhere": 18])
    }

    // MARK: token-errors-v1

    private struct TokenErrorInput: Decodable {
        let provider: String
        let status: Int?
        let contentType: String?
        let body: String?
    }

    private struct TokenErrorExpect: Decodable {
        let `class`: String
        let appClass: String?
    }

    func testVectorOAuthTokenErrors() async throws {
        var classes: [String: String] = [:]
        for vector in try ProtocolVectors.runnableCases(family: "oauth-v1", file: "token-errors-v1.json") {
            classes[vector.id] = try await Self.refreshFailureClass(try vector.decodeInput(TokenErrorInput.self))
        }
        let run = try ProtocolVectors.forEachCase(family: "oauth-v1", file: "token-errors-v1.json") { vector in
            let expect = try vector.decodeExpect(TokenErrorExpect.self)
            try vector.expectEqual(classes[vector.id], expect.appClass ?? expect.class, "class")
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 34, skipped: 0, pendingIDs: []))
    }

    /// Refreshes over a transport that gives the case's answer and classes the error as the access-token
    /// providers act on it: `invalidGrant` and `scopeMissing` mark the account for a new sign-in
    /// (`GoogleAccessTokenProvider.refresh`, `MicrosoftAccessTokenProvider.refresh`), `notConfigured`
    /// becomes `oauthNotConfigured`, and `unavailable` and `invalidResponse` are retried
    /// (`LocalOperationFailurePolicy`, `DirectMailDispatchErrors`).
    private static func refreshFailureClass(_ input: TokenErrorInput) async throws -> String {
        let http = VectorHTTP(answer: input.status.map {
            .response(status: $0, contentType: input.contentType ?? "application/json", body: input.body ?? "")
        } ?? .noAnswer)
        switch input.provider {
        case "google":
            let client = try XCTUnwrap(GoogleOAuthDesktopClient(clientID: "synthetic-client-id", clientSecret: "synthetic-secret"))
            do {
                _ = try await GoogleOAuthTokenClient(client: client, transport: ScriptedProviderTransport(http)).refresh(refreshToken: refreshToken)
            } catch let error as GoogleOAuthError {
                switch error {
                case .invalidGrant, .scopeMissing: return "reauthorize"
                case .notConfigured: return "client-rejected"
                case .unavailable, .invalidResponse: return "transient"
                default: throw VectorFailure(description: "refresh threw \(error), which has no class")
                }
            }
        case "microsoft":
            do {
                _ = try await MicrosoftMailOAuthProvider(client: try macMicrosoftClient(), transport: ScriptedProviderTransport(http)).refreshExchangeToken(refreshToken: refreshToken)
            } catch let error as MicrosoftOAuthError {
                switch error {
                case .invalidGrant, .scopeMissing: return "reauthorize"
                case .notConfigured: return "client-rejected"
                case .unavailable, .invalidResponse: return "transient"
                default: throw VectorFailure(description: "refresh threw \(error), which has no class")
                }
            }
        default:
            throw VectorFailure(description: "unknown provider \(input.provider)")
        }
        throw VectorFailure(description: "refresh succeeded")
    }

    // MARK: granted-scopes-v1

    private struct GrantedScopesInput: Decodable {
        let token: String
        let scope: String?
    }

    private struct GrantedScopesExpect: Decodable, Equatable {
        let accepted: Bool
        let appAccepted: Bool?
        let readsIdentity: Bool?
        let mailSend: String?
        let calendar: String?
    }

    private struct GrantedScopesReading: Equatable, CustomStringConvertible {
        let accepted: Bool
        let readsIdentity: Bool?
        let mailSend: String?
        /// Google only: whether the refreshed token's granted scopes allow the calendar.
        var calendar: String? = nil

        var description: String {
            "accepted \(accepted), readsIdentity \(readsIdentity.map(String.init) ?? "-"), mailSend \(mailSend ?? "-"), calendar \(calendar ?? "-")"
        }
    }

    func testVectorOAuthGrantedScopes() async throws {
        var readings: [String: GrantedScopesReading] = [:]
        for vector in try ProtocolVectors.runnableCases(family: "oauth-v1", file: "granted-scopes-v1.json") {
            readings[vector.id] = try await Self.grantedScopes(try vector.decodeInput(GrantedScopesInput.self))
        }
        var checkedCalendar = 0
        let run = try ProtocolVectors.forEachCase(family: "oauth-v1", file: "granted-scopes-v1.json") { vector in
            let expect = try vector.decodeExpect(GrantedScopesExpect.self)
            var reading = readings[vector.id]
            if expect.calendar == nil {
                reading?.calendar = nil
            } else {
                checkedCalendar += 1
            }
            try vector.expectEqual(
                reading,
                GrantedScopesReading(
                    accepted: expect.appAccepted ?? expect.accepted, readsIdentity: expect.readsIdentity,
                    mailSend: expect.mailSend, calendar: expect.calendar),
                "reading")
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 43, skipped: 0, pendingIDs: []))
        XCTAssertEqual(checkedCalendar, 10)
    }

    /// Refreshes over a transport that answers 200 with the case's scope. An answer is accepted when the
    /// refresh returns a token; for a Graph token, `graphReadsIdentity` and `graphMailSend` say what it may do.
    private static func grantedScopes(_ input: GrantedScopesInput) async throws -> GrantedScopesReading {
        var fields: [String: Any] = ["access_token": "synthetic-access", "token_type": "Bearer", "expires_in": 3600]
        if let scope = input.scope { fields["scope"] = scope }
        let body = String(decoding: try JSONSerialization.data(withJSONObject: fields), as: UTF8.self)
        let http = VectorHTTP(answer: .response(status: 200, contentType: "application/json", body: body))
        switch input.token {
        case "google":
            let client = try XCTUnwrap(GoogleOAuthDesktopClient(clientID: "synthetic-client-id", clientSecret: "synthetic-secret"))
            do {
                let token = try await GoogleOAuthTokenClient(client: client, transport: ScriptedProviderTransport(http)).refresh(refreshToken: refreshToken)
                return GrantedScopesReading(
                    accepted: true, readsIdentity: nil, mailSend: nil, calendar: token.grantsCalendar ? "granted" : "missing")
            } catch GoogleOAuthError.scopeMissing {
                return GrantedScopesReading(accepted: false, readsIdentity: nil, mailSend: nil)
            }
        case "google-calendar":
            // A Google Calendar grant (SPEC-H 8.1): the core redeems and refreshes it; the apps' reading of a grant's
            // calendar is `GoogleOAuthScopes.grantsCalendar` over the scopes it kept, which never needs the mail scope.
            let named = input.scope.map { $0.split(separator: " ").map(String.init) } ?? []
            return GrantedScopesReading(
                accepted: true, readsIdentity: nil, mailSend: nil,
                calendar: !named.isEmpty && GoogleOAuthScopes.grantsCalendar(named) ? "granted" : "missing")
        case "microsoft-exchange":
            do {
                _ = try await MicrosoftMailOAuthProvider(client: try macMicrosoftClient(), transport: ScriptedProviderTransport(http)).refreshExchangeToken(refreshToken: refreshToken)
                return GrantedScopesReading(accepted: true, readsIdentity: nil, mailSend: nil)
            } catch MicrosoftOAuthError.scopeMissing, MicrosoftOAuthError.wrongAudience {
                return GrantedScopesReading(accepted: false, readsIdentity: nil, mailSend: nil)
            }
        case "microsoft-graph":
            do {
                let token = try await MicrosoftMailOAuthProvider(client: try macMicrosoftClient(), transport: ScriptedProviderTransport(http)).refreshGraphToken(refreshToken: refreshToken)
                let mailSend = switch token.graphMailSend {
                case .granted: "granted"
                case .missing: "missing"
                case .unknown: "unknown"
                }
                return GrantedScopesReading(accepted: true, readsIdentity: token.graphReadsIdentity, mailSend: mailSend)
            } catch MicrosoftOAuthError.scopeMissing, MicrosoftOAuthError.wrongAudience {
                return GrantedScopesReading(accepted: false, readsIdentity: nil, mailSend: nil)
            }
        default:
            throw VectorFailure(description: "unknown token \(input.token)")
        }
    }

    // MARK: helpers

    private struct VectorFailure: Error, CustomStringConvertible {
        let description: String
    }

    private static func macMicrosoftClient() throws -> MicrosoftOAuthPublicClient {
        try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: microsoftClientID, loopbackPath: MicrosoftOAuthPublicClient.macLoopbackPath, supportsPersonalAccounts: true))
    }

    /// A form-encoded request body as a dictionary.
    private static func form(_ request: URLRequest) -> [String: String] {
        let body = request.httpBody.map { String(decoding: $0, as: UTF8.self) } ?? ""
        var fields: [String: String] = [:]
        for pair in body.split(separator: "&") {
            let parts = pair.split(separator: "=", maxSplits: 1, omittingEmptySubsequences: false)
            guard let key = parts.first?.removingPercentEncoding else { continue }
            fields[key] = parts.count > 1 ? parts[1].removingPercentEncoding ?? "" : ""
        }
        return fields
    }
}

/// Records each request and gives one fixed answer, or no answer at all (a dropped connection).
private final class VectorHTTP: ProviderHTTPScript, @unchecked Sendable {
    enum Answer {
        case response(status: Int, contentType: String, body: String)
        case noAnswer
    }

    private let answer: Answer
    private let lock = NSLock()
    private var recorded: [URLRequest] = []

    init(answer: Answer) { self.answer = answer }

    var requests: [URLRequest] { lock.withLock { recorded } }

    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        lock.withLock { recorded.append(request) }
        switch answer {
        case .noAnswer:
            throw URLError(.networkConnectionLost)
        case let .response(status, contentType, body):
            let response = HTTPURLResponse(
                url: request.url!, statusCode: status, httpVersion: "HTTP/1.1", headerFields: ["Content-Type": contentType])!
            return (Data(body.utf8), response)
        }
    }
}

private func assertThrowsAsync<T>(
    _ expression: @autoclosure () async throws -> T, file: StaticString = #filePath, line: UInt = #line
) async {
    do {
        _ = try await expression()
        XCTFail("expected an error", file: file, line: line)
    } catch {}
}
