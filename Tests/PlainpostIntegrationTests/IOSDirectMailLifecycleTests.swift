import Foundation
import XCTest
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostIOSRuntime
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostTestSupport
@testable import PlainpostUI
import PlainpostNodeSeeding
import PlainpostOperations

/// The iPhone's Direct mail lifecycle: account setup, and the device-wide runtime's passes over
/// every Direct account. Mail runs in the phone's writer core (P4-f1/P4-g): the setup's IMAP
/// check and every sync are the core's, against its own IMAP fixture (`DebugStartIMAPFixture`).
final class IOSDirectMailLifecycleTests: XCTestCase {
    override func setUp() {
        super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    // MARK: - Account setup

    @MainActor func testSecureGenericSetupPublishesDirectSourceAndCachesInbox() async throws {
        let world = try await DirectLifecycleWorld(messageCount: 1)
        defer { world.close() }
        let store = try world.openStore()
        await world.engine.prepare(store: store)
        let dependencies = IOSLocalMailRuntimeDependencies(
            credentials: world.vault, smtpClientFactory: world.smtpClientFactory, coreMail: world.engine
        )
        let setup = dependencies.makeAccountSetupHandler(
            store: store,
            inboxSyncOrchestrator: DeviceMailEngineInboxSyncer(
                engine: world.engine, notificationScheduler: NoopLocalNotificationScheduler(), didCompleteSync: {}
            )
        )
        let request = AccountSetupRequest(
            displayName: "Reader", email: EmailAddress(world.email),
            imapHost: world.host, imapPort: world.imapPort,
            smtpHost: world.host, smtpPort: world.smtpPort,
            imapPassword: world.password, smtpPassword: world.password
        )
        XCTAssertTrue(store.accounts.isEmpty)
        let result = try await setup.addAccount(request, progress: { _ in })
        try store.requireDirectMailSource(accountID: result.account.id)
        XCTAssertEqual(store.accounts.map(\.id), [result.account.id])
        world.engine.engine.catchUp()
        XCTAssertEqual(try store.mailboxListMessageCount(inMailboxPath: "INBOX", accountID: result.account.id, query: ""), 1)

        try await world.deliver(subject: "Incremental fixture")
        let runtime = try world.runtime()
        let first = await runtime.syncAllDirectMailNow()
        XCTAssertNoThrow(try first[result.account.id]?.get())
        let listed = try store.mailboxListMessages(inMailboxPath: "INBOX")
        XCTAssertEqual(listed.count, 2)
        let incremental = try XCTUnwrap(listed.first { $0.subject == "Incremental fixture" })
        XCTAssertEqual(try store.membership(for: incremental.id).accountID, result.account.id)
        _ = await runtime.syncAllDirectMailNow()
        XCTAssertEqual(try store.mailboxListMessages(inMailboxPath: "INBOX").count, 2)
        await runtime.shutdown()
    }

    /// The iPhone's setup over its real writer core: a password the server refuses comes back from
    /// the core's `VerifyIMAP` as the error setup has always shown (`IMAPClientError.authenticationFailed`,
    /// `CoreMailEngine.setupError`), and nothing is stored, published or synced.
    @MainActor func testARefusedIMAPPasswordThroughTheCoreLeavesNoAccountOrCredential() async throws {
        let world = try await DirectLifecycleWorld(messageCount: 1)
        defer { world.close() }
        let store = try world.openStore()
        await world.engine.prepare(store: store)
        let syncer = RecordingSetupInboxSyncer()
        let setup = IOSLocalMailRuntimeDependencies(
            credentials: world.vault, smtpClientFactory: world.smtpClientFactory, coreMail: world.engine
        ).makeAccountSetupHandler(store: store, inboxSyncOrchestrator: syncer)
        do {
            _ = try await setup.addAccount(AccountSetupRequest(
                displayName: "Reader", email: EmailAddress(world.email),
                imapHost: world.host, imapPort: world.imapPort,
                smtpHost: world.host, smtpPort: world.smtpPort,
                imapPassword: "not-the-password", smtpPassword: world.password
            ), progress: { _ in })
            XCTFail("a refused IMAP password published an account")
        } catch IMAPClientError.authenticationFailed {}
        XCTAssertTrue(store.accounts.isEmpty)
        XCTAssertEqual(syncer.reasons, [])
        let id = AccountID.stableAccountID(email: EmailAddress(world.email), scope: .personal)
        let savedIMAP = try await world.vault.load(MailCredentialKeys.imapPassword(id))
        XCTAssertNil(savedIMAP)
    }

    /// The core's `AddAccount` checks the SMTP login after IMAP (CR-6; the self-send setup made before is gone): a
    /// refused outgoing password is `SMTPClientError.authenticationFailed`, and nothing is stored or published.
    @MainActor func testARefusedSMTPPasswordThroughTheCoreLeavesNoAccountOrCredential() async throws {
        let world = try await DirectLifecycleWorld(messageCount: 1)
        defer { world.close() }
        let store = try world.openStore()
        await world.engine.prepare(store: store)
        let syncer = RecordingSetupInboxSyncer()
        let setup = IOSLocalMailRuntimeDependencies(
            credentials: world.vault, smtpClientFactory: world.smtpClientFactory, coreMail: world.engine
        ).makeAccountSetupHandler(store: store, inboxSyncOrchestrator: syncer)
        do {
            _ = try await setup.addAccount(AccountSetupRequest(
                displayName: "Reader", email: EmailAddress(world.email),
                imapHost: world.host, imapPort: world.imapPort,
                smtpHost: world.host, smtpPort: world.smtpPort,
                imapPassword: world.password, smtpPassword: "not-the-password"
            ), progress: { _ in })
            XCTFail("a refused SMTP password published an account")
        } catch SMTPClientError.authenticationFailed {}
        XCTAssertTrue(store.accounts.isEmpty)
        XCTAssertEqual(syncer.reasons, [])
        let id = AccountID.stableAccountID(email: EmailAddress(world.email), scope: .personal)
        let savedIMAP = try await world.vault.load(MailCredentialKeys.imapPassword(id))
        let savedSMTP = try await world.vault.load(MailCredentialKeys.smtpPassword(id))
        XCTAssertNil(savedIMAP)
        XCTAssertNil(savedSMTP)
    }

    /// A new iPhone account isn't connected until its first inbox pass succeeds: the core added it (registry row,
    /// secrets), the pass failed, and the deletion takes it again with its secrets (`DeleteAccount`).
    @MainActor func testFailedInitialSyncRollsBackPublishedDirectAccount() async throws {
        let world = try await DirectLifecycleWorld(messageCount: 1)
        defer { world.close() }
        let store = try world.openStore()
        await world.engine.prepare(store: store)
        let setup = IOSLocalMailRuntimeDependencies(
            credentials: world.vault, smtpClientFactory: world.smtpClientFactory, coreMail: world.engine
        ).makeAccountSetupHandler(store: store, inboxSyncOrchestrator: RecordingSetupInboxSyncer(failure: FirstSyncFailure.interrupted))
        do {
            _ = try await setup.addAccount(AccountSetupRequest(
                displayName: "Reader", email: EmailAddress(world.email),
                imapHost: world.host, imapPort: world.imapPort,
                smtpHost: world.host, smtpPort: world.smtpPort,
                imapPassword: world.password, smtpPassword: world.password
            ), progress: { _ in })
            XCTFail("Initial sync failure published an account")
        } catch FirstSyncFailure.interrupted {}
        XCTAssertTrue(store.accounts.isEmpty)
        XCTAssertEqual(try store.registryAccounts(), [], "the core's registry lost it too")
        let id = AccountID.stableAccountID(email: EmailAddress(world.email), scope: .personal)
        let savedIMAP = try await world.vault.load(MailCredentialKeys.imapPassword(id))
        let savedSMTP = try await world.vault.load(MailCredentialKeys.smtpPassword(id))
        XCTAssertNil(savedIMAP)
        XCTAssertNil(savedSMTP)
    }

    // MARK: - Device-wide runtime: every Direct account

    /// Two Direct accounts on the core's IMAP fixture (the same mailbox, two logins), and a
    /// device-wide runtime over both.
    @MainActor private func makeTwoAccountRuntime(
        firstPassword: String = DirectLifecycleWorld.fixturePassword,
        secondPassword: String = DirectLifecycleWorld.fixturePassword
    ) async throws -> (runtime: PlainpostAppRuntime, store: SQLiteMailStore, first: Account, second: Account,
                       sources: CoreNodeMirrorStore, stop: () -> Void) {
        let world = try await DirectLifecycleWorld(messageCount: 2)
        let first = try await world.seedAccount(id: "acc_reader_example_test", email: world.email, password: firstPassword)
        let second = try await world.seedAccount(id: "acc_work_example_test", email: "work@example.test", password: secondPassword)
        let store = try world.openStore()
        let runtime = try world.runtime()
        await world.engine.prepare(store: store)
        // Mail sources are the core's: a mode change goes through it, as the Node handoff's does.
        let sources = CoreNodeMirrorStore(core: world.core, appStore: store)
        return (runtime, store, first, second, sources, { world.close() })
    }

    @MainActor func testSyncAllDirectMailSyncsEveryDirectAccount() async throws {
        let fixture = try await makeTwoAccountRuntime()
        defer { fixture.stop() }
        let results = await fixture.runtime.syncAllDirectMailNow()
        XCTAssertEqual(Set(results.keys), [fixture.first.id, fixture.second.id])
        for (accountID, result) in results {
            XCTAssertNoThrow(try result.get(), accountID.rawValue)
        }
        for account in [fixture.first, fixture.second] {
            XCTAssertGreaterThan(
                try fixture.store.mailboxListMessageCount(inMailboxPath: "INBOX", accountID: account.id, query: ""), 0,
                account.id.rawValue
            )
        }
        await fixture.runtime.shutdown()
    }

    /// A Sync Node account whose Node is away (fallback) is synced by the phone like a
    /// Direct one; in Node mode its mail comes from the Node's mirror instead.
    @MainActor func testSyncAllDirectMailSyncsASyncNodeAccountOnlyInFallback() async throws {
        let fixture = try await makeTwoAccountRuntime()
        defer { fixture.stop() }
        let direct = try fixture.store.mailSource(accountID: fixture.second.id)
        let node = try fixture.sources.replaceMailSource(direct.nodeBacked(
            nodeID: "00112233-4455-6677-8899-aabbccddeeff",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: fixture.second.email.rawValue
        ), expectedGeneration: direct.generation)
        let inNodeMode = await fixture.runtime.syncAllDirectMailNow()
        XCTAssertEqual(Set(inNodeMode.keys), [fixture.first.id])
        // The pass's follow-up work (Smart Inbox) holds a mode change until it ends, as the
        // supervisor's next tick finds.
        let deadline = Date().addingTimeInterval(20)
        while (try? fixture.sources.replaceMailSource(node.withMode(.fallback), expectedGeneration: node.generation)) == nil {
            guard Date() < deadline else { return XCTFail("The account never left Node mode") }
            try await Task.sleep(for: .milliseconds(50))
        }
        let inFallback = await fixture.runtime.syncAllDirectMailNow()
        XCTAssertEqual(Set(inFallback.keys), [fixture.first.id, fixture.second.id])
        XCTAssertNoThrow(try inFallback[fixture.second.id]?.get())
        XCTAssertGreaterThan(
            try fixture.store.mailboxListMessageCount(inMailboxPath: "INBOX", accountID: fixture.second.id, query: ""), 0
        )
        await fixture.runtime.shutdown()
    }

    @MainActor func testOneFailingAccountDoesNotStopTheOthersSync() async throws {
        let fixture = try await makeTwoAccountRuntime(secondPassword: "wrong")
        defer { fixture.stop() }
        let results = await fixture.runtime.syncAllDirectMailNow()
        XCTAssertNoThrow(try results[fixture.first.id]?.get())
        XCTAssertThrowsError(try results[fixture.second.id]?.get())
        // The monitor keeps running through a failing account, reporting it after each pass.
        var reported: [AccountID?] = []
        fixture.runtime.directSyncFailureHandler = { reported.append($0?.accountID) }
        let monitor = Task { try await fixture.runtime.monitorMail(interval: .milliseconds(10)) }
        for _ in 0..<300 where reported.count < 3 { try await Task.sleep(for: .milliseconds(20)) }
        XCTAssertGreaterThanOrEqual(reported.count, 3, "the monitor stopped")
        XCTAssertTrue(reported.allSatisfy { $0 == fixture.second.id })
        monitor.cancel()
        _ = await monitor.result
        XCTAssertGreaterThan(
            try fixture.store.mailboxListMessageCount(inMailboxPath: "INBOX", accountID: fixture.first.id, query: ""), 0
        )
        await fixture.runtime.shutdown()
    }

    /// The periodic pass is the fallback sync: an account with Instant updates off still gets it.
    @MainActor func testTheMonitorSyncsAnAccountWithInstantUpdatesOff() async throws {
        let fixture = try await makeTwoAccountRuntime()
        defer { fixture.stop() }
        var preferences = try fixture.store.syncPreferences(accountID: fixture.first.id)
        preferences.realTimeMonitoringEnabled = false
        try fixture.store.saveSyncPreferences(preferences)
        let monitor = Task { try await fixture.runtime.monitorMail(interval: .milliseconds(10)) }
        var synced = false
        for _ in 0..<300 where !synced {
            try await Task.sleep(for: .milliseconds(20))
            synced = try fixture.store.mailboxListMessageCount(
                inMailboxPath: "INBOX", accountID: fixture.first.id, query: ""
            ) > 0
        }
        monitor.cancel()
        _ = await monitor.result
        XCTAssertTrue(synced)
        await fixture.runtime.shutdown()
    }

    /// A failing account that sorts first must not hold up the others while its sync retries.
    @MainActor func testAFailingAccountDoesNotDelayTheOthers() async throws {
        let fixture = try await makeTwoAccountRuntime(firstPassword: "wrong")
        defer { fixture.stop() }
        let sync = Task { await fixture.runtime.syncAllDirectMailNow() }
        var synced = false
        for _ in 0..<150 where !synced {
            try await Task.sleep(for: .milliseconds(100))
            synced = try fixture.store.mailboxListMessageCount(
                inMailboxPath: "INBOX", accountID: fixture.second.id, query: ""
            ) > 0
        }
        XCTAssertTrue(synced, "The healthy account waited for the failing one")
        sync.cancel()
        _ = await sync.value
        await fixture.runtime.shutdown()
    }

    @MainActor func testCompleteHistoryRunsForTheChosenAccountOnly() async throws {
        let fixture = try await makeTwoAccountRuntime()
        defer { fixture.stop() }
        try fixture.runtime.enableCompleteHistory(for: fixture.second.id)
        try await fixture.runtime.syncDirectMailHistoryNow(for: fixture.second.id)
        XCTAssertTrue(try fixture.store.syncPreferences(accountID: fixture.second.id).downloadCompleteHistory)
        XCTAssertFalse(try fixture.store.syncPreferences(accountID: fixture.first.id).downloadCompleteHistory)
        await fixture.runtime.shutdown()
    }
}

private enum FirstSyncFailure: Error {
    case interrupted
}

/// A writer core with its own IMAP/SMTP fixture, the phone's engine on it, and an app DB beside it
/// that `seedAccount` fills as account setup leaves it.
private final class DirectLifecycleWorld: @unchecked Sendable {
    static let fixturePassword = "incoming"

    let root: URL
    let url: URL
    let core: PlainpostCore
    let vault = InMemoryCredentialVault()
    let engine: IOSCoreMailEngine
    let email = "reader@example.test"
    let password = DirectLifecycleWorld.fixturePassword
    private let fixture: CoreAPIV1.DebugIMAPFixtureStarted

    init(messageCount: Int) async throws {
        PlainpostCoreRuntime.startForTesting()
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("idl-\(UUID().uuidString.prefix(8))", isDirectory: true)
        let directory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let host = CoreSecretHost(vault: vault)
        core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true, allowTestAnchors: true,
                                 newMailWindow: .seconds(24 * 60 * 60)),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
        guard case .debugIMAPFixtureStarted(let fixture) = try core.call(.debugStartIMAPFixture(.init(
            username: email, password: DirectLifecycleWorld.fixturePassword, messageCount: messageCount)))
        else { throw CancellationError() }
        self.fixture = fixture
        url = root.appendingPathComponent("p.sqlite")
        // The fixture's TLS on loopback ports, which setup's `AddAccount` and the seeded registry rows name (CR-6),
        // and its certificate, which the core trusts.
        MailFixtureTransport.tlsOnLoopback = true
        MailFixtureTransport.smtpStartTLS = true
        if let anchor = fixture.certificateDER.flatMap({ Data(base64Encoded: $0) }) { try core.debugTrustCertificate(der: anchor) }
        engine = IOSCoreMailEngine.shared(core: core)
    }

    var host: String { fixture.host }
    var imapPort: UInt16 { UInt16(fixture.port) }
    var smtpPort: Int { fixture.smtpPort ?? 587 }
    private var anchor: Data { fixture.certificateDER.flatMap { Data(base64Encoded: $0) } ?? Data() }

    /// Setup's SMTP check against the fixture's SMTP: STARTTLS, trusting its certificate.
    var smtpClientFactory: @Sendable (String, Int) -> SMTPClientProtocol {
        let core = core
        let anchor = anchor
        return { host, port in
            CoreSMTPClient(host: host, port: port, transport: core, security: .startTLS, trustAnchorsDER: [anchor])
        }
    }

    func openStore() throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }

    /// An account as setup leaves it: the account, its Direct source and Inbox, its IMAP password.
    /// It logs in to the fixture as the fixture's user (`password` decides whether that works).
    func seedAccount(id: String, email accountEmail: String, password accountPassword: String) async throws -> Account {
        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        let seed = try openStore()
        let account = Account(
            id: AccountID(id), displayName: "Reader", email: EmailAddress(accountEmail), username: email,
            imapHost: fixture.host, imapPort: UInt16(fixture.port), smtpHost: fixture.host, smtpPort: smtpPort)
        try seed.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_\(account.id.rawValue)_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        try await vault.store(Data(accountPassword.utf8), for: MailCredentialKeys.imapPassword(account.id))
        try await vault.store(Data(accountPassword.utf8), for: MailCredentialKeys.smtpPassword(account.id))
        return account
    }

    @MainActor func runtime() throws -> PlainpostAppRuntime {
        try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: url,
                runtimeDependencies: IOSLocalMailRuntimeDependencies(credentials: vault, coreMail: engine)),
            notificationScheduler: NoopLocalNotificationScheduler())
    }

    /// New mail on the fixture's server.
    func deliver(subject: String) async throws {
        try await FixtureIMAPAppender.append(
            host: fixture.host, port: UInt16(fixture.port), anchorDER: anchor, username: email, password: password,
            message:
            "From: Sender <sender@example.test>\r\nTo: \(email)\r\nSubject: \(subject)\r\nMessage-ID: <\(UUID().uuidString)@example.test>\r\n\r\nIncremental body\r\n")
    }

    func close() {
        CoreAttachSeedingForTesting.isOn = false
        MailFixtureTransport.tlsOnLoopback = false
        MailFixtureTransport.smtpStartTLS = false
        core.close()
        try? FileManager.default.removeItem(at: root)
    }
}
