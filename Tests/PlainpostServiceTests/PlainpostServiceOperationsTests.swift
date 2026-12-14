import PlainpostCoreBridge
import Foundation
import CryptoKit
import XCTest
import SQLite3
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostAI
import PlainpostCore
@testable import PlainpostDB
import PlainpostLocalServer
import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostSecrets
import PlainpostServiceIPC
import PlainpostServiceRuntime
import PlainpostTestSupport
import PlainpostNodeTransport
@testable import PlainpostService
import PlainpostNodeSeeding
import GRDB

final class PlainpostServiceOperationsTests: XCTestCase {
    /// SMTP sends to the loopback fixtures go through the Go core, as in the apps.
    override func setUp() async throws {
        try await super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    func testReopenStartsMonitorOnceAndIsIdempotent() async throws {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let monitors = RecordingMailMonitorFactory()
        let operations = fixture.makeOperations(
            mailMonitorFactory: { monitors.make(signal: $0.realtime) }
        )

        await operations.reopenRuntimeConstruction()
        await operations.reopenRuntimeConstruction()

        XCTAssertEqual(monitors.count, 1)
        let monitor = try XCTUnwrap(monitors.monitor(at: 0))
        let startCount = await monitor.startCount
        XCTAssertEqual(startCount, 1)
        await operations.beginVaultLockdown()
    }

    func testLockdownStopsMonitorBeforeRuntimeReferencesAreCleared() async throws {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let monitors = RecordingMailMonitorFactory(blockStops: true)
        let operations = fixture.makeOperations(
            mailMonitorFactory: { monitors.make(signal: $0.realtime) }
        )
        await operations.reopenRuntimeConstruction()
        _ = try await operations.processBackgroundJobs()
        let monitor = try XCTUnwrap(monitors.monitor(at: 0))

        let lockdown = Task { await operations.beginVaultLockdown() }
        try await waitForServiceCondition { await monitor.stopCount == 1 }

        let hasRuntimeWhileStopBlocked =
            await operations.hasBackgroundOperationRuntimeForTesting
        XCTAssertTrue(hasRuntimeWhileStopBlocked)
        await monitor.releaseStop()
        await lockdown.value
        let hasRuntimeAfterLockdown =
            await operations.hasBackgroundOperationRuntimeForTesting
        XCTAssertFalse(hasRuntimeAfterLockdown)
    }

    func testReopenAfterLockdownCreatesFreshMonitor() async throws {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let monitors = RecordingMailMonitorFactory()
        let operations = fixture.makeOperations(
            mailMonitorFactory: { monitors.make(signal: $0.realtime) }
        )

        await operations.reopenRuntimeConstruction()
        await operations.beginVaultLockdown()
        await operations.reopenRuntimeConstruction()

        XCTAssertEqual(monitors.count, 2)
        let first = try XCTUnwrap(monitors.monitor(at: 0))
        let second = try XCTUnwrap(monitors.monitor(at: 1))
        let firstStopCount = await first.stopCount
        let secondStartCount = await second.startCount
        XCTAssertEqual(firstStopCount, 1)
        XCTAssertEqual(secondStartCount, 1)
        await operations.beginVaultLockdown()
    }

    func testLockdownWaitsForMonitorStopToFinish() async throws {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let monitors = RecordingMailMonitorFactory(blockStops: true)
        let operations = fixture.makeOperations(
            mailMonitorFactory: { monitors.make(signal: $0.realtime) }
        )
        let finished = ServiceCompletionRecorder()
        await operations.reopenRuntimeConstruction()
        let monitor = try XCTUnwrap(monitors.monitor(at: 0))

        let lockdown = Task {
            await operations.beginVaultLockdown()
            await finished.finish()
        }
        try await waitForServiceCondition { await monitor.stopCount == 1 }
        let finishedWhileBlocked = await finished.isFinished
        XCTAssertFalse(finishedWhileBlocked)

        await monitor.releaseStop()
        await lockdown.value
        let finishedAfterRelease = await finished.isFinished
        XCTAssertTrue(finishedAfterRelease)
    }

    /// The core records and resumes an account's deletion itself (CR-10); what the app DB's part left when the process
    /// ended after the core dropped the account is the janitor's, which the service runs after an unlock too.
    func testProductionCompositionCleansARemovedAccountsRowsAfterUnlock() async throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-composition-deletion-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let databaseURL = directory.appendingPathComponent("plainpost.sqlite")
        let provider = FixedVaultKeyProvider()
        let initial = try SQLiteMailStore(path: databaseURL.path)
        try initial.migrate()
        let assembly = SQLiteCredentialVaultAssembly(store: initial, provider: provider)
        try await assembly.unlockForeground(prompt: "Initial test unlock")
        let account = serviceAccount(id: "composition-crash-delete", username: "crash@example.com")
        try initial.cacheAccounts([account])
        let accountID = account.id.rawValue
        try await initial.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO thread_summaries (account_id, thread_key, version, text, provider_id, model_id, created_at)
                VALUES (?, 'k', 'v', 'Summary', 'p', 'm', 0)
                """, arguments: [accountID])
            // The core's `DeleteAccount` ran (its registry row is gone); the app DB's part didn't.
            try database.execute(sql: "DELETE FROM core.core_accounts WHERE account_id = ?", arguments: [accountID])
        }
        XCTAssertFalse(initial.accounts.contains { $0.id == account.id })
        await assembly.session.lock()

        let recoveryStore = try SQLiteMailStore(path: databaseURL.path)
        try recoveryStore.migrate()
        let recoveryAssembly = SQLiteCredentialVaultAssembly(
            store: recoveryStore,
            provider: provider
        )
        let operations = PlainpostServiceOperations(
            applicationSupportURL: directory,
            store: recoveryStore,
            assembly: recoveryAssembly, nodeMailWriter: recoveryStore
        )
        let lifecycle = PlainpostServiceLifecycleCoordinator(
            vaultSession: recoveryAssembly.session,
            prepareForegroundUnlock: { try await recoveryAssembly.prepareForegroundUnlock() },
            beginVaultLockdown: { await operations.beginVaultLockdown() },
            confirmVaultLocked: { await operations.confirmVaultLocked() },
            recoverAfterUnlock: { try await recoveryAssembly.recoverPendingAccountDeletions() },
            reopenRuntimeConstruction: { await operations.reopenRuntimeConstruction() }
        )
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: lifecycle,
            performForegroundOperation: { try await operations.perform($0) },
            processBackgroundJobs: { try await operations.processBackgroundJobs() },
            syncDraftToServer: { try await operations.syncDraftToServer(draftID: $0, mailbox: $1) }
        )
        let composition = PlainpostServiceComposition(
            listener: listener, lifecycle: lifecycle, operations: operations, store: recoveryStore
        )
        try await composition.lifecycle.unlock(prompt: "Restart unlock", capability: .app)

        let reopened = try SQLiteMailStore(path: databaseURL.path)
        try reopened.migrate()
        let summaries = try await reopened.databasePool.read {
            try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM thread_summaries WHERE account_id = ?", arguments: [accountID])
        }
        XCTAssertEqual(summaries, 0, "the unlock's recovery ran the janitor")
        let status = try await composition.lifecycle.status()
        XCTAssertEqual(status.availability, .unlocked)
    }

    func testDecodedAccountRequestCannotExposeOrComparePasswords() {
        let imapPassword = "decoded-imap-top-secret"
        let smtpPassword = "decoded-smtp-top-secret"
        let payload = PlainpostAccountSetupPayload(
            displayName: "Example",
            email: "me@example.com",
            imapHost: "imap.example.com",
            imapPort: 993,
            smtpHost: "smtp.example.com",
            smtpPort: 587,
            username: "me@example.com",
            sentMailbox: "Sent",
            imapPassword: imapPassword,
            smtpPassword: smtpPassword
        )

        let request = PlainpostServiceOperations.accountRequest(payload)
        let snapshots = [
            String(describing: request),
            String(reflecting: request),
            Mirror(reflecting: request).children
                .map { String(describing: $0.value) }
                .joined(separator: "|"),
        ]

        let requestType: Any.Type = AccountSetupRequest.self
        XCTAssertFalse(requestType is any Equatable.Type)
        for snapshot in snapshots {
            XCTAssertFalse(snapshot.contains(imapPassword))
            XCTAssertFalse(snapshot.contains(smtpPassword))
        }
    }

    func testDeleteAccountUsesSemanticVaultAndNeverConstructsRemoteTransport() async throws {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let target = serviceAccount(
            id: "account-delete-target",
            username: "delete-target@example.com"
        )
        let retained = serviceAccount(
            id: "account-delete-retained",
            username: "delete-retained@example.com"
        )
        try fixture.store.cacheAccounts([target, retained])
        let targetIMAP = CredentialRecordKey(
            rawValue: "account:\(target.id.rawValue):imap-password"
        )
        let targetSMTP = CredentialRecordKey(
            rawValue: "account:\(target.id.rawValue):smtp-password"
        )
        let retainedIMAP = CredentialRecordKey(
            rawValue: "account:\(retained.id.rawValue):imap-password"
        )
        let retainedSMTP = CredentialRecordKey(
            rawValue: "account:\(retained.id.rawValue):smtp-password"
        )
        try await fixture.assembly.vault.store(Data("target-imap".utf8), for: targetIMAP)
        try await fixture.assembly.vault.store(Data("target-smtp".utf8), for: targetSMTP)
        try await fixture.assembly.vault.store(Data("retained-imap".utf8), for: retainedIMAP)
        try await fixture.assembly.vault.store(Data("retained-smtp".utf8), for: retainedSMTP)
        let transports = TransportFactoryCallProbe()
        let operations = fixture.makeOperations(
            accountRuntimeFactory: {
                AccountSetupService(
                    store: fixture.store,
                    credentials: fixture.assembly.vault,
                    smtpClientFactory: { host, port in
                        transports.recordSMTP()
                        return MailTransportClientFactory.smtpClient(host: host, port: port)
                    },
                    imapVerifier: { _, _, _, _ in
                        transports.recordIMAP()
                        return nil
                    }
                )
            }
        )
        await operations.reopenRuntimeConstruction()

        let result = try await operations.perform(
            .deleteAccount(
                PlainpostAccountDeletionPayload(accountID: target.id.rawValue)
            )
        )

        guard case .deleteAccount = result else {
            return XCTFail("Expected account deletion result.")
        }
        XCTAssertFalse(fixture.store.accounts.contains { $0.id == target.id })
        XCTAssertTrue(fixture.store.accounts.contains { $0.id == retained.id })
        let deletedIMAP = try await fixture.assembly.vault.load(targetIMAP)
        let deletedSMTP = try await fixture.assembly.vault.load(targetSMTP)
        let remainingIMAP = try await fixture.assembly.vault.load(retainedIMAP)
        let remainingSMTP = try await fixture.assembly.vault.load(retainedSMTP)
        XCTAssertNil(deletedIMAP)
        XCTAssertNil(deletedSMTP)
        XCTAssertEqual(remainingIMAP, Data("retained-imap".utf8))
        XCTAssertEqual(remainingSMTP, Data("retained-smtp".utf8))
        XCTAssertEqual(transports.snapshot(), .init(imap: 0, smtp: 0))
    }

    func testDeleteAccountRejectsNewForegroundWorkAndWaitsForExistingWork() async throws {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let account = serviceAccount(
            id: "account-delete-foreground-drain",
            username: "delete-foreground@example.com"
        )
        try fixture.store.cacheAccounts([account])
        let gate = BlockingAccountTestGate()
        let monitors = RecordingMailMonitorFactory()
        let operations = fixture.makeOperations(
            accountRuntimeFactory: {
                AccountSetupService(
                    store: fixture.store,
                    credentials: fixture.assembly.vault,
                    smtpClientFactory: { _, _ in UnsupportedSMTPSecurityClient() },
                    // The account test's IMAP check (the core's `VerifyIMAP` in the service), held.
                    imapVerifier: { _, _, _, _ in
                        await gate.block()
                        throw IMAPClientError.connectionFailed
                    }
                )
            },
            mailMonitorFactory: { monitors.make(signal: $0.realtime) }
        )
        await operations.reopenRuntimeConstruction()
        let monitor = try XCTUnwrap(monitors.monitor(at: 0))
        let setup = PlainpostAccountSetupPayload(
            displayName: account.displayName,
            email: account.email.rawValue,
            imapHost: account.imapHost,
            imapPort: account.imapPort,
            smtpHost: account.smtpHost,
            smtpPort: account.smtpPort,
            username: account.username,
            sentMailbox: account.sentMailbox,
            imapPassword: "foreground-secret",
            smtpPassword: "foreground-secret"
        )

        let existingWork = Task {
            try await operations.perform(.accountTest(setup))
        }
        await gate.waitUntilStarted()
        let deletion = Task {
            try await operations.perform(
                .deleteAccount(
                    PlainpostAccountDeletionPayload(accountID: account.id.rawValue)
                )
            )
        }
        for _ in 0..<200 { await Task.yield() }

        XCTAssertTrue(fixture.store.accounts.contains { $0.id == account.id })
        do {
            _ = try await operations.perform(.accountTest(setup))
            XCTFail("Expected new foreground work to be rejected during deletion.")
        } catch {
            XCTAssertEqual(error as? PlainpostServiceClientError, .operationFailed)
        }
        _ = try? await monitor.emit(account.id)

        await gate.release()
        do {
            _ = try await existingWork.value
            XCTFail("Expected the blocking account test to fail after release.")
        } catch {
            XCTAssertEqual(error as? IMAPClientError, .connectionFailed)
        }
        guard case .deleteAccount = try await deletion.value else {
            return XCTFail("Expected account deletion result.")
        }
        XCTAssertFalse(fixture.store.accounts.contains { $0.id == account.id })
    }

    func testDeleteAccountCancelsAndAwaitsIncrementalSharedClassifierBeforePreservingRetainedWork() async throws {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let target = serviceAccount(
            id: "account-delete-incremental-target",
            username: "incremental-target@example.com"
        )
        let retained = serviceAccount(
            id: "account-delete-incremental-retained",
            username: "incremental-retained@example.com"
        )
        try fixture.store.cacheAccounts([target, retained])
        for (account, suffix, uid) in [(target, "target", 201), (retained, "retained", 202)] {
            let message = serviceMessage(
                id: MessageID("message-incremental-\(suffix)"),
                threadID: ThreadID("thread-incremental-\(suffix)"),
                mailboxPath: "INBOX"
            )
            try fixture.store.cacheThread(MailThread(
                id: try XCTUnwrap(message.threadID),
                accountID: account.id,
                subjectNormalized: "incremental \(suffix)",
                participantEmails: [message.from]
            ))
            _ = try fixture.store.commitIncomingMessage(
                message,
                metadata: emptySearchMetadata,
                accountID: account.id,
                mailboxPath: "INBOX",
                uidValidity: 1,
                uid: uid,
                notificationEligible: false
            )
        }
        let provider = DeletionHoldingClassificationProvider()
        let operations = fixture.makeOperations(
            operationRuntimeFactory: {
                LocalOperationRuntime(
                    store: fixture.store,
                    credentials: fixture.assembly.vault,
                    aiProviderResolver: { _ in provider }
                )
            }
        )
        await operations.reopenRuntimeConstruction()
        let input = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "",
            providerID: provider.id,
            smartInboxRunRequest: .init(
                mode: .incremental,
                scope: .allAccounts,
                requestedLabelID: nil
            ),
            enqueueOnly: true
        )

        _ = try await operations.perform(.ai(input))
        await provider.waitUntilClassificationStarts()
        let sharedJob = try XCTUnwrap(
            fixture.store.jobs(limit: 20).first { $0.kind == .aiOperation }
        )
        let deletionProbe = AccountDeletionCompletionProbe()
        let deletion = Task {
            do {
                let result = try await operations.perform(
                    .deleteAccount(.init(accountID: target.id.rawValue))
                )
                await deletionProbe.finish(result: result)
            } catch {
                await deletionProbe.finish(error: error)
            }
        }
        defer {
            deletion.cancel()
            Task { await provider.releaseClassification() }
        }
        let clock = ContinuousClock()
        let deadline = clock.now.advanced(by: .seconds(10))
        var cancellationStarted = await provider.cancellationStarted()
        while !cancellationStarted, clock.now < deadline {
            try await Task.sleep(for: .milliseconds(5))
            cancellationStarted = await provider.cancellationStarted()
        }
        let deletionCompleted = await deletionProbe.isCompleted
        XCTAssertTrue(cancellationStarted)
        XCTAssertFalse(deletionCompleted)
        XCTAssertTrue(fixture.store.accounts.contains { $0.id == target.id })

        await provider.releaseClassification()
        _ = await deletion.value
        let deletionResult = try await deletionProbe.result()
        guard case .deleteAccount = deletionResult else {
            return XCTFail("Expected account deletion result.")
        }
        XCTAssertFalse(fixture.store.accounts.contains { $0.id == target.id })
        XCTAssertTrue(fixture.store.accounts.contains { $0.id == retained.id })
        let retainedJob = try fixture.store.job(id: sharedJob.id)
        XCTAssertEqual(retainedJob.id, sharedJob.id)
        XCTAssertEqual(retainedJob.state, .queued)
        XCTAssertNil(retainedJob.leaseToken)
        XCTAssertEqual(retainedJob.progress?.total, 1)

        _ = try await operations.perform(.ai(input))
        for _ in 0..<200 {
            if try fixture.store.job(id: sharedJob.id).state == .completed { break }
            try await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertEqual(try fixture.store.job(id: sharedJob.id).state, .completed)
    }

    func testVaultLockdownOwnsTransitionWhileAccountDeletionIsWaiting() async throws {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let account = serviceAccount(
            id: "account-delete-lockdown",
            username: "delete-lockdown@example.com"
        )
        try fixture.store.cacheAccounts([account])
        let gate = BlockingAccountTestGate()
        let scheduler = RecordingBackgroundJobWakeScheduler()
        let operations = fixture.makeOperations(
            backgroundJobWakeScheduler: scheduler,
            accountRuntimeFactory: {
                AccountSetupService(
                    store: fixture.store,
                    credentials: fixture.assembly.vault,
                    smtpClientFactory: { _, _ in UnsupportedSMTPSecurityClient() },
                    // The account test's IMAP check (the core's `VerifyIMAP` in the service), held.
                    imapVerifier: { _, _, _, _ in
                        await gate.block()
                        throw IMAPClientError.connectionFailed
                    }
                )
            }
        )
        await operations.reopenRuntimeConstruction()
        let setup = PlainpostAccountSetupPayload(
            displayName: account.displayName,
            email: account.email.rawValue,
            imapHost: account.imapHost,
            imapPort: account.imapPort,
            smtpHost: account.smtpHost,
            smtpPort: account.smtpPort,
            username: account.username,
            sentMailbox: account.sentMailbox,
            imapPassword: "lockdown-secret",
            smtpPassword: "lockdown-secret"
        )
        let existingWork = Task { try await operations.perform(.accountTest(setup)) }
        await gate.waitUntilStarted()
        let deletion = Task {
            try await operations.perform(
                .deleteAccount(
                    PlainpostAccountDeletionPayload(accountID: account.id.rawValue)
                )
            )
        }
        for _ in 0..<200 { await Task.yield() }
        let lockdown = Task { await operations.beginVaultLockdown() }
        for _ in 0..<200 { await Task.yield() }

        do {
            _ = try await operations.perform(.accountTest(setup))
            XCTFail("Expected lockdown to close runtime construction before waiting.")
        } catch {
            XCTAssertEqual(error as? CredentialVaultError, .locked)
        }

        await gate.release()
        _ = try? await existingWork.value
        guard case .deleteAccount = try await deletion.value else {
            return XCTFail("Expected the admitted deletion to complete.")
        }
        await lockdown.value
        await operations.confirmVaultLocked()
        let scheduledAt = await scheduler.scheduledAt
        XCTAssertNil(scheduledAt)
        do {
            _ = try await operations.perform(.accountTest(setup))
            XCTFail("Expected runtime construction to remain locked.")
        } catch {
            XCTAssertEqual(error as? CredentialVaultError, .locked)
        }
        do {
            _ = try await operations.perform(
                .deleteAccount(
                    PlainpostAccountDeletionPayload(accountID: account.id.rawValue)
                )
            )
            XCTFail("Expected deletion admitted after lockdown closure to fail.")
        } catch {
            XCTAssertEqual(error as? CredentialVaultError, .locked)
        }
    }

    func testBackgroundAgentOperationDrainsDurableJobsToTerminalState()
        async throws
    {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let draft = try fixture.store.createDraft(
            PlainpostFixtures.replyDraft,
            actor: PlainpostFixtures.codexActor
        )
        let request = try fixture.store.requestSend(
            draftID: draft.id,
            actor: PlainpostFixtures.codexActor,
            reason: "Agent drain verification"
        )
        let decision = PlainpostApprovalDecisionInput(
            requestID: request.id,
            actorID: PlainpostFixtures.guiUser.id
        )
        let job = try fixture.store.enqueueJob(
            PlainpostJobRequest(
                kind: .denySend,
                payloadJSON: String(
                    decoding: try JSONEncoder().encode(decision),
                    as: UTF8.self
                ),
                priority: 100,
                maxAttempts: 1,
                idempotencyKey: "agent-drain:\(request.id.rawValue)"
            )
        )
        let operations = fixture.makeOperations()
        await operations.reopenRuntimeConstruction()

        let result = try await operations.processBackgroundJobs()

        XCTAssertEqual(result.processedJobCount, 1)
        XCTAssertEqual(result.recoveredJobCount, 0)
        XCTAssertEqual(try fixture.store.job(id: job.id).state, .completed)
        XCTAssertEqual(
            try fixture.store.sendRequest(id: request.id).status,
            .denied
        )
    }

    func testBackgroundAgentContinuesAfterOneDurableJobFails()
        async throws
    {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let draft = try fixture.store.createDraft(
            PlainpostFixtures.replyDraft,
            actor: PlainpostFixtures.codexActor
        )
        let request = try fixture.store.requestSend(
            draftID: draft.id,
            actor: PlainpostFixtures.codexActor,
            reason: "Continue-after-failure verification"
        )
        let decision = PlainpostApprovalDecisionInput(
            requestID: request.id,
            actorID: PlainpostFixtures.guiUser.id
        )
        let decisionPayload = String(
            decoding: try JSONEncoder().encode(decision),
            as: UTF8.self
        )
        let failedJob = try fixture.store.enqueueJob(
            PlainpostJobRequest(
                kind: .denySend,
                payloadJSON: decisionPayload,
                priority: 200,
                maxAttempts: 1,
                idempotencyKey: "agent-drain-invalid"
            )
        )
        try await fixture.store.databasePool.write { database in
            try database.execute(
                sql: "UPDATE durable_jobs SET payload_json = '{}' WHERE id = ?",
                arguments: [failedJob.id]
            )
        }
        let successfulJob = try fixture.store.enqueueJob(
            PlainpostJobRequest(
                kind: .denySend,
                payloadJSON: String(
                    decoding: try JSONEncoder().encode(decision),
                    as: UTF8.self
                ),
                priority: 100,
                maxAttempts: 1,
                idempotencyKey: "agent-drain-valid"
            )
        )
        let operations = fixture.makeOperations()
        await operations.reopenRuntimeConstruction()

        let result = try await operations.processBackgroundJobs()

        XCTAssertEqual(result.processedJobCount, 2)
        XCTAssertEqual(
            try fixture.store.job(id: failedJob.id).state,
            .failed
        )
        XCTAssertEqual(
            try fixture.store.job(id: successfulJob.id).state,
            .completed
        )
        XCTAssertEqual(
            try fixture.store.sendRequest(id: request.id).status,
            .denied
        )
    }

    func testJobBecomingDueBetweenDrainAndWakeQueryContinuesCurrentDrainOnce()
        async throws
    {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let draft = try fixture.store.createDraft(
            PlainpostFixtures.replyDraft,
            actor: PlainpostFixtures.codexActor
        )
        let request = try fixture.store.requestSend(
            draftID: draft.id,
            actor: PlainpostFixtures.codexActor,
            reason: "Due-boundary wake verification"
        )
        let decision = PlainpostApprovalDecisionInput(
            requestID: request.id,
            actorID: PlainpostFixtures.guiUser.id
        )
        let drainTime = Date()
        let dueTime = drainTime.addingTimeInterval(60)
        let queryTime = dueTime.addingTimeInterval(1)
        let job = try fixture.store.enqueueJob(
            PlainpostJobRequest(
                kind: .denySend,
                payloadJSON: String(
                    decoding: try JSONEncoder().encode(decision),
                    as: UTF8.self
                ),
                priority: 100,
                maxAttempts: 1,
                idempotencyKey: "agent-due-boundary",
                availableAt: dueTime
            )
        )
        let clock = SequencedTestDateProvider([
            drainTime,
            queryTime,
        ])
        let scheduler = RecordingBackgroundJobWakeScheduler()
        let operations = fixture.makeOperations(
            backgroundJobWakeScheduler: scheduler,
            dateProvider: clock.now
        )
        await operations.reopenRuntimeConstruction()

        let initialDrain =
            try await operations.processBackgroundJobs()

        XCTAssertEqual(initialDrain.processedJobCount, 1)
        let completed = try fixture.store.job(id: job.id)
        XCTAssertEqual(completed.state, .completed)
        XCTAssertEqual(completed.attempt, 1)
        let fireCount = await scheduler.fireCount
        let scheduledAfterDrain = await scheduler.scheduledAt
        XCTAssertEqual(fireCount, 0)
        XCTAssertNil(scheduledAfterDrain)
        XCTAssertEqual(
            try fixture.store.sendRequest(id: request.id).status,
            .denied
        )
    }

    func testWakeEnteringBeforeFlightCleanupRunsOneAggregatedSuccessorDrain()
        async throws
    {
        let fixture = try await ServiceOperationsFixture()
        defer { fixture.cleanup() }
        let draft = try fixture.store.createDraft(
            PlainpostFixtures.replyDraft,
            actor: PlainpostFixtures.codexActor
        )
        let request = try fixture.store.requestSend(
            draftID: draft.id,
            actor: PlainpostFixtures.codexActor,
            reason: "Reentrant wake successor verification"
        )
        let decision = PlainpostApprovalDecisionInput(
            requestID: request.id,
            actorID: PlainpostFixtures.guiUser.id
        )
        let now = Date().addingTimeInterval(1)
        let clock = MutableTestDateProvider(now)
        let scheduler =
            ReentrantBeforeReturnBackgroundJobWakeScheduler()
        let operations = fixture.makeOperations(
            backgroundJobWakeScheduler: scheduler,
            dateProvider: clock.now
        )
        await operations.reopenRuntimeConstruction()
        let futureJob = try fixture.store.enqueueJob(
            PlainpostJobRequest(
                kind: .denySend,
                payloadJSON: String(
                    decoding: try JSONEncoder().encode(decision),
                    as: UTF8.self
                ),
                priority: 100,
                maxAttempts: 1,
                idempotencyKey: "agent-reentrant-future",
                availableAt: now.addingTimeInterval(3_600)
            )
        )

        let firstTask = Task {
            try await operations.processBackgroundJobs()
        }
        let replacementBlocked =
            await scheduler.waitUntilFutureReplacementIsBlocked()
        XCTAssertTrue(replacementBlocked)

        let dueJob = try fixture.store.enqueueJob(
            PlainpostJobRequest(
                kind: .denySend,
                payloadJSON: String(
                    decoding: try JSONEncoder().encode(decision),
                    as: UTF8.self
                ),
                priority: 200,
                maxAttempts: 1,
                idempotencyKey: "agent-reentrant-due",
                availableAt: now
            )
        )
        await scheduler.fireWhileReplacementIsBlocked()
        let reentrantActionStarted =
            await scheduler.waitUntilReentrantActionStarted()
        XCTAssertTrue(reentrantActionStarted)

        let joinedCall = BackgroundDrainCallProbe()
        let joinedTask = Task {
            await joinedCall.markStarted()
            do {
                await joinedCall.record(
                    try await operations.processBackgroundJobs()
                )
            } catch {
                await joinedCall.record(error)
            }
        }
        await joinedCall.waitUntilStarted()
        for _ in 0..<200 {
            await Task.yield()
        }
        await scheduler.releaseFutureReplacement()

        let firstResult = try await firstTask.value
        await joinedTask.value
        let reentrantActionCompleted =
            await scheduler.waitUntilReentrantActionCompleted()

        XCTAssertTrue(reentrantActionCompleted)
        XCTAssertEqual(
            firstResult,
            PlainpostBackgroundJobResult(
                recoveredJobCount: 0,
                processedJobCount: 1
            )
        )
        let joinedResult = await joinedCall.result
        XCTAssertEqual(joinedResult, firstResult)
        let joinedError = await joinedCall.errorDescription
        XCTAssertNil(joinedError)
        XCTAssertEqual(
            try fixture.store.job(id: dueJob.id).state,
            .completed
        )
        XCTAssertEqual(
            try fixture.store.job(id: dueJob.id).attempt,
            1
        )
        XCTAssertEqual(
            try fixture.store.job(id: futureJob.id).state,
            .queued
        )
        XCTAssertEqual(
            try fixture.store.job(id: futureJob.id).attempt,
            0
        )
        XCTAssertEqual(
            try fixture.store.sendRequest(id: request.id).status,
            .denied
        )
        let futureReplacementCount =
            await scheduler.futureReplacementCount
        let reentrantActionCount =
            await scheduler.reentrantActionCount
        XCTAssertEqual(futureReplacementCount, 2)
        XCTAssertEqual(reentrantActionCount, 1)
    }

    /// A Node-backed account in fallback, with one message in `mailbox` on a
    /// server that has MOVE and UIDPLUS and lists `serverMailboxes`.
    /// A Sync Node account in fallback with one message. Its refusals come before any route
    /// (the Direct one is the core's, none here: P4-g).
    private func nodeFallbackDeleteFixture(
        _ name: String, mailbox: String, serverMailboxes: [FallbackMailbox]
    ) async throws -> (ServiceOperationsFixture, PlainpostServiceOperations, MessageID) {
        let fixture = try await ServiceOperationsFixture()
        let account = serviceAccount(id: "account-\(name)", username: "\(name)@example.com")
        let message = serviceMessage(id: MessageID("msg_\(name)"), threadID: ThreadID("thread-\(name)"), mailboxPath: mailbox)
        try fixture.store.cacheAccounts([account])
        try fixture.store.cacheMailboxes(([FallbackMailbox(path: mailbox)] + serverMailboxes).map {
            Mailbox(id: MailboxID("\(name)-\($0.path)"), accountID: account.id, name: $0.path, path: $0.path, specialUse: $0.specialUse)
        })
        try fixture.store.cacheThread(MailThread(
            id: try XCTUnwrap(message.threadID), accountID: account.id,
            subjectNormalized: name, participantEmails: [message.from]
        ))
        _ = try fixture.store.commitIncomingMessage(
            message, metadata: emptySearchMetadata, accountID: account.id,
            mailboxPath: mailbox, uidValidity: 9_100, uid: 75, notificationEligible: false
        )
        let direct = try fixture.store.mailSource(accountID: account.id)
        let node = try fixture.store.replaceMailSource(direct.nodeBacked(
            nodeID: "30000000-0000-4000-8000-000000000802",
            logicalMailboxID: String(repeating: "B", count: 42) + "A",
            providerIdentity: account.username
        ), expectedGeneration: direct.generation)
        try fixture.store.replaceMailSource(node.withMode(.fallback), expectedGeneration: node.generation)
        let operations = fixture.makeOperations()
        await operations.reopenRuntimeConstruction()
        return (fixture, operations, message.id)
    }

    private struct FallbackMailbox {
        var path: String
        var specialUse: String? = nil
    }

    func testNodeBackedAccountRefusesDeletePermanently() async throws {
        let (fixture, operations, messageID) = try await nodeFallbackDeleteFixture(
            "fallback-permanent", mailbox: "Trash", serverMailboxes: []
        )
        defer { fixture.cleanup() }

        do {
            _ = try await operations.perform(
                .delete(PlainpostMailActionPayload(messageID: messageID.rawValue, permanent: true))
            )
            XCTFail("your server never erases, and its fallback mustn't either")
        } catch PlainpostError.validationFailed {}
    }

    /// A second Inbox UID of the same message, as a server that delivered it twice holds it.
    private func addDuplicateInboxCopy(
        of messageID: MessageID, uid: Int, uidValidity: Int, fixture: ServiceOperationsFixture
    ) throws {
        let message = try XCTUnwrap(try fixture.store.messageSummary(id: messageID))
        let accountID = try XCTUnwrap(fixture.store.accountID(forMessageID: messageID))
        _ = try fixture.store.commitIncomingMessage(
            message, metadata: emptySearchMetadata, accountID: accountID,
            mailboxPath: "INBOX", uidValidity: uidValidity, uid: uid, notificationEligible: false
        )
    }

}

private let emptySearchMetadata = IncomingMessageSearchMetadata(
    to: [],
    cc: [],
    bcc: [],
    attachments: [],
    messageIdentifiers: []
)

private func serviceAccount(id: String, username: String) -> Account {
    Account(
        id: AccountID(id),
        displayName: username,
        email: EmailAddress(username),
        username: username,
        sentMailbox: "Sent",
        imapHost: "127.0.0.1",
        imapPort: 1,
        smtpHost: "127.0.0.1",
        smtpPort: 1
    )
}

private func replacingIMAPEndpoint(
    _ account: Account,
    port: UInt16
) -> Account {
    Account(
        id: account.id,
        displayName: account.displayName,
        email: account.email,
        username: account.username,
        sentMailbox: account.sentMailbox,
        imapHost: "127.0.0.1",
        imapPort: port,
        smtpHost: account.smtpHost,
        smtpPort: account.smtpPort
    )
}

private func serviceMessage(
    id: MessageID,
    threadID: ThreadID,
    mailboxPath: String
) -> MessageSummary {
    MessageSummary(
        id: id,
        threadID: threadID,
        from: EmailAddress("sender@example.com"),
        fromDisplayName: "Sender",
        subject: "Canonical remote action",
        preview: "Canonical remote action body",
        smartCategory: .personal,
        labels: [],
        isSeen: false,
        mailboxPath: mailboxPath,
        isDeleted: false,
        body: "Canonical remote action body",
        sentAt: Date(timeIntervalSince1970: 1_720_000_000),
        to: [EmailAddress("recipient@example.com")]
    )
}

private func storeIMAPPassword(
    _ password: String,
    accountID: AccountID,
    fixture: ServiceOperationsFixture
) async throws {
    try await fixture.assembly.vault.store(
        Data(password.utf8),
        for: CredentialRecordKey(
            rawValue: "account:\(accountID.rawValue):imap-password"
        )
    )
}

private func XCTAssertThrowsErrorAsync<T>(
    _ expression: @autoclosure () async throws -> T,
    file: StaticString = #filePath,
    line: UInt = #line
) async {
    do {
        _ = try await expression()
        XCTFail("Expected operation to throw.", file: file, line: line)
    } catch {}
}

private actor FixedVaultKeyProvider: VaultKeyProvider {
    private let key = Data(repeating: 0x47, count: 32)

    func createIfMissing() async throws {}

    func load(interactive: Bool, prompt: String?) async throws -> Data? {
        key
    }

    func countMatchingItems() async throws -> Int {
        1
    }
}

private final class ServiceOperationsFixture: @unchecked Sendable {
    let applicationSupportURL: URL
    let store: SQLiteMailStore
    let assembly: SQLiteCredentialVaultAssembly

    init() async throws {
        applicationSupportURL = FileManager.default.temporaryDirectory
            .appendingPathComponent(
                "plainpost-service-operations-\(UUID().uuidString)",
                isDirectory: true
            )
        try FileManager.default.createDirectory(
            at: applicationSupportURL,
            withIntermediateDirectories: true
        )
        let databaseURL = applicationSupportURL.appendingPathComponent("plainpost.sqlite")
        store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        assembly = SQLiteCredentialVaultAssembly(
            store: store,
            provider: FixedVaultKeyProvider()
        )
        try await assembly.unlockForeground(prompt: "Test-only in-memory vault unlock")
    }

    func cleanup() {
        try? FileManager.default.removeItem(at: applicationSupportURL)
    }

    func makeOperations(
        backgroundJobWakeScheduler:
            (any BackgroundJobWakeScheduling)? = nil,
        dateProvider: @escaping @Sendable () -> Date = { Date() },
        accountRuntimeFactory: (@Sendable () -> AccountSetupService)? = nil,
        operationRuntimeFactory: (@Sendable () -> LocalOperationRuntime)? = nil,
        mailMonitorFactory: @escaping @Sendable (
            ServiceMailSignals
        ) -> any ServiceMailMonitoring = { _ in NoopServiceMailMonitor() }
    ) -> PlainpostServiceOperations {
        PlainpostServiceOperations(
            applicationSupportURL: applicationSupportURL,
            store: store,
            assembly: assembly,
            backgroundJobWakeScheduler: backgroundJobWakeScheduler,
            dateProvider: dateProvider,
            accountRuntimeFactory: accountRuntimeFactory,
            operationRuntimeFactory: operationRuntimeFactory,
            mailMonitorFactory: mailMonitorFactory, nodeMailWriter: store
        )
    }
}

private actor NoopServiceMailMonitor: ServiceMailMonitoring {
    func start() {}
    func stop() {}
}

private final class RecordingMailMonitorFactory: @unchecked Sendable {
    private let lock = NSLock()
    private let blockStops: Bool
    private var monitors: [RecordingServiceMailMonitor] = []

    init(blockStops: Bool = false) {
        self.blockStops = blockStops
    }

    var count: Int { lock.withLock { monitors.count } }

    func make(
        signal: @escaping ServiceMailSignal
    ) -> any ServiceMailMonitoring {
        let monitor = RecordingServiceMailMonitor(
            signal: signal,
            blockStop: blockStops
        )
        lock.withLock { monitors.append(monitor) }
        return monitor
    }

    func monitor(at index: Int) -> RecordingServiceMailMonitor? {
        lock.withLock {
            monitors.indices.contains(index) ? monitors[index] : nil
        }
    }
}

private actor RecordingServiceMailMonitor: ServiceMailMonitoring {
    private(set) var startCount = 0
    private(set) var stopCount = 0
    private let signal: ServiceMailSignal
    private let blockStop: Bool
    private var stopContinuation: CheckedContinuation<Void, Never>?

    init(
        signal: @escaping ServiceMailSignal,
        blockStop: Bool
    ) {
        self.signal = signal
        self.blockStop = blockStop
    }

    func start() {
        startCount += 1
    }

    func stop() async {
        stopCount += 1
        guard blockStop else { return }
        await withCheckedContinuation { stopContinuation = $0 }
    }

    func emit(_ accountID: AccountID) async throws {
        try await signal(accountID)
    }

    func releaseStop() {
        stopContinuation?.resume()
        stopContinuation = nil
    }
}

private actor ServiceCompletionRecorder {
    private(set) var isFinished = false

    func finish() {
        isFinished = true
    }
}

private func waitForServiceCondition(
    timeout: Duration = .seconds(2),
    _ predicate: @escaping @Sendable () async -> Bool
) async throws {
    let deadline = ContinuousClock.now.advanced(by: timeout)
    while !(await predicate()) {
        guard ContinuousClock.now < deadline else {
            XCTFail("Timed out waiting for service condition")
            return
        }
        try await Task.sleep(for: .milliseconds(10))
    }
}

private actor AccountDeletionCompletionProbe {
    private var completedResult: PlainpostForegroundOperationResult?
    private var completedError: Error?

    var isCompleted: Bool {
        completedResult != nil || completedError != nil
    }

    func finish(result: PlainpostForegroundOperationResult) {
        completedResult = result
    }

    func finish(error: Error) {
        completedError = error
    }

    func result() throws -> PlainpostForegroundOperationResult {
        if let completedError { throw completedError }
        return try XCTUnwrap(completedResult)
    }
}

private final class DeletionHoldingClassificationProvider: AIProvider, @unchecked Sendable {
    let id = "deletion-holding"
    let displayName = "Deletion Holding"
    let capabilities = AICapabilities(
        supportsChat: true,
        supportsEmbeddings: false,
        supportsJSONMode: true,
        supportsStreaming: false,
        maxContextTokens: 4_096,
        runsLocally: true
    )
    private let controller = DeletionHoldingClassificationController()

    func waitUntilClassificationStarts() async {
        await controller.waitUntilClassificationStarts()
    }

    func cancellationStarted() async -> Bool {
        await controller.cancellationStarted
    }

    func releaseClassification() async {
        await controller.release()
    }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        .init(text: "Generated", modelID: id, localOnly: true)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse {
        throw AIProviderError.unavailable
    }

    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse {
        throw AIProviderError.unavailable
    }

    func classifyBatch(
        _ request: AIClassificationBatchRequest
    ) async throws -> AIClassificationBatchResponse {
        try await controller.classify(request)
    }

    func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse {
        throw AIProviderError.unavailable
    }
}

private actor DeletionHoldingClassificationController {
    private var started = false
    private(set) var cancellationStarted = false
    private var startWaiters: [CheckedContinuation<Void, Never>] = []
    private var releaseContinuation: CheckedContinuation<Void, Never>?
    private var attempt = 0

    func waitUntilClassificationStarts() async {
        guard !started else { return }
        await withCheckedContinuation { startWaiters.append($0) }
    }

    func classify(
        _ request: AIClassificationBatchRequest
    ) async throws -> AIClassificationBatchResponse {
        attempt += 1
        if attempt > 1 {
            return AIClassificationBatchResponse(results: request.messages.map {
                AIClassificationCandidate(
                    id: $0.id.rawValue,
                    category: SmartCategory.newsletter.rawValue,
                    priority: SmartPriority.normal.rawValue,
                    requiresAction: false,
                    confidence: 0.9
                )
            })
        }
        started = true
        let waiters = startWaiters
        startWaiters.removeAll()
        waiters.forEach { $0.resume() }
        await withTaskCancellationHandler {
            await withCheckedContinuation { releaseContinuation = $0 }
        } onCancel: {
            Task { await self.markCancellationStarted() }
        }
        try Task.checkCancellation()
        throw CancellationError()
    }

    func release() {
        releaseContinuation?.resume()
        releaseContinuation = nil
    }

    private func markCancellationStarted() {
        cancellationStarted = true
    }
}

private final class TransportFactoryCallProbe: @unchecked Sendable {
    struct Snapshot: Equatable {
        let imap: Int
        let smtp: Int
    }

    private let lock = NSLock()
    private var imapCalls = 0
    private var smtpCalls = 0

    func recordIMAP() {
        lock.withLock { imapCalls += 1 }
    }

    func recordSMTP() {
        lock.withLock { smtpCalls += 1 }
    }

    func snapshot() -> Snapshot {
        lock.withLock { Snapshot(imap: imapCalls, smtp: smtpCalls) }
    }
}

private actor BlockingAccountTestGate {
    private var started = false
    private var releaseContinuation: CheckedContinuation<Void, Never>?
    private var startContinuations: [CheckedContinuation<Void, Never>] = []

    func block() async {
        started = true
        let continuations = startContinuations
        startContinuations.removeAll()
        continuations.forEach { $0.resume() }
        await withCheckedContinuation { releaseContinuation = $0 }
    }

    func waitUntilStarted() async {
        guard !started else { return }
        await withCheckedContinuation { startContinuations.append($0) }
    }

    func release() {
        releaseContinuation?.resume()
        releaseContinuation = nil
    }
}

private actor RecordingBackgroundJobWakeScheduler:
    BackgroundJobWakeScheduling
{
    private(set) var scheduledAt: Date?
    private var action: (@Sendable () async -> Void)?
    private(set) var fireCount = 0

    func replaceWake(
        at date: Date?,
        action: @escaping @Sendable () async -> Void
    ) {
        scheduledAt = date
        self.action = date == nil ? nil : action
    }

    func fire() async {
        let current = action
        action = nil
        scheduledAt = nil
        guard current != nil else { return }
        fireCount += 1
        await current?()
    }
}

private actor ReentrantBeforeReturnBackgroundJobWakeScheduler:
    BackgroundJobWakeScheduling
{
    private(set) var futureReplacementCount = 0
    private(set) var reentrantActionCount = 0
    private var didBlockFutureReplacement = false
    private var futureReplacementIsBlocked = false
    private var blockedAction: (@Sendable () async -> Void)?
    private var replacementRelease:
        CheckedContinuation<Void, Never>?
    private var reentrantActionStarted = false
    private var reentrantActionCompleted = false

    func replaceWake(
        at date: Date?,
        action: @escaping @Sendable () async -> Void
    ) async {
        guard date != nil else { return }
        futureReplacementCount += 1
        guard !didBlockFutureReplacement else { return }
        didBlockFutureReplacement = true
        futureReplacementIsBlocked = true
        blockedAction = action
        await withCheckedContinuation {
            replacementRelease = $0
        }
        futureReplacementIsBlocked = false
        blockedAction = nil
    }

    func waitUntilFutureReplacementIsBlocked() async -> Bool {
        await waitUntil { futureReplacementIsBlocked }
    }

    func fireWhileReplacementIsBlocked() {
        guard let blockedAction else { return }
        reentrantActionCount += 1
        Task {
            reentrantActionStarted = true
            await blockedAction()
            reentrantActionCompleted = true
        }
    }

    func waitUntilReentrantActionStarted() async -> Bool {
        await waitUntil { reentrantActionStarted }
    }

    func waitUntilReentrantActionCompleted() async -> Bool {
        await waitUntil { reentrantActionCompleted }
    }

    func releaseFutureReplacement() {
        let continuation = replacementRelease
        replacementRelease = nil
        continuation?.resume()
    }

    private func waitUntil(
        _ predicate: () -> Bool
    ) async -> Bool {
        for _ in 0..<500 {
            if predicate() {
                return true
            }
            try? await Task.sleep(for: .milliseconds(1))
        }
        return false
    }
}

private final class MutableTestDateProvider: @unchecked Sendable {
    private let lock = NSLock()
    private var date: Date

    init(_ date: Date) {
        self.date = date
    }

    func now() -> Date {
        lock.withLock { date }
    }

    func set(_ date: Date) {
        lock.withLock { self.date = date }
    }
}

private final class SequencedTestDateProvider: @unchecked Sendable {
    private let lock = NSLock()
    private var dates: [Date]

    init(_ dates: [Date]) {
        precondition(!dates.isEmpty)
        self.dates = dates
    }

    func now() -> Date {
        lock.withLock {
            if dates.count > 1 {
                return dates.removeFirst()
            }
            return dates[0]
        }
    }
}

private actor BackgroundDrainCallProbe {
    private(set) var result: PlainpostBackgroundJobResult?
    private(set) var errorDescription: String?
    private var started = false
    private var startedWaiters: [CheckedContinuation<Void, Never>] = []

    var isCompleted: Bool {
        result != nil || errorDescription != nil
    }

    func markStarted() {
        started = true
        let waiters = startedWaiters
        startedWaiters.removeAll()
        waiters.forEach { $0.resume() }
    }

    func waitUntilStarted() async {
        guard !started else { return }
        await withCheckedContinuation {
            startedWaiters.append($0)
        }
    }

    func record(_ result: PlainpostBackgroundJobResult) {
        self.result = result
    }

    func record(_ error: Error) {
        errorDescription = String(describing: error)
    }
}
