import Foundation
import PlainpostCore

/// Public native client configuration. `supportsPersonalAccounts` records the
/// reviewed Entra registration audience; the registration itself is external.
///
/// The iPhone redirects to `msauth.<bundle id, lowercase>://auth`, Microsoft's
/// documented iOS form, with that scheme registered in `CFBundleURLSchemes`.
/// The Mac redirects to an
/// RFC 8252 loopback `http://127.0.0.1:<port>/oauth/mail/microsoft`; Entra
/// ignores the port of a loopback redirect, so any port the receiver bound is
/// accepted, and each code carries the exact redirect it was issued for.
public struct MicrosoftOAuthPublicClient: Equatable, Sendable {
    public enum Redirect: Equatable, Sendable {
        case customScheme(redirectURI: String)
        case loopback(path: String)
    }

    public static let clientIDInfoKey = "PlainpostMicrosoftIOSOAuthClientID"
    public static let redirectURIInfoKey = "PlainpostMicrosoftIOSOAuthRedirectURI"
    public static let personalAudienceInfoKey = "PlainpostMicrosoftIOSOAuthPersonalAudience"
    public static let macClientIDInfoKey = "PlainpostMicrosoftMacOAuthClientID"
    public static let macPersonalAudienceInfoKey = "PlainpostMicrosoftMacOAuthPersonalAudience"
    public static let macLoopbackPath = "/oauth/mail/microsoft"
    public let clientID: String
    public let redirect: Redirect

    /// The custom-scheme redirect, or the loopback redirect without its port
    /// (the form registered with Entra).
    public var redirectURI: String {
        switch redirect {
        case .customScheme(let redirectURI): redirectURI
        case .loopback(let path): "http://127.0.0.1\(path)"
        }
    }

    public var callbackScheme: String { URLComponents(string: redirectURI)!.scheme! }

    public static func resolve(from bundle: Bundle) -> MicrosoftOAuthPublicClient? {
        guard let info = bundle.infoDictionary,
              let clientID = info[clientIDInfoKey] as? String,
              let redirectURI = info[redirectURIInfoKey] as? String,
              let audience = info[personalAudienceInfoKey] as? String,
              let types = info["CFBundleURLTypes"] as? [[String: Any]] else { return nil }
        let schemes = types.flatMap { $0["CFBundleURLSchemes"] as? [String] ?? [] }
        return MicrosoftOAuthPublicClient(
            clientID: clientID, redirectURI: redirectURI, registeredSchemes: schemes,
            supportsPersonalAccounts: audience == "YES")
    }

    /// The Mac client, read from `bundle` or, for
    /// `Contents/Library/Helpers/PlainpostService.app`, from the containing
    /// Plainpost.app. A missing, empty or unexpanded value yields `nil`.
    public static func resolveMac(from bundle: Bundle) -> MicrosoftOAuthPublicClient? {
        for info in PackagedAppInfo.dictionaries(for: bundle) {
            guard let clientID = info[macClientIDInfoKey] as? String else { continue }
            return MicrosoftOAuthPublicClient(
                clientID: clientID, loopbackPath: macLoopbackPath,
                supportsPersonalAccounts: (info[macPersonalAudienceInfoKey] as? String) == "YES")
        }
        return nil
    }

    /// The scheme of an `msauth.<lowercase scheme>://auth` redirect: host
    /// `auth`, no path, port, user, query or fragment, and a scheme of at most
    /// 128 characters, as the Node accepts it (Protocol/oauth-v1,
    /// redirect-uri-v1). Any other form is nil.
    public static func customRedirectScheme(_ redirectURI: String) -> String? {
        let suffix = "://auth"
        guard redirectURI.utf8.count <= 512, redirectURI.hasPrefix("msauth."), redirectURI.hasSuffix(suffix) else { return nil }
        let scheme = String(redirectURI.dropLast(suffix.count))
        guard scheme.utf8.count <= 128 else { return nil }
        let rest = scheme.dropFirst("msauth.".count)
        guard let first = rest.unicodeScalars.first, ("a"..."z").contains(first),
              scheme.unicodeScalars.allSatisfy({
                  ("a"..."z").contains($0) || ("0"..."9").contains($0) || $0 == "." || $0 == "-" || $0 == "+"
              }),
              let components = URLComponents(string: redirectURI),
              components.scheme == scheme, components.host == "auth", components.path.isEmpty,
              components.port == nil, components.user == nil, components.password == nil,
              components.query == nil, components.fragment == nil
        else { return nil }
        return scheme
    }

    public static func loopbackRedirectURI(port: UInt16, path: String = macLoopbackPath) -> String {
        "http://127.0.0.1:\(port)\(path)"
    }

    public init?(
        clientID: String,
        redirectURI: String,
        registeredSchemes: [String],
        supportsPersonalAccounts: Bool
    ) {
        guard !clientID.hasPrefix("$("), UUID(uuidString: clientID) != nil,
              supportsPersonalAccounts,
              let scheme = Self.customRedirectScheme(redirectURI),
              registeredSchemes.contains(scheme)
        else { return nil }
        self.clientID = clientID
        self.redirect = .customScheme(redirectURI: redirectURI)
    }

    public init?(clientID: String, loopbackPath: String, supportsPersonalAccounts: Bool) {
        guard !clientID.hasPrefix("$("), UUID(uuidString: clientID) != nil,
              supportsPersonalAccounts, loopbackPath == Self.macLoopbackPath
        else { return nil }
        self.clientID = clientID
        self.redirect = .loopback(path: loopbackPath)
    }

    /// Whether a code issued for `redirectURI` belongs to this client: the
    /// exact custom-scheme URI, or `http://127.0.0.1:<port><path>` for an
    /// unprivileged port.
    public func accepts(redirectURI candidate: String) -> Bool {
        switch redirect {
        case .customScheme(let redirectURI):
            return candidate == redirectURI
        case .loopback(let path):
            guard candidate.utf8.count <= 512,
                  let components = URLComponents(string: candidate),
                  components.scheme == "http", components.host == "127.0.0.1",
                  let port = components.port, (1024...65535).contains(port),
                  components.path == path,
                  components.user == nil, components.password == nil,
                  components.query == nil, components.fragment == nil
            else { return false }
            return candidate == Self.loopbackRedirectURI(port: UInt16(port), path: path)
        }
    }
}

/// The Info.plist of a bundle, then — for
/// `Plainpost.app/Contents/Library/Helpers/<Helper>.app` — the containing
/// app's, so the service helper reads the keys packaging writes into the app.
public enum PackagedAppInfo {
    public static func dictionaries(for bundle: Bundle) -> [[String: Any]] {
        var result: [[String: Any]] = []
        if let info = bundle.infoDictionary { result.append(info) }
        let helpers = bundle.bundleURL.deletingLastPathComponent()
        let library = helpers.deletingLastPathComponent()
        let contents = library.deletingLastPathComponent()
        let container = contents.deletingLastPathComponent()
        guard bundle.bundleURL.pathExtension == "app",
              helpers.lastPathComponent == "Helpers",
              library.lastPathComponent == "Library",
              contents.lastPathComponent == "Contents",
              container.pathExtension == "app",
              let data = try? Data(contentsOf: contents.appendingPathComponent("Info.plist")),
              let info = try? PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
        else { return result }
        result.append(info)
        return result
    }
}

/// Microsoft refused a sign-in because the organization has to approve the app first. `tenant`
/// is the organization named in the refusal, when it names one.
public struct MicrosoftConsentBlocked: Error, Equatable, Sendable {
    public let tenant: String?

    public init(tenant: String?) { self.tenant = tenant }

    /// Reads a refused authorization: `consent_required`, or the description naming AADSTS65001
    /// or AADSTS90094. Any other refusal is nil, and stays an ordinary denial.
    public static func classify(error: String, description: String?, errorURI: String?) -> MicrosoftConsentBlocked? {
        let description = description ?? ""
        guard error == "consent_required" || description.contains("AADSTS65001") || description.contains("AADSTS90094") else { return nil }
        let tid = errorURI.flatMap { URLComponents(string: $0) }?.queryItems?.first { $0.name == "tid" }?.value
        return MicrosoftConsentBlocked(tenant: tid.flatMap { UUID(uuidString: $0) == nil ? nil : $0 })
    }
}

public struct MicrosoftAuthorizationCode: Sendable, CustomStringConvertible,
    CustomDebugStringConvertible, CustomReflectable
{
    public let code: String
    public let verifier: String
    public let redirectURI: String

    public init(code: String, verifier: String, redirectURI: String) {
        self.code = code
        self.verifier = verifier
        self.redirectURI = redirectURI
    }

    public var description: String { "MicrosoftAuthorizationCode(<redacted>)" }
    public var debugDescription: String { description }
    public var customMirror: Mirror {
        Mirror(self, children: ["authorization": "<redacted>"], displayStyle: .struct)
    }
}

public struct MicrosoftMailGrant: Sendable, CustomStringConvertible,
    CustomDebugStringConvertible, CustomReflectable
{
    public let email: String
    public let exchangeAccessToken: String
    public let refreshToken: String
    public let expiresAt: Date
    /// Whether the grant's Graph token may send mail. Only `.granted` proves
    /// sending at setup; otherwise the SMTP probe must.
    public let graphMailSend: MicrosoftGraphMailSend

    public init(email: String, exchangeAccessToken: String, refreshToken: String, expiresAt: Date,
                graphMailSend: MicrosoftGraphMailSend = .unknown) {
        self.email = email
        self.exchangeAccessToken = exchangeAccessToken
        self.refreshToken = refreshToken
        self.expiresAt = expiresAt
        self.graphMailSend = graphMailSend
    }

    public var description: String { "MicrosoftMailGrant(email: \(email), credentials: <redacted>)" }
    public var debugDescription: String { description }
    public var customMirror: Mirror {
        Mirror(self, children: ["email": email, "credentials": "<redacted>"], displayStyle: .struct)
    }
}

public enum MicrosoftOAuthError: Error, Equatable, Sendable {
    case notConfigured
    case invalidGrant
    case identityMismatch
    case scopeMissing
    case wrongAudience
    case invalidResponse
    case unavailable
}

public struct MicrosoftMailOAuthProvider: Sendable {
    public static let exchangeScope =
        "https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send"
    public static let graphUserReadScope = "https://graph.microsoft.com/User.Read"
    public static let graphMailSendScope = "https://graph.microsoft.com/Mail.Send"
    /// Graph token calls: identity (`/me`) and sending (`/me/sendMail`).
    public static let graphScope = "\(graphUserReadScope) \(graphMailSendScope)"
    /// One consent for both resources; each token call then names one of them.
    public static let consentScope = "offline_access \(graphScope) \(exchangeScope)"
    public static let authorizationEndpoint = URL(string: "https://login.microsoftonline.com/common/oauth2/v2.0/authorize")!

    private let client: MicrosoftOAuthPublicClient
    private let tokens: MicrosoftMailOAuthTokenClient
    /// The core transport the token calls and Graph mail sending use.
    var transport: any ProviderTransport { tokens.transport }

    public init(client: MicrosoftOAuthPublicClient, transport: any ProviderTransport) {
        self.client = client
        self.tokens = MicrosoftMailOAuthTokenClient(client: client, transport: transport)
    }

    /// `redirectURI` defaults to the client's; a loopback client passes the
    /// exact redirect its receiver bound.
    /// `scope` defaults to the apps' own consent; a sign-in for the Node's client passes the
    /// scopes the Node names.
    public func authorizationURL(
        state: String, codeChallenge: String, loginHint: String, redirectURI: String? = nil, scope: String? = nil
    ) throws -> URL {
        try Self.authorizationURL(
            client: client, state: state, codeChallenge: codeChallenge, loginHint: loginHint,
            redirectURI: redirectURI, scope: scope)
    }

    /// The authorization URL alone: no token call, so no transport.
    public static func authorizationURL(
        client: MicrosoftOAuthPublicClient, state: String, codeChallenge: String, loginHint: String,
        redirectURI: String? = nil, scope: String? = nil
    ) throws -> URL {
        let redirectURI = redirectURI ?? client.redirectURI
        guard client.accepts(redirectURI: redirectURI),
              isSafeParameter(state, maximum: 512),
              codeChallenge.utf8.count == 43,
              codeChallenge.unicodeScalars.allSatisfy({
                  CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_")
                      .contains($0)
              }),
              isSafeParameter(loginHint, maximum: 320)
        else { throw MicrosoftOAuthError.invalidResponse }
        var components = URLComponents(url: authorizationEndpoint, resolvingAgainstBaseURL: false)!
        components.queryItems = [
            .init(name: "client_id", value: client.clientID),
            .init(name: "redirect_uri", value: redirectURI),
            .init(name: "response_type", value: "code"),
            .init(name: "response_mode", value: "query"),
            .init(name: "scope", value: scope ?? consentScope),
            .init(name: "state", value: state),
            .init(name: "code_challenge_method", value: "S256"),
            .init(name: "code_challenge", value: codeChallenge),
            .init(name: "login_hint", value: loginHint),
        ]
        // URLComponents leaves "+" unescaped in queries, which a form decoder
        // reads as a space (for example in a plus-addressed login hint).
        components.percentEncodedQuery = components.percentEncodedQuery?.replacingOccurrences(of: "+", with: "%2B")
        guard let url = components.url else { throw MicrosoftOAuthError.invalidResponse }
        return url
    }

    /// No credential is stored here. The caller commits `refreshToken` only
    /// after the shared setup service verifies IMAP and sending and publishes
    /// the matching account. The Graph token proves the identity and says
    /// whether Graph may send (`graphMailSend`); it is not kept.
    public func exchangeAndVerify(
        _ code: MicrosoftAuthorizationCode,
        expectedEmail: String
    ) async throws -> MicrosoftMailGrant {
        let exchange = try await tokens.exchangeCode(code)
        let graph = try await tokens.refreshGraphToken(refreshToken: exchange.refreshToken)
        // Consent always asks for `User.Read`; without it nobody can be proven.
        guard graph.graphReadsIdentity else { throw MicrosoftOAuthError.scopeMissing }
        let identity = try await tokens.graphIdentity(accessToken: graph.value)
        guard identity.caseInsensitiveCompare(expectedEmail) == .orderedSame else {
            throw MicrosoftOAuthError.identityMismatch
        }
        return MicrosoftMailGrant(
            email: identity,
            exchangeAccessToken: exchange.value,
            refreshToken: graph.rotatedRefreshToken ?? exchange.refreshToken,
            expiresAt: exchange.expiresAt,
            graphMailSend: graph.graphMailSend
        )
    }

    public func refreshExchangeToken(refreshToken: String) async throws -> MicrosoftAccessToken {
        try await tokens.refreshExchangeToken(refreshToken: refreshToken)
    }

    public func refreshGraphToken(refreshToken: String) async throws -> MicrosoftAccessToken {
        try await tokens.refreshGraphToken(refreshToken: refreshToken)
    }

    private static func isSafeParameter(_ value: String, maximum: Int) -> Bool {
        !value.isEmpty && value.utf8.count <= maximum
            && !value.unicodeScalars.contains {
                $0.properties.isWhitespace || $0.properties.generalCategory == .control
            }
    }
}
