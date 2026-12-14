import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostSecrets
import SQLite3
import XCTest
import PlainpostTestSupport

/// Whether the phone holds an account's own provider sign-in, so a Sync Node account may
/// sync directly while its Node is away.
final class MailProviderSignInTests: XCTestCase {
    private func makeStore(imapHost: String = "imap.gmail.com") throws -> (SQLiteMailStore, AccountID) {
        let url = SQLiteTestFiles.databaseURL("sign-in")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(id: AccountID("acc_user"), displayName: "User", email: EmailAddress("user@gmail.com"),
                              imapHost: imapHost, smtpHost: imapHost.isEmpty ? "" : "smtp.gmail.com")
        try store.cacheAccounts([account])
        return (store, account.id)
    }

    func testANodeCatalogAccountHasNoSignInUntilOneIsStored() async throws {
        let (store, id) = try makeStore()
        let vault = InMemoryCredentialVault()
        let none = await MailProviderSignIn.isStored(accountID: id, store: store, credentials: vault)
        XCTAssertFalse(none)
        try store.setAccountAuthentication(accountID: id, method: .googleOAuth, state: .ready)
        try await vault.store(Data("refresh".utf8), for: MailCredentialKeys.googleRefreshToken(id))
        let google = await MailProviderSignIn.isStored(accountID: id, store: store, credentials: vault)
        XCTAssertTrue(google)
        try store.setAccountAuthentication(accountID: id, method: .googleOAuth, state: .reauthorizationRequired)
        let expired = await MailProviderSignIn.isStored(accountID: id, store: store, credentials: vault)
        XCTAssertFalse(expired, "a grant that needs renewing can't sync")
    }

    /// A Node release removes an account "not signed in here" with its mail, so an accounts table that doesn't
    /// read must throw (the switch host answers `unreadable`), never read as no account.
    func testAnAccountsTableThatDoesntReadIsNeverNoSignIn() async throws {
        let url = SQLiteTestFiles.databaseURL("sign-in-unreadable")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let id = AccountID("acc_user")
        try store.cacheAccounts([Account(id: id, displayName: "User", email: EmailAddress("user@example.com"),
                                         imapHost: "imap.example.com", smtpHost: "smtp.example.com")])
        let vault = InMemoryCredentialVault()
        try await vault.store(Data("imap".utf8), for: MailCredentialKeys.imapPassword(id))
        let signedIn = try await MailProviderSignIn.wasSignedInHere(accountID: id, store: store, credentials: vault)
        XCTAssertTrue(signedIn)

        // The accounts don't read (the core's registry read fails, CR-6).
        let coreFile = URL(fileURLWithPath: try XCTUnwrap(store.coreStorePath))
        CoreMailStoreReaders.install(CoreCallReader { _ in throw CocoaError(.fileReadUnknown) }, forCoreFile: coreFile)
        defer { CoreMailStoreReaders.uninstall(forCoreFile: coreFile) }
        do {
            _ = try await MailProviderSignIn.wasSignedInHere(accountID: id, store: store, credentials: vault)
            XCTFail("a failed read is no answer")
        } catch {}
    }

    func testPasswordsNeedBothAndAKnownServer() async throws {
        let (store, id) = try makeStore()
        let vault = InMemoryCredentialVault()
        try await vault.store(Data("imap".utf8), for: MailCredentialKeys.imapPassword(id))
        let half = await MailProviderSignIn.isStored(accountID: id, store: store, credentials: vault)
        XCTAssertFalse(half)
        try await vault.store(Data("smtp".utf8), for: MailCredentialKeys.smtpPassword(id))
        let both = await MailProviderSignIn.isStored(accountID: id, store: store, credentials: vault)
        XCTAssertTrue(both)

        let (serverless, other) = try makeStore(imapHost: "")
        try await vault.store(Data("imap".utf8), for: MailCredentialKeys.imapPassword(other))
        try await vault.store(Data("smtp".utf8), for: MailCredentialKeys.smtpPassword(other))
        let noServer = await MailProviderSignIn.isStored(accountID: other, store: serverless, credentials: vault)
        XCTAssertFalse(noServer, "a catalog account with no server can't sync from here")
    }
}
