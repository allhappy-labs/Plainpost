import XCTest
import PlainpostCoreBridge
@testable import PlainpostAccounts
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes
import PlainpostRuntimeTestSupport
import PlainpostSecrets
import PlainpostTestSupport
import GRDB

/// Account setup through the core's registry calls (core-account-registry CR-6): adding an account is `AddAccount`
/// (the core checks the IMAP and SMTP logins, puts the credentials into the vault once and writes the account), new
/// passwords are `UpdateAccount`. The core's calls are stood in for by `SeedingAccountRegistry` on a seeding store;
/// the iPhone's real writer core runs them in `IOSDirectMailLifecycleTests`. Swift no longer writes or rolls back
/// vault records itself, so the tests of that rollback went with it (the core's `putSecrets` runs after the check).
final class AccountSetupFlowTests: XCTestCase {
    override func setUp() {
        super.setUp()
        // Sends go through the process's core (ProviderTransportRuntime).
        PlainpostCoreRuntime.startForTesting()
    }

    func testICloudProviderUsesFullAddressAndOneAppSpecificPassword() {
        let request = MailProviderProfile.icloud.makeRequest(
            displayName: "Personal",
            email: EmailAddress("person@icloud.com"),
            appPassword: "abcd efgh ijkl mnop"
        )

        XCTAssertEqual(request.imapHost, "imap.mail.me.com")
        XCTAssertEqual(request.imapPort, 993)
        XCTAssertEqual(request.smtpHost, "smtp.mail.me.com")
        XCTAssertEqual(request.smtpPort, 587)
        XCTAssertEqual(request.username, "person@icloud.com")
        XCTAssertEqual(request.imapPassword, "abcdefghijklmnop")
        XCTAssertEqual(request.smtpPassword, request.imapPassword)
        XCTAssertFalse(MailProviderProfile.icloud.storesSentMessagesAutomatically(for: Account(
            id: AccountID("acc_icloud"), displayName: "Personal",
            email: EmailAddress("person@icloud.com"),
            imapHost: request.imapHost, smtpHost: request.smtpHost
        )))
    }

    func testICloudDirectSetupPublishesReopenableAccountAndBothCredentialRecords() async throws {
        let fixture = try AccountSetupFixture(publishDirectMailSource: true)
        defer { fixture.cleanup() }
        let request = MailProviderProfile.icloud.makeRequest(
            displayName: "Personal", email: EmailAddress("person@icloud.com"),
            appPassword: "abcd efgh ijkl mnop"
        )

        let result = try await fixture.service.addAccount(request)
        let reopened = try SQLiteMailStore(path: fixture.dbURL.path)
        try reopened.migrate()
        XCTAssertEqual(reopened.accounts, [result.account])
        XCTAssertEqual(reopened.accounts.first?.username, "person@icloud.com")
        XCTAssertEqual(try reopened.explicitMailSource(accountID: result.account.id)?.kind, .direct)
        let imapKey = CredentialRecordKey(rawValue: "account:\(result.account.id.rawValue):imap-password")
        let smtpKey = CredentialRecordKey(rawValue: "account:\(result.account.id.rawValue):smtp-password")
        let storedIMAP = try await fixture.credentials.load(imapKey)
        let storedSMTP = try await fixture.credentials.load(smtpKey)
        XCTAssertEqual(storedIMAP, Data("abcdefghijklmnop".utf8))
        XCTAssertEqual(storedSMTP, Data("abcdefghijklmnop".utf8))
    }

    func testICloudCredentialReplacementRequiresSameAppSpecificPassword() async throws {
        let account = Account(
            id: AccountID("acc_icloud"), displayName: "Personal", email: EmailAddress("person@icloud.com"),
            imapHost: "imap.mail.me.com", smtpHost: "smtp.mail.me.com"
        )
        let fixture = try await CredentialReplacementFixture(account: account)
        defer { fixture.cleanup() }

        await XCTAssertThrowsErrorAsync {
            try await fixture.service.replaceCredentials(
                accountID: account.id, imapPassword: "first", smtpPassword: "different"
            )
        }
        let previousIMAP = try await fixture.credentials.load(fixture.imapKey)
        let previousSMTP = try await fixture.credentials.load(fixture.smtpKey)
        XCTAssertEqual(previousIMAP, Data("old-imap".utf8))
        XCTAssertEqual(previousSMTP, Data("old-smtp".utf8))

        try await fixture.service.replaceCredentials(
            accountID: account.id, imapPassword: "abcd efgh", smtpPassword: "abcd\tefgh"
        )
        let storedIMAP = try await fixture.credentials.load(fixture.imapKey)
        let storedSMTP = try await fixture.credentials.load(fixture.smtpKey)
        XCTAssertEqual(storedIMAP, Data("abcdefgh".utf8))
        XCTAssertEqual(storedSMTP, Data("abcdefgh".utf8))
    }

    func testGmailProviderBuildsResolvedRequestFromOneAppPassword() {
        let request = MailProviderProfile.gmail.makeRequest(
            displayName: "Work",
            email: EmailAddress("person@company.example"),
            appPassword: "abcd efgh ijkl mnop"
        )

        XCTAssertEqual(request.displayName, "Work")
        XCTAssertEqual(request.email, EmailAddress("person@company.example"))
        XCTAssertEqual(request.imapHost, "imap.gmail.com")
        XCTAssertEqual(request.imapPort, 993)
        XCTAssertEqual(request.smtpHost, "smtp.gmail.com")
        XCTAssertEqual(request.smtpPort, 587)
        XCTAssertEqual(request.username, "person@company.example")
        XCTAssertEqual(request.sentMailbox, "[Gmail]/Sent Mail")
        XCTAssertEqual(request.imapPassword, "abcdefghijklmnop")
        XCTAssertEqual(request.smtpPassword, "abcdefghijklmnop")
    }

    func testGmailProviderNormalizesAllWhitespaceInAppPassword() {
        XCTAssertEqual(
            MailProviderProfile.gmail.normalizedAppPassword("abcd\tefgh\nijkl mnop"),
            "abcdefghijklmnop"
        )
    }

    func testGmailProviderRecognizesServerManagedSentCopies() {
        let gmail = Account(
            id: AccountID("acc_gmail"),
            displayName: "Gmail",
            email: EmailAddress("me@gmail.com"),
            imapHost: "imap.gmail.com",
            smtpHost: "SMTP.GMAIL.COM"
        )
        let custom = Account(
            id: AccountID("acc_custom"),
            displayName: "Custom",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )

        XCTAssertTrue(MailProviderProfile.gmail.storesSentMessagesAutomatically(for: gmail))
        XCTAssertFalse(MailProviderProfile.gmail.storesSentMessagesAutomatically(for: custom))
    }

    func testAccountSetupRequestDefaultsMissingUsernameToEmail() {
        let request = AccountSetupRequest(
            displayName: "Personal",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            imapPort: 993,
            smtpHost: "smtp.example.com",
            smtpPort: 587,
            imapPassword: "imap-secret",
            smtpPassword: "smtp-secret"
        )

        XCTAssertEqual(request.username, "me@example.com")
    }

    func testAccountSetupRequestDefaultsMissingSentMailboxToSent() {
        let request = AccountSetupRequest(
            displayName: "Personal",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            imapPort: 993,
            smtpHost: "smtp.example.com",
            smtpPort: 587,
            imapPassword: "imap-secret",
            smtpPassword: "smtp-secret"
        )

        XCTAssertEqual(request.sentMailbox, "Sent")
    }

    func testAddsVerifiedAccountToSQLiteAndVaultWithoutPlaintextSecrets() async throws {
        let fixture = try AccountSetupFixture()
        defer { fixture.cleanup() }
        let imapPort: UInt16 = 1143
        let request = AccountSetupRequest(
            displayName: "Personal", email: EmailAddress("me@example.com"),
            imapHost: "127.0.0.1", imapPort: imapPort, smtpHost: "127.0.0.1", smtpPort: 2525,
            username: "me@example.com", imapPassword: "imap-secret", smtpPassword: "smtp-secret")

        let result = try await fixture.service.addAccount(request)

        XCTAssertEqual(result.account.id, AccountID.stableAccountID(email: EmailAddress("me@example.com"), scope: .personal))
        XCTAssertTrue(result.imapVerified)
        XCTAssertTrue(result.smtpVerified)
        let reloaded = try SQLiteMailStore(path: fixture.dbURL.path)
        try reloaded.migrate()
        XCTAssertEqual(reloaded.accounts, [result.account])
        XCTAssertEqual(reloaded.accounts[0].imapPort, imapPort)
        XCTAssertEqual(reloaded.accounts[0].smtpPort, 2525)
        XCTAssertEqual(fixture.checks.logins, [.init(
            imapHost: "127.0.0.1", imapPort: Int(imapPort), smtpHost: "127.0.0.1", smtpPort: 2525,
            username: "me@example.com", credentials: .password(.init(imapPassword: "imap-secret", smtpPassword: "smtp-secret")))])
        XCTAssertEqual(fixture.syncer.reasons, [.accountSetup])
        XCTAssertEqual(reloaded.mailboxes.map(\.path), ["INBOX"])
        XCTAssertEqual(try reloaded.accountAuthentication(accountID: result.account.id).method, .password)
        XCTAssertEqual(try reloaded.accountAuthentication(accountID: result.account.id).state, .ready)

        let storedIMAP = try await fixture.credentials.load(MailCredentialKeys.imapPassword(result.account.id))
        let storedSMTP = try await fixture.credentials.load(MailCredentialKeys.smtpPassword(result.account.id))
        XCTAssertEqual(storedIMAP, Data("imap-secret".utf8))
        XCTAssertEqual(storedSMTP, Data("smtp-secret".utf8))

        for file in [fixture.dbURL.path, try XCTUnwrap(fixture.store.coreStorePath)] {
            let text = String(decoding: try Data(contentsOf: URL(fileURLWithPath: file)), as: UTF8.self)
            XCTAssertFalse(text.contains("imap-secret"), file)
            XCTAssertFalse(text.contains("smtp-secret"), file)
        }
    }

    /// Setup is the core's `AddAccount` with the typed login, then the first sync. Setup sends no verification
    /// message any more: the core checks the SMTP login itself (`ProbeSMTP`).
    func testAccountSetupIsTheCoresAddAccountThenTheFirstSync() async throws {
        let fixture = try AccountSetupFixture()
        defer { fixture.cleanup() }

        let result = try await fixture.service.addAccount(fixture.request)

        XCTAssertTrue(result.imapVerified)
        XCTAssertTrue(result.smtpVerified)
        XCTAssertEqual(fixture.checks.logins.map(\.username), ["custom-login"])
        XCTAssertEqual(fixture.registry.calls, ["add \(result.account.id.rawValue)"])
        XCTAssertNil(fixture.smtp.data, "no self-send")
        XCTAssertEqual(fixture.syncer.reasons, [.accountSetup])
    }

    /// A refused login (the core's check) adds nothing and starts no sync.
    func testARefusedLoginAddsNothing() async throws {
        let fixture = try AccountSetupFixture(publishDirectMailSource: true, refuse: true)
        defer { fixture.cleanup() }

        await XCTAssertThrowsErrorAsync { _ = try await fixture.service.addAccount(fixture.request) }

        XCTAssertTrue(fixture.store.accounts.isEmpty)
        XCTAssertTrue(fixture.syncer.reasons.isEmpty)
        let stored = try await fixture.credentials.load(MailCredentialKeys.imapPassword(
            AccountID.stableAccountID(email: EmailAddress("me@example.com"), scope: .personal)))
        XCTAssertNil(stored)
    }

    /// Without the mail core (no IMAP check) setup refuses before storing anything.
    func testAccountSetupWithoutTheMailCoreRefusesBeforeAnyChange() async throws {
        let dbURL = SQLiteTestFiles.databaseURL("plainpost-account")
        defer { FileManager.default.removeSQLiteDatabase(at: dbURL) }
        let credentials = InMemoryCredentialVault()
        let store = try SQLiteMailStore(path: dbURL.path)
        let service = AccountSetupService(store: store, credentials: credentials)
        let fixture = try AccountSetupFixture()
        defer { fixture.cleanup() }

        await XCTAssertThrowsErrorAsync { _ = try await service.addAccount(fixture.request) }

        try store.migrate()
        XCTAssertTrue(store.accounts.isEmpty)
        let stored = try await credentials.load(CredentialRecordKey(rawValue: "account:\(AccountID.stableAccountID(email: EmailAddress("me@example.com"), scope: .personal).rawValue):imap-password"))
        XCTAssertNil(stored)
    }

    func testDirectSetupPublishesPasswordAuthenticationWithoutSeparateAuthWrite() async throws {
        let fixture = try AccountSetupFixture(publishDirectMailSource: true)
        defer { fixture.cleanup() }
        try fixture.store.migrate()
        // The app DB has no authentication table to write (CR-10): the sign-in method is the registry's.
        let tables = try await fixture.store.databasePool.read { try String.fetchAll($0, sql: "SELECT name FROM main.sqlite_master WHERE name = 'account_authentication'") }
        XCTAssertEqual(tables, [])

        let result = try await fixture.service.addAccount(fixture.request)

        XCTAssertEqual(fixture.store.accounts.map(\.id), [result.account.id])
        XCTAssertEqual(fixture.store.mailboxes.map(\.path), ["INBOX"])
        XCTAssertEqual(try fixture.store.accountAuthentication(accountID: result.account.id).method, .password)
        XCTAssertEqual(try fixture.store.explicitMailSource(accountID: result.account.id)?.kind, .direct)
        XCTAssertEqual(fixture.syncer.reasons, [.accountSetup])
    }

    func testGmailProviderMatchesCanonicalEndpointsCaseInsensitively() {
        let gmail = Account(
            id: AccountID("acc_gmail"),
            displayName: "Gmail",
            email: EmailAddress("me@custom-domain.example"),
            imapHost: "IMAP.GMAIL.COM",
            smtpHost: "smtp.Gmail.com"
        )
        let customIMAP = Account(
            id: AccountID("acc_custom_imap"),
            displayName: "Custom IMAP",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            smtpHost: "smtp.gmail.com"
        )
        let customSMTP = Account(
            id: AccountID("acc_custom_smtp"),
            displayName: "Custom SMTP",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.gmail.com",
            smtpHost: "smtp.example.com"
        )

        XCTAssertTrue(MailProviderProfile.gmail.matches(gmail))
        XCTAssertFalse(MailProviderProfile.gmail.matches(customIMAP))
        XCTAssertFalse(MailProviderProfile.gmail.matches(customSMTP))
    }

    func testReplacementNormalizesMatchingGmailAppPasswordsBeforeStoring() async throws {
        let fixture = try await CredentialReplacementFixture(account: CredentialReplacementFixture.gmail)
        defer { fixture.cleanup() }

        try await fixture.service.replaceCredentials(
            accountID: fixture.account.id,
            imapPassword: "abcd efgh\nijkl mnop",
            smtpPassword: "abcd\tefgh ijkl mnop"
        )

        let storedIMAP = try await fixture.credentials.load(fixture.imapKey)
        let storedSMTP = try await fixture.credentials.load(fixture.smtpKey)
        XCTAssertEqual(storedIMAP, Data("abcdefghijklmnop".utf8))
        XCTAssertEqual(storedSMTP, Data("abcdefghijklmnop".utf8))
    }

    func testReplacementRejectsInvalidLengthGmailPasswordsWithoutMutatingCredentials() async throws {
        for replacement in ["abcdefghijklmno", "abcdefghijklmnopq"] {
            let imapKey = CredentialRecordKey(rawValue: "account:acc_gmail:imap-password")
            let smtpKey = CredentialRecordKey(rawValue: "account:acc_gmail:smtp-password")
            let credentials = FaultingCredentialVault(
                initial: [
                    imapKey: Data("old-imap".utf8),
                    smtpKey: Data("old-smtp".utf8),
                ],
                failingStoreCall: .max
            )
            let fixture = try await CredentialReplacementFixture(
                account: CredentialReplacementFixture.gmail,
                credentials: credentials,
                seedMissingCredentials: false
            )
            defer { fixture.cleanup() }

            await XCTAssertThrowsErrorAsync {
                try await fixture.service.replaceCredentials(
                    accountID: fixture.account.id,
                    imapPassword: replacement,
                    smtpPassword: replacement
                )
            }

            let operations = await credentials.recordedOperations()
            XCTAssertTrue(
                operations.isEmpty,
                "Invalid Gmail credentials must be rejected before vault access."
            )
            let storedIMAP = try await credentials.load(imapKey)
            let storedSMTP = try await credentials.load(smtpKey)
            XCTAssertEqual(storedIMAP, Data("old-imap".utf8))
            XCTAssertEqual(storedSMTP, Data("old-smtp".utf8))
        }
    }

    func testReplacementRejectsDifferingNormalizedGmailPasswordsWithoutMutatingCredentials() async throws {
        let imapKey = CredentialRecordKey(rawValue: "account:acc_gmail:imap-password")
        let smtpKey = CredentialRecordKey(rawValue: "account:acc_gmail:smtp-password")
        let credentials = FaultingCredentialVault(
            initial: [
                imapKey: Data("old-imap".utf8),
                smtpKey: Data("old-smtp".utf8),
            ],
            failingStoreCall: .max
        )
        let fixture = try await CredentialReplacementFixture(
            account: CredentialReplacementFixture.gmail,
            credentials: credentials,
            seedMissingCredentials: false
        )
        defer { fixture.cleanup() }

        await XCTAssertThrowsErrorAsync {
            try await fixture.service.replaceCredentials(
                accountID: fixture.account.id,
                imapPassword: "abcd efgh ijkl mnop",
                smtpPassword: "abcd efgh ijkl mnox"
            )
        }

        let operations = await credentials.recordedOperations()
        XCTAssertTrue(
            operations.isEmpty,
            "Differing Gmail credentials must be rejected before vault access."
        )
        let storedIMAP = try await credentials.load(imapKey)
        let storedSMTP = try await credentials.load(smtpKey)
        XCTAssertEqual(storedIMAP, Data("old-imap".utf8))
        XCTAssertEqual(storedSMTP, Data("old-smtp".utf8))
    }

    func testReplacementPreservesNonGmailWhitespaceExactly() async throws {
        let fixture = try await CredentialReplacementFixture(account: CredentialReplacementFixture.custom)
        defer { fixture.cleanup() }

        try await fixture.service.replaceCredentials(
            accountID: fixture.account.id,
            imapPassword: "imap secret\nwith tab\t",
            smtpPassword: "smtp secret with spaces"
        )

        let storedIMAP = try await fixture.credentials.load(fixture.imapKey)
        let storedSMTP = try await fixture.credentials.load(fixture.smtpKey)
        XCTAssertEqual(storedIMAP, Data("imap secret\nwith tab\t".utf8))
        XCTAssertEqual(storedSMTP, Data("smtp secret with spaces".utf8))
    }

    func testPasswordReplacementRefusesMicrosoftAccountsWithoutMutatingCredentials() async throws {
        let fixture = try await CredentialReplacementFixture(account: CredentialReplacementFixture.custom)
        defer { fixture.cleanup() }
        try fixture.store.setAccountAuthentication(accountID: fixture.account.id, method: .microsoftOAuth, state: .ready)
        let beforeIMAP = try await fixture.credentials.load(fixture.imapKey)

        do {
            try await fixture.service.replaceCredentials(
                accountID: fixture.account.id, imapPassword: "new-imap", smtpPassword: "new-smtp")
            XCTFail("a Microsoft account accepted a password replacement")
        } catch PlainpostError.validationFailed(let message) {
            XCTAssertEqual(message, "This account signs in with Microsoft. Use Sign in again instead of a password.")
        }

        let afterIMAP = try await fixture.credentials.load(fixture.imapKey)
        XCTAssertEqual(afterIMAP, beforeIMAP)
        XCTAssertEqual(fixture.registry.calls, [], "the core was never asked")
        XCTAssertEqual(try fixture.store.accountAuthentication(accountID: fixture.account.id).method, .microsoftOAuth)
    }

    /// A Gmail account signed in with Google before the cutover moves to an app password (#50): `UpdateAccount`
    /// with the password makes it a password account.
    func testPasswordReplacementMovesAGoogleSignedInGmailAccountToAnAppPassword() async throws {
        let fixture = try await CredentialReplacementFixture(account: CredentialReplacementFixture.gmail)
        defer { fixture.cleanup() }
        try fixture.store.setAccountAuthentication(accountID: fixture.account.id, method: .googleOAuth, state: .ready)

        try await fixture.service.replaceCredentials(
            accountID: fixture.account.id, imapPassword: "abcd efgh ijkl mnop", smtpPassword: "abcdefghijklmnop")

        XCTAssertEqual(try fixture.store.accountAuthentication(accountID: fixture.account.id).method, .password)
        let storedIMAP = try await fixture.credentials.load(fixture.imapKey)
        XCTAssertEqual(storedIMAP, Data("abcdefghijklmnop".utf8))
    }

    func testPasswordReplacementClearsSignInAgainForAPasswordAccount() async throws {
        let fixture = try await CredentialReplacementFixture(account: CredentialReplacementFixture.custom)
        defer { fixture.cleanup() }
        // "Start Over with Saved Sign-ins" asks a password account to sign in again.
        try fixture.store.setAccountAuthentication(
            accountID: fixture.account.id, method: .password, state: .reauthorizationRequired)

        try await fixture.service.replaceCredentials(
            accountID: fixture.account.id, imapPassword: "new-imap", smtpPassword: "new-smtp")

        let authentication = try fixture.store.accountAuthentication(accountID: fixture.account.id)
        XCTAssertEqual(authentication.method, .password)
        XCTAssertEqual(authentication.state, .ready)
        XCTAssertEqual(try fixture.store.reauthorizationRequiredAccountIDs(), [])
    }

    func testDeleteAccountRoutesThroughSemanticVaultDeletion() async throws {
        let fixture = try await CredentialReplacementFixture(
            account: CredentialReplacementFixture.custom
        )
        defer { fixture.cleanup() }

        try await fixture.service.deleteAccount(accountID: fixture.account.id)

        XCTAssertFalse(fixture.store.accounts.contains { $0.id == fixture.account.id })
        let deletedIMAP = try await fixture.credentials.load(fixture.imapKey)
        let deletedSMTP = try await fixture.credentials.load(fixture.smtpKey)
        XCTAssertNil(deletedIMAP)
        XCTAssertNil(deletedSMTP)
    }
}

private enum FaultingCredentialVaultError: Error, Equatable {
    case injectedSecondStore
    case injectedRemove
}

private enum CredentialVaultOperation: Equatable, Sendable {
    case load(CredentialRecordKey)
    case store(CredentialRecordKey)
    case remove(CredentialRecordKey)
    case loadOrCreate([CredentialRecordKey])
}

private actor FaultingCredentialVault: CredentialVault {
    private var values: [CredentialRecordKey: Data]
    private let failingStoreCall: Int
    private let failingRemoveKey: CredentialRecordKey?
    private var storeCallCount = 0
    private var operations: [CredentialVaultOperation] = []

    init(
        initial: [CredentialRecordKey: Data],
        failingStoreCall: Int,
        failingRemoveKey: CredentialRecordKey? = nil
    ) {
        values = initial
        self.failingStoreCall = failingStoreCall
        self.failingRemoveKey = failingRemoveKey
    }

    func store(_ secret: Data, for key: CredentialRecordKey) throws {
        operations.append(.store(key))
        storeCallCount += 1
        if storeCallCount == failingStoreCall {
            throw FaultingCredentialVaultError.injectedSecondStore
        }
        values[key] = secret
    }

    func load(_ key: CredentialRecordKey) throws -> Data? {
        operations.append(.load(key))
        return values[key]
    }

    func remove(_ key: CredentialRecordKey) throws {
        operations.append(.remove(key))
        if key == failingRemoveKey {
            throw FaultingCredentialVaultError.injectedRemove
        }
        values.removeValue(forKey: key)
    }

    func loadOrCreate(
        _ keys: [CredentialRecordKey],
        create: @escaping @Sendable () throws -> [Data]
    ) throws -> [Data?] {
        operations.append(.loadOrCreate(keys))
        let current = keys.map { values[$0] }
        guard current.allSatisfy({ $0 == nil }) else { return current }
        let created = try create()
        guard created.count == keys.count else {
            throw CredentialVaultError.ciphertextInvalid
        }
        for (key, value) in zip(keys, created) { values[key] = value }
        return created.map(Optional.some)
    }

    func recordedOperations() -> [CredentialVaultOperation] {
        operations
    }

    func resetRecordedOperations() {
        operations.removeAll(keepingCapacity: true)
    }
}

private func XCTAssertThrowsErrorAsync(
    _ expression: () async throws -> Void,
    file: StaticString = #filePath,
    line: UInt = #line
) async {
    do {
        try await expression()
        XCTFail("Expected an error.", file: file, line: line)
    } catch {
        // Expected.
    }
}

private final class VerificationDeliveryRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var storedData: String?

    var data: String? {
        lock.lock()
        defer { lock.unlock() }
        return storedData
    }

    func record(_ data: String) {
        lock.lock()
        storedData = data
        lock.unlock()
    }
}

private final class RecordingVerificationSMTPClient: SMTPClientProtocol, @unchecked Sendable {
    private let recorder: VerificationDeliveryRecorder

    init(recorder: VerificationDeliveryRecorder) {
        self.recorder = recorder
    }

    var data: String? { recorder.data }

    func send(
        username: String,
        password: String,
        from: EmailAddress,
        to recipients: [EmailAddress],
        data: String
    ) async throws {
        recorder.record(data)
    }
}

private final class CredentialReplacementFixture {
    static let gmail = Account(
        id: AccountID("acc_gmail"),
        displayName: "Gmail",
        email: EmailAddress("me@gmail.com"),
        imapHost: "imap.gmail.com",
        smtpHost: "smtp.gmail.com"
    )
    static let custom = Account(
        id: AccountID("acc_custom"),
        displayName: "Custom",
        email: EmailAddress("me@example.com"),
        imapHost: "imap.example.com",
        smtpHost: "smtp.example.com"
    )

    let dbURL: URL
    let account: Account
    let credentials: any CredentialVault
    let store: SQLiteMailStore
    let service: AccountSetupService
    let registry: SeedingAccountRegistry
    let imapKey: CredentialRecordKey
    let smtpKey: CredentialRecordKey

    init(
        account: Account,
        credentials: any CredentialVault = InMemoryCredentialVault(),
        seedMissingCredentials: Bool = true
    ) async throws {
        dbURL = SQLiteTestFiles.databaseURL("plainpost-credential-replacement")
        self.account = account
        self.credentials = credentials
        store = try SQLiteMailStore(path: dbURL.path)
        imapKey = CredentialRecordKey(rawValue: "account:\(account.id.rawValue):imap-password")
        smtpKey = CredentialRecordKey(rawValue: "account:\(account.id.rawValue):smtp-password")

        try store.migrate()
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(
                id: MailboxID("mbx_\(account.id.rawValue)_inbox"),
                accountID: account.id,
                name: "INBOX",
                path: "INBOX",
                specialUse: "\\Inbox"
            )
        )
        if seedMissingCredentials {
            if try await credentials.load(imapKey) == nil {
                try await credentials.store(Data("old-imap".utf8), for: imapKey)
            }
            if try await credentials.load(smtpKey) == nil {
                try await credentials.store(Data("old-smtp".utf8), for: smtpKey)
            }
        }
        registry = SeedingAccountRegistry.install(on: store, credentials: credentials)
        service = AccountSetupService(store: store, credentials: credentials)
    }

    func cleanup() {
        registry.uninstall()
        FileManager.default.removeSQLiteDatabase(at: dbURL)
    }
}

private final class AccountSetupFixture {
    let dbURL: URL
    let credentials: any CredentialVault
    let store: SQLiteMailStore
    let checks = RegistryLoginChecks()
    let registry: SeedingAccountRegistry
    let smtp: RecordingVerificationSMTPClient
    let syncer: RecordingSetupInboxSyncer
    let service: AccountSetupService
    let request: AccountSetupRequest

    /// `refuse`: the core's login check refuses every login (an `authFailed`).
    init(
        credentials: any CredentialVault = InMemoryCredentialVault(),
        publishDirectMailSource: Bool = false,
        refuse: Bool = false
    ) throws {
        dbURL = SQLiteTestFiles.databaseURL("plainpost-verification-setup")
        self.credentials = credentials
        store = try SQLiteMailStore(path: dbURL.path)
        // The store is migrated (and, on the iPhone, split) before setup runs: setup itself never migrates.
        try store.migrate()
        registry = SeedingAccountRegistry.install(on: store, credentials: credentials, check: checks.check(refusing: refuse))

        let recorder = VerificationDeliveryRecorder()
        let smtp = RecordingVerificationSMTPClient(recorder: recorder)
        let syncer = RecordingSetupInboxSyncer()
        self.smtp = smtp
        self.syncer = syncer
        self.service = AccountSetupService(
            store: store,
            credentials: credentials,
            inboxSyncOrchestrator: syncer,
            smtpClientFactory: { _, _ in smtp },
            publishDirectMailSource: publishDirectMailSource,
            imapVerifier: RecordingSetupIMAPVerifier().verifier
        )
        request = AccountSetupRequest(
            displayName: "Personal",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            imapPort: 993,
            smtpHost: "smtp.example.com",
            smtpPort: 587,
            username: "custom-login",
            imapPassword: "imap-secret",
            smtpPassword: "smtp-secret"
        )
    }

    func cleanup() {
        registry.uninstall()
        FileManager.default.removeSQLiteDatabase(at: dbURL)
    }
}

/// The logins the core's registry calls were asked to check (`SeedingAccountRegistry`'s check).
final class RegistryLoginChecks: @unchecked Sendable {
    struct Login: Equatable {
        let imapHost: String
        let imapPort: Int
        let smtpHost: String
        let smtpPort: Int
        let username: String
        let credentials: CoreAPIV1.AccountCredentials
    }

    private let lock = NSLock()
    private var recorded: [Login] = []
    var logins: [Login] { lock.withLock { recorded } }

    func check(refusing: Bool = false) -> SeedingAccountRegistry.Check {
        { [self] servers, username, credentials in
            lock.withLock {
                recorded.append(Login(
                    imapHost: servers.imap.host, imapPort: servers.imap.port, smtpHost: servers.smtp.host,
                    smtpPort: servers.smtp.port, username: username, credentials: credentials))
            }
            if refusing { throw ProviderFailure(kind: .authFailed, phase: .auth, message: "refused") }
        }
    }
}

/// The core's registry login check against a local fixture: IMAP through the process's core on `imapPort`, with the
/// login `AddAccount`/`UpdateAccount` was given (a password, or Microsoft's Exchange access token). Its refusal is
/// the core's `ProviderFailure`, as the registry call answers it.
func fixtureLoginCheck(imapPort: UInt16) -> SeedingAccountRegistry.Check {
    { _, username, credentials in
        let core = PlainpostCoreRuntime.startForTesting()
        let auth: CoreAPIV1.SubmitAuth = switch credentials {
        case .password(let password): .plain(.init(username: username, password: password.imapPassword))
        case .microsoftOAuth(let grant): .xoauth2(.init(username: username, accessToken: grant.accessToken ?? ""))
        }
        _ = try await core.verifyIMAP(.init(
            endpoint: .init(host: "127.0.0.1", port: Int(imapPort), security: .onThisMac), auth: auth, timeoutSeconds: 15))
    }
}
