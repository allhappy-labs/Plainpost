import Foundation
import PlainpostAccountRuntime

/// The account a change started on (email-passkey sign-in review B1). A sign-in in the change's middle (a step-up,
/// or signing in again after the session ended) must be this account, or nothing is kept and the change stops;
/// `label` is how the notice names it.
public struct HostedSignInAccount: Equatable, Sendable {
    public let accountID: String
    public let label: String

    public init(accountID: String, label: String) {
        self.accountID = accountID
        self.label = label
    }

    /// `emailLabel` is the account's masked email address when the app knows it (Sign-in methods' list, or the
    /// address an email sign-in proved); otherwise the label says how the session signed in.
    public init(session: HostedSession, emailLabel: String?) {
        accountID = session.accountID
        if let emailLabel, !emailLabel.isEmpty {
            label = emailLabel
        } else {
            switch session.provider {
            case HostedSyncWire.providerApple: label = "the account you use with Sign in with Apple"
            case HostedSyncWire.providerPasskey: label = "the account you use with a passkey"
            case HostedSyncWire.providerEmail: label = "the account you use with your email address"
            default: label = "the account you started with"
            }
        }
    }
}

/// A sign-in ended on another account: the change stopped, and `notice` says so.
public enum HostedSignInStopped: Error, Equatable, Sendable {
    case otherAccount(notice: String)
}

/// One Central request that, when Central wants a sign-in first, signs in once and is asked again: a step-up
/// for `recent_sign_in_required` (`stepUp`, or `.recentSignIn` where any fresh sign-in will do), signing in again
/// for `signInRequired` or `unauthenticated` (a session ended or revoked, review S4). The sign-in is bound to the
/// account the request started on (`account`, read before the request: a refused refresh forgets the session).
/// Closed without a session, Central's refusal is rethrown for the caller's words; another account throws
/// `HostedSignInStopped` and the request isn't asked again. The warning address, the billing portal, Sign-in
/// methods and Settings' erase and start over share it, on both apps.
@MainActor
public enum HostedSignInGate {
    public typealias SignIn = @MainActor (HostedSignInModel.Purpose, HostedSignInAccount?) async -> HostedSignInModel.Outcome

    public static func run<T>(
        account: HostedSignInAccount?, stepUp: HostedSignInModel.Purpose = .stepUp, signIn: SignIn,
        _ request: () async throws -> T
    ) async throws -> T {
        do {
            return try await request()
        } catch {
            guard let purpose = purpose(for: error, stepUp: stepUp) else { throw error }
            switch await signIn(purpose, account) {
            case .signedIn: return try await request()
            case .cancelled: throw error
            case .otherAccount(let notice): throw HostedSignInStopped.otherAccount(notice: notice)
            }
        }
    }

    /// The sign-in an error asks for, if any.
    public static func purpose(for error: Error, stepUp: HostedSignInModel.Purpose = .stepUp) -> HostedSignInModel.Purpose? {
        switch error {
        case HostedCentralError.refused(.recentSignInRequired): return stepUp
        case HostedCentralError.signInRequired, HostedCentralError.refused(.unauthenticated): return .signIn
        default: return nil
        }
    }

    /// The words for a change that stopped on an account question, if it did.
    public static func notice(for error: Error) -> String? {
        switch error {
        case HostedSignInStopped.otherAccount(let notice): return notice
        case HostedSessionMismatch.otherAccount: return HostedSignInCopy.accountChanged
        default: return nil
        }
    }
}
