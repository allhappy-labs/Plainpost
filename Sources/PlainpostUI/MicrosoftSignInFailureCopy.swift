import PlainpostAccounts

/// What the Mac and the iPhone say when Microsoft's sign-in comes back without a code. A
/// refusal quotes Microsoft's AADSTS code (or OAuth error), so a person reporting it gives the
/// exact reason; the rest of Microsoft's description is never shown.
public enum MicrosoftSignInFailureCopy {
    /// The return wasn't an answer to this sign-in (state, code or redirect didn't match).
    public static let unexpectedReturn =
        "Microsoft sign-in didn't return to Plainpost as expected. Try again. If it keeps happening, update Plainpost."

    /// The organization has to approve Plainpost before this account can sign in.
    public static let organizationApproval =
        "Your organization has to approve Plainpost before you can sign in. Ask your IT admin, then try again."

    public static func message(for refused: MicrosoftAuthorizationRefused) -> String {
        let detail = refused.detail
        switch refused.reason {
        case .appRegistration:
            return "Microsoft didn't accept this version of Plainpost's sign-in (\(detail)). Update Plainpost, then try again."
        case .accountNotSupported:
            return "Microsoft doesn't let this account sign in to Plainpost (\(detail)). Check the email address, or use another account."
        case .organizationPolicy:
            return "Your organization's policy blocked this sign-in (\(detail)). Ask your IT admin."
        case .accountLocked:
            return "Microsoft says this account is locked or disabled (\(detail)). Sign in at account.microsoft.com to fix it, then try again."
        case .signInIncomplete:
            return "Microsoft sign-in didn't finish (\(detail)). Try again and complete every step Microsoft asks for."
        case .serviceUnavailable:
            return "Microsoft sign-in isn't working right now (\(detail)). Try again in a few minutes."
        case .other:
            return "Microsoft refused the sign-in (\(detail)). Try again. If it keeps happening, update Plainpost."
        }
    }
}
