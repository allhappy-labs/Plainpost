import Foundation

/// Microsoft answered a sign-in at the redirect with an error that is neither the person
/// cancelling (`access_denied`) nor an organization's approval (`MicrosoftConsentBlocked`).
/// It keeps only the OAuth `error` code and the `AADSTS…` code named in `error_description`;
/// the rest of the description (trace and correlation IDs, timestamps) is dropped.
public struct MicrosoftAuthorizationRefused: Error, Equatable, Sendable {
    public enum Reason: Equatable, Sendable {
        /// The request didn't match the app registration: client, redirect, scopes.
        case appRegistration
        /// Microsoft doesn't let this account use the app (a personal account where only work
        /// accounts are allowed, or an account another directory doesn't know).
        case accountNotSupported
        /// The organization's policy (Conditional Access, user assignment) blocked it.
        case organizationPolicy
        /// The account is locked or disabled.
        case accountLocked
        /// The sign-in needs a step the person didn't finish.
        case signInIncomplete
        /// Microsoft's sign-in is failing on its side.
        case serviceUnavailable
        case other
    }

    /// The OAuth `error` code (`invalid_request`, `unauthorized_client`, …), or `unknown` when it
    /// isn't one.
    public let error: String
    /// The `AADSTS…` code named in `error_description`, when it names one.
    public let code: String?

    public init(error: String, description: String?) {
        let error = error.lowercased()
        self.error = !error.isEmpty && error.utf8.count <= 64
            && error.unicodeScalars.allSatisfy({ ("a"..."z").contains($0) || $0 == "_" }) ? error : "unknown"
        self.code = description.flatMap(Self.aadstsCode)
    }

    /// The `AADSTS` code to quote to the person, or the OAuth error code.
    public var detail: String { code ?? error }

    public var reason: Reason {
        if let code, let reason = Self.reasons[code] { return reason }
        switch error {
        case "invalid_request", "invalid_client", "unauthorized_client", "invalid_scope", "unsupported_response_type":
            return .appRegistration
        case "interaction_required", "login_required":
            return .signInIncomplete
        case "server_error", "temporarily_unavailable":
            return .serviceUnavailable
        default:
            return .other
        }
    }

    private static let reasons: [String: Reason] = [
        // Redirect, client, scope or request shape the registration doesn't allow.
        "AADSTS50011": .appRegistration, "AADSTS700016": .appRegistration, "AADSTS700054": .appRegistration,
        "AADSTS70011": .appRegistration, "AADSTS900144": .appRegistration, "AADSTS90014": .appRegistration,
        "AADSTS9002313": .appRegistration, "AADSTS650053": .appRegistration, "AADSTS50194": .appRegistration,
        // Personal account on a work-only app, or an account the directory doesn't hold.
        "AADSTS500200": .accountNotSupported, "AADSTS50020": .accountNotSupported, "AADSTS50034": .accountNotSupported,
        "AADSTS500021": .accountNotSupported,
        // Conditional Access, compliance and user assignment.
        "AADSTS53000": .organizationPolicy, "AADSTS53001": .organizationPolicy, "AADSTS53003": .organizationPolicy,
        "AADSTS530032": .organizationPolicy, "AADSTS50105": .organizationPolicy, "AADSTS50097": .organizationPolicy,
        "AADSTS50131": .organizationPolicy,
        "AADSTS50053": .accountLocked, "AADSTS50057": .accountLocked,
        "AADSTS50076": .signInIncomplete, "AADSTS50079": .signInIncomplete, "AADSTS50074": .signInIncomplete,
        "AADSTS50158": .signInIncomplete,
        "AADSTS90033": .serviceUnavailable, "AADSTS90055": .serviceUnavailable,
    ]

    /// The first `AADSTS` followed by 4 to 9 digits (and no more) in `description`.
    static func aadstsCode(in description: String) -> String? {
        let text = String(description.prefix(4096))
        return text.range(of: #"AADSTS[0-9]{4,9}(?![0-9])"#, options: .regularExpression).map { String(text[$0]) }
    }
}

/// What a Microsoft authorization redirect carried, read the same way on the iPhone (its
/// `msauth.<bundle id>://auth` return) and the Mac (its loopback receiver). Nothing is trusted
/// unless the callback names exactly this attempt's state.
public enum MicrosoftAuthorizationCallback {
    public enum Outcome: Equatable, Sendable {
        case code(String)
        /// The person cancelled or declined (`access_denied`).
        case denied
        case consentBlocked(MicrosoftConsentBlocked)
        case refused(MicrosoftAuthorizationRefused)
        /// Not an answer to this attempt: wrong or missing state, no code, a malformed callback.
        case invalid
    }

    public static let maximumItems = 16
    public static let maximumQueryBytes = 16 * 1024
    public static let maximumCodeBytes = 16 * 1024

    /// The iPhone's custom-scheme return. Scheme and host compare without case, and a
    /// redirect registered without a path (`msauth.<bundle id>://auth`) also matches `…://auth/`:
    /// Microsoft's personal-account sign-in matches both forms against the registration, so its
    /// answer may come back in either.
    public static func classify(callback: URL, redirectURI: String, expectedState: String) -> Outcome {
        guard let expected = URLComponents(string: redirectURI),
              let returned = URLComponents(url: callback, resolvingAgainstBaseURL: false),
              let expectedScheme = expected.scheme, returned.scheme?.lowercased() == expectedScheme.lowercased(),
              returned.host?.lowercased() == expected.host?.lowercased(),
              returned.path == expected.path || (expected.path.isEmpty && returned.path == "/"),
              returned.port == nil, returned.user == nil, returned.password == nil,
              returned.fragment == nil || returned.fragment == "",
              let items = returned.queryItems
        else { return .invalid }
        return classify(queryItems: items, expectedState: expectedState)
    }

    /// The callback's query: exactly one `state` equal to `expectedState`, then either one
    /// `error` (and no `code`) or one usable `code`. A name may appear only once.
    public static func classify(
        queryItems items: [URLQueryItem], expectedState: String, maximumCodeBytes: Int = maximumCodeBytes
    ) -> Outcome {
        guard items.count <= maximumItems,
              items.reduce(0, { $0 + $1.name.utf8.count + ($1.value?.utf8.count ?? 0) }) <= maximumQueryBytes,
              Set(items.map(\.name)).count == items.count,
              let state = items.first(where: { $0.name == "state" })?.value,
              constantTimeEqual(state, expectedState)
        else { return .invalid }
        func value(_ name: String) -> String? { items.first { $0.name == name }?.value }
        if let error = items.first(where: { $0.name == "error" }) {
            guard value("code") == nil, let error = error.value, !error.isEmpty else { return .invalid }
            let description = value("error_description")
            if let blocked = MicrosoftConsentBlocked.classify(error: error, description: description, errorURI: value("error_uri")) {
                return .consentBlocked(blocked)
            }
            if error == "access_denied" { return .denied }
            return .refused(MicrosoftAuthorizationRefused(error: error, description: description))
        }
        guard let code = value("code"), !code.isEmpty, code.utf8.count <= maximumCodeBytes,
              !code.unicodeScalars.contains(where: {
                  $0.properties.isWhitespace || $0.properties.generalCategory == .control
              })
        else { return .invalid }
        return .code(code)
    }

    private static func constantTimeEqual(_ a: String, _ b: String) -> Bool {
        let left = Array(a.utf8), right = Array(b.utf8)
        guard left.count == right.count else { return false }
        var different: UInt8 = 0
        for index in left.indices { different |= left[index] ^ right[index] }
        return different == 0
    }
}
