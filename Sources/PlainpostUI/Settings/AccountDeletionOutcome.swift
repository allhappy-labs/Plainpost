import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostServiceIPC

/// How a Remove Account attempt ended, read the same on both apps: the Mac's service answers with
/// `PlainpostServiceClientError`, the iPhone's own store throws its errors as they are.
enum AccountDeletionOutcome {
    /// The account is gone, or its mail is: the core purged it and only the local cleanup after that (audit
    /// redaction, the account's last rows) still has to finish, which the next attempt or launch does.
    static func isCleanupPending(_ error: Error) -> Bool {
        if case PlainpostServiceClientError.accountDeletionCleanupPending = error { return true }
        return error is AccountDeletionCleanupPendingError
    }

    /// The account was already removed (another window, an earlier attempt that finished).
    static func isAlreadyRemoved(_ error: Error) -> Bool {
        if case PlainpostError.notFound = error { return true }
        return false
    }

    static let removedCleanupPendingMessage =
        "Account deleted from Plainpost. Local audit cleanup will finish automatically."
    static let unfinishedMessage =
        "Plainpost removed this account’s mail but couldn’t finish removing the account. Remove it again, or it finishes the next time Plainpost opens."

    /// Why the account wasn't removed. Nothing was removed: a failure before the core's purge puts every
    /// credential back.
    static func failureMessage(for error: Error) -> String {
        switch CredentialAccessFailure.of(error) {
        case .locked:
            return "Plainpost couldn’t open its saved passwords, so the account wasn’t removed. Unlock this \(ThisDevice.name) and try again."
        case .authorizationCancelled, .authorizationFailed:
            return "Removing the account needs access to its saved password. Allow it, then try again."
        case nil: break
        }
        switch error {
        case PlainpostServiceClientError.accountDeletionCompensationFailed:
            return "The account wasn’t removed, and Plainpost couldn’t put its saved sign-in back. Fix it under Sign-in, then try again."
        case NodeMailModeStoreError.generationConflict:
            return "The account changed while it was being removed, so it wasn’t. Try again."
        case PlainpostServiceClientError.serviceUnavailable, PlainpostServiceClientError.timedOut:
            return "Plainpost’s mail service didn’t answer, so the account wasn’t removed. Try again in a moment."
        default:
            return "Account could not be deleted from Plainpost. Try again."
        }
    }
}
