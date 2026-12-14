import Foundation
import PlainpostAccountRuntime

public enum HostedPasskeyError: Error, Equatable, Sendable {
    /// The person closed the system sheet, or chose nothing.
    case cancelled
    /// Central named a relying party this build doesn't sign in to (another Central, or a staging answer to a
    /// release build): nothing is asked of the authenticator.
    case wrongRelyingParty
    /// The authenticator failed or answered something unusable.
    case failed
}

/// A step of hosted sign-in (Protocol/hosted-session-v1 next-step.json): the sign-in sheet's `choose` (Apple,
/// email, passkey), `code`, `no-account` (Q6: ask before creating), `offer-passkey` (Q4) and `done`, and Settings ›
/// Sign-in Methods' `methods` and `step-up` (a fresh strong sign-in for a gated change).
public enum HostedSignInStep: String, Sendable, CaseIterable {
    case choose, code, noAccount = "no-account", offerPasskey = "offer-passkey", done, methods, stepUp = "step-up"
}

/// The words of hosted sign-in (hosted spec §6.5).
public enum HostedSignInCopy {
    public static let title = "Sign in to Plainpost Sync"
    public static let stepUpTitle = "Sign in again"
    public static let intro = "Use the same sign-in on every device you turn Plainpost Sync on."
    public static let signInWithApple = "Sign in with Apple"
    public static let continueWithEmail = "Continue with email"
    public static let signInWithPasskey = "Sign in with a passkey"
    public static let emailPlaceholder = "Email address"
    public static let codeTitle = "Check your email"
    public static let codePlaceholder = "8-digit code"
    public static let verify = "Continue"
    public static let sendNewCode = "Send a new code"
    /// Send a new code's short label, where it shares a row with Continue (its accessibility label stays the long one).
    public static let newCode = "New code"
    public static let useAnotherWay = "Use another way to sign in"
    public static let noAccountDetail = "Create an account with this address, or sign in with Apple if you used Apple before."
    public static let createAccount = "Create account"
    public static let signInWithAppleInstead = "Sign in with Apple instead"
    public static let offerPasskeyTitle = "Add a passkey"
    public static let addPasskey = "Add a passkey"
    public static let notNow = "Not now"
    public static let cancel = "Cancel"

    public static let sentCode = "We sent a code to {address}."
    public static func enterCode(sentTo address: String) -> String { "Enter the 8-digit code we sent to \(address). It works for 10 minutes." }
    public static let checkAddress = "Check that address and try again."
    public static let tryLater = "That didn’t work. Try again in a little while."
    public static let tooManyTries = "Too many tries. Try again later."
    public static let unreachable = "Couldn’t reach Plainpost Sync."
    public static let offerPasskey = "Add a passkey so you can sign in with Face ID or Touch ID."
    public static let passkeyRefused = "That passkey doesn’t work here. Continue with email instead."
    public static let cancelled = "Sign-in was cancelled."
    public static let noAccount = "No Plainpost account uses this address."
    public static let codeInvalid = "That code doesn’t work."
    public static let codeExpired = "That code has expired. Send a new one."
    public static let identityInUse = "This sign-in method already belongs to another Plainpost account."
    public static let lastMethod = "Add another way to sign in before you remove this one."
    /// Why a method has no Remove (Central's `last_sign_in_method` rule), naming what to add first.
    public static func addBeforeRemoving(_ additions: [String]) -> String {
        switch additions.count {
        case 0: return lastMethod
        case 1: return "Add \(additions[0]) before you remove this one."
        default: return "Add \(additions.dropLast().joined(separator: ", ")) or \(additions.last!) before you remove this one."
        }
    }
    public static let stepUp = "Sign in again with a passkey or Apple to do this."
    /// Adding a passkey long after the last sign-in: any fresh sign-in of the account will do.
    public static let recentSignIn = "Sign in again to do this."
    /// A step-up that answered a standard session (an email code, on an account that has a passkey or Apple).
    public static let stepUpNotStrong = "An email code can’t approve this. Use a passkey or Sign in with Apple."
    /// Linking an email address whose sign-in window closed before its code came back: the code is spent.
    public static let sendLinkCodeAgain = "You’re signed in again. Send a new code to add this address."
    /// A request whose session became another account's while it waited (`HostedSessionMismatch` on a retry).
    public static let accountChanged = "The account signed in on this device changed, so nothing changed. Try again."

    /// A sign-in in the middle of a change answered another account (review B1): nothing was kept or changed.
    /// `account` names the one the change started on.
    public static func otherAccount(_ account: String?, stillSignedIn: Bool) -> String {
        let account = account ?? "the account you started with"
        return stillSignedIn
            ? "You signed in to a different account, so nothing changed. You’re still signed in to \(account)."
            : "You signed in to a different account, so nothing changed. Sign in to \(account) to do this."
    }
    /// A method change whose session has ended (removed elsewhere, signed out, past the cap): 401 `unauthenticated`.
    public static let signInAgain = "Your sign-in has ended. Sign in again to do this."
    /// A registration or link Central refused (`sign_in_refused`, also a passkey stored already): it names nothing.
    public static let refused = "That didn’t work. Try again."
}

/// The next step for an answer, one table for every client (Protocol/hosted-session-v1 next-step.json; a later
/// Android or web client reads the same). An answer is a document kind, a `hosted.problem.v1` code, or
/// `cancelled` (the system sheet was closed). The message's `{address}` is the masked address.
public enum HostedSignInFlow {
    public static let sessionAnswer = "hosted.session.v1"
    public static let emailChallengeAnswer = "hosted.email-sign-in-challenge.v1"
    public static let noAccountAnswer = "hosted.email-sign-in-no-account.v1"
    public static let methodsAnswer = "hosted.sign-in-methods.v1"
    public static let cancelledAnswer = "cancelled"
    public static let unavailableAnswer = HostedProblemCode.unavailable.rawValue
    /// The system's passkey sheet failed (no problem code: Central wasn't asked).
    public static let passkeyFailedAnswer = "passkey_failed"

    public static func next(from step: HostedSignInStep, answer: String, accountCreated: Bool = false) -> (step: HostedSignInStep, message: String?) {
        typealias Copy = HostedSignInCopy
        let signedIn: (step: HostedSignInStep, message: String?) = accountCreated ? (.offerPasskey, Copy.offerPasskey) : (.done, nil)
        switch step {
        case .choose:
            switch answer {
            case emailChallengeAnswer: return (.code, Copy.sentCode)
            case sessionAnswer: return signedIn
            case "email_invalid", "invalid_request": return (.choose, Copy.checkAddress)
            case "rate_limited": return (.choose, Copy.tooManyTries)
            case "sign_in_refused": return (.choose, Copy.passkeyRefused)
            case cancelledAnswer: return (.choose, Copy.cancelled)
            case "unavailable": return (.choose, Copy.unreachable)
            default: return (.choose, Copy.tryLater)
            }
        case .code:
            switch answer {
            case sessionAnswer: return signedIn
            case noAccountAnswer: return (.noAccount, Copy.noAccount)
            case "email_code_invalid", "invalid_request": return (.code, Copy.codeInvalid)
            case "email_code_expired": return (.code, Copy.codeExpired)
            case "rate_limited": return (.code, Copy.tooManyTries)
            case "unavailable": return (.code, Copy.unreachable)
            default: return (.code, Copy.tryLater)
            }
        case .noAccount:
            switch answer {
            case sessionAnswer: return signedIn
            case "email_code_expired": return (.choose, Copy.codeExpired)
            case "rate_limited": return (.noAccount, Copy.tooManyTries)
            case "unavailable": return (.noAccount, Copy.unreachable)
            default: return (.noAccount, Copy.tryLater)
            }
        case .offerPasskey, .done:
            // Signed in all the same: a passkey not added now is offered again in Settings.
            return (.done, nil)
        case .methods:
            switch answer {
            case methodsAnswer, cancelledAnswer: return (.methods, nil)
            case emailChallengeAnswer: return (.methods, Copy.sentCode)
            case "identity_in_use": return (.methods, Copy.identityInUse)
            case "last_sign_in_method": return (.methods, Copy.lastMethod)
            case "recent_sign_in_required": return (.stepUp, Copy.stepUp)
            case "unauthenticated": return (.stepUp, Copy.signInAgain)
            case "email_code_invalid": return (.methods, Copy.codeInvalid)
            case "email_code_expired": return (.methods, Copy.codeExpired)
            case "email_invalid": return (.methods, Copy.checkAddress)
            case "rate_limited": return (.methods, Copy.tooManyTries)
            case "sign_in_refused", "apple_refused": return (.methods, Copy.refused)
            case "unavailable": return (.methods, Copy.unreachable)
            default: return (.methods, Copy.tryLater)
            }
        case .stepUp:
            switch answer {
            case sessionAnswer: return (.methods, nil)
            case cancelledAnswer: return (.methods, Copy.cancelled)
            default: return (.stepUp, next(from: .choose, answer: answer).message)
            }
        }
    }

    /// The answer an error names: its problem code, `unavailable` for a network failure or an answer that failed a
    /// check, `unauthenticated` for a session that needs signing in again, `cancelled` for a closed system sheet.
    public static func answer(for error: Error) -> String {
        switch error {
        case let error as HostedCentralError:
            switch error {
            case .refused(let code): return code.rawValue
            case .signInRequired: return HostedProblemCode.unauthenticated.rawValue
            case .unreachable, .untrusted, .notConfigured: return unavailableAnswer
            }
        case HostedPasskeyError.cancelled: return cancelledAnswer
        // The authenticator failed (or this build can't use passkeys yet): not Central's fault, so not
        // "Couldn't reach"; the generic words.
        case HostedPasskeyError.failed, HostedPasskeyError.wrongRelyingParty: return passkeyFailedAnswer
        default:
            return NodeAccountPageModel.isCancellation(error) ? cancelledAnswer : unavailableAnswer
        }
    }

    /// A message that tells rather than warns (shown as info, not as an error).
    public static func isNotice(_ message: String) -> Bool {
        let notices = [HostedSignInCopy.offerPasskey, HostedSignInCopy.noAccount, HostedSignInCopy.stepUp, HostedSignInCopy.signInAgain, HostedSignInCopy.recentSignIn, HostedSignInCopy.sendLinkCodeAgain]
        let sent = HostedSignInCopy.sentCode.components(separatedBy: "{address}")
        return notices.contains(message) || (sent.count == 2 && message.hasPrefix(sent[0]) && message.hasSuffix(sent[1]))
    }

    /// The message with the masked address in place of `{address}`.
    public static func message(_ template: String?, address: String?) -> String? {
        template.map { $0.replacingOccurrences(of: "{address}", with: address ?? "your address") }
    }
}
