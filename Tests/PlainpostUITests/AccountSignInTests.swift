import Foundation
import XCTest
@testable import PlainpostAccounts
import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostIOSRuntime
import PlainpostNodeMailMode
import PlainpostProtocolTypes
import PlainpostRuntimeTestSupport
import PlainpostSecrets
import PlainpostServiceIPC
import PlainpostTestSupport
@testable import PlainpostUI

/// The account page's Sign-in row and "Use an App Password" (SPEC-H §8.1: Gmail mail connects with a Google app
/// password): the shared presenter, the view model, and the setup service both apps switch through. One test
/// target, run on the Mac (`swift test`) and on the iOS simulator (`Scripts/test-shared-ios.sh`).
final class AccountSignInPresenterTests: XCTestCase {
    private typealias P = AccountSignInPresenter

    private func titles(_ presentation: AccountSignInPresentation) -> [String] { presentation.buttons.map(\.title) }

    func testGmailWithAnAppPassword() {
        let ready = P.presentation(provider: .gmail, method: .password, state: .ready, microsoftSignInAvailable: true)
        XCTAssertEqual(ready.method, "Google app password")
        XCTAssertNil(ready.detail)
        XCTAssertEqual(titles(ready), ["Change App Password…"])
        XCTAssertEqual(ready.buttons.map(\.action), [.changePassword])
        XCTAssertFalse(ready.buttons[0].isProminent)

        let missing = P.presentation(provider: .gmail, method: .password, state: .reauthorizationRequired,
                                     microsoftSignInAvailable: true)
        XCTAssertEqual(missing.detail, P.appPasswordMissingDetail)
        XCTAssertEqual(missing.detailKind, .warning)
        XCTAssertEqual(titles(missing), ["Enter App Password…"])
        XCTAssertFalse(missing.buttons[0].isProminent, "the banner above carries the filled button")
    }

    /// A Gmail account still signed in with Google is offered the app password, never Google sign-in again, and
    /// the same whatever the build's Google client.
    func testGmailSignedInWithGoogleOffersOnlyTheAppPassword() {
        let ready = P.presentation(provider: .gmail, method: .googleOAuth, state: .ready, microsoftSignInAvailable: false)
        XCTAssertEqual(ready.method, "Signed in with Google")
        XCTAssertEqual(ready.detail, P.googleSwitchDetail)
        XCTAssertEqual(ready.detailKind, .neutral)
        XCTAssertEqual(titles(ready), ["Use an App Password…"])
        XCTAssertTrue(ready.buttons[0].isProminent)
        XCTAssertEqual(ready.buttons.map(\.action), [.useAppPassword])
        XCTAssertEqual(ready.buttons[0].identifier, "settings.account.sign-in.use-app-password")

        let refused = P.presentation(provider: .gmail, method: .googleOAuth, state: .reauthorizationRequired,
                                     microsoftSignInAvailable: true)
        XCTAssertEqual(refused.detail, P.googleRefusedDetail)
        XCTAssertEqual(refused.detailKind, .warning)
        XCTAssertEqual(titles(refused), ["Use an App Password…"])
        XCTAssertFalse(refused.buttons[0].isProminent, "the banner above carries the filled button")
        for presentation in [ready, refused] {
            let words = ([presentation.method, presentation.detail ?? ""] + titles(presentation)).joined(separator: " ")
            XCTAssertFalse(words.localizedCaseInsensitiveContains("sign in again"), words)
            XCTAssertFalse(words.localizedCaseInsensitiveContains("available"), words)
        }
    }

    func testICloud() {
        let ready = P.presentation(provider: .icloud, method: .password, state: .ready, microsoftSignInAvailable: true)
        XCTAssertEqual(ready.method, "App-specific password")
        XCTAssertEqual(titles(ready), ["Change App-Specific Password…"], "the button names what the row names")
        let missing = P.presentation(provider: .icloud, method: .password, state: .reauthorizationRequired,
                                     microsoftSignInAvailable: true)
        XCTAssertEqual(missing.detail, P.appPasswordMissingDetail)
        XCTAssertEqual(titles(missing), ["Enter App-Specific Password…"])
    }

    /// Microsoft keeps its own sign-in; a build without a Microsoft client offers no button at all.
    func testMicrosoft() {
        let ready = P.presentation(provider: .microsoft, method: .microsoftOAuth, state: .ready, microsoftSignInAvailable: true)
        XCTAssertEqual(ready.method, "Signed in with Microsoft")
        XCTAssertNil(ready.detail)
        XCTAssertEqual(titles(ready), ["Sign In Again"])
        XCTAssertFalse(ready.buttons[0].isProminent)

        let refused = P.presentation(provider: .microsoft, method: .microsoftOAuth, state: .reauthorizationRequired,
                                     microsoftSignInAvailable: true)
        XCTAssertEqual(refused.detail, P.microsoftRefusedDetail)
        XCTAssertEqual(refused.detailKind, .warning)
        XCTAssertFalse(refused.buttons[0].isProminent)

        let signingIn = P.presentation(provider: .microsoft, method: .microsoftOAuth, state: .ready,
                                       microsoftSignInAvailable: true, isSigningIn: true)
        XCTAssertEqual(titles(signingIn), ["Waiting for Microsoft…"])
        XCTAssertTrue(signingIn.buttons[0].isWorking)

        for state in [AccountAuthenticationState.ready, .reauthorizationRequired] {
            let noClient = P.presentation(provider: .microsoft, method: .microsoftOAuth, state: state,
                                          microsoftSignInAvailable: false)
            XCTAssertEqual(noClient.buttons, [])
            XCTAssertFalse((noClient.detail ?? "").localizedCaseInsensitiveContains("available"))
        }
    }

    func testOtherMailWithAPassword() {
        let ready = P.presentation(provider: .other, method: .password, state: .ready, microsoftSignInAvailable: true)
        XCTAssertEqual(ready.method, "Password")
        XCTAssertNil(ready.detail)
        XCTAssertEqual(titles(ready), ["Change Password…"])
        let missing = P.presentation(provider: .other, method: .password, state: .reauthorizationRequired,
                                     microsoftSignInAvailable: true)
        XCTAssertEqual(missing.detail, P.passwordMissingDetail)
        XCTAssertEqual(titles(missing), ["Enter Password…"])
    }

    func testProviderComesFromTheServersAndTheMethod() {
        let gmail = MailProviderProfile.gmail.makeGoogleAccount(displayName: "Ada", email: EmailAddress("ada@gmail.com"))
        let icloud = Account(id: AccountID("acc_icloud"), displayName: "Ada", email: EmailAddress("ada@icloud.com"),
                             imapHost: "imap.mail.me.com", smtpHost: "smtp.mail.me.com")
        let outlook = MailProviderProfile.microsoft.makeOAuthAccount(displayName: "Ada", email: EmailAddress("ada@outlook.com"))
        let other = Account(id: AccountID("acc_other"), displayName: "Ada", email: EmailAddress("ada@example.com"),
                            imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        XCTAssertEqual(AccountSignInProvider.of(gmail, method: .password), .gmail)
        XCTAssertEqual(AccountSignInProvider.of(gmail, method: .googleOAuth), .gmail)
        XCTAssertEqual(AccountSignInProvider.of(icloud, method: .password), .icloud)
        XCTAssertEqual(AccountSignInProvider.of(outlook, method: .microsoftOAuth), .microsoft)
        XCTAssertEqual(AccountSignInProvider.of(other, method: .password), .other)
    }

    /// Only Gmail refusing the app password blames the password; every other failure says what it was, and the
    /// Mac (its reason carried across XPC) words it as the iPhone (the service's error as it is).
    func testSwitchFailureWords() {
        let rejected = GoogleAppPasswordSwitchFailure.rejected.message
        for error: Error in [IMAPClientError.authenticationFailed, MailAuthenticationError.rejected,
                             SMTPClientError.authenticationFailed,
                             PlainpostServiceClientError.appPasswordSwitchFailed(.rejected)] {
            XCTAssertEqual(P.switchFailureMessage(for: error), rejected, "\(error)")
        }
        let unreachable = GoogleAppPasswordSwitchFailure.unreachable.message
        for error: Error in [IMAPClientError.timedOut, IMAPClientError.unreachableBeforeCommand, SMTPClientError.unreachableBeforeData,
                             URLError(.notConnectedToInternet), PlainpostServiceClientError.appPasswordSwitchFailed(.unreachable),
                             PlainpostServiceClientError.serviceUnavailable] {
            XCTAssertEqual(P.switchFailureMessage(for: error), unreachable, "\(error)")
        }
        XCTAssertEqual(P.switchFailureMessage(for: MailAuthenticationError.temporarilyRefused), GoogleAppPasswordSwitchFailure.busy.message)
        XCTAssertEqual(P.switchFailureMessage(for: GoogleAppPasswordSwitchFailure.invalidAppPassword),
                       "Enter the 16-character Google App Password.")
        XCTAssertEqual(P.switchFailureMessage(for: GoogleAppPasswordSwitchFailure.alreadyAppPassword),
                       P.switchFailureMessage(for: PlainpostServiceClientError.appPasswordSwitchFailed(.alreadyAppPassword)))
        XCTAssertEqual(P.switchFailureMessage(for: PlainpostError.notFound("Account not found.")),
                       GoogleAppPasswordSwitchFailure.accountMissing.message)
        XCTAssertEqual(P.switchFailureMessage(for: CredentialVaultError.locked), P.switchVaultLockedMessage)
        XCTAssertEqual(P.switchFailureMessage(for: PlainpostServiceClientError.vaultLocked), P.switchVaultLockedMessage)
        XCTAssertEqual(P.switchFailureMessage(for: CredentialVaultError.authorizationCancelled), P.switchVaultLockedMessage)
        XCTAssertEqual(P.switchFailureMessage(for: PlainpostServiceClientError.authorizationCancelled), P.switchVaultLockedMessage)
        XCTAssertEqual(P.switchFailureMessage(for: CredentialVaultError.authorizationFailed), P.switchFailedMessage)
        XCTAssertEqual(P.switchFailureMessage(for: AccountSetupHandlingError.unsupported), P.switchUnavailableMessage)
        // An unknown failure doesn't blame the password either.
        XCTAssertEqual(P.switchFailureMessage(for: PlainpostServiceClientError.operationFailed), P.switchFailedMessage)
        for failure in GoogleAppPasswordSwitchFailure.allCases where failure != .rejected {
            XCTAssertFalse(failure.message.contains("didn’t accept"), "\(failure)")
        }
    }

    /// Remove Account's words for a vault that refused: the iPhone's own error and the Mac service's answer for it
    /// read the same, without the app naming the vault's types (the service vault boundary).
    func testAccountDeletionVaultFailureWords() {
        let locked = AccountDeletionOutcome.failureMessage(for: CredentialVaultError.locked)
        XCTAssertTrue(locked.hasPrefix("Plainpost couldn’t open its saved passwords"), locked)
        XCTAssertEqual(AccountDeletionOutcome.failureMessage(for: PlainpostServiceClientError.vaultLocked), locked)
        let access = "Removing the account needs access to its saved password. Allow it, then try again."
        for error: Error in [CredentialVaultError.authorizationCancelled, CredentialVaultError.authorizationFailed,
                             PlainpostServiceClientError.authorizationCancelled, PlainpostServiceClientError.authorizationFailed] {
            XCTAssertEqual(AccountDeletionOutcome.failureMessage(for: error), access, "\(error)")
        }
        XCTAssertEqual(AccountDeletionOutcome.failureMessage(for: CredentialVaultError.keyMissing),
                       "Account could not be deleted from Plainpost. Try again.")
        XCTAssertNil(CredentialAccessFailure(PlainpostServiceClientError.vaultLocked), "the service's answer is the app's to map")
    }

}

@MainActor
final class GoogleAppPasswordSwitchViewModelTests: XCTestCase {
    private let gmail = MailProviderProfile.gmail.makeGoogleAccount(displayName: "Ada", email: EmailAddress("ada@gmail.com"))

    private func makeModel(
        setup: AppPasswordSwitchRecorder, method: AccountAuthenticationMethod = .googleOAuth,
        methods: MethodBox? = nil
    ) -> AccountSetupViewModel {
        let box = methods ?? MethodBox(method)
        return AccountSetupViewModel(
            setup: setup, account: gmail, accounts: [gmail],
            accountAuthenticationProvider: { _ in AccountAuthenticationSummary(method: box.method, state: .ready) })
    }

    func testSwitchSendsTheNormalisedAppPasswordAndShowsTheAccountOnAnAppPassword() async {
        let setup = AppPasswordSwitchRecorder()
        let methods = MethodBox(.googleOAuth)
        setup.onSwitch = { methods.method = .password }
        let model = makeModel(setup: setup, methods: methods)
        XCTAssertTrue(model.canSwitchSelectedAccountToAppPassword)
        XCTAssertEqual(model.selectedAccountSignIn?.buttons.map(\.action), [.useAppPassword])

        model.imapPassword = "abcd efgh ijkl"
        XCTAssertTrue(model.isAppPasswordSwitchDisabled, "15 or fewer characters can't be an app password")
        model.imapPassword = "abcd efgh ijkl mnop"
        XCTAssertFalse(model.isAppPasswordSwitchDisabled)

        let switched = await model.switchSelectedAccountToAppPassword()

        XCTAssertTrue(switched)
        XCTAssertEqual(setup.switches, [.init(accountID: gmail.id, appPassword: "abcdefghijklmnop")])
        XCTAssertEqual(model.imapPassword, "")
        XCTAssertEqual(model.credentialSettingsMessageKind, .success)
        XCTAssertEqual(model.credentialSettingsMessage, "Gmail now connects with your app password.")
        XCTAssertFalse(model.isSavingAccountCredentials)
        XCTAssertFalse(model.isSelectedAccountGoogleOAuth)
        XCTAssertEqual(model.selectedAccountSignIn?.method, "Google app password")
        XCTAssertEqual(model.selectedAccountSignIn?.buttons.map(\.action), [.changePassword])
        XCTAssertFalse(model.canSwitchSelectedAccountToAppPassword)
    }

    func testAFailedSwitchKeepsTheDraftAndSaysWhy() async {
        let setup = AppPasswordSwitchRecorder()
        setup.failure = MailAuthenticationError.rejected
        let model = makeModel(setup: setup)
        model.imapPassword = "abcdefghijklmnop"

        let switched = await model.switchSelectedAccountToAppPassword()

        XCTAssertFalse(switched)
        XCTAssertEqual(model.imapPassword, "abcdefghijklmnop")
        XCTAssertEqual(model.credentialSettingsMessageKind, .warning)
        XCTAssertEqual(model.credentialSettingsMessage, GoogleAppPasswordSwitchFailure.rejected.message)
        XCTAssertTrue(model.isSelectedAccountGoogleOAuth)
    }

    func testAnInvalidAppPasswordNeverReachesTheService() async {
        let setup = AppPasswordSwitchRecorder()
        let model = makeModel(setup: setup)
        model.imapPassword = "too short"
        let switched = await model.switchSelectedAccountToAppPassword()
        XCTAssertFalse(switched)
        XCTAssertEqual(setup.switches, [])
        XCTAssertEqual(model.credentialSettingsMessage, "Enter the 16-character Google App Password.")
    }

    func testAPasswordAccountHasNoSwitch() async {
        let setup = AppPasswordSwitchRecorder()
        let model = makeModel(setup: setup, method: .password)
        XCTAssertFalse(model.canSwitchSelectedAccountToAppPassword)
        model.imapPassword = "abcdefghijklmnop"
        let switched = await model.switchSelectedAccountToAppPassword()
        XCTAssertFalse(switched)
        XCTAssertEqual(setup.switches, [])
    }

    /// The Mac's adapter sends the switch as its own foreground operation, with the app password only.
    func testTheMacAdapterSendsTheSwitchToTheService() async throws {
        let client = RuntimeServiceClientFake()
        let adapter = PlainpostServiceAccountSetupAdapter(serviceClient: client)
        try await adapter.switchGoogleAccountToAppPassword(accountID: gmail.id, appPassword: "abcdefghijklmnop")
        let sent = await client.snapshot()
        XCTAssertEqual(sent.foregroundOperationKinds, [.switchGoogleAccountToAppPassword])
    }
}

/// The switch itself, in the setup service the iPhone runs in-process and the Mac's service runs behind XPC. It is
/// the core's `UpdateAccount` with the app password (core-account-registry CR-6): the seeding registry stands in for
/// the core's login check and its write. Keeping the old records on a failed vault write is the core's (one
/// `UpdateAccount`), tested in the Go core.
final class GoogleAppPasswordSwitchServiceTests: XCTestCase {
    private let account = MailProviderProfile.gmail.makeGoogleAccount(displayName: "Ada", email: EmailAddress("ada@gmail.com"))
    private var imapKey: CredentialRecordKey { MailCredentialKeys.imapPassword(account.id) }
    private var smtpKey: CredentialRecordKey { MailCredentialKeys.smtpPassword(account.id) }
    private var refreshKey: CredentialRecordKey { MailCredentialKeys.googleRefreshToken(account.id) }

    private struct Fixture {
        let store: SQLiteMailStore
        let url: URL
        let vault: any CredentialVault
        let logins: SwitchLoginRecorder
        let registry: SeedingAccountRegistry
        let service: AccountSetupService

        func cleanup() {
            registry.uninstall()
            FileManager.default.removeSQLiteDatabase(at: url)
        }
    }

    private func makeFixture(
        method: AccountAuthenticationMethod = .googleOAuth, state: AccountAuthenticationState = .ready,
        failure: Error? = nil
    ) async throws -> Fixture {
        let url = SQLiteTestFiles.databaseURL("plainpost-app-password-switch")
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_\(account.id.rawValue)_inbox"), accountID: account.id, name: "INBOX",
                           path: "INBOX", specialUse: "\\Inbox"))
        try store.setAccountAuthentication(accountID: account.id, method: method, state: state)
        let vault = InMemoryCredentialVault()
        try await vault.store(Data("1//refresh".utf8), for: refreshKey)
        let logins = SwitchLoginRecorder(failure: failure)
        let registry = SeedingAccountRegistry.install(on: store, credentials: vault, check: logins.check)
        let service = AccountSetupService(store: store, credentials: vault)
        return Fixture(store: store, url: url, vault: vault, logins: logins, registry: registry, service: service)
    }

    func testSwitchIsOneUpdateAccountWithTheAppPassword() async throws {
        let fixture = try await makeFixture(state: .reauthorizationRequired)
        defer { fixture.cleanup() }

        try await fixture.service.switchGoogleAccountToAppPassword(accountID: account.id, appPassword: "abcd efgh ijkl mnop")

        XCTAssertEqual(fixture.logins.calls, [.init(host: "imap.gmail.com", username: "ada@gmail.com", password: "abcdefghijklmnop")])
        XCTAssertEqual(fixture.registry.calls, ["update \(account.id.rawValue)"])
        let authentication = try fixture.store.accountAuthentication(accountID: account.id)
        XCTAssertEqual(authentication.method, .password)
        XCTAssertEqual(authentication.state, .ready)
        let imap = try await fixture.vault.load(imapKey)
        let smtp = try await fixture.vault.load(smtpKey)
        XCTAssertEqual(imap, Data("abcdefghijklmnop".utf8))
        XCTAssertEqual(smtp, Data("abcdefghijklmnop".utf8))
        XCTAssertEqual(fixture.store.accounts.map(\.id), [account.id], "the account and its ID stay")
        let signedIn = await MailProviderSignIn.isStored(accountID: account.id, store: fixture.store, credentials: fixture.vault)
        XCTAssertTrue(signedIn)
    }

    /// The Sync Node's keep (#50, `NodeAccountMove.keepAppPassword`): an app password the Node took becomes this
    /// device's own sign-in for the account, as one `UpdateAccount`, so the Node-away fallback finds it.
    func testNodeKeepAppPasswordIsOneUpdateAccount() async throws {
        let fixture = try await makeFixture(state: .reauthorizationRequired)
        defer { fixture.cleanup() }

        let keep = NodeAccountMove.keepAppPassword(accountID: account.id) { [store = fixture.store] in store }
        try await keep("abcdefghijklmnop")

        XCTAssertEqual(fixture.registry.calls, ["update \(account.id.rawValue)"])
        let authentication = try fixture.store.accountAuthentication(accountID: account.id)
        XCTAssertEqual(authentication.method, .password)
        XCTAssertEqual(authentication.state, .ready)
        let imap = try await fixture.vault.load(imapKey)
        let smtp = try await fixture.vault.load(smtpKey)
        XCTAssertEqual(imap, Data("abcdefghijklmnop".utf8))
        XCTAssertEqual(smtp, Data("abcdefghijklmnop".utf8))
        let signedIn = try await MailProviderSignIn.wasSignedInHere(
            accountID: account.id, store: fixture.store, credentials: fixture.vault)
        XCTAssertTrue(signedIn, "the Node-away fallback finds this device's sign-in")
    }

    /// #102: a Gmail account this device knows only through its Sync Node has no servers here. The keep gives it
    /// Gmail's fixed servers with the password, as one `UpdateAccount` (the core takes a serverless account's servers
    /// only with its credentials), so the Node-away fallback has something to sync with. Without the servers the
    /// registry refuses, as the core does.
    func testNodeKeepGivesANodeOnlyGmailAccountGmailsServers() async throws {
        let url = SQLiteTestFiles.databaseURL("plainpost-node-only-keep")
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let nodeOnly = Account(id: AccountID("acc_node_only"), displayName: "Pat", email: EmailAddress("pat@gmail.com"),
                               imapHost: "", smtpHost: "")
        try store.cacheAccounts([nodeOnly])
        try store.setAccountAuthentication(accountID: nodeOnly.id, method: .password, state: .ready)
        let vault = InMemoryCredentialVault()
        let logins = SwitchLoginRecorder(failure: nil)
        let registry = SeedingAccountRegistry.install(on: store, credentials: vault, check: logins.check)
        defer { registry.uninstall() }

        do {
            try await AccountSetupService.replaceCredentials(
                accountID: nodeOnly.id, imapPassword: "abcdefghijklmnop", smtpPassword: "abcdefghijklmnop", store: store)
            XCTFail("a serverless account took credentials alone")
        } catch {}
        XCTAssertEqual(logins.calls, [], "refused before any login")

        let keep = NodeAccountMove.keepAppPassword(accountID: nodeOnly.id) { store }
        try await keep("abcd efgh ijkl mnop")

        XCTAssertEqual(logins.calls, [.init(host: "imap.gmail.com", username: "pat@gmail.com", password: "abcdefghijklmnop")])
        let kept = try XCTUnwrap(store.readAccounts().first { $0.id == nodeOnly.id })
        XCTAssertEqual(kept.imapHost, "imap.gmail.com")
        XCTAssertEqual(kept.imapPort, 993)
        XCTAssertEqual(kept.smtpHost, "smtp.gmail.com")
        XCTAssertEqual(kept.smtpPort, 587)
        let imap = try await vault.load(MailCredentialKeys.imapPassword(nodeOnly.id))
        XCTAssertEqual(imap, Data("abcdefghijklmnop".utf8))
        let signedIn = try await MailProviderSignIn.wasSignedInHere(accountID: nodeOnly.id, store: store, credentials: vault)
        XCTAssertTrue(signedIn, "the Node-away fallback finds this device's sign-in")
    }

    func testARejectedAppPasswordChangesNothing() async throws {
        for failure in [IMAPClientError.authenticationFailed as Error, SMTPClientError.authenticationFailed as Error] {
            let fixture = try await makeFixture(failure: failure)
            defer { fixture.cleanup() }

            do {
                try await fixture.service.switchGoogleAccountToAppPassword(accountID: account.id, appPassword: "abcdefghijklmnop")
                XCTFail("an app password Gmail refused was installed")
            } catch {
                XCTAssertEqual(GoogleAppPasswordSwitchFailure(error: error), .rejected, "\(error)")
            }

            try await assertStillSignedInWithGoogle(fixture)
        }
    }

    /// The iPhone starts the account's mail pass once it switched (the Mac's service does on its side), and not
    /// after a switch that failed.
    func testTheIPhoneStartsASyncAfterASwitch() async throws {
        let fixture = try await makeFixture()
        defer { fixture.cleanup() }
        let synced = InstallRecorder()
        let handler = IOSDirectGoogleAccountSetupHandler(
            service: fixture.service, tokens: nil, syncAfterSwitch: { await synced.record($0) })

        do {
            try await handler.switchGoogleAccountToAppPassword(accountID: account.id, appPassword: "short")
            XCTFail("a malformed app password switched")
        } catch GoogleAppPasswordSwitchFailure.invalidAppPassword {}
        let none = await synced.accountIDs
        XCTAssertEqual(none, [])

        try await handler.switchGoogleAccountToAppPassword(accountID: account.id, appPassword: "abcdefghijklmnop")
        let once = await synced.accountIDs
        XCTAssertEqual(once, [account.id])
    }

    func testTheSwitchRefusesAccountsItIsNotFor() async throws {
        let fixture = try await makeFixture(method: .password)
        defer { fixture.cleanup() }
        do {
            try await fixture.service.switchGoogleAccountToAppPassword(accountID: account.id, appPassword: "abcdefghijklmnop")
            XCTFail("a password account switched again")
        } catch GoogleAppPasswordSwitchFailure.alreadyAppPassword {}

        let other = Account(id: AccountID("acc2_other"), displayName: "Ada", email: EmailAddress("ada@example.com"),
                            imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        try fixture.store.cacheAccounts([other])
        try fixture.store.setAccountAuthentication(accountID: other.id, method: .googleOAuth, state: .ready)
        do {
            try await fixture.service.switchGoogleAccountToAppPassword(accountID: other.id, appPassword: "abcdefghijklmnop")
            XCTFail("a non-Gmail account took a Google app password")
        } catch GoogleAppPasswordSwitchFailure.notGmail {}

        let google = try await makeFixture()
        defer { google.cleanup() }
        do {
            try await google.service.switchGoogleAccountToAppPassword(accountID: account.id, appPassword: "abcd")
            XCTFail("a 4-character app password was accepted")
        } catch GoogleAppPasswordSwitchFailure.invalidAppPassword {}
        XCTAssertEqual(google.logins.calls, [], "a malformed app password never reaches Gmail")
        XCTAssertEqual(google.registry.calls, [])
        XCTAssertEqual(fixture.logins.calls, [])
        XCTAssertEqual(fixture.registry.calls, [])
    }

    /// The iPhone's setup handler forwards the switch to the service (here without a mail core, so the service
    /// stops at "Mail can't start" instead of refusing the switch as unsupported).
    func testTheIPhoneSetupHandlerForwardsTheSwitch() async throws {
        let fixture = try await makeFixture()
        defer { fixture.cleanup() }
        fixture.registry.uninstall()
        let dependencies = IOSLocalMailRuntimeDependencies(credentials: fixture.vault)
        let handler = dependencies.makeAccountSetupHandler(
            store: fixture.store, inboxSyncOrchestrator: NoInboxSync())
        do {
            try await handler.switchGoogleAccountToAppPassword(accountID: account.id, appPassword: "abcdefghijklmnop")
            XCTFail("the switch ran without a mail core")
        } catch PlainpostError.validationFailed(let message) {
            XCTAssertTrue(message.hasPrefix("Mail can't start"), message)
        }
        try await assertStillSignedInWithGoogle(fixture)
    }

    private func assertStillSignedInWithGoogle(_ fixture: Fixture, file: StaticString = #filePath, line: UInt = #line) async throws {
        XCTAssertEqual(try fixture.store.accountAuthentication(accountID: account.id).method, .googleOAuth, file: file, line: line)
        let imap = try await fixture.vault.load(imapKey)
        let smtp = try await fixture.vault.load(smtpKey)
        let refresh = try await fixture.vault.load(refreshKey)
        XCTAssertNil(imap, file: file, line: line)
        XCTAssertNil(smtp, file: file, line: line)
        XCTAssertEqual(refresh, Data("1//refresh".utf8), file: file, line: line)
    }
}

// MARK: Doubles

private final class MethodBox: @unchecked Sendable {
    var method: AccountAuthenticationMethod
    init(_ method: AccountAuthenticationMethod) { self.method = method }
}

private final class AppPasswordSwitchRecorder: AccountSetupHandling, @unchecked Sendable {
    struct Switch: Equatable { let accountID: AccountID; let appPassword: String }
    private(set) var switches: [Switch] = []
    var failure: Error?
    var onSwitch: () -> Void = {}

    func addAccount(
        _ request: AccountSetupRequest, progress: @escaping @Sendable (AccountSetupProgress) async -> Void
    ) async throws -> AccountSetupResult { throw AccountSetupHandlingError.unsupported }

    func syncInbox(
        for account: Account, progress: @escaping @Sendable (IMAPSyncProgress) async -> Void
    ) async throws -> IMAPSyncResult { IMAPSyncResult(syncedMessageCount: 0) }

    func switchGoogleAccountToAppPassword(accountID: AccountID, appPassword: String) async throws {
        switches.append(Switch(accountID: accountID, appPassword: appPassword))
        if let failure { throw failure }
        onSwitch()
    }
}

/// The seeding registry's login check: records each app password it was asked to check and refuses with `failure`.
private final class SwitchLoginRecorder: @unchecked Sendable {
    struct Call: Equatable { let host: String; let username: String; let password: String }
    private let lock = NSLock()
    private var storage: [Call] = []
    private let failure: Error?
    init(failure: Error?) { self.failure = failure }
    var calls: [Call] { lock.withLock { storage } }
    var check: SeedingAccountRegistry.Check {
        { [self] servers, username, credentials in
            guard case .password(let password) = credentials else { throw MailAuthenticationError.mechanismUnavailable }
            lock.withLock { storage.append(Call(host: servers.imap.host, username: username, password: password.imapPassword)) }
            if let failure { throw failure }
        }
    }
}

private actor InstallRecorder {
    private(set) var accountIDs: [AccountID] = []
    func record(_ accountID: AccountID) { accountIDs.append(accountID) }
}

private struct NoInboxSync: AccountInboxSyncOrchestrating {
    func syncInbox(for account: Account, reason: AccountInboxSyncReason) async throws -> IMAPSyncResult {
        IMAPSyncResult(syncedMessageCount: 0)
    }
}

#if os(iOS)
import SwiftUI
import UIKit

/// The owner's screenshot: "Google account | Sign-in isn't available in this build" squeezed into one iPhone row.
/// The row now fits a phone's grouped-form width with its state and button on lines of their own.
@MainActor
final class AccountSignInRowPhoneLayoutTests: XCTestCase {
    func testEveryRowFitsAPhoneWidth() {
        let rows: [AccountSignInPresentation] = [
            AccountSignInPresenter.presentation(provider: .gmail, method: .googleOAuth, state: .ready, microsoftSignInAvailable: false),
            AccountSignInPresenter.presentation(provider: .gmail, method: .googleOAuth, state: .reauthorizationRequired, microsoftSignInAvailable: false),
            AccountSignInPresenter.presentation(provider: .gmail, method: .password, state: .ready, microsoftSignInAvailable: false),
            AccountSignInPresenter.presentation(provider: .microsoft, method: .microsoftOAuth, state: .ready, microsoftSignInAvailable: true,
                                                isSigningIn: true),
            AccountSignInPresenter.presentation(provider: .other, method: .password, state: .reauthorizationRequired, microsoftSignInAvailable: false),
        ]
        // The width a grouped form row's content has on an iPhone.
        let width: CGFloat = 330
        for row in rows {
            let hosting = UIHostingController(rootView: AccountSignInRow(presentation: row, perform: { _ in }))
            let size = hosting.sizeThatFits(in: CGSize(width: width, height: .greatestFiniteMagnitude))
            XCTAssertLessThanOrEqual(size.width, width + 0.5, "\(row.method) overflows the row")
            // The label line, a few lines of state at most, the button: never a column of words.
            XCTAssertLessThan(size.height, 190, "\(row.method): \(size)")
        }
    }
}
#endif
