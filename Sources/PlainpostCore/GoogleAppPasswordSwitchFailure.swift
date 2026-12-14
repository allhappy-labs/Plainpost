/// Why "Use an App Password" (a Gmail account signed in with Google switching to a Google app password) didn't
/// switch. The service throws it for its own refusals; the Mac's service sends it across XPC as
/// `PlainpostServiceClientError.appPasswordSwitchFailed`, so both apps word a failure the same
/// (`AccountSignInPresenter.switchFailureMessage`). Nothing changed in any case: the app password is checked first.
public enum GoogleAppPasswordSwitchFailure: Int, Error, Sendable, CaseIterable {
    /// Gmail refused the app password, on incoming or outgoing mail.
    case rejected = 401
    /// Gmail couldn't be reached (no connection, TLS, a timeout).
    case unreachable = 402
    /// Not 16 letters.
    case invalidAppPassword = 403
    /// The account uses an app password already.
    case alreadyAppPassword = 404
    /// Not a Gmail account.
    case notGmail = 405
    /// The account is gone (removed meanwhile).
    case accountMissing = 406
    /// The mail core isn't running ("Mail can't start").
    case mailUnavailable = 407
    /// Gmail asked to wait (login throttling, too many connections).
    case busy = 408
}

public extension GoogleAppPasswordSwitchFailure {
    /// The failure in words, the same on the Mac and the iPhone.
    var message: String {
        switch self {
        case .rejected:
            "Gmail didn’t accept this app password. Check the 16 characters, or create a new one, then try again."
        case .unreachable:
            "Plainpost couldn’t reach Gmail to check the app password. Check your connection, then try again."
        case .invalidAppPassword: "Enter the 16-character Google App Password."
        case .alreadyAppPassword: "This account already uses an app password. Change the password instead."
        case .notGmail: "Only a Gmail account can use a Google app password."
        case .accountMissing: "This account isn’t on this device any more."
        case .mailUnavailable: "Mail can’t start, so the app password can’t be checked. Restart Plainpost, then try again."
        case .busy: "Gmail asked Plainpost to wait before signing in again. Try again in a few minutes."
        }
    }
}
