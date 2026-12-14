import Foundation
import XCTest
import PlainpostTestSupport
@testable import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostSecrets
import PlainpostNodeSeeding
import PlainpostProtocolTypes
import PlainpostRuntimeTestSupport

/// Microsoft mail setup and Sign In Again (core-account-registry CR-6): the Graph identity and sending check stay in
/// setup; the account, its refresh token and the Exchange IMAP check are the core's `AddAccount`/`UpdateAccount`,
/// stood in for here by `SeedingAccountRegistry`, whose check logs in to the local XOAUTH2 fixture through the
/// process's core (the core's own registry calls can't reach a fixture under Exchange's host names).
final class MicrosoftAccountSetupIntegrationTests: XCTestCase {
    private let address = EmailAddress("ada@example.test")
    private let clientID = "00000000-1111-4222-8333-444444444444"
    private let redirectURI = "msauth.com.plainpost.mail://auth"

    override func setUp() {
        super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    func testGraphIdentityAndExchangeProtocolAcceptancePublishDirectAccount() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: address.rawValue, acceptedToken: "exchange-access")
        defer { fixture.stop() }
        let vault = InMemoryCredentialVault()
        let (store, url) = try makeStore(imapPort: fixture.imapPort, vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let http = MicrosoftSetupHTTP(email: address.rawValue)
        let provider = try makeProvider(http: http)
        let service = AccountSetupService(
            store: store, credentials: vault, inboxSyncOrchestrator: RecordingSetupInboxSyncer(),
            smtpClientFactory: { _, _ in MailTransportClientFactory.smtpClient(host: "127.0.0.1", port: fixture.smtpPort) },
            microsoftOAuth: provider, publishDirectMailSource: true,
            imapVerifier: coreIMAPVerifier(port: UInt16(fixture.imapPort)))

        let result = try await service.addMicrosoftAccount(
            displayName: "Ada", email: address, authorization: code(), progress: { _ in })

        XCTAssertEqual(result.account.imapHost, "outlook.office365.com")
        XCTAssertEqual(result.account.smtpHost, "smtp.office365.com")
        XCTAssertEqual(try store.accountAuthentication(accountID: result.account.id).method, .microsoftOAuth)
        XCTAssertEqual(try store.accountAuthentication(accountID: result.account.id).state, .ready)
        let microsoftRefresh = try await vault.load(MailCredentialKeys.microsoftRefreshToken(result.account.id))
        let googleRefresh = try await vault.load(MailCredentialKeys.googleRefreshToken(result.account.id))
        let password = try await vault.load(MailCredentialKeys.imapPassword(result.account.id))
        XCTAssertEqual(microsoftRefresh, Data("graph-refresh".utf8))
        XCTAssertNil(googleRefresh)
        XCTAssertNil(password)
        // Setup's SMTP self-send (no Mail.Send) and the registry call's Exchange IMAP check; the first sync is the
        // core's.
        XCTAssertGreaterThanOrEqual(fixture.acceptedAuthenticationCount, 2)
        let forms = await http.requestScopes
        XCTAssertEqual(forms, [MicrosoftMailOAuthProvider.exchangeScope, MicrosoftMailOAuthProvider.graphScope])
        XCTAssertFalse(fixture.transcript.contains("exchange-access"))
    }

    /// Graph `Mail.Send` proves sending, so a mailbox with SMTP AUTH off
    /// (`535 5.7.139`) is added without the SMTP probe.
    func testGraphMailSendAddsAccountWhoseSMTPAuthIsOff() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: address.rawValue, acceptedToken: "exchange-access")
        defer { fixture.stop() }
        let vault = InMemoryCredentialVault()
        let (store, url) = try makeStore(imapPort: fixture.imapPort, vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let smtp = SMTPAuthDisabledClient()
        let provider = try makeProvider(http: MicrosoftSetupHTTP(
            email: address.rawValue, graphScopes: MicrosoftMailOAuthProvider.graphScope))
        let service = AccountSetupService(
            store: store, credentials: vault, inboxSyncOrchestrator: RecordingSetupInboxSyncer(),
            smtpClientFactory: { _, _ in smtp },
            microsoftOAuth: provider,
            publishDirectMailSource: true, imapVerifier: coreIMAPVerifier(port: UInt16(fixture.imapPort)))

        let result = try await service.addMicrosoftAccount(
            displayName: "Ada", email: address, authorization: code(), progress: { _ in })

        XCTAssertEqual(try store.accountAuthentication(accountID: result.account.id).state, .ready)
        XCTAssertEqual(smtp.attempts, 0)
    }

    /// Without `Mail.Send`, the SMTP probe decides; SMTP AUTH off is then
    /// `incompatibleMailbox("sending")`, and nothing is kept.
    func testWithoutGraphMailSendSMTPAuthOffRefusesSetup() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: address.rawValue, acceptedToken: "exchange-access")
        defer { fixture.stop() }
        let vault = InMemoryCredentialVault()
        let (store, url) = try makeStore(vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let smtp = SMTPAuthDisabledClient()
        let provider = try makeProvider(http: MicrosoftSetupHTTP(email: address.rawValue))
        let service = AccountSetupService(
            store: store, credentials: vault, inboxSyncOrchestrator: RecordingSetupInboxSyncer(),
            smtpClientFactory: { _, _ in smtp },
            microsoftOAuth: provider,
            publishDirectMailSource: true, imapVerifier: coreIMAPVerifier(port: UInt16(fixture.imapPort)))

        await XCTAssertThrowsAsync(try await service.addMicrosoftAccount(
            displayName: "Ada", email: address, authorization: code(), progress: { _ in })) {
            XCTAssertEqual($0 as? MicrosoftAccountSetupError, .incompatibleMailbox(service: "sending"))
            XCTAssertEqual(($0 as? LocalizedError)?.errorDescription,
                           "This Microsoft account doesn't let mail apps send mail. If it's a work or school account, ask your administrator to allow Plainpost to send, then try again.")
        }
        XCTAssertEqual(smtp.attempts, 1)
        XCTAssertTrue(store.accounts.isEmpty)
        let stored = try await vault.load(MailCredentialKeys.microsoftRefreshToken(accountID))
        XCTAssertNil(stored)
    }

    func testReauthorizationWithGraphMailSendSkipsSMTPProbe() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: address.rawValue, acceptedToken: "exchange-access")
        defer { fixture.stop() }
        let account = MailProviderProfile.microsoft.makeOAuthAccount(displayName: "Ada", email: address)
        let vault = InMemoryCredentialVault(records: [
            MailCredentialKeys.microsoftRefreshToken(account.id): Data("old-refresh".utf8)
        ])
        let (store, url) = try makeStore(imapPort: fixture.imapPort, vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try seedMicrosoftAccount(account, in: store, needsSignIn: true)
        let smtp = SMTPAuthDisabledClient()
        let provider = try makeProvider(http: MicrosoftSetupHTTP(
            email: address.rawValue, graphScopes: "User.Read Mail.Send"))
        let service = AccountSetupService(
            store: store, credentials: vault, inboxSyncOrchestrator: RecordingSetupInboxSyncer(),
            smtpClientFactory: { _, _ in smtp },
            microsoftOAuth: provider,
            publishDirectMailSource: true, imapVerifier: coreIMAPVerifier(port: UInt16(fixture.imapPort)))

        try await service.replaceMicrosoftCredential(accountID: account.id, authorization: code())

        XCTAssertEqual(try store.accountAuthentication(accountID: account.id).state, .ready)
        XCTAssertEqual(smtp.attempts, 0)
    }

    /// The Mac service's setup service (no service-wide Direct publication)
    /// still publishes a Microsoft account with its Direct source and OAuth
    /// method, from a loopback code.
    func testMacServiceModePublishesDirectMicrosoftAccountFromLoopbackCode() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: address.rawValue, acceptedToken: "exchange-access")
        defer { fixture.stop() }
        let vault = InMemoryCredentialVault()
        let (store, url) = try makeStore(imapPort: fixture.imapPort, vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let client = try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: clientID, loopbackPath: "/oauth/mail/microsoft", supportsPersonalAccounts: true))
        let provider = MicrosoftMailOAuthProvider(client: client, transport: Self.transport(MicrosoftSetupHTTP(email: address.rawValue)))
        let service = AccountSetupService(
            store: store, credentials: vault, inboxSyncOrchestrator: RecordingSetupInboxSyncer(),
            smtpClientFactory: { _, _ in MailTransportClientFactory.smtpClient(host: "127.0.0.1", port: fixture.smtpPort) },
            microsoftOAuth: provider, imapVerifier: coreIMAPVerifier(port: UInt16(fixture.imapPort)))

        let result = try await service.addMicrosoftAccount(
            displayName: "Ada", email: address,
            authorization: MicrosoftAuthorizationCode(
                code: "auth-code", verifier: String(repeating: "v", count: 43),
                redirectURI: "http://127.0.0.1:53123/oauth/mail/microsoft"),
            progress: { _ in })

        XCTAssertEqual(try store.accountAuthentication(accountID: result.account.id).method, .microsoftOAuth)
        XCTAssertEqual(try store.mailSource(accountID: result.account.id).kind, .direct)
        let refresh = try await vault.load(MailCredentialKeys.microsoftRefreshToken(result.account.id))
        XCTAssertEqual(refresh, Data("graph-refresh".utf8))
    }

    func testIdentityMismatchLeavesNoAccountOrCredential() async throws {
        let vault = InMemoryCredentialVault()
        let (store, url) = try makeStore(vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let provider = try makeProvider(http: MicrosoftSetupHTTP(email: "other@example.test"))
        let service = AccountSetupService(store: store, credentials: vault,
            microsoftOAuth: provider,
            publishDirectMailSource: true)

        await XCTAssertThrowsAsync(try await service.addMicrosoftAccount(
            displayName: "Ada", email: address, authorization: code(), progress: { _ in })) {
            XCTAssertEqual($0 as? MicrosoftOAuthError, .identityMismatch)
        }
        XCTAssertTrue(store.accounts.isEmpty)
        let stored = try await vault.load(MailCredentialKeys.microsoftRefreshToken(accountID))
        XCTAssertNil(stored)
    }

    /// Exchange refuses the token on IMAP in the registry call's check: Microsoft setup words it as an IMAP
    /// incompatibility, and the core stored nothing.
    func testExchangeIMAPRefusalLeavesNoAccountOrCredential() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: address.rawValue, acceptedToken: "different-token")
        defer { fixture.stop() }
        let vault = InMemoryCredentialVault()
        let (store, url) = try makeStore(imapPort: fixture.imapPort, vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let provider = try makeProvider(http: MicrosoftSetupHTTP(email: address.rawValue))
        let service = AccountSetupService(store: store, credentials: vault, inboxSyncOrchestrator: RecordingSetupInboxSyncer(),
            smtpClientFactory: { _, _ in MailTransportClientFactory.smtpClient(host: "127.0.0.1", port: fixture.smtpPort) },
            microsoftOAuth: provider,
            publishDirectMailSource: true, imapVerifier: coreIMAPVerifier(port: UInt16(fixture.imapPort)))

        await XCTAssertThrowsAsync(try await service.addMicrosoftAccount(
            displayName: "Ada", email: address, authorization: code(), progress: { _ in })) {
            XCTAssertEqual($0 as? MicrosoftAccountSetupError, .incompatibleMailbox(service: "IMAP"))
        }
        XCTAssertTrue(store.accounts.isEmpty)
        let stored = try await vault.load(MailCredentialKeys.microsoftRefreshToken(accountID))
        XCTAssertNil(stored)
    }

    func testMicrosoftReauthorizationProvesMailProtocolsAndRestoresReadyState() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: address.rawValue, acceptedToken: "exchange-access")
        defer { fixture.stop() }
        let account = MailProviderProfile.microsoft.makeOAuthAccount(displayName: "Ada", email: address)
        let vault = InMemoryCredentialVault(records: [
            MailCredentialKeys.microsoftRefreshToken(account.id): Data("old-refresh".utf8)
        ])
        let (store, url) = try makeStore(imapPort: fixture.imapPort, vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try seedMicrosoftAccount(account, in: store, needsSignIn: true)
        let provider = try makeProvider(http: MicrosoftSetupHTTP(email: address.rawValue))
        let service = AccountSetupService(
            store: store, credentials: vault, inboxSyncOrchestrator: RecordingSetupInboxSyncer(),
            smtpClientFactory: { _, _ in MailTransportClientFactory.smtpClient(host: "127.0.0.1", port: fixture.smtpPort) },
            microsoftOAuth: provider,
            publishDirectMailSource: true, imapVerifier: coreIMAPVerifier(port: UInt16(fixture.imapPort)))

        try await service.replaceMicrosoftCredential(accountID: account.id, authorization: code())

        XCTAssertEqual(try store.accountAuthentication(accountID: account.id).state, .ready)
        let replacement = try await vault.load(MailCredentialKeys.microsoftRefreshToken(account.id))
        XCTAssertEqual(replacement, Data("graph-refresh".utf8))
        // Reauthorization proves sending (setup's SMTP self-send) and IMAP (the registry call's check); it does not
        // run an initial sync.
        XCTAssertGreaterThanOrEqual(fixture.acceptedAuthenticationCount, 2)
    }

    func testMicrosoftReauthorizationWrongIdentityKeepsOldGrant() async throws {
        let account = MailProviderProfile.microsoft.makeOAuthAccount(displayName: "Ada", email: address)
        let vault = InMemoryCredentialVault(records: [
            MailCredentialKeys.microsoftRefreshToken(account.id): Data("old-refresh".utf8)
        ])
        let (store, url) = try makeStore(vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try seedMicrosoftAccount(account, in: store, needsSignIn: true)
        let provider = try makeProvider(http: MicrosoftSetupHTTP(email: "other@example.test"))
        let service = AccountSetupService(
            store: store, credentials: vault,
            microsoftOAuth: provider,
            publishDirectMailSource: true)

        await XCTAssertThrowsAsync(try await service.replaceMicrosoftCredential(
            accountID: account.id, authorization: code())) {
            XCTAssertEqual($0 as? MicrosoftOAuthError, .identityMismatch)
        }
        XCTAssertEqual(try store.accountAuthentication(accountID: account.id).state,
                       .reauthorizationRequired)
        let retained = try await vault.load(MailCredentialKeys.microsoftRefreshToken(account.id))
        XCTAssertEqual(retained, Data("old-refresh".utf8))
    }

    func testFirstSyncFailureDeletesPublishedMicrosoftAccountAndRefreshToken() async throws {
        let fixture = try await XOAUTH2MailFixture.start(username: address.rawValue, acceptedToken: "exchange-access")
        defer { fixture.stop() }
        let vault = InMemoryCredentialVault()
        let (store, url) = try makeStore(imapPort: fixture.imapPort, vault: vault)
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let provider = try makeProvider(http: MicrosoftSetupHTTP(email: address.rawValue))
        let service = AccountSetupService(store: store, credentials: vault,
            inboxSyncOrchestrator: MicrosoftFailingFirstSync(),
            smtpClientFactory: { _, _ in MailTransportClientFactory.smtpClient(host: "127.0.0.1", port: fixture.smtpPort) },
            microsoftOAuth: provider,
            publishDirectMailSource: true, imapVerifier: coreIMAPVerifier(port: UInt16(fixture.imapPort)))

        await XCTAssertThrowsAsync(try await service.addMicrosoftAccount(
            displayName: "Ada", email: address, authorization: code(), progress: { _ in }))
        XCTAssertTrue(store.accounts.isEmpty)
        let stored = try await vault.load(MailCredentialKeys.microsoftRefreshToken(accountID))
        XCTAssertNil(stored)
    }

    // Two setups of the same address at once were serialised by Swift's grant install queue; the core's
    // `AddAccount` now writes the account once and answers the second `alreadyOnDevice` (Go's registry tests), so
    // the race test that stood here went with the queue.

    /// A Microsoft account as `AddAccount` left it, Direct, needing Sign In Again when `needsSignIn`.
    private func seedMicrosoftAccount(_ account: Account, in store: SQLiteMailStore, needsSignIn: Bool) throws {
        try store.cacheOAuthAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_\(account.id.rawValue)_inbox"), accountID: account.id, name: "INBOX",
                           path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1),
            authentication: .microsoftOAuth)
        if needsSignIn {
            try store.setAccountAuthentication(accountID: account.id, method: .microsoftOAuth, state: .reauthorizationRequired)
        }
    }

    /// Microsoft's token and Graph answers scripted; the setup's SMTP goes to the real core (a local fixture).
    private static func transport(_ http: any ProviderHTTPScript) -> ScriptedProviderTransport {
        ScriptedProviderTransport(microsoft: http, smtp: ProviderTransportRuntime.installed)
    }

    private var accountID: AccountID { MailProviderProfile.microsoft.makeOAuthAccount(displayName: "Ada", email: address).id }

    /// A store whose registry calls go to the stand-in, checking logins against the fixture on `imapPort` (none: a
    /// test that must not get that far).
    private func makeStore(imapPort: UInt16? = nil, vault: any CredentialVault) throws -> (SQLiteMailStore, URL) {
        let url = SQLiteTestFiles.databaseURL("microsoft-setup")
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let check: SeedingAccountRegistry.Check
        if let imapPort {
            check = fixtureLoginCheck(imapPort: imapPort)
        } else {
            check = { @Sendable _, _, _ in XCTFail("the registry was asked") }
        }
        let registry = SeedingAccountRegistry.install(on: store, credentials: vault, check: check)
        addTeardownBlock { registry.uninstall() }
        return (store, url)
    }

    private func makeProvider(http: any ProviderHTTPScript) throws -> MicrosoftMailOAuthProvider {
        let client = try XCTUnwrap(MicrosoftOAuthPublicClient(
            clientID: clientID, redirectURI: redirectURI,
            registeredSchemes: ["msauth.com.plainpost.mail"], supportsPersonalAccounts: true))
        return MicrosoftMailOAuthProvider(client: client, transport: Self.transport(http))
    }

    private func code(_ value: String = "auth-code") -> MicrosoftAuthorizationCode {
        MicrosoftAuthorizationCode(code: value, verifier: String(repeating: "v", count: 43), redirectURI: redirectURI)
    }
}

private struct MicrosoftFailingFirstSync: AccountInboxSyncOrchestrating {
    func syncInbox(for account: Account, reason: AccountInboxSyncReason) async throws -> IMAPSyncResult {
        throw PlainpostError.validationFailed("Fixture first sync failure")
    }
}

private actor MicrosoftSetupHTTP: ProviderHTTPScript {
    let email: String
    let uniqueRefresh: Bool
    let graphScopes: String
    private(set) var requestScopes: [String] = []
    init(email: String, uniqueRefresh: Bool = false, graphScopes: String = "https://graph.microsoft.com/User.Read") {
        self.email = email
        self.uniqueRefresh = uniqueRefresh
        self.graphScopes = graphScopes
    }

    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let body: String
        if request.url?.host == "graph.microsoft.com" {
            body = #"{"mail":"\#(email)"}"#
        } else {
            var components = URLComponents()
            components.percentEncodedQuery = request.httpBody.map { String(decoding: $0, as: UTF8.self) }
            let scope = components.queryItems?.first(where: { $0.name == "scope" })?.value ?? ""
            let source = components.queryItems?.first(where: { $0.name == "code" || $0.name == "refresh_token" })?.value ?? ""
            let suffix = uniqueRefresh ? (source.hasSuffix("-a") ? "-a" : "-b") : ""
            requestScopes.append(scope)
            if scope == MicrosoftMailOAuthProvider.exchangeScope {
                body = #"{"access_token":"exchange-access","refresh_token":"exchange-refresh\#(suffix)","expires_in":3600,"scope":"https://outlook.office.com/IMAP.AccessAsUser.All https://outlook.office.com/SMTP.Send","token_type":"Bearer"}"#
            } else {
                body = #"{"access_token":"graph-access","refresh_token":"graph-refresh\#(suffix)","expires_in":3600,"scope":"\#(graphScopes)","token_type":"Bearer"}"#
            }
        }
        return (Data(body.utf8), HTTPURLResponse(url: request.url!, statusCode: 200,
            httpVersion: nil, headerFields: nil)!)
    }
}

/// Exchange's answer for a mailbox with SMTP AUTH turned off.
private final class SMTPAuthDisabledClient: SMTPClientProtocol, @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    var attempts: Int { lock.withLock { count } }

    func send(username: String, password: String, from: EmailAddress, to recipients: [EmailAddress], data: String) async throws {
        try refuse()
    }

    func send(username: String, authentication: MailAuthentication, from: EmailAddress,
              to recipients: [EmailAddress], data: String) async throws {
        try refuse()
    }

    private func refuse() throws {
        lock.withLock { count += 1 }
        throw SMTPClientError.refusedBeforeData(
            "535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox.")
    }
}
