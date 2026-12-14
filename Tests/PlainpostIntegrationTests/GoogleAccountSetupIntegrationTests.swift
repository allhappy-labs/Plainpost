import Foundation
import XCTest
@testable import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostRuntimeTestSupport
import PlainpostSecrets
import PlainpostTestSupport

/// Gmail mail signs in with an app password (owner ruling of 2026-11-20, #50; core-account-registry CR-5/CR-6): the
/// core's `AddAccount` and `UpdateAccount` take no Google credentials, so a Google sign-in for mail, on setup or on
/// Sign In Again, is refused before anything changes. Google sign-in is Google Calendar's. (The Google mail setup,
/// reauthorization and rollback tests that stood here described Swift's own grant install, which CR-6 removed.)
final class GoogleAccountSetupIntegrationTests: XCTestCase {
    override func setUp() {
        super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    func testGmailMailSignInWithGoogleIsRefusedAndChangesNothing() async throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-google-setup")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let vault = InMemoryCredentialVault()
        let registry = SeedingAccountRegistry.install(on: store, credentials: vault)
        defer { registry.uninstall() }
        let tokens = GoogleOAuthTokenClient(
            client: try XCTUnwrap(GoogleOAuthDesktopClient(clientID: "123-desktop.apps.googleusercontent.com", clientSecret: "fixture-secret")),
            transport: ScriptedProviderTransport(google: RefusingGoogleHTTP(), smtp: ProviderTransportRuntime.installed))
        let grant = GoogleTokenGrant(accessToken: "access-1", refreshToken: "1//refresh", expiresAt: Date().addingTimeInterval(3600))
        let account = MailProviderProfile.gmail.makeGoogleAccount(displayName: "Ada", email: EmailAddress("ada@gmail.com"))

        // Both apps' setup (the Mac's and the iPhone's direct publish).
        for publishes in [false, true] {
            let service = AccountSetupService(
                store: store, credentials: vault, inboxSyncOrchestrator: RecordingSetupInboxSyncer(),
                googleOAuthTokens: tokens, publishDirectMailSource: publishes)
            do {
                _ = try await service.addGoogleAccount(
                    GoogleAccountSetupRequest(displayName: "Ada", email: account.email, grant: grant),
                    identity: account.email.rawValue, progress: { _ in })
                XCTFail("Gmail mail signed in with Google")
            } catch let error as PlainpostError {
                XCTAssertEqual(error, AccountSetupService.gmailUsesAppPassword)
            }
        }
        XCTAssertTrue(store.accounts.isEmpty)
        XCTAssertEqual(registry.calls, [], "the core was never asked")
        let refresh = try await vault.load(MailCredentialKeys.googleRefreshToken(account.id))
        XCTAssertNil(refresh)

        // Sign In Again on a Gmail account (an app-password one): no grant replaces its passwords.
        try store.cacheAccounts([account])
        try await vault.store(Data("app-password".utf8), for: MailCredentialKeys.imapPassword(account.id))
        let service = AccountSetupService(store: store, credentials: vault, googleOAuthTokens: tokens)
        do {
            try await service.replaceGoogleCredential(accountID: account.id, grant: grant, identity: account.email.rawValue)
            XCTFail("a Google grant replaced a Gmail account's sign-in")
        } catch let error as PlainpostError {
            XCTAssertEqual(error, AccountSetupService.gmailUsesAppPassword)
        }
        XCTAssertEqual(registry.calls, [])
        let password = try await vault.load(MailCredentialKeys.imapPassword(account.id))
        XCTAssertEqual(password, Data("app-password".utf8))
        let stillNoRefresh = try await vault.load(MailCredentialKeys.googleRefreshToken(account.id))
        XCTAssertNil(stillNoRefresh)
        XCTAssertEqual(try store.accountAuthentication(accountID: account.id).method, .password)
    }

    func testGoogleSetupRequestRedactsTheGrant() {
        let request = GoogleAccountSetupRequest(
            displayName: "Ada", email: EmailAddress("ada@example.test"),
            grant: GoogleTokenGrant(accessToken: "ya29.secret", refreshToken: "1//secret", expiresAt: Date()))
        var dumped = ""
        dump(request, to: &dumped)
        for rendering in [String(describing: request), String(reflecting: request), dumped] {
            XCTAssertFalse(rendering.contains("secret"), rendering)
        }
    }
}

/// Google is never reached: the refusal comes first.
private struct RefusingGoogleHTTP: ProviderHTTPScript {
    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        XCTFail("Google was asked: \(request.url?.absoluteString ?? "")")
        throw GoogleOAuthError.unavailable
    }
}
