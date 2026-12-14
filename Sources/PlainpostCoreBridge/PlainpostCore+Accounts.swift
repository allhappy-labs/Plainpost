import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostProtocolTypes

/// The core's device accounts (phase 4 plan decision 12, P4-b; core-account-registry CR-6): the core keeps its registry
/// in its store and the apps change it through `AddAccount`, `UpdateAccount` and `DeleteAccount`
/// (`CoreMailStoreWriter`). `VerifyIMAP` is setup's connection check. A registered account's credentials are read
/// through the SecretStore host port (`CoreSecretHost`), and the core sends, refreshes and marks it `needsSignIn`
/// itself (`AccountState` events).
extension PlainpostCore {
    #if DEBUG
    /// Test and fixture seeding only (CR-6): registers an account with no check, as `RegisterAccount` did for the
    /// apps before the registry calls. A bounded `call`.
    public nonisolated func registerAccount(_ registration: CoreAPIV1.RegisterAccount) throws {
        let result = try call(.registerAccount(registration))
        guard case .accepted = result else { throw Self.unexpected(result) }
    }

    /// Test only: `RemoveAccount` (a Node-backed account's is refused, CR-6).
    public func removeAccount(_ accountID: String, deleteSecrets: Bool = false) async throws {
        let request = CoreAPIV1.Request.removeAccount(.init(accountID: accountID, deleteSecrets: deleteSecrets ? true : nil))
        let result = deleteSecrets ? try await submit(request) : try call(request)
        guard case .accepted = result else { throw Self.unexpected(result) }
    }
    #endif

    /// Logs in, lists the mailboxes and reads INBOX's highest UID: a registered account's
    /// (`accountID`) or setup's inline credential. A refusal throws a `ProviderFailure`.
    public func verifyIMAP(_ request: CoreAPIV1.VerifyIMAP) async throws -> CoreAPIV1.VerifyIMAPResult {
        let timeout = request.timeoutSeconds ?? 60
        let result = try await submitProvider(.verifyIMAP(request), coreTimeoutSeconds: timeout, lateFailure: .timeout)
        guard case .verifyIMAPResult(let verified) = result else { throw Self.unexpected(result) }
        return verified
    }

    /// The vault ref of one of an account's mail credentials.
    public nonisolated static func secretRef(_ accountID: AccountID, _ kind: CoreAPIV1.SecretKind) -> CoreAPIV1.SecretRef {
        CoreAPIV1.SecretRef(accountID: accountID.rawValue, kind: kind)
    }
}

// MARK: The account bootstrap manifest (#87)

extension PlainpostCore {
    /// The account bootstrap manifest the core holds (`BootstrapManifestStatus`, a bounded `call` on a reader or a
    /// writer): the response the apps verify Central link documents with, bundled or refreshed from Central, and
    /// whether to ask for an app update (docs/plans/2026-11-22-backup-root-design.md §6).
    public nonisolated func bootstrapManifestStatus() throws -> CoreAPIV1.BootstrapManifestStatusResult {
        let result = try call(.bootstrapManifestStatus(.init()))
        guard case .bootstrapManifestStatusResult(let status) = result else { throw Self.unexpected(result) }
        return status
    }
}
