import Foundation
import XCTest
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostSecrets
import PlainpostServiceIPC
import PlainpostTestSupport
@testable import PlainpostService

final class ServiceOAuthClientTests: XCTestCase {
    func testCompositionWithoutPackagedGoogleClientHasNoGoogleSetupClient() async throws {
        let fixture = try await ResolverServiceFixture()
        defer { fixture.cleanup() }
        let passwordAccount = fixture.account(id: "acc-password", port: 1)
        let googleAccount = fixture.googleAccount(email: "me@gmail.com")
        try fixture.store.cacheAccounts([passwordAccount, googleAccount])
        try await fixture.assembly.vault.store(Data("pw".utf8), for: MailCredentialKeys.imapPassword(passwordAccount.id))

        let credentials = PlainpostServiceComposition.makeMailCredentials(
            store: fixture.store, vault: fixture.assembly.vault, bundle: try fixture.bundle(values: [:]),
            transport: ScriptedProviderTransport(google: RefusingGoogleHTTP()))

        // Signed-in accounts authenticate in the core (P4-g); without a packaged client the
        // service has no Google client for setup.
        XCTAssertNil(credentials.googleOAuthTokens)
    }

    func testCompositionWithPackagedGoogleClientHasAGoogleSetupClient() async throws {
        let fixture = try await ResolverServiceFixture()
        defer { fixture.cleanup() }
        let account = fixture.googleAccount(email: "me@gmail.com")
        try fixture.store.cacheAccounts([account])
        try fixture.store.setAccountAuthentication(accountID: account.id, method: .googleOAuth, state: .ready)
        try await fixture.assembly.vault.store(Data("1//refresh".utf8), for: MailCredentialKeys.googleRefreshToken(account.id))
        let bundle = try fixture.bundle(values: [
            GoogleOAuthDesktopClient.clientIDInfoKey: "123-desktop.apps.googleusercontent.com",
            GoogleOAuthDesktopClient.clientSecretInfoKey: "fixture-secret",
        ])

        let credentials = PlainpostServiceComposition.makeMailCredentials(
            store: fixture.store, vault: fixture.assembly.vault, bundle: bundle, transport: ScriptedProviderTransport(google: TokenGoogleHTTP()))

        XCTAssertNotNil(credentials.googleOAuthTokens)
    }

    func testGoogleForegroundOperationsDispatchToTheAccountRuntime() async throws {
        let fixture = try await ResolverServiceFixture()
        defer { fixture.cleanup() }
        let account = fixture.account(id: "acc-custom", port: 1)
        try fixture.store.cacheAccounts([account])
        let operations = PlainpostServiceOperations(
            applicationSupportURL: fixture.applicationSupportURL,
            store: fixture.store,
            assembly: fixture.assembly,
            mailMonitorFactory: { _ in ResolverNoopMailMonitor() }, nodeMailWriter: fixture.store
        )
        await operations.reopenRuntimeConstruction()

        // Gmail mail signs in with an app password (#50, CR-6): both Google mail operations reach the setup service
        // and are refused there, before anything is stored.
        do {
            _ = try await operations.perform(.replaceGoogleAccountCredential(
                PlainpostGoogleCredentialReplacementPayload(
                    accountID: account.id.rawValue, identity: "me@example.com", accessToken: "a",
                    refreshToken: "r", accessTokenExpiresAt: 1_800_000_000)))
            XCTFail("a Google grant was accepted for mail")
        } catch let error as PlainpostError {
            XCTAssertEqual(error, AccountSetupService.gmailUsesAppPassword)
        }
        do {
            _ = try await operations.perform(.googleAccountAdd(
                PlainpostGoogleAccountSetupPayload(
                    displayName: "Ada", email: "ada@gmail.com", identity: "ada@gmail.com", accessToken: "a",
                    refreshToken: "r", accessTokenExpiresAt: 1_800_000_000)))
            XCTFail("Google mail setup ran")
        } catch let error as PlainpostError {
            XCTAssertEqual(error, AccountSetupService.gmailUsesAppPassword)
        }
        let refresh = try await fixture.assembly.vault.load(MailCredentialKeys.googleRefreshToken(AccountID("acc_ada_gmail_com")))
        XCTAssertNil(refresh)
    }

    /// "Use an App Password" reaches the account runtime, which refuses what it isn't for before any check.
    func testAppPasswordSwitchDispatchesToTheAccountRuntime() async throws {
        let fixture = try await ResolverServiceFixture()
        defer { fixture.cleanup() }
        let custom = fixture.account(id: "acc-custom", port: 1)
        let gmail = fixture.googleAccount(email: "me@gmail.com")
        try fixture.store.cacheAccounts([custom, gmail])
        let operations = PlainpostServiceOperations(
            applicationSupportURL: fixture.applicationSupportURL,
            store: fixture.store,
            assembly: fixture.assembly,
            mailMonitorFactory: { _ in ResolverNoopMailMonitor() }, nodeMailWriter: fixture.store
        )
        await operations.reopenRuntimeConstruction()

        do {
            _ = try await operations.perform(.switchGoogleAccountToAppPassword(
                PlainpostGoogleAppPasswordSwitchPayload(accountID: custom.id.rawValue, appPassword: "abcdefghijklmnop")))
            XCTFail("a non-Gmail account took a Google app password")
        } catch PlainpostServiceClientError.appPasswordSwitchFailed(.notGmail) {}
        do {
            _ = try await operations.perform(.switchGoogleAccountToAppPassword(
                PlainpostGoogleAppPasswordSwitchPayload(accountID: gmail.id.rawValue, appPassword: "abcdefghijklmnop")))
            XCTFail("a Gmail account already on an app password switched again")
        } catch PlainpostServiceClientError.appPasswordSwitchFailed(.alreadyAppPassword) {}
        let imap = try await fixture.assembly.vault.load(MailCredentialKeys.imapPassword(gmail.id))
        XCTAssertNil(imap)
    }

}

private final class ResolverServiceFixture: @unchecked Sendable {
    let applicationSupportURL: URL
    let store: SQLiteMailStore
    let assembly: SQLiteCredentialVaultAssembly

    init() async throws {
        applicationSupportURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-service-resolver-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: applicationSupportURL, withIntermediateDirectories: true)
        store = try SQLiteMailStore(path: applicationSupportURL.appendingPathComponent("plainpost.sqlite").path)
        try store.migrate()
        assembly = SQLiteCredentialVaultAssembly(store: store, provider: ResolverFixedVaultKeyProvider())
        try await assembly.unlockForeground(prompt: "Test-only in-memory vault unlock")
    }

    func cleanup() {
        try? FileManager.default.removeItem(at: applicationSupportURL)
    }

    func account(id: String, port: UInt16) -> Account {
        Account(
            id: AccountID(id), displayName: "Personal", email: EmailAddress("me@example.com"),
            username: "me@example.com", sentMailbox: "Sent", imapHost: "127.0.0.1", imapPort: port,
            smtpHost: "127.0.0.1", smtpPort: 1)
    }

    func googleAccount(email: String) -> Account {
        MailProviderProfile.gmail.makeGoogleAccount(displayName: "Personal", email: EmailAddress(email))
    }

    func bundle(values: [String: String]) throws -> Bundle {
        let url = applicationSupportURL.appendingPathComponent("Fixture-\(UUID().uuidString).app")
        let contents = url.appendingPathComponent("Contents")
        try FileManager.default.createDirectory(at: contents, withIntermediateDirectories: true)
        var info = ["CFBundleIdentifier": "com.olhapi.fixture.\(UUID().uuidString)", "CFBundlePackageType": "APPL"]
        info.merge(values) { _, new in new }
        try PropertyListSerialization.data(fromPropertyList: info, format: .xml, options: 0)
            .write(to: contents.appendingPathComponent("Info.plist"))
        return try XCTUnwrap(Bundle(url: url))
    }
}

private actor ResolverFixedVaultKeyProvider: VaultKeyProvider {
    private let key = Data(repeating: 0x52, count: 32)
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { key }
    func countMatchingItems() async throws -> Int { 1 }
}

private actor ResolverNoopMailMonitor: ServiceMailMonitoring {
    func start() {}
    func stop() {}
}

private struct RefusingGoogleHTTP: ProviderHTTPScript {
    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        XCTFail("unexpected Google request")
        throw URLError(.cannotConnectToHost)
    }
}

private struct TokenGoogleHTTP: ProviderHTTPScript {
    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let body = Data(#"{"access_token":"service-access","expires_in":3599,"scope":"https://mail.google.com/","token_type":"Bearer"}"#.utf8)
        return (body, HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: "HTTP/1.1", headerFields: nil)!)
    }
}

/// Answers token refreshes with `service-access` and the Gmail profile with
/// `profileEmail`, counting refreshes only.
private actor CountingTokenGoogleHTTP: ProviderHTTPScript {
    private let profileEmail: String
    private(set) var count = 0

    init(profileEmail: String = "me@example.com") {
        self.profileEmail = profileEmail
    }

    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let url = request.url!
        let body: String
        if url.path == "/gmail/v1/users/me/profile" {
            body = #"{"emailAddress":"\#(profileEmail)","historyId":"1","messagesTotal":0,"threadsTotal":0}"#
        } else {
            count += 1
            body = #"{"access_token":"service-access","expires_in":3599,"scope":"https://mail.google.com/","token_type":"Bearer"}"#
        }
        return (Data(body.utf8), HTTPURLResponse(url: url, statusCode: 200, httpVersion: "HTTP/1.1", headerFields: nil)!)
    }
}
