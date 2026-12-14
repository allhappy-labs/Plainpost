import PlainpostAccounts
import PlainpostServiceIPC

extension CredentialAccessFailure {
    /// Either app's: the iPhone's own vault error, or the Mac service's answer for one.
    static func of(_ error: Error) -> CredentialAccessFailure? {
        switch error {
        case PlainpostServiceClientError.vaultLocked: .locked
        case PlainpostServiceClientError.authorizationCancelled: .authorizationCancelled
        case PlainpostServiceClientError.authorizationFailed: .authorizationFailed
        default: CredentialAccessFailure(error)
        }
    }
}
