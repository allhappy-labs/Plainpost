import Foundation
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostSecrets

/// Plain words for a failed move or switch to the Sync Node, on iPhone and Mac: what
/// happened and what to do, never an internal error name or number.
public enum NodeAccountMoveMessages {
    /// What the app says when a move or switch to the Sync Node fails: what happened and what
    /// to do, never an internal error name or number.
    public static func message(for error: Error, email: String? = nil, wording w: PlainpostNodeWording = .process) -> String {
        let account = email ?? "This account"
        // The Node said why the mail server (or its own setup) failed.
        if case let NodeSyncClientError.problem(_, reason?) = error, let message = reason.plainMessage {
            return message
        }
        switch error {
        case NodeAccountMove.Failure.passwordMissing:
            return "This \(ThisDevice.name) has no saved password for \(email ?? "this account"). Sign in to it again in Settings, then try again."
        case NodeAccountMove.Failure.separateSMTPPassword:
            return "\(account) uses a different password for sending than for receiving. \(w.yourNameCapitalized) needs one password for both."
        case NodeAccountMove.Failure.unsupportedPort(let server):
            return "\(account) uses an \(server) port \(w.yourName) doesn’t support. It needs \(server == "IMAP" ? "993 or 143" : "465 or 587")."
        case NodeAccountMove.Failure.mailboxRoleMissing(let role):
            return "\(account) has no \(role) folder. \(w.yourNameCapitalized) needs one; create it in your mail provider, then try again."
        case NodeAccountMove.Failure.invalidAccount:
            return "\(account) has an address or server name \(w.yourName) can’t use."
        case NodeAccountMove.Failure.googleSignInRequired:
            return "\(account) needs a Google sign-in for \(w.yourName)."
        case NodeAccountMove.Failure.googleSignInRefused:
            // The Node also refuses a sign-in to another Google account than this one.
            return "Google didn’t let \(w.yourName) sign in to \(email ?? "this account"). Try again, choose \(email ?? "this account") in Google’s sign-in, and allow full Gmail access when Google asks."
        case NodeAccountMove.Failure.appPasswordRequired:
            return "\(account) needs a Gmail app password. Use Finish connecting accounts."
        case NodeAccountMove.Failure.appPasswordRejected:
            return "Google didn’t accept that password."
        case NodeAccountMove.Failure.appPasswordInvalid:
            return "An app password is 16 letters."
        case NodeAccountMove.Failure.signInAgainNeedsGmail:
            return "\(w.yourNameCapitalized) needs a new password for \(email ?? "this account"), and Plainpost can’t give it one yet. Check the account’s password with your mail provider."
        case NodeAccountMove.Failure.nodeStillSyncing:
            return "\(w.yourNameCapitalized) is still syncing \(email ?? "this account") for the first time. Move it again in a few minutes; you won’t need to sign in again."
        case NodeAccountMove.Failure.nodeNeedsSignIn:
            return "\(w.yourNameCapitalized) has \(email ?? "this account") but can’t sign in to it, so it stays on this \(ThisDevice.name) for now."
        case NodeAccountMove.Failure.providerUnreachable:
            return w.isHosted
                ? "Plainpost Sync couldn’t reach the mail server for \(email ?? "this account"). Try again in a moment."
                : "Your server couldn’t reach the mail server for \(email ?? "this account"). Check that your server can reach the internet, then try again."
        case NodeAccountMove.Failure.googleSignInCancelled:
            return "The Google sign-in for \(email ?? "this account") was closed, so it stays on this \(ThisDevice.name). Try again when you’re ready."
        case NodeAccountMove.Failure.unsupportedProvider:
            return w.isHosted
                ? "Plainpost Sync can’t take \(email ?? "this Outlook account") right now. Try again later."
                : "Your server hasn’t set up Outlook accounts yet, so \(email ?? "this account") stays on this \(ThisDevice.name)."
        case NodeAccountMove.Failure.microsoftSignInRequired:
            return "\(account) needs a Microsoft sign-in for \(w.yourName)."
        case NodeAccountMove.Failure.microsoftSignInRefused:
            return "Microsoft didn’t let \(w.yourName) sign in to \(email ?? "this account"). Try again, and allow mail access when Microsoft asks. If it keeps happening, your organization may have turned off this kind of sign-in."
        case NodeAccountMove.Failure.microsoftSignInCancelled:
            return "The Microsoft sign-in for \(email ?? "this account") was closed, so it stays on this \(ThisDevice.name). Try again when you’re ready."
        case NodeAccountMove.Failure.microsoftSignInMismatch:
            return "Microsoft signed in to a different account. Try again and choose \(email ?? "this account")."
        case NodeAccountMove.Failure.adminConsentRequired:
            return "\(email ?? "This account")’s organization needs to approve \(w.yourName) first. Ask your IT admin."
        case NodeAccountMove.Failure.nodeCannotImport:
            return nodeNeedsUpdate(w)
        case NodeAccountMove.Failure.identityMismatch(let nodeIdentity):
            return "\(w.yourNameCapitalized) signed in as \(nodeIdentity), not \(email ?? "this account"). Check the account’s username."
        case NodeAccountMove.Failure.nodeAccountProblem:
            return "\(w.yourNameCapitalized) reports a problem with \(email ?? "this account") that this version of Plainpost doesn’t recognize, so it stays on this \(ThisDevice.name). Update Plainpost, then try again."
        case NodeAccountMove.Failure.providerSignInRefused:
            return "\(w.yourNameCapitalized) couldn’t sign in to \(email ?? "this account") with its saved password. Check the password and server settings, then try again."
        case NodeAccountMove.Failure.nodeRefusedAccount:
            return w.isHosted
                ? "Plainpost Sync couldn’t take \(email ?? "this account"): its mail server answered in a way Plainpost Sync can’t use, or hit a limit. Try again later."
                : "Your server couldn’t take \(email ?? "this account"): its mail server answered in a way your server can’t use, or hit a limit. Try again later; if it keeps happening, update your server."
        case NodeAccountMove.Failure.mailboxLimitReached(let limit):
            return MailboxLimitRefusal.message(name: w.yourNameCapitalized, limit: limit)
        case NodeAccountMove.Failure.providerProblem(let reason):
            return reason.plainMessage ?? "\(w.yourNameCapitalized) couldn’t take \(email ?? "this account") right now. Try again in a moment."
        case NodeAccountMove.Failure.nodeBusyWithAccount, NodeSyncClientError.conflict, NodeSyncClientError.problem(.conflict, _):
            return "\(w.yourNameCapitalized) is already changing \(email ?? "this account"). Wait a minute, then try again."
        // The Node serves only a newer app (the version handshake): Update Plainpost, before any other reading of
        // the category.
        case NodeSyncClientError.updateRequired, NodeSyncClientError.problem(_, reason: .clientUpdateRequired?):
            return w.updateAppMessage
        // What's left came from the Node session itself, not from the mail server.
        case NodeSyncClientError.problem(.unavailable, _):
            return "\(w.yourNameCapitalized) can’t take \(email ?? "this account") right now. Try again in a moment."
        case NodeSyncClientError.problem(.unauthorized, _):
            return w.isHosted
                ? "Plainpost Sync didn’t accept this \(ThisDevice.name)’s request. In Settings ▸ Plainpost Sync, check that this device is still listed, then try again."
                : "Your server didn’t accept this \(ThisDevice.name)’s request. In Settings ▸ Plainpost Sync, check that this device still uses your server, then try again."
        case NodeSyncClientError.problem(.invalidRequest, _), NodeSyncClientError.notFound:
            return nodeNeedsUpdate(w)
        case NodeSyncClientError.problem(.unknown, _):
            return "\(w.yourNameCapitalized) couldn’t take \(email ?? "this account") for a reason this version of Plainpost doesn’t recognize. Update Plainpost, then try again."
        case NodeSyncClientError.invalidResponse, NodeSyncError.invalidValue:
            return w.isHosted
                ? "Plainpost Sync answered in a way this version of Plainpost can’t read. Update Plainpost, then try again."
                : "Your server answered in a way this version of Plainpost can’t read. Update Plainpost and your server, then try again."
        case NodeSyncClientError.transportAfterDispatch, NodeSyncClientError.cancelledAfterDispatch, NodeSyncClientError.transport:
            return "The connection to \(w.yourName) dropped. Try again; nothing is moved twice."
        case NodeAccountSwitch.Failure.accountNotOnNode(let email):
            return "\(w.yourNameCapitalized) doesn’t have \(email) yet. Add the account to \(w.yourName) first, then try again."
        case NodeAccountSwitch.Failure.ambiguousAccount(let email):
            return "\(w.yourNameCapitalized) has more than one account for \(email). Remove the extra one from \(w.yourName), then try again."
        case NodeSessionBrokerError.noEnrolledNode:
            return w.isHosted ? "This device isn’t using Plainpost Sync." : "This device isn’t connected to your own server."
        case NodeSessionBrokerError.notAdmitted, NodeSessionBrokerError.noActiveSession:
            return "\(w.yourNameCapitalized) can’t take changes right now. Check that you’re online and signed in, then try again."
        default:
            // The switch's own checks, the local store and the keychain.
            return NodeAccountSwitchDiagnosis.message(for: error, email: email)
                ?? "\(account) couldn’t be switched to \(w.yourName). Try again in a moment."
        }
    }

    /// The Node took a Gmail app password but this device couldn't keep it (`NodeAccountMove.NotKeptHere`): the
    /// account is fine on the Node, but this device can't sync it itself while the Node is away. A refusal the core
    /// worded (a password Gmail turned down here, a locked keychain) follows.
    public static func notKeptHere(email: String, reason: any Error, wording w: PlainpostNodeWording = .process) -> String {
        let head = "This \(ThisDevice.name) couldn’t keep the app password for \(email), so it can’t sync it while \(w.yourName) is away."
        switch reason {
        case CredentialVaultError.locked:
            return head + " Unlock Plainpost, then use the app password again."
        case let PlainpostError.validationFailed(detail), let PlainpostError.notFound(detail):
            return head + " " + detail
        default:
            return head + " Use the app password again later."
        }
    }

    /// A Node that can't take the account: your own server needs an update; Plainpost Sync
    /// can't take it yet.
    private static func nodeNeedsUpdate(_ w: PlainpostNodeWording) -> String {
        w.isHosted ? "Plainpost Sync can’t take this account yet." : "Your server needs an update before it can take this account."
    }

    /// The code shown under a failed account's message, so a failure the message can't
    /// explain can be reported.
    public static func reportCode(for error: Error) -> String? {
        switch error {
        case is NodeAccountSwitch.Failure: nil
        default: NodeAccountSwitchDiagnosis.reportCode(for: error)
        }
    }
}
