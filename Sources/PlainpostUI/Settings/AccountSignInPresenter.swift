import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostServiceIPC

/// Which provider an account's Sign-in row speaks for.
public enum AccountSignInProvider: Equatable, Sendable {
    case gmail, icloud, microsoft, other

    /// The account's provider by its servers and sign-in method.
    public static func of(_ account: Account, method: AccountAuthenticationMethod) -> AccountSignInProvider {
        switch method {
        case .googleOAuth: return .gmail
        case .microsoftOAuth: return .microsoft
        case .password:
            if MailProviderProfile.gmail.matches(account) { return .gmail }
            if MailProviderProfile.icloud.matches(account) { return .icloud }
            // A Microsoft mailbox on a password (an old account) is an ordinary password account here.
            return .other
        }
    }
}

/// An account page's Sign-in row, the same on the Mac and the iPhone: how the account signs in, what state that
/// sign-in is in, and the actions this build can take. An action the build can't do isn't offered at all.
///
/// Gmail mail connects with a Google app password (SPEC-H §8.1): a Gmail account still signed in with Google is
/// offered "Use an App Password…", never Google sign-in again. Microsoft keeps its own sign-in.
public struct AccountSignInPresentation: Equatable, Sendable {
    public enum Action: Equatable, Sendable {
        /// The password sheet: a new password, or the one Plainpost no longer has.
        case changePassword
        /// A Gmail account signed in with Google switches to a Google app password.
        case useAppPassword
        /// Microsoft sign-in in the browser again.
        case signInAgainWithMicrosoft
    }

    public struct Button: Equatable, Sendable, Identifiable {
        public let action: Action
        public let title: String
        public let identifier: String
        /// The row's main step, drawn filled: a Gmail account still signed in with Google switching.
        public let isProminent: Bool
        /// A sign-in under way: the button waits.
        public let isWorking: Bool
        public var id: String { identifier }
    }

    /// How the account signs in: "Google app password", "Signed in with Google".
    public let method: String
    /// The sign-in's state or what to do about it, on its own line; nil when there's nothing to say.
    public let detail: String?
    /// `.warning` while the sign-in doesn't work, else `.neutral`.
    public let detailKind: StatusKind
    public let buttons: [Button]

    /// The row under the page's sign-in-again section (`AccountReauthorizationPresentation`), which says what
    /// went wrong and carries the step: the row names the method alone, without repeating the warning or the step.
    public func underReauthorization(_ section: AccountReauthorizationPresentation) -> AccountSignInPresentation {
        AccountSignInPresentation(
            method: method, detail: nil, detailKind: .neutral,
            buttons: buttons.filter { $0.action != section.action?.action })
    }
}

public enum AccountSignInPresenter {
    public static let rowTitle = "Sign-in"

    // Methods.
    public static let googleAppPassword = "Google app password"
    public static let signedInWithGoogle = "Signed in with Google"
    public static let appleAppPassword = "App-specific password"
    public static let signedInWithMicrosoft = "Signed in with Microsoft"
    public static let password = "Password"

    // Actions.
    public static let changePasswordTitle = "Change Password…"
    public static let changeAppPasswordTitle = "Change App Password…"
    public static let enterPasswordTitle = "Enter Password…"
    public static let enterAppPasswordTitle = "Enter App Password…"
    public static let changeAppSpecificPasswordTitle = "Change App-Specific Password…"
    public static let enterAppSpecificPasswordTitle = "Enter App-Specific Password…"
    public static let useAppPasswordTitle = "Use an App Password…"
    public static let signInAgainTitle = "Sign In Again"
    public static let waitingForMicrosoftTitle = "Waiting for Microsoft…"

    // Details. A sign-in that stopped working also has the page's banner above, which says what it means and
    // carries the filled button: the row only names the state.
    public static let googleSwitchDetail =
        "Plainpost now connects Gmail with an app password. Switching keeps this account, its mail and its settings."
    public static let googleRefusedDetail = "Google stopped accepting this sign-in."
    public static let passwordMissingDetail = "Plainpost no longer has this password."
    public static let appPasswordMissingDetail = "Plainpost no longer has this app password."
    public static let microsoftRefusedDetail = "Microsoft stopped accepting this sign-in."

    /// The row for an account signing in with `method`, in `state`. `microsoftSignInAvailable`: this build has a
    /// Microsoft client; `isSigningIn`: a Microsoft sign-in for this account is under way.
    public static func presentation(
        provider: AccountSignInProvider,
        method: AccountAuthenticationMethod,
        state: AccountAuthenticationState,
        microsoftSignInAvailable: Bool,
        isSigningIn: Bool = false
    ) -> AccountSignInPresentation {
        let refused = state == .reauthorizationRequired
        switch method {
        case .googleOAuth:
            return AccountSignInPresentation(
                method: signedInWithGoogle,
                detail: refused ? googleRefusedDetail : googleSwitchDetail,
                detailKind: refused ? .warning : .neutral,
                // The switch is the row's main step while nothing else (the banner) asks for it.
                buttons: [button(.useAppPassword, useAppPasswordTitle, prominent: !refused)])
        case .microsoftOAuth:
            let buttons = microsoftSignInAvailable
                ? [button(.signInAgainWithMicrosoft, isSigningIn ? waitingForMicrosoftTitle : signInAgainTitle,
                          prominent: false, working: isSigningIn)]
                : []
            return AccountSignInPresentation(
                method: signedInWithMicrosoft, detail: refused ? microsoftRefusedDetail : nil,
                detailKind: refused ? .warning : .neutral, buttons: buttons)
        case .password:
            let appPassword = provider == .gmail || provider == .icloud
            let method = switch provider {
            case .gmail: googleAppPassword
            case .icloud: appleAppPassword
            case .microsoft, .other: password
            }
            // A password set aside ("Start Over with Saved Sign-ins") is entered again in the same sheet. Each button
            // names what the row names: an app password, Apple's app-specific password, or a password.
            let title = switch (provider, refused) {
            case (.gmail, false): changeAppPasswordTitle
            case (.gmail, true): enterAppPasswordTitle
            case (.icloud, false): changeAppSpecificPasswordTitle
            case (.icloud, true): enterAppSpecificPasswordTitle
            case (_, false): changePasswordTitle
            case (_, true): enterPasswordTitle
            }
            return AccountSignInPresentation(
                method: method,
                detail: refused ? (appPassword ? appPasswordMissingDetail : passwordMissingDetail) : nil,
                detailKind: refused ? .warning : .neutral,
                buttons: [button(.changePassword, title, prominent: false)])
        }
    }

    private static func button(
        _ action: AccountSignInPresentation.Action, _ title: String, prominent: Bool, working: Bool = false
    ) -> AccountSignInPresentation.Button {
        let identifier = switch action {
        case .changePassword: "settings.account.sign-in.change-password"
        case .useAppPassword: "settings.account.sign-in.use-app-password"
        case .signInAgainWithMicrosoft: "settings.account.sign-in.microsoft"
        }
        return .init(action: action, title: title, identifier: identifier, isProminent: prominent, isWorking: working)
    }

    // MARK: Use an App Password (the sheet)

    public static let switchSheetTitle = "Use an App Password"
    public static let switchLead =
        "Gmail connects with an app password from your Google account. Plainpost checks it with Gmail, then switches this account over. Its mail and settings stay."
    public static let switchButtonTitle = "Switch"
    public static let switchingButtonTitle = "Checking…"
    public static let switchedMessage = "Gmail now connects with your app password."
    public static let switchUnavailableMessage = "This account can’t switch to an app password here."
    public static let switchFailedMessage = "Plainpost couldn’t switch this account. Nothing changed; try again."
    public static let switchVaultLockedMessage =
        "Plainpost couldn’t open its saved passwords, so nothing changed. Unlock this \(ThisDevice.name), then try again."

    /// Why a switch failed, in words, the same on both apps: the iPhone's service throws its errors as they are,
    /// the Mac's sends the reason across XPC (`PlainpostServiceClientError.appPasswordSwitchFailed`). Only Gmail
    /// refusing the app password blames the password. Nothing changed in any case: the app password is checked
    /// before anything is stored.
    public static func switchFailureMessage(for error: Error) -> String {
        if case PlainpostServiceClientError.appPasswordSwitchFailed(let failure) = error { return failure.message }
        if let failure = GoogleAppPasswordSwitchFailure(error: error) { return failure.message }
        switch CredentialAccessFailure.of(error) {
        case .locked, .authorizationCancelled: return switchVaultLockedMessage
        case .authorizationFailed, nil: break
        }
        switch error {
        case AccountSetupHandlingError.unsupported: return switchUnavailableMessage
        case PlainpostServiceClientError.serviceUnavailable, PlainpostServiceClientError.timedOut:
            return GoogleAppPasswordSwitchFailure.unreachable.message
        default: return switchFailedMessage
        }
    }

    // MARK: A Sync Node account the Node can't sign in to

    /// The Sync Node section's button: a Gmail account takes a new app password, as every Gmail account signs in
    /// (on the Node too: issue #50); an Outlook account signs in to Microsoft again.
    public static func nodeSignInAgainTitle(isGmail: Bool) -> String { isGmail ? useAppPasswordTitle : signInAgainTitle }

    /// What the Sync Node section says above that button.
    public static func nodeSignInAgainDetail(isGmail: Bool, wording: NodeWording = .current) -> String {
        let cant = "\(wording.yourNameCapitalized) can’t sign in to this account, so it isn’t syncing."
        return isGmail
            ? "\(cant) Give it a new Gmail app password to sync it again."
            : "\(cant) Sign in to Microsoft again to give it a new sign-in."
    }

    /// The Sync Node's "Use an App Password" sheet: its lead and its button.
    public static func nodeAppPasswordLead(wording: NodeWording = .current) -> String {
        "Gmail connects with an app password from your Google account. \(wording.yourNameCapitalized) checks it with Gmail, then syncs this account again. Its mail and settings stay."
    }
    public static let nodeAppPasswordButtonTitle = "Sign In"
    public static let nodeAppPasswordWorkingTitle = "Checking…"

    /// A Gmail account whose Google sign-in can't run in this build: what the iPhone's sync line says.
    public static let googleSignInUnavailableSyncFailure =
        "Gmail can’t sync with Google sign-in. Use an app password: Settings › the account › Sign-in."
}

/// What an account page says above everything else when the account must sign in again (an OAuth provider
/// refused the grant, or "Start Over with Saved Sign-ins" set the saved password aside): the state, what it means,
/// and the one step that fixes it. One presenter for both apps; `AccountReauthorizationSection` lays it out.
public struct AccountReauthorizationPresentation: Equatable {
    public let title: String
    public let message: String
    /// The step, where this device can take it (a Microsoft sign-in needs this build's Microsoft client).
    public let action: AccountSignInPresentation.Button?

    public static func defaultMessage(microsoft: Bool) -> String {
        microsoft
            ? "Microsoft stopped accepting Plainpost's access to this mailbox. Mail won't sync or send until you sign in again."
            : "Google stopped accepting Plainpost's access to this account. Mail won't sync or send until you sign in again."
    }

    public static let passwordTitle = "Enter your password again"
    public static let passwordMessage =
        "Plainpost no longer has the saved password for this account. Mail won't sync or send until you enter it again."

    public static let googleTitle = "Gmail needs an app password"
    public static let googleMessage =
        "Google stopped accepting Plainpost’s sign-in for this account. Mail won’t sync or send until it connects with an app password."

    public static let microsoftTitle = "Microsoft Mail needs you to sign in again"

    /// - Parameters:
    ///   - needsPasswordAgain: the saved password was set aside.
    ///   - isGoogleOAuth: a Gmail account still signed in with Google (Gmail mail doesn't sign in with Google again,
    ///     SPEC-H §8.1).
    ///   - microsoftMessage: what Microsoft said of the last attempt, if anything.
    public static func presentation(
        needsPasswordAgain: Bool, isGoogleOAuth: Bool, microsoftMessage: String?, microsoftSignInAvailable: Bool,
        isSigningIn: Bool
    ) -> AccountReauthorizationPresentation {
        if needsPasswordAgain {
            return .init(title: passwordTitle, message: passwordMessage, action: .init(
                action: .changePassword, title: AccountSignInPresenter.enterPasswordTitle, identifier: "password-reenter",
                isProminent: true, isWorking: false))
        }
        if isGoogleOAuth {
            return .init(title: googleTitle, message: googleMessage, action: .init(
                action: .useAppPassword, title: AccountSignInPresenter.useAppPasswordTitle,
                identifier: "gmail-use-app-password", isProminent: true, isWorking: false))
        }
        return .init(
            title: microsoftTitle, message: microsoftMessage ?? defaultMessage(microsoft: true),
            action: microsoftSignInAvailable ? .init(
                action: .signInAgainWithMicrosoft,
                title: isSigningIn ? AccountSignInPresenter.waitingForMicrosoftTitle : AccountSignInPresenter.signInAgainTitle,
                identifier: "microsoft-reauthorize", isProminent: true, isWorking: isSigningIn) : nil)
    }
}
