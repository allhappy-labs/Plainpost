import Foundation
import PlainpostCore

/// Whether a Graph access token may send mail (`Mail.Send`), read from the
/// token endpoint's `scope` metadata.
public enum MicrosoftGraphMailSend: Equatable, Sendable {
    /// The answer named `Mail.Send`.
    case granted
    /// The answer named its scopes, without `Mail.Send` (an older grant, or a
    /// tenant that blocks it): sending goes over SMTP.
    case missing
    /// The answer named no scopes: Graph is tried, and a `403` falls back.
    case unknown
}

public struct MicrosoftAccessToken: Sendable, CustomStringConvertible,
    CustomDebugStringConvertible, CustomReflectable
{
    public let value: String
    public let expiresAt: Date
    public let rotatedRefreshToken: String?
    /// For a Graph token, whether it carries `Mail.Send`; `.unknown` for an
    /// Exchange token.
    public let graphMailSend: MicrosoftGraphMailSend
    /// For a Graph token, whether it may read `/me` (`User.Read` named, or no
    /// scopes named), which proving the identity at setup needs. Sending needs
    /// only `Mail.Send`, as on the Node. False for an Exchange token.
    public let graphReadsIdentity: Bool

    public init(value: String, expiresAt: Date, rotatedRefreshToken: String?,
                graphMailSend: MicrosoftGraphMailSend = .unknown, graphReadsIdentity: Bool = false) {
        self.value = value
        self.expiresAt = expiresAt
        self.rotatedRefreshToken = rotatedRefreshToken
        self.graphMailSend = graphMailSend
        self.graphReadsIdentity = graphReadsIdentity
    }

    public var description: String {
        "MicrosoftAccessToken(expiresAt: \(expiresAt), rotated: \(rotatedRefreshToken != nil), credentials: <redacted>)"
    }
    public var debugDescription: String { description }
    public var customMirror: Mirror {
        Mirror(self, children: ["expiresAt": expiresAt, "credentials": "<redacted>"], displayStyle: .struct)
    }
}

/// Microsoft's token and Graph `/me` calls, in the Go mail core (`ProviderTransport`). The app's
/// reading of each answer stays here: the Exchange and Graph token checks, `Mail.Send` and
/// `User.Read`, the rotated refresh token and the lower-cased identity. Failures come back as
/// today's `MicrosoftOAuthError`s (`ProviderFailureAdapter.microsoftOAuthError`).
struct MicrosoftMailOAuthTokenClient: Sendable {
    private static let maximumTokenBytes = 16 * 1024

    private let client: MicrosoftOAuthPublicClient
    let transport: any ProviderTransport

    init(client: MicrosoftOAuthPublicClient, transport: any ProviderTransport) {
        self.client = client
        self.transport = transport
    }

    func exchangeCode(_ code: MicrosoftAuthorizationCode) async throws -> ExchangeGrant {
        guard client.accepts(redirectURI: code.redirectURI),
              Self.isFramable(code.code), code.verifier.utf8.count >= 43,
              code.verifier.utf8.count <= 128,
              code.verifier.unicodeScalars.allSatisfy({
                  CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~")
                      .contains($0)
              })
        else { throw MicrosoftOAuthError.invalidResponse }
        let response = try await token(.exchange, resource: .exchange) {
            try await transport.oauthExchange(ProviderOAuthExchange(
                issuer: .microsoft, code: code.code, verifier: code.verifier, redirectURI: code.redirectURI,
                clientID: client.clientID, scope: MicrosoftMailOAuthProvider.exchangeScope
            ))
        }
        guard let refresh = response.refreshToken, Self.isFramable(refresh) else {
            throw MicrosoftOAuthError.invalidResponse
        }
        return ExchangeGrant(value: response.accessToken, expiresAt: response.expiresAt, refreshToken: refresh)
    }

    func refreshExchangeToken(refreshToken: String) async throws -> MicrosoftAccessToken {
        try await refresh(refreshToken: refreshToken, resource: .exchange)
    }

    func refreshGraphToken(refreshToken: String) async throws -> MicrosoftAccessToken {
        try await refresh(refreshToken: refreshToken, resource: .graph)
    }

    private func refresh(refreshToken: String, resource: Resource) async throws -> MicrosoftAccessToken {
        guard Self.isFramable(refreshToken) else { throw MicrosoftOAuthError.invalidGrant }
        let response = try await token(.refresh, resource: resource) {
            try await transport.oauthRefresh(ProviderOAuthRefresh(
                issuer: .microsoft, refreshToken: refreshToken, clientID: client.clientID,
                scope: resource == .graph ? MicrosoftMailOAuthProvider.graphScope : MicrosoftMailOAuthProvider.exchangeScope,
                resource: resource == .graph ? .graph : .exchange
            ))
        }
        return try accessToken(from: response, previousRefresh: refreshToken, resource: resource)
    }

    func graphIdentity(accessToken: String) async throws -> String {
        guard Self.isFramable(accessToken) else { throw MicrosoftOAuthError.invalidGrant }
        let address: String
        do {
            address = try await transport.microsoftVerify(accessToken: accessToken)
        } catch let failure as ProviderFailure {
            throw ProviderFailureAdapter.microsoftOAuthError(failure, call: .verify)
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            throw MicrosoftOAuthError.unavailable
        }
        guard Self.isEmail(address) else { throw MicrosoftOAuthError.invalidResponse }
        return address.lowercased()
    }

    private func accessToken(
        from response: ProviderOAuthTokens, previousRefresh: String, resource: Resource
    ) throws -> MicrosoftAccessToken {
        let rotated = response.refreshToken.flatMap { $0 == previousRefresh ? nil : $0 }
        if let rotated, !Self.isFramable(rotated) { throw MicrosoftOAuthError.invalidResponse }
        let scope = response.scopes.joined(separator: " ")
        return MicrosoftAccessToken(
            value: response.accessToken,
            expiresAt: response.expiresAt,
            rotatedRefreshToken: rotated,
            graphMailSend: resource == .graph ? Self.graphMailSend(scope: scope) : .unknown,
            graphReadsIdentity: resource == .graph && Self.graphReadsIdentity(scope: scope)
        )
    }

    /// `User.Read` in a Graph answer's scopes, or no scopes named (then the
    /// grant is what was asked for).
    static func graphReadsIdentity(scope: String?) -> Bool {
        guard let scope = namedScope(scope) else { return true }
        return normalizedScopes(scope, resource: .graph)
            .contains(normalizedScope(MicrosoftMailOAuthProvider.graphUserReadScope, resource: .graph))
    }

    /// `Mail.Send` in a Graph answer's scopes. Graph is the default resource,
    /// so Microsoft may name its scopes without the resource prefix
    /// (`Mail.Send`) and in any case; both forms count.
    static func graphMailSend(scope: String?) -> MicrosoftGraphMailSend {
        guard let scope = namedScope(scope) else { return .unknown }
        let returned = normalizedScopes(scope, resource: .graph)
        return returned.contains(normalizedScope(MicrosoftMailOAuthProvider.graphMailSendScope, resource: .graph))
            ? .granted : .missing
    }

    enum Resource { case exchange, graph }

    /// The answer's scopes, or nil when it names none: an absent and an empty
    /// `scope` both mean the grant is what was asked for, as on the Node.
    private static func namedScope(_ scope: String?) -> String? {
        guard let scope, scope.split(separator: " ").contains(where: { !$0.isEmpty }) else { return nil }
        return scope
    }

    /// A scope compared case-insensitively; for Graph, without its
    /// `https://graph.microsoft.com/` prefix.
    private static func normalizedScope(_ scope: String, resource: Resource) -> String {
        let lowered = scope.lowercased()
        let graphPrefix = "https://graph.microsoft.com/"
        if resource == .graph, lowered.hasPrefix(graphPrefix) { return String(lowered.dropFirst(graphPrefix.count)) }
        return lowered
    }

    private static func normalizedScopes(_ scope: String, resource: Resource) -> Set<String> {
        Set(scope.split(separator: " ").map { normalizedScope(String($0), resource: resource) })
    }

    /// One token call through the core, then the app's check of the answer's scopes.
    private func token(
        _ call: ProviderFailureAdapter.OAuthCall, resource: Resource, _ body: () async throws -> ProviderOAuthTokens
    ) async throws -> ProviderOAuthTokens {
        let token: ProviderOAuthTokens
        do {
            token = try await body()
        } catch let failure as ProviderFailure {
            throw ProviderFailureAdapter.microsoftOAuthError(failure, call: call)
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            // The core itself failed (not Microsoft's answer): try again later.
            throw MicrosoftOAuthError.unavailable
        }
        // Microsoft access tokens belong to the resource API and can be
        // encrypted or opaque, especially for consumer accounts. Bind the
        // request to one resource and check the token endpoint's scope
        // metadata when it supplies it; Graph and Exchange then verify tokens
        // against their own resources. Never parse JWT claims here.
        // An Exchange answer must name both mailbox scopes. A Graph answer
        // needs none here: `User.Read` (identity, `graphReadsIdentity`) is
        // checked by setup, and `Mail.Send` only decides how mail is sent
        // (`graphMailSend`), as on the Node (Protocol/oauth-v1, granted-scopes-v1).
        // An answer naming another resource's scope by its resource URI, or
        // Google's mail scope, is a token for another audience. Unprefixed
        // `IMAP.AccessAsUser.All` / `SMTP.Send` in a Graph answer are no such
        // signal: they are Microsoft Graph delegated permissions
        // (learn.microsoft.com/graph/permissions-reference), an unprefixed
        // scope means Graph (learn.microsoft.com/entra/identity-platform/
        // scopes-oidc), and a Graph answer may list every consented Graph scope.
        let requiredResponseScopes: Set<String>
        let isOtherResource: (String) -> Bool
        let googleMailScope = GoogleOAuthTokenClient.mailScope.lowercased()
        switch resource {
        case .exchange:
            requiredResponseScopes = Self.normalizedScopes(MicrosoftMailOAuthProvider.exchangeScope, resource: .exchange)
            isOtherResource = { $0.hasPrefix("https://graph.microsoft.com/") || $0 == googleMailScope }
        case .graph:
            requiredResponseScopes = []
            isOtherResource = {
                $0.hasPrefix("https://outlook.office.com/") || $0.hasPrefix("https://outlook.office365.com/")
                    || $0 == googleMailScope
            }
        }
        if let scope = Self.namedScope(token.scopes.joined(separator: " ")) {
            let returnedScopes = Self.normalizedScopes(scope, resource: resource)
            if returnedScopes.contains(where: isOtherResource) {
                throw MicrosoftOAuthError.wrongAudience
            }
            guard requiredResponseScopes.isSubset(of: returnedScopes) else {
                throw MicrosoftOAuthError.scopeMissing
            }
        }
        return token
    }

    private static func isFramable(_ value: String) -> Bool {
        !value.isEmpty && value.utf8.count <= maximumTokenBytes
            && !value.unicodeScalars.contains {
                $0.properties.isWhitespace || $0.properties.generalCategory == .control
            }
    }

    private static func isEmail(_ value: String) -> Bool {
        let parts = value.split(separator: "@", omittingEmptySubsequences: false)
        return value.utf8.count <= 320 && parts.count == 2
            && !parts[0].isEmpty && !parts[1].isEmpty
            && !value.unicodeScalars.contains {
                $0.properties.isWhitespace || $0.properties.generalCategory == .control
            }
    }

    struct ExchangeGrant {
        let value: String
        let expiresAt: Date
        let refreshToken: String
    }
}
