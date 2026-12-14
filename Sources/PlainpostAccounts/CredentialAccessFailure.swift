import PlainpostSecrets

/// Why the saved passwords couldn't be used, for the apps' words. The iPhone's own store throws the vault's errors as
/// they are, and the apps never name the vault's types (the service vault boundary,
/// `Scripts/plainpost/assert-service-vault-boundary.sh`), so they ask this instead.
public enum CredentialAccessFailure: Equatable, Sendable {
    /// The vault is locked: the device is, or its key can't be read yet.
    case locked
    /// The user declined the vault's authorization prompt.
    case authorizationCancelled
    /// The vault's authorization failed.
    case authorizationFailed

    /// `error`'s, when it is the vault refusing; nil for anything else.
    public init?(_ error: Error) {
        switch error {
        case CredentialVaultError.locked: self = .locked
        case CredentialVaultError.authorizationCancelled: self = .authorizationCancelled
        case CredentialVaultError.authorizationFailed: self = .authorizationFailed
        default: return nil
        }
    }
}
