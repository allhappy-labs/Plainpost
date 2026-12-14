import Foundation
import PlainpostCore

/// Plainpost's Google "Desktop app" OAuth client.
///
/// Google requires the client secret at the token endpoint for Desktop
/// clients. The secret is not confidential in that model, but it is injected at
/// packaging time, never committed, and redacted from every rendering.
public struct GoogleOAuthDesktopClient: Equatable, Sendable, CustomStringConvertible,
    CustomDebugStringConvertible, CustomReflectable
{
    public static let clientIDInfoKey = "PlainpostGoogleOAuthClientID"
    public static let clientSecretInfoKey = "PlainpostGoogleOAuthClientSecret"

    public let clientID: String
    public let clientSecret: String

    public init?(clientID: String, clientSecret: String) {
        guard Self.isUsable(clientID), Self.isUsable(clientSecret) else { return nil }
        self.clientID = clientID
        self.clientSecret = clientSecret
    }

    /// Reads the keys from `bundle`, or — for
    /// `Contents/Library/Helpers/PlainpostService.app` — from the containing
    /// Plainpost.app. A missing, empty or unexpanded build-setting value
    /// yields `nil`, which makes Google OAuth accounts `oauthNotConfigured`.
    public static func resolve(from bundle: Bundle) -> GoogleOAuthDesktopClient? {
        PackagedAppInfo.dictionaries(for: bundle).lazy.compactMap { client(in: $0) }.first
    }

    public var description: String {
        "GoogleOAuthDesktopClient(clientID: \(clientID), clientSecret: <redacted>)"
    }

    public var debugDescription: String { description }

    public var customMirror: Mirror {
        Mirror(self, children: ["clientID": clientID, "clientSecret": "<redacted>"], displayStyle: .struct)
    }

    private static func client(in info: [String: Any]?) -> GoogleOAuthDesktopClient? {
        guard let id = info?[clientIDInfoKey] as? String, let secret = info?[clientSecretInfoKey] as? String else {
            return nil
        }
        return GoogleOAuthDesktopClient(clientID: id, clientSecret: secret)
    }

    private static func isUsable(_ value: String) -> Bool {
        !value.isEmpty && value.utf8.count <= 512 && !value.hasPrefix("$(")
            && !value.unicodeScalars.contains { $0.properties.isWhitespace || $0.properties.generalCategory == .control }
    }
}

/// A Google iOS public client. The reversed client ID is both the callback
/// scheme registered in Info.plist and the scheme Google redirects to.
/// Native clients never include a client secret in a token request.
public struct GoogleOAuthPublicClient: Equatable, Sendable, CustomStringConvertible,
    CustomDebugStringConvertible, CustomReflectable
{
    public static let clientIDInfoKey = "PlainpostGoogleIOSOAuthClientID"
    public let clientID: String
    public let callbackScheme: String
    public var redirectURI: String { "\(callbackScheme):/oauth2redirect" }

    public init?(clientID: String, registeredSchemes: [String]) {
        let suffix = ".apps.googleusercontent.com"
        guard clientID.hasSuffix(suffix), clientID.utf8.count <= 512,
              !clientID.unicodeScalars.contains(where: { $0.properties.isWhitespace || $0.properties.generalCategory == .control })
        else { return nil }
        let prefix = String(clientID.dropLast(suffix.count))
        guard !prefix.isEmpty,
              prefix.unicodeScalars.allSatisfy({ CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_").contains($0) })
        else { return nil }
        let scheme = "com.googleusercontent.apps.\(prefix)"
        guard registeredSchemes.contains(scheme) else { return nil }
        self.clientID = clientID
        self.callbackScheme = scheme
    }

    public static func resolve(from bundle: Bundle) -> GoogleOAuthPublicClient? {
        guard let info = bundle.infoDictionary,
              let clientID = info[clientIDInfoKey] as? String,
              let types = info["CFBundleURLTypes"] as? [[String: Any]]
        else { return nil }
        let schemes = types.flatMap { $0["CFBundleURLSchemes"] as? [String] ?? [] }
        return GoogleOAuthPublicClient(clientID: clientID, registeredSchemes: schemes)
    }

    public var description: String { "GoogleOAuthPublicClient(clientID: \(clientID), callbackScheme: \(callbackScheme))" }
    public var debugDescription: String { description }
    public var customMirror: Mirror {
        Mirror(self, children: ["clientID": clientID, "callbackScheme": callbackScheme], displayStyle: .struct)
    }
}

/// The Google scopes Plainpost asks for, sorted (Protocol/oauth-v1). The full mail scope IMAP and SMTP
/// need, and the two narrow calendar scopes the account's calendar runs on (the Node's own Google
/// Calendar asks for the same two; never `auth/calendar`). One set for the Mac and the iPhone, the
/// consent (`GoogleOAuthConsent`: `GmailOAuthAuthorizer`, `IOSMailOAuthSession`) and the token client; the Go twin is
/// `gmailCredentialScopes` in `Services/PlainpostGo/core/provider/oauth.go`.
public enum GoogleOAuthScopes {
    public static let mail = "https://mail.google.com/"
    public static let calendarList = "https://www.googleapis.com/auth/calendar.calendarlist.readonly"
    public static let calendarEvents = "https://www.googleapis.com/auth/calendar.events"
    /// The two calendar scopes, sorted: the account's calendar needs both.
    public static let calendar = [calendarList, calendarEvents]
    /// Every scope a Google account's grant may hold, sorted.
    public static let all = [mail, calendarList, calendarEvents]

    /// The scopes a token answer granted, as kept: the known ones it names, sorted and unique. An
    /// answer that names none was accepted as the mail grant it was asked for, so it keeps the mail
    /// scope alone (calendar unproven). Scopes are compared whole and case-sensitively.
    public static func granted(_ named: [String]) -> [String] {
        guard !named.isEmpty else { return [mail] }
        return all.filter(named.contains)
    }

    /// Whether `scopes` hold both calendar scopes. Mail never depends on it (granted-scopes-v1).
    public static func grantsCalendar(_ scopes: [String]) -> Bool {
        calendar.allSatisfy(scopes.contains)
    }
}

/// Which Google consent page the apps open (decision 15, Protocol/oauth-v1 scopes-v1). The device's own mail grant
/// (`newSignIn`, `signInAgain`), the device's Google Calendar grant (`calendar`, SPEC-H 8.1) and, apart from them, the
/// Sync Node's mail grant (`nodeMail`).
public enum GoogleOAuthConsent: String, Sendable, CaseIterable {
    /// A new Google sign-in asks for mail and calendar together; Google's granular consent lets the user untick
    /// calendar, and the token answer says what was granted.
    case newSignIn = "new-sign-in"
    /// "Sign in again": the mail scope with `include_granted_scopes`, so the new grant keeps every scope the account
    /// still had (its calendar included), without asking for calendar anew.
    case signInAgain = "sign-in-again"
    /// Moving a Gmail account to the Sync Node, with the Node's own client: mail only (the Node's Google Calendar keeps
    /// its grant apart).
    case nodeMail = "node-mail"
    /// "Connect Google Calendar" (SPEC-H 8.1: Gmail mail signs in with an app password, Google sign-in is for Calendar
    /// only): the two calendar scopes alone, without `include_granted_scopes`, for any Google account whatever its
    /// mail signs in with. The grant is the calendar's own; the core redeems the code and keeps it.
    case calendar = "calendar"

    /// The scopes the consent asks for, sorted.
    public var scopes: [String] {
        switch self {
        case .newSignIn: GoogleOAuthScopes.all
        case .calendar: GoogleOAuthScopes.calendar
        case .signInAgain, .nodeMail: [GoogleOAuthScopes.mail]
        }
    }

    /// Whether the consent sets `include_granted_scopes=true`.
    public var includeGrantedScopes: Bool {
        switch self {
        case .signInAgain: true
        case .newSignIn, .nodeMail, .calendar: false
        }
    }

    /// The consent page's `scope` (space-separated) and, when set, `include_granted_scopes`.
    public var queryItems: [URLQueryItem] {
        [URLQueryItem(name: "scope", value: scopes.joined(separator: " "))]
            + (includeGrantedScopes ? [URLQueryItem(name: "include_granted_scopes", value: "true")] : [])
    }
}

/// The result of an authorization-code exchange. Crosses app → service XPC
/// once during setup; always redacted.
public struct GoogleTokenGrant: Equatable, Sendable, CustomStringConvertible, CustomDebugStringConvertible,
    CustomReflectable
{
    public let accessToken: String
    public let refreshToken: String
    public let expiresAt: Date
    /// The scopes Google granted, from the token answer (`GoogleOAuthScopes.granted`): never assumed,
    /// so a grant whose calendar the user unticked keeps mail and leaves calendar not granted.
    public let grantedScopes: [String]

    public init(accessToken: String, refreshToken: String, expiresAt: Date, grantedScopes: [String] = [GoogleOAuthScopes.mail]) {
        self.accessToken = accessToken
        self.refreshToken = refreshToken
        self.expiresAt = expiresAt
        self.grantedScopes = grantedScopes
    }

    public var grantsCalendar: Bool { GoogleOAuthScopes.grantsCalendar(grantedScopes) }

    public var description: String {
        "GoogleTokenGrant(expiresAt: \(expiresAt), scopes: \(grantedScopes), accessToken: <redacted>, refreshToken: <redacted>)"
    }

    public var debugDescription: String { description }

    public var customMirror: Mirror {
        Mirror(self, children: ["expiresAt": expiresAt, "grantedScopes": grantedScopes, "tokens": "<redacted>"], displayStyle: .struct)
    }
}

public struct GoogleAccessToken: Equatable, Sendable, CustomStringConvertible, CustomDebugStringConvertible,
    CustomReflectable
{
    public let value: String
    public let expiresAt: Date
    /// Present only when Google rotated the refresh token.
    public let rotatedRefreshToken: String?
    /// The scopes the refreshed token carries (`GoogleOAuthScopes.granted`). The refresh names no
    /// scope, so the token keeps the whole grant: mail and, once allowed, calendar.
    public let grantedScopes: [String]

    public init(value: String, expiresAt: Date, rotatedRefreshToken: String?, grantedScopes: [String] = [GoogleOAuthScopes.mail]) {
        self.value = value
        self.expiresAt = expiresAt
        self.rotatedRefreshToken = rotatedRefreshToken
        self.grantedScopes = grantedScopes
    }

    public var grantsCalendar: Bool { GoogleOAuthScopes.grantsCalendar(grantedScopes) }

    public var description: String {
        "GoogleAccessToken(expiresAt: \(expiresAt), rotated: \(rotatedRefreshToken != nil), value: <redacted>)"
    }

    public var debugDescription: String { description }

    public var customMirror: Mirror {
        Mirror(self, children: ["expiresAt": expiresAt, "tokens": "<redacted>"], displayStyle: .struct)
    }
}

public enum GoogleOAuthError: Error, Equatable, Sendable {
    /// No usable Desktop client is packaged, or Google refused the client.
    case notConfigured
    /// The grant was revoked, expired or never valid; the user must sign in again.
    case invalidGrant
    case identityMismatch
    /// The grant does not include `https://mail.google.com/`.
    case scopeMissing
    /// Google refused the Gmail profile because this Cloud project has not enabled the Gmail API.
    case gmailAPIUnavailable
    /// Gmail refused profile access for a policy or permission reason other than a missing scope.
    case gmailAccessDenied
    case invalidResponse
    /// Transport failure, throttling or a Google server error; retry later.
    case unavailable
}

/// Google's token and Gmail profile calls, in the Go mail core (`ProviderTransport`: the Mac
/// service's and the iPhone's writer core, and for setup's exchange and profile the Mac app's
/// reader core). What the answer means for the app stays here: a refresh token is required at
/// exchange, a grant that names its scopes must include Gmail's, and the profile's address is
/// lower-cased. Failures come back as today's `GoogleOAuthError`s
/// (`ProviderFailureAdapter.googleOAuthError`, Protocol/provider-failure-v1).
public struct GoogleOAuthTokenClient: Sendable {
    static let maximumTokenBytes = 16 * 1024

    private enum Client: Sendable {
        case desktop(GoogleOAuthDesktopClient)
        case ios(GoogleOAuthPublicClient)

        var clientID: String {
            switch self {
            case .desktop(let client): client.clientID
            case .ios(let client): client.clientID
            }
        }
        var clientSecret: String? {
            if case .desktop(let client) = self { return client.clientSecret }
            return nil
        }
    }

    private let client: Client
    private let transport: any ProviderTransport

    public init(client: GoogleOAuthDesktopClient, transport: any ProviderTransport) {
        self.client = .desktop(client)
        self.transport = transport
    }

    public init(client: GoogleOAuthPublicClient, transport: any ProviderTransport) {
        self.client = .ios(client)
        self.transport = transport
    }

    /// Exchanges an authorization code. Requires a refresh token and rejects
    /// an explicit grant that omits Gmail. OAuth permits the token response to
    /// omit `scope` when it matches the request; callers verify Gmail access
    /// with the profile endpoint before persisting the grant.
    public func exchange(_ code: GmailAuthorizationCode) async throws -> GoogleTokenGrant {
        guard Self.isFramable(code.code), Self.isFramable(code.verifier), !code.redirectURI.isEmpty else {
            throw GoogleOAuthError.invalidResponse
        }
        if case .ios(let publicClient) = client, code.redirectURI != publicClient.redirectURI {
            throw GoogleOAuthError.invalidResponse
        }
        let tokens = try await call(.exchange) {
            try await transport.oauthExchange(ProviderOAuthExchange(
                issuer: .google, code: code.code, verifier: code.verifier, redirectURI: code.redirectURI,
                // No scope: the code carries the consented one (Protocol/oauth-v1, scopes-v1).
                clientID: client.clientID, clientSecret: client.clientSecret
            ))
        }
        guard let refreshToken = tokens.refreshToken, Self.isFramable(refreshToken) else {
            throw GoogleOAuthError.invalidResponse
        }
        try Self.requireMailScope(tokens.scopes)
        return GoogleTokenGrant(
            accessToken: tokens.accessToken, refreshToken: refreshToken, expiresAt: tokens.expiresAt,
            grantedScopes: GoogleOAuthScopes.granted(tokens.scopes))
    }

    /// Refreshes an access token. HTTP 400 `{"error":"invalid_grant"}` → `.invalidGrant`.
    public func refresh(refreshToken: String) async throws -> GoogleAccessToken {
        guard Self.isFramable(refreshToken) else { throw GoogleOAuthError.invalidGrant }
        let tokens = try await call(.refresh) {
            try await transport.oauthRefresh(ProviderOAuthRefresh(
                issuer: .google, refreshToken: refreshToken, clientID: client.clientID,
                // No scope, so the token keeps the whole grant: mail and, once allowed, calendar
                // (scopes-v1 appScopes, credential-v1).
                clientSecret: client.clientSecret
            ))
        }
        try Self.requireMailScope(tokens.scopes)
        let rotated = tokens.refreshToken.flatMap { $0 == refreshToken ? nil : $0 }
        if let rotated, !Self.isFramable(rotated) { throw GoogleOAuthError.invalidResponse }
        return GoogleAccessToken(
            value: tokens.accessToken, expiresAt: tokens.expiresAt, rotatedRefreshToken: rotated,
            grantedScopes: GoogleOAuthScopes.granted(tokens.scopes))
    }

    /// Reads the Gmail profile with the access token and returns its
    /// lower-cased `emailAddress`: the identity Google actually granted.
    public func verifiedIdentity(accessToken: String) async throws -> String {
        guard Self.isFramable(accessToken) else { throw GoogleOAuthError.invalidGrant }
        let address = try await call(.profile) { try await transport.googleProfile(accessToken: accessToken) }
        let identity = address.lowercased()
        guard !identity.isEmpty, identity.utf8.count <= 320, identity.contains("@"),
              !identity.unicodeScalars.contains(where: { $0.properties.isWhitespace || $0.properties.generalCategory == .control })
        else { throw GoogleOAuthError.invalidResponse }
        return identity
    }

    /// The full mail scope IMAP and SMTP need, on the Mac and the iPhone, Direct and Node alike
    /// (Protocol/oauth-v1, scopes-v1). Every Google scope is in `GoogleOAuthScopes`.
    public static let mailScope = GoogleOAuthScopes.mail

    static func includesMailScope(_ scope: String) -> Bool {
        scope.split(separator: " ").contains { $0 == mailScope }
    }

    /// A grant that names its scopes must name Gmail's; one that names none is what was asked for.
    private static func requireMailScope(_ scopes: [String]) throws {
        guard !scopes.isEmpty else { return }
        guard scopes.contains(mailScope) else { throw GoogleOAuthError.scopeMissing }
    }

    /// One core call, its `ProviderFailure` read as today's error.
    private func call<T: Sendable>(
        _ kind: ProviderFailureAdapter.OAuthCall, _ body: () async throws -> T
    ) async throws -> T {
        do {
            return try await body()
        } catch let failure as ProviderFailure {
            throw ProviderFailureAdapter.googleOAuthError(failure, call: kind)
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            // The core itself failed (not Google's answer): try again later.
            throw GoogleOAuthError.unavailable
        }
    }

    static func isFramable(_ value: String) -> Bool {
        !value.isEmpty && value.utf8.count <= maximumTokenBytes
            && !value.unicodeScalars.contains { $0.properties.isWhitespace || $0.properties.generalCategory == .control }
    }
}
