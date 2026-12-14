import Foundation
import PlainpostCore

/// The OAuth half of `ProviderFailureAdapter`: a token, Gmail profile or Graph `/me` call's
/// `ProviderFailure` → the error `GoogleOAuthTokenClient` and `MicrosoftMailOAuthTokenClient` throw
/// today for the same answer (pinned by Protocol/provider-failure-v1). The core reports the
/// answer's status and its fixed error code (`message`); the reading of them stays here.
extension ProviderFailureAdapter {
    public enum OAuthCall: String, Sendable, Equatable, Codable, CaseIterable {
        /// The authorization-code exchange.
        case exchange
        case refresh
        /// Google's Gmail profile.
        case profile
        /// Microsoft's Graph `/me`.
        case verify
    }

    public static func googleOAuthError(_ failure: ProviderFailure, call: OAuthCall) -> any Error {
        if failure.kind == .cancelled { return CancellationError() }
        guard let status = failure.httpStatus else {
            // No answer: refused before any I/O (a credential that can't be framed, as today's
            // `isFramable` guards), or the network failed (transport, throttling: retry later).
            if isRefusedBeforeIO(failure) { return call == .exchange ? GoogleOAuthError.invalidResponse : GoogleOAuthError.invalidGrant }
            return GoogleOAuthError.unavailable
        }
        if status == 200 { return GoogleOAuthError.invalidResponse }
        if call == .profile {
            switch status {
            case 401: return GoogleOAuthError.invalidGrant
            case 403: return gmailProfileForbidden(failure)
            case 408, 429, 500...599: return GoogleOAuthError.unavailable
            default: return GoogleOAuthError.invalidResponse
            }
        }
        switch status {
        case 400, 401:
            switch failure.message {
            case "invalid_grant", "unauthorized_client": return GoogleOAuthError.invalidGrant
            case "invalid_client", "deleted_client", "redirect_uri_mismatch": return GoogleOAuthError.notConfigured
            case "invalid_scope": return GoogleOAuthError.scopeMissing
            default: return GoogleOAuthError.invalidResponse
            }
        case 408, 429, 500...599:
            return GoogleOAuthError.unavailable
        default:
            return GoogleOAuthError.invalidResponse
        }
    }

    public static func microsoftOAuthError(_ failure: ProviderFailure, call: OAuthCall) -> any Error {
        if failure.kind == .cancelled { return CancellationError() }
        guard let status = failure.httpStatus else {
            if isRefusedBeforeIO(failure) { return call == .exchange ? MicrosoftOAuthError.invalidResponse : MicrosoftOAuthError.invalidGrant }
            return MicrosoftOAuthError.unavailable
        }
        if status == 200 { return MicrosoftOAuthError.invalidResponse }
        if call == .verify || call == .profile {
            switch status {
            case 401: return MicrosoftOAuthError.invalidGrant
            case 403: return MicrosoftOAuthError.scopeMissing
            case 408, 429, 500...599: return MicrosoftOAuthError.unavailable
            default: return MicrosoftOAuthError.invalidResponse
            }
        }
        switch status {
        case 400, 401:
            switch failure.message {
            case "invalid_grant", "interaction_required": return MicrosoftOAuthError.invalidGrant
            case "invalid_client", "unauthorized_client": return MicrosoftOAuthError.notConfigured
            case "invalid_scope", "consent_required": return MicrosoftOAuthError.scopeMissing
            default: return MicrosoftOAuthError.invalidResponse
            }
        case 408, 429, 500...599:
            return MicrosoftOAuthError.unavailable
        default:
            return MicrosoftOAuthError.invalidResponse
        }
    }

    /// The core refused the request before any I/O (`invalid_request`, no answer).
    private static func isRefusedBeforeIO(_ failure: ProviderFailure) -> Bool {
        failure.kind == .rejected && failure.message == "invalid_request" && !failure.requestWritten
    }

    /// `GoogleOAuthTokenClient.gmailProfileForbidden`: the core reports the one documented reason
    /// it read, and a quota reason as `.unavailable`.
    private static func gmailProfileForbidden(_ failure: ProviderFailure) -> GoogleOAuthError {
        if failure.kind == .unavailable { return .unavailable }
        switch failure.message {
        case "accessNotConfigured", "SERVICE_DISABLED": return .gmailAPIUnavailable
        case "insufficientPermissions": return .scopeMissing
        case "rateLimitExceeded", "userRateLimitExceeded", "dailyLimitExceeded": return .unavailable
        default: return .gmailAccessDenied
        }
    }
}
