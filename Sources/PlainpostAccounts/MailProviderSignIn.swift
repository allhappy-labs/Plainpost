import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostSecrets

/// Whether this device holds an account's own provider sign-in: the stored credential its
/// authentication method needs, in a usable state. A locked vault reads as no sign-in.
public enum MailProviderSignIn {
    public static func isStored(
        accountID: AccountID, store: SQLiteMailStore, credentials: any CredentialVault
    ) async -> Bool {
        // An account made from a Sync Node's catalog knows no server until it signs in here.
        guard let account = store.accounts.first(where: { $0.id == accountID }), !account.imapHost.isEmpty,
              let authentication = try? store.accountAuthentication(accountID: accountID) else { return false }
        let keys: [CredentialRecordKey]
        switch authentication.method {
        case .password:
            keys = [MailCredentialKeys.imapPassword(accountID), MailCredentialKeys.smtpPassword(accountID)]
        case .googleOAuth:
            keys = [MailCredentialKeys.googleRefreshToken(accountID)]
        case .microsoftOAuth:
            keys = [MailCredentialKeys.microsoftRefreshToken(accountID)]
        }
        guard authentication.method == .password || authentication.state == .ready else { return false }
        for key in keys {
            guard let secret = try? await credentials.load(key), !secret.isEmpty else { return false }
        }
        return true
    }

    /// Whether the account was signed in to on this device: its server is known and its
    /// sign-in is stored here, usable or waiting to be renewed. Unlike `isStored`, a
    /// database or vault that can't be read throws rather than reading as no sign-in.
    public static func wasSignedInHere(
        accountID: AccountID, store: SQLiteMailStore, credentials: any CredentialVault
    ) async throws -> Bool {
        // `store.accounts` reads a failed query as no accounts: here that would be "not signed in here", and a
        // release then removes the account with its mail. A read that fails throws (`unreadable`).
        guard let account = try store.readAccounts().first(where: { $0.id == accountID }), !account.imapHost.isEmpty else { return false }
        let authentication = try store.accountAuthentication(accountID: accountID)
        let key: CredentialRecordKey = switch authentication.method {
        case .password: MailCredentialKeys.imapPassword(accountID)
        case .googleOAuth: MailCredentialKeys.googleRefreshToken(accountID)
        case .microsoftOAuth: MailCredentialKeys.microsoftRefreshToken(accountID)
        }
        guard let secret = try await credentials.load(key) else { return false }
        return !secret.isEmpty
    }

    /// Keeps one Gmail app password as the account's IMAP and SMTP password with password sign-in: `UpdateAccount`
    /// with the password (core-account-registry CR-6, `AccountSetupService.replaceCredentials`), which checks the
    /// IMAP and SMTP logins, stores both records once in this device's vault and makes the account `password`/OK; a
    /// refusal changes nothing. The caller has proven the password: the Sync Node imported the account with it as a
    /// Gmail account (`NodeAccountMove`), so this device can sync the account itself while its Node is away, as it
    /// does an IMAP account's. An account that came through the Node and was never signed in here knows no server:
    /// it gets Gmail's fixed servers with the password (#102; the autoconfig vector's imap.gmail.com:993 and
    /// smtp.gmail.com:587, TLS from host and port).
    public static func installAppPassword(_ password: String, accountID: AccountID, store: SQLiteMailStore) async throws {
        try await AccountSetupService.replaceCredentials(
            accountID: accountID, imapPassword: password, smtpPassword: password, store: store,
            serversIfUnknown: .gmail)
    }
}
