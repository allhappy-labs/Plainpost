import PlainpostCoreBridge
import Foundation
import XCTest
import PlainpostCore
import PlainpostDB
@testable import PlainpostAccounts
import PlainpostLocalServer
import PlainpostOperations
import PlainpostOperationRuntime
import PlainpostSecrets
@testable import PlainpostIOSRuntime
import PlainpostRuntimeTestSupport
import PlainpostTestSupport
@testable import PlainpostUI
import PlainpostNodeSeeding

final class IOSLocalMailRuntimeDependenciesTests: XCTestCase {
    /// SMTP sends to the loopback fixtures go through the Go core, as in the apps.
    override func setUp() async throws {
        try await super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    /// The settings' new passwords are the core's `UpdateAccount` on the store's writer (CR-6): without a writer
    /// (no core) they are refused before anything changes.
    func testNewPasswordsWithoutTheCoreAreRefused() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-passwords-no-core")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let dependencies = IOSLocalMailRuntimeDependencies(credentials: InMemoryCredentialVault())
        do {
            try await dependencies.saveAccountCredentials(
                accountID: AccountID("repair"), imapPassword: "new-imap", smtpPassword: "new-smtp", store: store)
            XCTFail("saved without the core")
        } catch let error as PlainpostError {
            XCTAssertEqual(error, AccountSetupService.mailEngineUnavailable)
        }
    }

    @MainActor func testReopenedRuntimeSurfacesPersistedUncertainDirectSend() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-uncertain-reopen")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let owner = account("uncertain")
        let direct = try AccountMailSource(
            accountID: owner.id, kind: .direct, mode: nil, nodeID: nil,
            logicalMailboxID: nil, providerIdentity: nil, generation: 1
        )
        try store.cacheAccountSetup(account: owner, inbox: inbox(for: owner), source: direct)
        let proposed = Draft(
            id: DraftID("drf_uncertain_reopen"), accountID: owner.id, from: owner.email,
            to: [EmailAddress("friend@example.com")], cc: [], bcc: [], subject: "Review",
            bodyPlain: "Body", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil
        )
        let draft = try store.createDraft(proposed, actor: Actor(
            id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser
        ))
        _ = try store.reserveDirectSend(draftID: draft.id, contentHash: draft.contentHash, accountID: owner.id)
        try store.markDirectSendSubmitting(draftID: draft.id, contentHash: draft.contentHash)
        try store.markDirectSendUncertain(draftID: draft.id, contentHash: draft.contentHash)
        let runtime = try PlainpostAppRuntime(configuration: PlainpostAppRuntimeConfiguration(
            databaseURL: url,
            runtimeDependencies: IOSLocalMailRuntimeDependencies(credentials: InMemoryCredentialVault())
        ))
        XCTAssertTrue(runtime.hasUncertainSend)
        await runtime.shutdown()
    }
    /// Setup's IMAP check and first sync are the mail core's: without it setup refuses before
    /// it stores an account or a password (the core-backed setup is IOSWriteBoundaryTests').
    @MainActor func testProductionIOSSetupWithoutTheCoreRefusesBeforeAnyChange() async throws {
        let smtp = LocalSMTPServer(username: "me@example.com", password: "smtp-secret")
        try await smtp.start()
        defer { smtp.stop() }

        let url = SQLiteTestFiles.databaseURL("ios-setup")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        let credentials = InMemoryCredentialVault()
        let dependencies = IOSLocalMailRuntimeDependencies(credentials: credentials)
        let handler = dependencies.makeAccountSetupHandler(store: store, inboxSyncOrchestrator: SuccessfulAccountInboxSyncer())
        do {
            _ = try await handler.addAccount(
                AccountSetupRequest(
                    displayName: "Personal", email: EmailAddress("me@example.com"),
                    imapHost: "127.0.0.1", imapPort: 993,
                    smtpHost: "127.0.0.1", smtpPort: smtp.port,
                    imapPassword: "imap-secret", smtpPassword: "smtp-secret"
                ), progress: { _ in }
            )
            XCTFail("setup ran without the mail core")
        } catch {
            XCTAssertEqual(error as? PlainpostError, AccountSetupService.mailEngineUnavailable)
        }
        try store.migrate()
        XCTAssertTrue(store.accounts.isEmpty)
        let accepted = await smtp.acceptedMessages()
        XCTAssertTrue(accepted.isEmpty, "nothing was sent")
        let storedIMAP = try await credentials.load(MailCredentialKeys.imapPassword(AccountID("acc_me_example_com")))
        XCTAssertNil(storedIMAP)
    }
    @MainActor func testProductionConfigurationAssemblesLocalRuntimeWithoutServiceMonitor() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-local-runtime")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let credentials = InMemoryCredentialVault()
        let dependencies = IOSLocalMailRuntimeDependencies(credentials: credentials)
        let service = RuntimeServiceClientFake()
        let seededStore = try SQLiteMailStore(path: url.path)
        try seededStore.migrate()
        let existing = account("existing")
        let direct = try AccountMailSource(
            accountID: existing.id, kind: .direct, mode: nil, nodeID: nil,
            logicalMailboxID: nil, providerIdentity: nil, generation: 1
        )
        try seededStore.cacheAccountSetup(account: existing, inbox: inbox(for: existing), source: direct)
        let configuration = PlainpostAppRuntimeConfiguration(
            databaseURL: url, serviceClient: service, runtimeDependencies: dependencies
        )
        let runtime = try PlainpostAppRuntime(configuration: configuration)
        let store = runtime.store
        let hasMonitor = runtime.hasServiceFailureMonitor
        let setup = dependencies.makeAccountSetupHandler(
            store: store, inboxSyncOrchestrator: NoopAccountInboxSyncer()
        )
        let sender = try dependencies.makeDirectComposerSender(store: store)
        let actions = dependencies.makeInboxMailActionHandler(store: store)

        XCTAssertFalse(hasMonitor)
        XCTAssertTrue(setup is IOSDirectGoogleAccountSetupHandler)
        XCTAssertTrue(sender is IOSDirectComposerSender)
        XCTAssertTrue(actions is IOSDirectInboxActionHandler)
        let accountSetup = runtime.makeAccountSetupViewModel()
        accountSetup.reloadAccounts(selecting: existing.id)
        XCTAssertEqual(accountSetup.account?.id, existing.id)
        await accountSetup.deleteSelectedAccount()
        XCTAssertTrue(store.accounts.isEmpty)
        let calls = await service.snapshot()
        XCTAssertEqual(calls.statusCallCount, 0)
        XCTAssertEqual(calls.lockCallCount, 0)
        XCTAssertTrue(calls.unlockReasons.isEmpty)
        XCTAssertTrue(calls.foregroundOperationKinds.isEmpty)
    }

    func testLocalRuntimeNeverClaimsApprovedDeliveryBeforeDurableIntentExists() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-approval-fence")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([PlainpostFixtures.personalAccount])
        let draft = try store.createDraft(
            PlainpostFixtures.replyDraft, actor: PlainpostFixtures.codexActor
        )
        let request = try store.requestSend(
            draftID: draft.id, actor: PlainpostFixtures.codexActor, reason: "Durable approval"
        )
        let input = PlainpostApprovalDecisionInput(
            requestID: request.id, actorID: PlainpostFixtures.guiUser.id
        )
        let job = try store.enqueueJob(PlainpostJobRequest(
            kind: .approvedDelivery,
            payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
            maxAttempts: 1, idempotencyKey: "ios-approval-fence"
        ))
        let runtime = IOSLocalMailRuntimeDependencies(credentials: InMemoryCredentialVault())
            .makeOperationRuntime(store: store, allowedJobKinds: [.approvedDelivery])

        let processed = try await runtime.processNextJob()
        XCTAssertNil(processed)
        XCTAssertEqual(try store.job(id: job.id).state, .queued)
    }

    func testStrictDirectRuntimeRejectsApprovedDeliveryEvenIfKindIsExplicitlyAllowed() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-approval-execution-fence")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([PlainpostFixtures.personalAccount])
        let draft = try store.createDraft(
            PlainpostFixtures.replyDraft, actor: PlainpostFixtures.codexActor
        )
        let request = try store.requestSend(
            draftID: draft.id, actor: PlainpostFixtures.codexActor, reason: "Durable approval"
        )
        let input = PlainpostApprovalDecisionInput(
            requestID: request.id, actorID: PlainpostFixtures.guiUser.id
        )
        let job = try store.enqueueJob(PlainpostJobRequest(
            kind: .approvedDelivery,
            payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
            maxAttempts: 1, idempotencyKey: "ios-execution-fence"
        ))
        let runtime = LocalOperationRuntime(
            store: store, credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.approvedDelivery], requireExplicitDirectSource: true
        )

        do {
            _ = try await runtime.processNextJob()
            XCTFail("Strict direct runtime must reject the delivery job")
        } catch {
            XCTAssertEqual(
                error as? PlainpostError,
                .permissionDenied("Direct delivery requires durable send intent.")
            )
        }
        XCTAssertEqual(try store.job(id: job.id).state, .failed)
    }

    func testDirectInboxActionFailsClosedUntilAccountOwnershipIsAvailable() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-action-fence")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let handler = IOSDirectInboxActionHandler(store: store, coreMail: nil)
        do {
            _ = try await handler.perform(.markRead, messageID: MessageID("unowned"))
            XCTFail("Unowned action must fail closed")
        } catch {
            XCTAssertTrue(error is PlainpostError)
        }
    }

    func testDirectComposerFailsClosedUntilDurableSendIntentIsAvailable() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-send-fence")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let sender = IOSDirectComposerSender(store: store, coreMail: nil)
        let draft = Draft(
            id: DraftID("unowned"), accountID: AccountID("unowned"),
            from: EmailAddress("from@example.com"), to: [EmailAddress("to@example.com")],
            cc: [], bcc: [], subject: "Test", bodyPlain: "Message",
            createdBy: "local-user", aiGenerated: false, sourceThreadID: nil
        )
        do {
            _ = try await sender.send(draft: draft)
            XCTFail("Direct send must fail before durable intent exists")
        } catch {
            XCTAssertTrue(error is PlainpostError)
        }
    }

    func testLocalAccountDeletionRemovesOnlySelectedAccountAndCredentials() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-delete")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let first = account("first")
        let second = account("second")
        for account in [first, second] {
            try store.cacheAccountSetup(account: account, inbox: inbox(for: account), source: try AccountMailSource(
                accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            ))
        }
        let credentials = InMemoryCredentialVault()
        let dependencies = IOSLocalMailRuntimeDependencies(credentials: credentials)
        try await credentials.store(Data("first-imap".utf8), for: MailCredentialKeys.imapPassword(first.id))
        try await credentials.store(Data("first-smtp".utf8), for: MailCredentialKeys.smtpPassword(first.id))
        try await credentials.store(Data("second-imap".utf8), for: MailCredentialKeys.imapPassword(second.id))
        try await credentials.store(Data("second-smtp".utf8), for: MailCredentialKeys.smtpPassword(second.id))

        try await dependencies.deleteLocalAccount(accountID: first.id, store: store)

        let firstIMAP = try await credentials.load(MailCredentialKeys.imapPassword(first.id))
        let firstSMTP = try await credentials.load(MailCredentialKeys.smtpPassword(first.id))
        let secondIMAP = try await credentials.load(MailCredentialKeys.imapPassword(second.id))
        XCTAssertEqual(store.accounts.map(\.id), [second.id])
        XCTAssertNil(firstIMAP)
        XCTAssertNil(firstSMTP)
        XCTAssertEqual(secondIMAP, Data("second-imap".utf8))
    }

    @MainActor func testDeviceWideSettingsRefuseAnExistingNodeIdentityAndDeleteItFromThisDeviceOnly() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-settings-source-fence")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let directAccount = account("direct")
        let nodeAccount = account("node")
        let directSource = try AccountMailSource(
            accountID: directAccount.id, kind: .direct, mode: nil, nodeID: nil,
            logicalMailboxID: nil, providerIdentity: nil, generation: 1
        )
        try store.cacheAccountSetup(account: directAccount, inbox: inbox(for: directAccount), source: directSource)
        let credentials = InMemoryCredentialVault()
        let dependencies = IOSLocalMailRuntimeDependencies(credentials: credentials)
        let runtime = try PlainpostAppRuntime(configuration: PlainpostAppRuntimeConfiguration(
            databaseURL: url, runtimeDependencies: dependencies
        ))
        defer { Task { await runtime.shutdown() } }

        // Add the Node projection after construction to exercise account-settings boundaries.
        try store.cacheAccountSetup(
            account: nodeAccount, inbox: inbox(for: nodeAccount),
            source: try AccountMailSource(
                accountID: nodeAccount.id, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
        )
        let nodeSource = try store.mailSource(accountID: nodeAccount.id).nodeBacked(
            nodeID: "A5BE1F45-6473-4D29-BC58-18B63F13B1EA",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: nodeAccount.email.rawValue
        )
        try store.replaceMailSource(nodeSource, expectedGeneration: 1)
        try await credentials.store(Data("node-imap".utf8), for: MailCredentialKeys.imapPassword(nodeAccount.id))
        try await credentials.store(Data("node-smtp".utf8), for: MailCredentialKeys.smtpPassword(nodeAccount.id))

        let settings = runtime.makeAccountSetupViewModel()
        settings.reloadAccounts(selecting: nodeAccount.id)
        XCTAssertEqual(Set(settings.accounts.map(\.id)), [directAccount.id, nodeAccount.id])

        let additional = settings.makeAdditionalAccountViewModel()
        additional.displayName = "Conflicting Node"
        additional.email = nodeAccount.email.rawValue
        additional.username = nodeAccount.email.rawValue
        additional.imapHost = "imap.example.com"
        additional.smtpHost = "smtp.example.com"
        additional.imapPassword = "unused-imap"
        additional.smtpPassword = "unused-smtp"
        do {
            try await additional.submit()
            XCTFail("Adding an existing Node identity must fail before provider I/O")
        } catch {
            XCTAssertTrue(error is PlainpostError)
        }

        // Removing it takes it, and the sign-in it kept, off this device; the Node keeps it.
        try await dependencies.deleteLocalAccount(accountID: nodeAccount.id, store: store)
        XCTAssertEqual(store.accounts.map(\.id), [directAccount.id])
        let removedNodeIMAP = try await credentials.load(MailCredentialKeys.imapPassword(nodeAccount.id))
        XCTAssertNil(removedNodeIMAP)
    }

    /// The device-wide runtime serves the Direct account only; the Node-backed one's leftover
    /// Direct-era state never reaches it, and building it contacts no service.
    @MainActor func testMixedSourceDeviceWideRuntimeServesTheDirectAndTheMirroredSyncNodeAccount() async throws {
        let url = SQLiteTestFiles.databaseURL("ios-mixed-source")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let nodeAccount = account("a-node")
        let directAccount = account("z-direct")
        let nodeDirect = try AccountMailSource(
            accountID: nodeAccount.id, kind: .direct, mode: nil, nodeID: nil,
            logicalMailboxID: nil, providerIdentity: nil, generation: 1
        )
        try store.cacheAccountSetup(account: nodeAccount, inbox: inbox(for: nodeAccount), source: nodeDirect)
        try store.cacheAccountSetup(
            account: directAccount, inbox: inbox(for: directAccount),
            source: try AccountMailSource(
                accountID: directAccount.id, kind: .direct, mode: nil, nodeID: nil,
                logicalMailboxID: nil, providerIdentity: nil, generation: 1
            )
        )
        try store.replaceMailSource(nodeDirect.nodeBacked(
            nodeID: "A5BE1F45-6473-4D29-BC58-18B63F13B1EA",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: "a-node@example.com"
        ), expectedGeneration: 1)
        XCTAssertEqual(store.accounts.first?.id, nodeAccount.id)
        let service = RuntimeServiceClientFake()
        let configuration = PlainpostAppRuntimeConfiguration(
            databaseURL: url, serviceClient: service,
            runtimeDependencies: IOSLocalMailRuntimeDependencies(credentials: InMemoryCredentialVault())
        )

        let runtime = try PlainpostAppRuntime(configuration: configuration)
        defer { Task { await runtime.shutdown() } }
        XCTAssertEqual(runtime.makeAccountSetupViewModel().accounts.map(\.id), [nodeAccount.id, directAccount.id])
        let sections = await runtime.mailboxDirectorySections()
        XCTAssertEqual(sections.map(\.id), [nodeAccount.id, directAccount.id])
        let calls = await service.snapshot()
        XCTAssertEqual(calls.statusCallCount, 0)
        XCTAssertTrue(calls.foregroundOperationKinds.isEmpty)
    }

    private func account(_ id: String) -> Account {
        Account(id: AccountID(id), displayName: id,
                email: EmailAddress("\(id)@example.com"),
                imapHost: "imap.example.com", smtpHost: "smtp.example.com")
    }

    private func inbox(for account: Account) -> Mailbox {
        Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                name: "Inbox", path: "INBOX", specialUse: "\\Inbox")
    }
}


private struct NoopAccountInboxSyncer: AccountInboxSyncOrchestrating {
    func syncInbox(for account: Account, reason: AccountInboxSyncReason) async throws -> IMAPSyncResult {
        throw PlainpostError.validationFailed("Unexpected test sync")
    }
}

private struct SuccessfulAccountInboxSyncer: AccountInboxSyncOrchestrating {
    func syncInbox(for account: Account, reason: AccountInboxSyncReason) async throws -> IMAPSyncResult {
        IMAPSyncResult(syncedMessageCount: 0)
    }
}
