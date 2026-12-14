import Foundation
import os
import SQLite3
import XCTest
@testable import PlainpostAI
import PlainpostAccounts
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperations
@testable import PlainpostOperationRuntime
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostTestSupport
import PlainpostCoreBridge
import PlainpostNodeSeeding
import GRDB

final class LocalOperationsTests: XCTestCase {
    override func setUp() {
        super.setUp()
        // Synced mail runs its rules in the Go core, as in the apps.
        PlainpostCoreRuntime.startForTesting()
    }

    /// A job queued for later (a send's Undo window) has no signal of its own when it falls
    /// due: the in-process worker wakes itself, or the send would wait for the next signal.
    func testInProcessWorkerWakesItselfForAJobQueuedForLater() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let account = PlainpostFixtures.personalAccount
        _ = try store.replaceMailSource(
            AccountMailSource.direct(account.id).nodeBacked(
                nodeID: "40000000-0000-4000-8000-000000000920",
                logicalMailboxID: String(repeating: "W", count: 42) + "A",
                providerIdentity: account.email.rawValue
            ),
            expectedGeneration: 0
        )
        let draft = try store.createDraft(PlainpostFixtures.replyDraft, actor: PlainpostFixtures.codexActor)
        let request = try store.requestSend(draftID: draft.id, actor: PlainpostFixtures.codexActor, reason: "Undo window")
        let job = try store.enqueueJob(try approvalJob(
            kind: .approvedDelivery,
            input: PlainpostApprovalDecisionInput(requestID: request.id, actorID: PlainpostFixtures.guiUser.id),
            priority: 100,
            key: "in-process-wake",
            availableAt: Date().addingTimeInterval(0.4)
        ))
        let handedOff = ApprovedSendRecorder()
        let worker = InProcessOperationWorkerSignal(runtime: LocalOperationRuntime(
            store: store, credentials: InMemoryCredentialVault(), allowedJobKinds: [.approvedDelivery],
            nodeModeApprovedSendHandoff: { @Sendable work in handedOff.record(work) }
        ))

        try await worker.signalWork()
        await worker.waitUntilIdle()
        XCTAssertEqual(try store.job(id: job.id).state, .queued, "not due yet")

        // Nothing signals again; the worker's own wake runs the job once it is due.
        for _ in 0..<100 where try store.job(id: job.id).state != .completed {
            try await Task.sleep(for: .milliseconds(50))
        }
        XCTAssertEqual(try store.job(id: job.id).state, .completed)
        XCTAssertEqual(handedOff.sends.map(\.requestID), [request.id])
    }

    func testInteractiveAIRejectsInjectedNonLocalProviderBeforeGeneration() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try store.cacheOwnedTestMessage(PlainpostFixtures.aliceMessage)
        let provider = NonLocalAIProviderProbe()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let input = PlainpostAIOperationInput(
            operation: .summarizeMessage,
            recordID: PlainpostFixtures.aliceMessage.id.rawValue,
            accountID: PlainpostFixtures.personalAccount.id,
            providerID: provider.id
        )
        _ = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: String(
                    decoding: try JSONEncoder().encode(input),
                    as: UTF8.self
                ),
                maxAttempts: 1,
                idempotencyKey: "reject-non-local-provider"
            )
        )

        do {
            _ = try await runtime.processNextJob()
            XCTFail("Expected a non-local provider to be rejected.")
        } catch {
            XCTAssertEqual(error as? AIProviderError, .remoteEndpointDisallowed)
            XCTAssertEqual(provider.generationCount, 0)
        }
    }

    func testOpenRouterRejectionFailsNowWithItsReason() {
        let job = PlainpostDurableJob(
            id: "job-ai-rejected", kind: .aiOperation, payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .running, attempt: 1, maxAttempts: 5, leaseToken: "lease", idempotencyKey: "ai-rejected"
        )
        let rejected = LocalOperationFailurePolicy.disposition(
            error: RemoteAIError(.openRouter, .requestFailed(status: 401, message: "No auth credentials found")), job: job
        )
        XCTAssertEqual(rejected.code, "AI_PROVIDER_REJECTED")
        XCTAssertEqual(rejected.message, AIProviderFailure.unauthorized.message(for: .openRouter))
        XCTAssertNil(rejected.retryAt)

        let badRequest = LocalOperationFailurePolicy.disposition(
            error: RemoteAIError(.openRouter, .requestFailed(status: 400, message: "response_format not supported")), job: job
        )
        XCTAssertNil(badRequest.retryAt)
        XCTAssertEqual(badRequest.message, AIProviderFailure.badRequest.message(for: .openRouter))
    }

    func testTransientOpenRouterFailureRetriesWithItsReason() {
        let job = PlainpostDurableJob(
            id: "job-ai-transient", kind: .aiOperation, payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .running, attempt: 1, maxAttempts: 5, leaseToken: "lease", idempotencyKey: "ai-transient"
        )
        for reason in [RemoteAIError.Reason.requestFailed(status: 429, message: ""), .unreachable, .requestFailed(status: 503, message: "")] {
            let error = RemoteAIError(.openRouter, reason)
            let disposition = LocalOperationFailurePolicy.disposition(error: error, job: job)
            XCTAssertEqual(disposition.code, "AI_PROVIDER_UNAVAILABLE")
            XCTAssertEqual(disposition.message, error.failureMessage)
            XCTAssertNotNil(disposition.retryAt)
        }
    }

    func testRejectedSummaryJobFailsOnFirstAttemptWithTheReason() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try store.cacheOwnedTestMessage(PlainpostFixtures.aliceMessage)
        let provider = RejectingOpenRouterProbe(error: RemoteAIError(.openRouter, .requestFailed(status: 402, message: "Insufficient credits")))
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let input = PlainpostAIOperationInput(
            operation: .summarizeMessage,
            recordID: PlainpostFixtures.aliceMessage.id.rawValue,
            accountID: PlainpostFixtures.personalAccount.id,
            providerID: provider.id
        )
        let job = try store.enqueueJob(PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
            maxAttempts: 5,
            idempotencyKey: "rejected-summary"
        ))

        _ = try? await runtime.processNextJob()

        let finished = try store.job(id: job.id)
        XCTAssertEqual(finished.state, .failed)
        XCTAssertEqual(finished.errorMessage, AIProviderFailure.paymentRequired.message(for: .openRouter))
        XCTAssertEqual(provider.callCount, 1, "a permanent rejection must not be retried")
    }

    // The Mac service runs AI through LocalOperationClient and maps errors for XPC from
    // `validationFailed(message)`; a raw RemoteAIError would reach the app as a generic failure.
    func testServiceClientReportsARejectedAIJobInTheShapeThatCrossesXPC() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try store.cacheOwnedTestMessage(PlainpostFixtures.aliceMessage)
        let provider = RejectingOpenRouterProbe(error: RemoteAIError(.openRouter, .requestFailed(status: 402, message: "Insufficient credits")))
        let client = LocalOperationClient(runtime: LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        ))

        do {
            _ = try await client.executeAI(PlainpostAIOperationInput(
                operation: .summarizeMessage,
                recordID: PlainpostFixtures.aliceMessage.id.rawValue,
                accountID: PlainpostFixtures.personalAccount.id,
                providerID: provider.id
            ))
            XCTFail("Expected the rejection to surface")
        } catch {
            XCTAssertEqual(error as? PlainpostError, .validationFailed(AIProviderFailure.paymentRequired.message(for: .openRouter)))
        }
        XCTAssertEqual(provider.callCount, 1)
    }

    // The message names the Settings button the user actually sees.
    func testReauthorizationFailurePointsAtSignInAgain() {
        let job = PlainpostDurableJob(
            id: "job-reauthorize", kind: .aiOperation, payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .running, leaseToken: "lease", idempotencyKey: "reauthorize"
        )
        let disposition = LocalOperationFailurePolicy.disposition(
            error: MailCredentialError.reauthorizationRequired, job: job, now: Date()
        )
        XCTAssertEqual(disposition.code, "MAIL_REAUTHORIZATION_REQUIRED")
        XCTAssertEqual(disposition.message, "This account’s sign-in has expired. Open the account in Settings to fix it.")
    }

    func testSQLiteContentionFailurePolicyUsesDeterministicBoundedRetry() throws {
        let now = Date(timeIntervalSince1970: 2_000_000_000)
        let job = PlainpostDurableJob(
            id: "job-contention-a",
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .running,
            attempt: 3,
            maxAttempts: 5,
            leaseToken: "lease",
            idempotencyKey: "contention-a"
        )

        let first = LocalOperationFailurePolicy.disposition(
            error: SQLiteMailStoreError.transientContention,
            job: job,
            now: now
        )
        let repeated = LocalOperationFailurePolicy.disposition(
            error: SQLiteMailStoreError.transientContention,
            job: job,
            now: now
        )
        let otherJob = PlainpostDurableJob(
            id: "job-contention-b",
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .running,
            attempt: job.attempt,
            maxAttempts: job.maxAttempts,
            leaseToken: "lease",
            idempotencyKey: "contention-b"
        )
        let other = LocalOperationFailurePolicy.disposition(
            error: SQLiteMailStoreError.transientContention,
            job: otherJob,
            now: now
        )
        let base = pow(2, Double(job.attempt)) * 2
        let delay = try XCTUnwrap(first.retryAt).timeIntervalSince(now)

        XCTAssertEqual(first.code, "DATABASE_BUSY")
        XCTAssertEqual(first.message, "The local mail database is busy. Plainpost will retry automatically.")
        XCTAssertFalse(first.message.localizedCaseInsensitiveContains("secret"))
        XCTAssertEqual(first.retryAt, repeated.retryAt)
        XCTAssertNotEqual(first.retryAt, other.retryAt)
        XCTAssertGreaterThanOrEqual(delay, base * 0.8)
        XCTAssertLessThanOrEqual(delay, base * 1.2)
        XCTAssertLessThanOrEqual(LocalOperationFailurePolicy.retryDelay(attempt: 20, jobID: job.id), 300)

        let exhausted = PlainpostDurableJob(
            id: job.id,
            kind: job.kind,
            payloadJSON: job.payloadJSON,
            state: .running,
            attempt: job.maxAttempts,
            maxAttempts: job.maxAttempts,
            leaseToken: "lease",
            idempotencyKey: job.idempotencyKey
        )
        XCTAssertNil(LocalOperationFailurePolicy.disposition(
            error: SQLiteMailStoreError.transientContention,
            job: exhausted,
            now: now
        ).retryAt)
    }

    func testValidationFailurePolicyRemainsPermanent() {
        let job = PlainpostDurableJob(
            id: "job-validation",
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .running,
            attempt: 1,
            maxAttempts: 5,
            leaseToken: "lease",
            idempotencyKey: "validation"
        )

        let disposition = LocalOperationFailurePolicy.disposition(
            error: PlainpostError.validationFailed("Mailbox selection is invalid."),
            job: job,
            now: Date(timeIntervalSince1970: 2_000_000_000)
        )

        XCTAssertEqual(disposition.code, "VALIDATION_FAILED")
        XCTAssertEqual(disposition.message, "Mailbox selection is invalid.")
        XCTAssertNil(disposition.retryAt)
    }

    func testUnconfiguredGoogleOAuthFailsWithoutRetrying() {
        let job = PlainpostDurableJob(
            id: "job-google-client-missing",
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .running,
            attempt: 1,
            maxAttempts: 5,
            leaseToken: "lease",
            idempotencyKey: "google-client-missing"
        )

        let disposition = LocalOperationFailurePolicy.disposition(
            error: MailCredentialError.oauthNotConfigured,
            job: job
        )

        XCTAssertEqual(disposition.code, "GOOGLE_OAUTH_NOT_CONFIGURED")
        XCTAssertNil(disposition.retryAt)
    }

    func testIMAPFailurePolicyUsesSanitizedSpecificReasons() {
        let job = PlainpostDurableJob(
            id: "job-imap-failure-policy",
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .running,
            attempt: 1,
            maxAttempts: 5,
            leaseToken: "lease",
            idempotencyKey: "imap-failure-policy"
        )
        let cases: [(IMAPClientError, String, String)] = [
            (.authenticationFailed, "IMAP_AUTHENTICATION_REJECTED", "The mail server rejected the saved account credentials."),
            (.connectionLimit, "IMAP_CONNECTION_LIMIT", "The mail server has too many simultaneous connections. Plainpost will retry."),
            (.throttled, "IMAP_THROTTLED", "The mail server temporarily limited synchronization. Plainpost will retry."),
            (.tlsFailed, "IMAP_TLS_FAILED", "Plainpost could not establish a trusted secure connection to the mail server."),
            (.timedOut, "IMAP_NETWORK_UNAVAILABLE", "The mail server did not respond in time. Plainpost will retry."),
            (.connectionFailed, "IMAP_NETWORK_UNAVAILABLE", "Plainpost could not reach the mail server. Plainpost will retry."),
            (.resourceLimit, "IMAP_RESOURCE_LIMIT", "The mail server response exceeded Plainpost's safety limit."),
        ]

        for (error, code, message) in cases {
            let disposition = LocalOperationFailurePolicy.disposition(
                error: error,
                job: job,
                now: Date(timeIntervalSince1970: 2_000_000_000)
            )
            XCTAssertEqual(disposition.code, code)
            XCTAssertEqual(disposition.message, message)
        }

        let protocolDisposition = LocalOperationFailurePolicy.disposition(
            error: IMAPClientError.protocolError("server-only detail"),
            job: job,
            now: Date(timeIntervalSince1970: 2_000_000_000)
        )
        XCTAssertEqual(protocolDisposition.code, "IMAP_PROTOCOL_ERROR")
        XCTAssertEqual(protocolDisposition.message, "The mail server returned an unsupported response.")
        XCTAssertFalse(protocolDisposition.message.contains("server-only detail"))
    }

    func testRuntimeAnchorsRetryAtToFailureTimeInsteadOfClaimTime() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let claimTime = Date(timeIntervalSince1970: 2_000_000_000)
        let failureTime = claimTime.addingTimeInterval(600)
        let input = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "",
            providerID: "failure-time"
        )
        let job = try store.enqueueJob(try Self.aiRequest(
            input: input,
            priority: 100,
            key: "failure-time-anchor"
        ))
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in throw FailureTimeTestError.transient },
            failureDateProvider: { failureTime }
        )

        do {
            _ = try await runtime.processNextJob(now: claimTime)
            XCTFail("Expected the injected transient failure.")
        } catch FailureTimeTestError.transient {
            let queued = try store.job(id: job.id)
            let expectedRetryAt = failureTime.addingTimeInterval(
                LocalOperationFailurePolicy.retryDelay(attempt: queued.attempt, jobID: queued.id)
            )
            XCTAssertEqual(queued.state, .queued)
            XCTAssertGreaterThan(queued.availableAt, failureTime)
            XCTAssertEqual(
                queued.availableAt.timeIntervalSince1970,
                expectedRetryAt.timeIntervalSince1970,
                accuracy: 0.001
            )
        }
    }

    func testBackgroundAgentOwnsMailAndAIJobKinds() {
        XCTAssertEqual(
            PlainpostBackgroundAgentJobPolicy.allowedKinds,
            [
                .approvedDelivery, .denySend, .aiOperation,
            ]
        )
    }

    func testBackgroundAgentPendingWorkIgnoresAcknowledgedManualPause() {
        let manualPause = PlainpostDurableJob(
            id: "manual-pause",
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .paused,
            idempotencyKey: "manual-pause",
            pauseReason: "user-requested"
        )

        XCTAssertFalse(PlainpostBackgroundAgentJobPolicy.hasPendingWork([manualPause]))
    }

    func testBackgroundAgentPendingWorkIgnoresAcknowledgedLowPowerPause() {
        let lowPowerPause = PlainpostDurableJob(
            id: "low-power-pause",
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .paused,
            idempotencyKey: "low-power-pause",
            pauseReason: "low-power"
        )

        XCTAssertFalse(PlainpostBackgroundAgentJobPolicy.hasPendingWork([lowPowerPause]))
    }

    func testBackgroundAgentPendingWorkRetainsUnacknowledgedPauseRequest() {
        let awaitingAcknowledgement = PlainpostDurableJob(
            id: "pause-requested",
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            state: .running,
            leaseToken: "lease",
            cancellationRequested: false,
            pauseRequested: true,
            idempotencyKey: "pause-requested"
        )

        XCTAssertTrue(PlainpostBackgroundAgentJobPolicy.hasPendingWork([awaitingAcknowledgement]))
    }

    func testRunUntilTerminalStateContinuesAfterCompetingJobFails() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let draft = try store.createDraft(PlainpostFixtures.replyDraft, actor: PlainpostFixtures.codexActor)
        let request = try store.requestSend(
            draftID: draft.id,
            actor: PlainpostFixtures.codexActor,
            reason: "Runtime target"
        )
        let missing = PlainpostApprovalDecisionInput(
            requestID: SendRequestID("missing-request"),
            actorID: PlainpostFixtures.guiUser.id
        )
        let target = PlainpostApprovalDecisionInput(
            requestID: request.id,
            actorID: PlainpostFixtures.guiUser.id
        )
        let competing = try store.enqueueJob(try approvalJob(
            kind: .denySend,
            input: target,
            priority: 200,
            key: "competing-failure"
        ))
        let missingPayload = String(
            decoding: try JSONEncoder().encode(missing),
            as: UTF8.self
        )
        try await store.databasePool.write { database in
            try database.execute(
                sql: "UPDATE durable_jobs SET payload_json = ? WHERE id = ?",
                arguments: [missingPayload, competing.id]
            )
        }
        let targetJob = try store.enqueueJob(try approvalJob(
            kind: .denySend,
            input: target,
            priority: 100,
            key: "terminal-target"
        ))
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.denySend]
        )

        let terminal = try await runtime.runUntilTerminalState(
            jobID: targetJob.id,
            pollInterval: .milliseconds(5)
        )

        XCTAssertEqual(try store.job(id: competing.id).state, .failed)
        XCTAssertEqual(terminal.state, .completed)
        XCTAssertEqual(try store.sendRequest(id: request.id).status, .denied)
    }

    /// Controller ruling R3 (Task 16 review, routed in Task 17 fix round 1):
    /// an approved send (agent approval or browser reply) of a Node-backed
    /// account, in either mode, goes to the service's mail-intent router and
    /// never over this runtime's direct SMTP. A runtime without that route
    /// sends nothing: the job ends as a transient failure would, never
    /// completed and never uncertain.
    func testApprovedDeliveryOfANodeBackedAccountIsHandedToTheRouterAndNeverSentOverSMTP() async throws {
        for mode in [NodeBackedMode.node, .fallback] {
            for routed in [false, true] {
                let fixture = try await ApprovedNodeDeliveryFixture.make(mode: mode, key: "\(mode.rawValue)-\(routed)")
                defer { fixture.cleanUp() }
                let handedOff = ApprovedSendRecorder()
                let handoff: NodeModeApprovedSendHandoff = { @Sendable work in handedOff.record(work) }
                let runtime = LocalOperationRuntime(
                    store: fixture.store, credentials: fixture.credentials, allowedJobKinds: [.approvedDelivery],
                    nodeModeApprovedSendHandoff: routed ? handoff : nil
                )

                _ = try? await runtime.processNextJob()

                let accepted = await fixture.smtp.acceptedMessages()
                XCTAssertEqual(accepted.count, 0, "no direct SMTP for a Node-backed account (\(mode), routed: \(routed))")
                let job = try fixture.store.job(id: fixture.jobID)
                if routed {
                    XCTAssertEqual(handedOff.sends.map(\.requestID), [fixture.requestID])
                    XCTAssertEqual(handedOff.sends.map(\.jobID), [fixture.jobID])
                    XCTAssertEqual(job.state, .completed)
                } else {
                    XCTAssertNotEqual(job.state, .completed, "no route here: nothing sent")
                    XCTAssertNotEqual(job.state, .deliveryUncertain)
                }
            }
        }
    }

    /// Once an approved send's intent is journaled, no job for that request
    /// ever takes the direct SMTP path, even after its account reverted to
    /// Direct (or on a lease-recovered retry).
    func testAJournaledApprovedSendNeverTakesTheDirectPath() async throws {
        let fixture = try await ApprovedNodeDeliveryFixture.make(mode: .node, key: "journaled")
        defer { fixture.cleanUp() }
        let draft = try fixture.store.draft(id: try fixture.store.sendRequest(id: fixture.requestID).draftID)
        let operationID = UUID().uuidString.lowercased()
        _ = try fixture.store.claimSendRequestForDelivery(
            id: fixture.requestID, currentDraftHash: draft.contentHash, actor: PlainpostFixtures.guiUser, deliveryOperationID: operationID)
        _ = try fixture.store.journalMailIntent(
            operationID: operationID, accountID: draft.accountID,
            kind: .send, messageID: nil, draftID: draft.id, contentHash: draft.contentHash, now: Date())
        let source = try fixture.store.mailSource(accountID: draft.accountID)
        // Normal source changes cannot pass an unresolved approved-delivery
        // job. Recreate a legacy/recovered Direct row to exercise the runtime's
        // independent journal fence if such state is ever encountered.
        XCTAssertThrowsError(try fixture.store.replaceMailSource(
            source.revertedToDirect(), expectedGeneration: source.generation
        )) { error in
            XCTAssertEqual(error as? NodeMailModeStoreError, .operationUnresolved)
        }
        try await fixture.store.databasePool.write { database in
            try database.execute(
                sql: """
                    UPDATE account_mail_sources
                    SET kind = 'direct', mode = NULL, node_id = NULL,
                        logical_mailbox_id = NULL, provider_identity = NULL,
                        generation = ?
                    WHERE account_id = ?
                    """,
                arguments: [source.generation + 1, draft.accountID.rawValue]
            )
        }
        XCTAssertEqual(try fixture.store.mailSource(accountID: draft.accountID).kind, .direct)
        let runtime = LocalOperationRuntime(store: fixture.store, credentials: fixture.credentials, allowedJobKinds: [.approvedDelivery])

        _ = try? await runtime.processNextJob()

        let accepted = await fixture.smtp.acceptedMessages()
        XCTAssertEqual(accepted.count, 0)
        XCTAssertNotEqual(try fixture.store.job(id: fixture.jobID).state, .completed)
    }

    func testRunUntilTerminalStateCancelsWhileTargetIsPersistedRunning() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let job = try store.enqueueJob(PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            idempotencyKey: "persisted-running-cancellation"
        ))
        _ = try XCTUnwrap(store.claimNextJob(now: Date(), leaseDuration: 60))
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation]
        )
        let waiter = Task {
            try await runtime.runUntilTerminalState(
                jobID: job.id,
                pollInterval: .milliseconds(5)
            )
        }

        try await Task.sleep(for: .milliseconds(30))
        waiter.cancel()

        do {
            _ = try await waiter.value
            XCTFail("Expected cancellation.")
        } catch is CancellationError {
            // Expected.
        }
        XCTAssertEqual(try store.job(id: job.id).state, .running)
    }

    func testCanonicalMailboxMembershipPrefersInbox() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let message = PlainpostFixtures.aliceMessage
        let metadata = IncomingMessageSearchMetadata(
            to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
        )
        _ = try store.commitIncomingMessage(
            message,
            metadata: metadata,
            accountID: PlainpostFixtures.personalAccount.id,
            mailboxPath: "Archive",
            uidValidity: 7,
            uid: 42,
            notificationEligible: false
        )
        _ = try store.commitIncomingMessage(
            message,
            metadata: metadata,
            accountID: PlainpostFixtures.personalAccount.id,
            mailboxPath: "INBOX",
            uidValidity: 8,
            uid: 5,
            notificationEligible: false
        )

        XCTAssertEqual(
            try store.membership(for: message.id),
            MailboxMessageMembership(
                accountID: PlainpostFixtures.personalAccount.id,
                mailboxPath: "INBOX",
                uidValidity: 8,
                uid: 5,
                messageID: message.id
            )
        )
    }

    func testMissingMailboxMembershipThrowsCanonicalNotFoundError() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }

        XCTAssertThrowsError(try store.membership(for: MessageID("msg-missing"))) { error in
            XCTAssertEqual(
                error as? PlainpostError,
                .notFound("Message mailbox membership was not found.")
            )
        }
    }

    func testSmartInboxRunModeDefaultsToIncrementalForOlderPayloads() throws {
        let data = Data(#"{"operation":"recategorizeInbox","recordID":"","providerID":"foundation"}"#.utf8)

        let input = try JSONDecoder().decode(PlainpostAIOperationInput.self, from: data)

        XCTAssertEqual(input.smartInboxRunMode, .incremental)
        XCTAssertNil(input.smartInboxRequestID)
        XCTAssertNil(input.targetLanguageIdentifier)
        XCTAssertNil(input.targetLanguageName)
    }

    func testAIOperationPrioritiesMatchUserIntent() {
        XCTAssertEqual(PlainpostAIOperationKind.summarizeThread.serviceClass, .interactive)
        XCTAssertEqual(PlainpostAIOperationKind.summarizeMessage.serviceClass, .interactive)
        XCTAssertEqual(PlainpostAIOperationKind.translateMessage.serviceClass, .interactive)
        XCTAssertEqual(PlainpostAIOperationKind.translateMessage.priority, 100)
        XCTAssertEqual(PlainpostAIOperationKind.answerThreadQuestion.serviceClass, .interactive)
        XCTAssertEqual(PlainpostAIOperationKind.answerMailboxQuestion.serviceClass, .interactive)
        XCTAssertEqual(PlainpostAIOperationKind.draftReply.serviceClass, .interactive)
        XCTAssertEqual(PlainpostAIOperationKind.rewriteDraft.serviceClass, .interactive)
        XCTAssertEqual(PlainpostAIOperationKind.classifyMessage.serviceClass, .direct)
        XCTAssertEqual(PlainpostAIOperationKind.recategorizeInbox.serviceClass, .bulk)
        XCTAssertGreaterThan(PlainpostAIServiceClass.interactive.priority, PlainpostAIServiceClass.bulk.priority)
    }

    func testTranslationOperationPersistsCompleteArtifactAndMessageCache() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let message = MessageSummary(
            id: MessageID("msg-translate-runtime"),
            threadID: nil,
            from: EmailAddress("sender@example.com"),
            subject: "Translate",
            preview: "Hallo Welt",
            body: "Hallo Welt",
            smartCategory: .personal
        )
        try store.cacheOwnedTestMessage(message)
        let provider = DeterministicAIProvider()
        let input = PlainpostAIOperationInput(
            operation: .translateMessage,
            recordID: message.id.rawValue,
            accountID: PlainpostFixtures.personalAccount.id,
            providerID: provider.id,
            targetLanguageIdentifier: "en",
            targetLanguageName: "English"
        )
        let job = try store.enqueueJob(
            try Self.aiRequest(
                input: input,
                priority: input.operation.priority,
                key: "translate-message-runtime"
            )
        )
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )

        let processed = try await runtime.processNextJob()
        let completed = try XCTUnwrap(processed)
        let artifactID = try XCTUnwrap(completed.resultArtifactID)
        let artifact = try store.durableOperationArtifact(id: artifactID)
        let payload = try JSONDecoder().decode(
            PlainpostLocalAIArtifactPayload.self,
            from: Data(artifact.payloadJSON.utf8)
        )
        let cached = try XCTUnwrap(
            store.cachedTranslation(messageID: message.id, targetLanguageID: "en")
        )

        XCTAssertEqual(completed.id, job.id)
        XCTAssertEqual(completed.state, .completed)
        XCTAssertEqual(payload.translatedBodyKind, EmailBodyKind.plainText.rawValue)
        XCTAssertEqual(payload.translatedBody, "Hallo Welt")
        XCTAssertEqual(payload.sourceFingerprint, MailTranslationFingerprint.message(message))
        XCTAssertEqual(payload.modelID, provider.chatModelID)
        XCTAssertEqual(cached.translatedBody, payload.translatedBody)
        XCTAssertEqual(cached.sourceFingerprint, payload.sourceFingerprint)
    }

    func testTranslationOperationPublishesProgressAndKeepsAnIncompleteResultOutOfTheCache() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let message = MessageSummary(
            id: MessageID("msg-translate-incomplete"),
            threadID: nil,
            from: EmailAddress("sender@example.com"),
            subject: "Translate",
            preview: "Hallo Welt",
            body: "Hallo Welt",
            bodyHTML: "<p>Hallo</p><p>Welt</p>",
            smartCategory: .personal
        )
        try store.cacheOwnedTestMessage(message)
        let provider = SkippingTranslationProvider(skipping: "Welt")
        let input = PlainpostAIOperationInput(
            operation: .translateMessage,
            recordID: message.id.rawValue,
            accountID: PlainpostFixtures.personalAccount.id,
            providerID: provider.id,
            targetLanguageIdentifier: "en",
            targetLanguageName: "English"
        )
        _ = try store.enqueueJob(
            try Self.aiRequest(
                input: input,
                priority: input.operation.priority,
                key: "translate-message-incomplete"
            )
        )
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let published = OSAllocatedUnfairLock(initialState: [MailTranslationProgress]())

        let processed = try await MailTranslationProgressHub.shared.listening(
            messageID: message.id,
            targetLanguageID: "en",
            onProgress: { progress in published.withLock { $0.append(progress) } }
        ) {
            try await runtime.processNextJob()
        }

        let completed = try XCTUnwrap(processed)
        XCTAssertEqual(completed.state, .completed)
        let artifact = try store.durableOperationArtifact(id: try XCTUnwrap(completed.resultArtifactID))
        let payload = try JSONDecoder().decode(
            PlainpostLocalAIArtifactPayload.self,
            from: Data(artifact.payloadJSON.utf8)
        )
        XCTAssertEqual(payload.translatedBody, "<p>[en] Hallo</p><p>Welt</p>")
        XCTAssertEqual(payload.translationIncomplete, true)
        XCTAssertNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
        XCTAssertEqual(published.withLock { $0 }.last?.renderedBody.safeHTML, "<p>[en] Hallo</p><p>Welt</p>")
        XCTAssertEqual(published.withLock { $0 }.last?.translatedSegmentCount, 1)
        XCTAssertEqual(published.withLock { $0 }.last?.totalSegmentCount, 2)
    }

    func testMessageReferencedConversationOperationsExecuteForUnthreadedAndLegacyMessages() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let account = PlainpostFixtures.personalAccount
        let messages = [
            MessageSummary(
                id: MessageID("msg-runtime-unthreaded"), threadID: nil,
                from: EmailAddress("sender@example.com"), subject: "Unthreaded runtime",
                preview: "Unthreaded body", body: "Unthreaded body", smartCategory: .personal
            ),
            MessageSummary(
                id: MessageID("msg-runtime-legacy"), threadID: ThreadID("thr_uid_INBOX_1_502"),
                from: EmailAddress("legacy@example.com"), subject: "Legacy runtime",
                preview: "Legacy body", body: "Legacy body", smartCategory: .personal
            ),
        ]
        try store.cacheAccounts([account])
        for (index, message) in messages.enumerated() {
            _ = try store.commitIncomingMessage(
                message,
                metadata: emptySearchMetadata(),
                accountID: account.id,
                mailboxPath: "INBOX",
                uidValidity: 1,
                uid: 501 + index,
                notificationEligible: false
            )
        }
        let provider = DeterministicAIProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )

        func execute(
            _ operation: PlainpostAIOperationKind,
            for message: MessageSummary,
            suffix: String
        ) async throws -> PlainpostLocalAIArtifactPayload {
            let input = PlainpostAIOperationInput(
                operation: operation,
                recordID: message.id.rawValue,
                conversationReferenceKind: .message,
                accountID: account.id,
                providerID: provider.id,
                question: operation == .answerThreadQuestion ? "What happened?" : nil
            )
            let job = try store.enqueueJob(try Self.aiRequest(
                input: input,
                priority: input.operation.priority,
                key: "message-conversation-\(suffix)-\(operation.rawValue)"
            ))
            let completed = try await runtime.runUntilTerminal(jobID: job.id)
            let artifact = try store.durableOperationArtifact(
                id: try XCTUnwrap(completed.resultArtifactID)
            )
            return try JSONDecoder().decode(
                PlainpostLocalAIArtifactPayload.self,
                from: Data(artifact.payloadJSON.utf8)
            )
        }

        for (index, message) in messages.enumerated() {
            let suffix = index == 0 ? "unthreaded" : "legacy"
            let summary = try await execute(.summarizeThread, for: message, suffix: suffix)
            XCTAssertEqual(summary.resultRecordID, message.id.rawValue)
            XCTAssertFalse(summary.text?.isEmpty ?? true)

            let answer = try await execute(.answerThreadQuestion, for: message, suffix: suffix)
            XCTAssertEqual(answer.resultRecordID, message.id.rawValue)
            XCTAssertFalse(answer.text?.isEmpty ?? true)

            let reply = try await execute(.draftReply, for: message, suffix: suffix)
            let draft = try store.draft(id: DraftID(try XCTUnwrap(reply.resultRecordID)))
            XCTAssertEqual(draft.accountID, account.id)
            XCTAssertEqual(draft.sourceThreadID, message.threadID)
            XCTAssertTrue(draft.aiGenerated)
        }
    }

    /// An AI job reads its own message's and conversation's bodies, never every body of the account: on the owner's
    /// iPhone that one read (`MessagesQuery`, the account, every body) was a 501 MB core reply, and copying it out of
    /// the core aborted the app, on each AI job, Smart Inbox's included (2026-11-17).
    func testAIJobsReadOnlyTheirOwnConversationsBodies() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let account = PlainpostFixtures.personalAccount
        let thread = ThreadID("thr_ai_bounded")
        let asked = MessageSummary(
            id: MessageID("msg-ai-asked"), threadID: thread, from: EmailAddress("sender@example.com"),
            subject: "Plans", preview: "Shall we meet?", body: "Shall we meet on Friday?", smartCategory: .personal,
            sentAt: Date(timeIntervalSince1970: 1_700_000_000)
        )
        let reply = MessageSummary(
            id: MessageID("msg-ai-reply"), threadID: thread, from: EmailAddress("sender@example.com"),
            subject: "Re: Plans", preview: "Or Saturday", body: "Or Saturday works too.", smartCategory: .personal,
            sentAt: Date(timeIntervalSince1970: 1_700_000_100)
        )
        let unrelated = MessageSummary(
            id: MessageID("msg-ai-unrelated"), threadID: ThreadID("thr_ai_other"), from: EmailAddress("news@example.com"),
            subject: "Newsletter", preview: "Big", body: String(repeating: "newsletter ", count: 2_000),
            smartCategory: .newsletter, sentAt: Date(timeIntervalSince1970: 1_700_000_200)
        )
        try store.cacheAccounts([account])
        for (index, message) in [asked, reply, unrelated].enumerated() {
            _ = try store.commitIncomingMessage(
                message, metadata: emptySearchMetadata(), accountID: account.id, mailboxPath: "INBOX",
                uidValidity: 1, uid: 601 + index, notificationEligible: false
            )
        }
        // The core threads incoming mail by its headers: the conversation is whichever thread it gave the message.
        let storedThread = try XCTUnwrap(store.message(id: asked.id)?.threadID)
        let sameThread = store.message(id: reply.id)?.threadID == storedThread
        try store.cacheThread(MailThread(
            id: storedThread, accountID: account.id, subjectNormalized: "plans",
            participantEmails: [EmailAddress("sender@example.com")]
        ))
        let coreFile = URL(fileURLWithPath: try XCTUnwrap(store.coreStorePath))
        let requests = OSAllocatedUnfairLock<[String]>(initialState: [])
        CoreMailStoreReaders.install(BodyReadRecorder(coreFile: coreFile.path) { line in
            requests.withLock { $0.append(line) }
        }, forCoreFile: coreFile)
        defer { CoreMailStoreReaders.uninstall(forCoreFile: coreFile) }

        let provider = DeterministicAIProvider()
        let runtime = LocalOperationRuntime(
            store: store, credentials: InMemoryCredentialVault(), allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let operations: [(PlainpostAIOperationKind, PlainpostAIConversationReferenceKind?, String)] = [
            (.summarizeMessage, nil, asked.id.rawValue),
            (.classifyMessage, nil, asked.id.rawValue),
            (.answerThreadQuestion, .message, asked.id.rawValue),
            (.draftReply, .message, asked.id.rawValue),
            (.draftReply, .thread, storedThread.rawValue),
        ]
        for (index, (operation, reference, recordID)) in operations.enumerated() {
            let input = PlainpostAIOperationInput(
                operation: operation, recordID: recordID, conversationReferenceKind: reference,
                accountID: account.id, providerID: provider.id,
                question: operation == .answerThreadQuestion ? "When?" : nil
            )
            do {
                let job = try store.enqueueJob(try Self.aiRequest(
                    input: input, priority: input.operation.priority, key: "bounded-bodies-\(index)-\(operation.rawValue)"
                ))
                let completed = try await runtime.runUntilTerminal(jobID: job.id)
                XCTAssertEqual(completed.state, .completed, "\(operation) \(String(describing: reference)): \(completed)")
            } catch {
                XCTFail("\(operation) \(String(describing: reference)) on \(recordID): \(error)")
            }
        }

        let lines = requests.withLock { $0 }
        XCTAssertFalse(lines.isEmpty, "the recorder saw no core read")
        XCTAssertEqual(lines.filter { $0.hasPrefix("MessagesQuery account bodies") || $0.hasPrefix("MessagesQuery all bodies") }, [],
                       "an AI job read every body of the account")
        XCTAssertEqual(lines.filter { $0.hasPrefix("Messages ") && $0.contains(unrelated.id.rawValue) }, [],
                       "an AI job read a message outside its conversation")
        XCTAssertTrue(lines.contains { $0.hasPrefix("Messages ") && $0.contains(asked.id.rawValue) },
                      "no job read its own message: \(lines)")
        if sameThread {
            XCTAssertTrue(lines.contains { $0.hasPrefix("Messages ") && $0.contains(reply.id.rawValue) },
                          "a conversation job read none of the conversation: \(lines)")
        }
    }

    func testTranslationOperationRequiresBothTargetLanguageFields() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let message = MessageSummary(
            id: MessageID("msg-translate-missing-target"),
            threadID: nil,
            from: EmailAddress("sender@example.com"),
            subject: "Translate",
            preview: "Hallo",
            body: "Hallo",
            smartCategory: .personal
        )
        try store.cacheOwnedTestMessage(message)
        let input = PlainpostAIOperationInput(
            operation: .translateMessage,
            recordID: message.id.rawValue,
            accountID: PlainpostFixtures.personalAccount.id,
            providerID: "deterministic",
            targetLanguageIdentifier: "en"
        )
        let job = try store.enqueueJob(
            try Self.aiRequest(
                input: input,
                priority: input.operation.priority,
                key: "translate-message-missing-target"
            )
        )
        let resolutionCounter = TranslationProviderResolutionCounter()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in
                resolutionCounter.increment()
                return DeterministicAIProvider()
            }
        )

        do {
            _ = try await runtime.processNextJob()
            XCTFail("Expected target-language validation failure")
        } catch {
            XCTAssertEqual(
                error as? PlainpostError,
                .validationFailed("Translation target language is required.")
            )
        }

        XCTAssertEqual(try store.job(id: job.id).state, .failed)
        XCTAssertEqual(resolutionCounter.value, 0)
        XCTAssertNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testPausedBulkJobRetainsProgressAndRetryBudgetThenResumesAfterInteractiveWork() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let bulk = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                priority: PlainpostAIServiceClass.bulk.priority,
                maxAttempts: 1,
                idempotencyKey: "bulk"
            )
        )
        let running = try XCTUnwrap(store.claimNextJob())
        let lease = try XCTUnwrap(running.leaseToken)
        let interactive = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                priority: PlainpostAIServiceClass.interactive.priority,
                idempotencyKey: "interactive"
            )
        )
        XCTAssertEqual(
            try store.nextPendingJob(
                higherPriorityThan: running.priority,
                now: Date(),
                allowedKinds: [.aiOperation]
            )?.id,
            interactive.id
        )

        try store.pauseJob(
            id: bulk.id,
            leaseToken: lease,
            reason: "thread-summary",
            progress: .init(current: 42, total: 100, phase: "paused", label: "Smart Inbox")
        )
        let paused = try store.job(id: bulk.id)
        XCTAssertEqual(paused.state, .paused)
        XCTAssertEqual(paused.pauseReason, "thread-summary")
        XCTAssertEqual(paused.progress?.current, 42)
        XCTAssertEqual(paused.attempt, 1)

        let claimedInteractive = try XCTUnwrap(store.claimNextJob())
        XCTAssertEqual(claimedInteractive.id, interactive.id)
        try store.completeJob(
            id: claimedInteractive.id,
            leaseToken: try XCTUnwrap(claimedInteractive.leaseToken),
            resultArtifactID: nil
        )
        let resumed = try XCTUnwrap(store.claimNextJob())
        XCTAssertEqual(resumed.id, bulk.id)
        XCTAssertEqual(resumed.attempt, 1)
        XCTAssertEqual(resumed.progress?.current, 42)
    }

    func testCancellingPausedJobIsTerminal() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let bulk = try store.enqueueJob(
            PlainpostJobRequest(kind: .aiOperation, payloadJSON: plainpostTestAIOperationPayloadJSON, priority: 10, idempotencyKey: "bulk-cancel")
        )
        let running = try XCTUnwrap(store.claimNextJob())
        try store.pauseJob(
            id: bulk.id,
            leaseToken: try XCTUnwrap(running.leaseToken),
            reason: "ai-draft",
            progress: .init(current: 1, total: 2, phase: "paused", label: "Smart Inbox")
        )

        try store.requestJobCancellation(id: bulk.id)

        XCTAssertEqual(try store.job(id: bulk.id).state, .cancelled)
        XCTAssertNil(try store.claimNextJob())
    }

    func testRunningCancellationIsAcknowledgedAtSafeBoundary() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let job = try store.enqueueJob(
            PlainpostJobRequest(kind: .aiOperation, payloadJSON: plainpostTestAIOperationPayloadJSON, idempotencyKey: "running-cancel")
        )
        let running = try XCTUnwrap(store.claimNextJob())
        let lease = try XCTUnwrap(running.leaseToken)

        try store.requestJobCancellation(id: job.id)
        XCTAssertTrue(try store.job(id: job.id).cancellationRequested)
        try store.acknowledgeJobCancellation(id: job.id, leaseToken: lease)

        let cancelled = try store.job(id: job.id)
        XCTAssertEqual(cancelled.state, .cancelled)
        XCTAssertNil(cancelled.leaseToken)
    }

    func testHigherPriorityLookupRespectsWorkerAllowedKinds() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        _ = try store.enqueueJob(try mailRequest(in: store, key: "delivery", priority: 100))

        XCTAssertNil(
            try store.nextPendingJob(
                higherPriorityThan: 10,
                now: Date(),
                allowedKinds: [.aiOperation]
            )
        )
    }

    func testSeparateAIRunnersCannotClaimConcurrently() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let bulk = try store.enqueueJob(
            PlainpostJobRequest(kind: .aiOperation, payloadJSON: plainpostTestAIOperationPayloadJSON, priority: 10, idempotencyKey: "runner-bulk")
        )
        let interactive = try store.enqueueJob(
            PlainpostJobRequest(kind: .aiOperation, payloadJSON: plainpostTestAIOperationPayloadJSON, priority: 100, idempotencyKey: "runner-interactive")
        )
        let first = try XCTUnwrap(
            store.claimNextJob(now: Date(), leaseDuration: 30, allowedKinds: [.aiOperation])
        )
        XCTAssertEqual(first.id, interactive.id)

        XCTAssertNil(
            try store.claimNextJob(now: Date(), leaseDuration: 30, allowedKinds: [.aiOperation])
        )
        try store.completeJob(
            id: first.id,
            leaseToken: try XCTUnwrap(first.leaseToken),
            resultArtifactID: nil
        )
        XCTAssertEqual(
            try store.claimNextJob(
                now: Date(),
                leaseDuration: 30,
                allowedKinds: [.aiOperation]
            )?.id,
            bulk.id
        )
    }

    func testFailedAndCancelledCoalescedJobsCanBeReplaced() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let failedRequest = PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            idempotencyKey: "replace-failed",
            replaceTerminalDuplicate: true
        )
        let failed = try store.enqueueJob(failedRequest)
        let failedRunning = try XCTUnwrap(store.claimNextJob())
        try store.failJob(
            id: failed.id,
            leaseToken: try XCTUnwrap(failedRunning.leaseToken),
            code: "TEST",
            message: "failed",
            retryAt: nil
        )
        let failedReplacement = try store.enqueueJob(failedRequest)
        XCTAssertNotEqual(failedReplacement.id, failed.id)
        XCTAssertEqual(failedReplacement.state, .queued)
        XCTAssertEqual(try store.job(id: failed.id).state, .failed)

        try store.requestJobCancellation(id: failedReplacement.id)
        let cancelledReplacement = try store.enqueueJob(failedRequest)
        XCTAssertNotEqual(cancelledReplacement.id, failedReplacement.id)
        XCTAssertEqual(cancelledReplacement.state, .queued)
        XCTAssertEqual(try store.job(id: failedReplacement.id).state, .cancelled)
    }

    func testConfirmedExistingRuleRunRunsWhatIsThereThen() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let account = localAccount(port: 1)
        try store.cacheAccounts([account])
        try store.cacheMailboxes([
            Mailbox(
                id: MailboxID("mbx-existing-inbox"),
                accountID: account.id,
                name: "Inbox",
                path: "INBOX",
                specialUse: "\\Inbox"
            ),
            Mailbox(
                id: MailboxID("mbx-existing-archive"),
                accountID: account.id,
                name: "Archive",
                path: "Archive",
                specialUse: "\\Archive"
            ),
        ])
        func insert(_ id: String, uid: Int) throws {
            try store.cacheMessageReliably(MessageSummary(
                id: MessageID(id),
                threadID: nil,
                from: EmailAddress("noise@example.com"),
                subject: id,
                preview: "Preview",
                smartCategory: .notification,
                labels: [],
                isSeen: false,
                mailboxPath: "INBOX",
                isDeleted: false
            ))
            try store.recordCachedUID(
                accountID: account.id,
                mailboxPath: "INBOX",
                uidValidity: 1,
                uid: uid,
                messageID: MessageID(id)
            )
        }
        try insert("msg-existing-1", uid: 1)
        try insert("msg-existing-2", uid: 2)
        let rule = try MailRule.validated(
            id: "existing-noise",
            name: "Existing noise",
            scope: .account(account.id),
            conditions: [.init(field: .from, operator: .domainIs, value: "example.com")],
            actions: [.skipInbox, .markAsRead, .suppressNotification]
        )
        try store.saveMailRule(rule)
        let processor = MailRuleProcessor(store: store)

        let preview = try processor.previewExisting(rule: rule)
        try insert("msg-existing-later", uid: 3)
        // The core previews the rule again when it runs (#82): what runs is what is there to do then.
        let run = try processor.applyExisting(rule: try XCTUnwrap(store.mailRule(id: rule.id)))

        XCTAssertEqual(preview.archiveCount, 2)
        XCTAssertEqual(preview.markReadCount, 2)
        XCTAssertEqual(preview.countsByAccount[account.id], .init(archiveCount: 2, markReadCount: 2))
        XCTAssertEqual(
            Set(run.messageIDs),
            [MessageID("msg-existing-1"), MessageID("msg-existing-2"), MessageID("msg-existing-later")]
        )
    }

    func testActiveAIRunnerDoesNotStarveUnrelatedEligibleWork() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let activeAI = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                priority: 300,
                idempotencyKey: "active-ai"
            )
        )
        let running = try XCTUnwrap(store.claimNextJob())
        XCTAssertEqual(running.id, activeAI.id)
        _ = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                priority: 200,
                idempotencyKey: "queued-ai"
            )
        )
        let unrelated = try store.enqueueJob(
            try mailRequest(in: store, key: "unrelated-delivery", priority: 100)
        )

        let claimed = try store.claimNextJob()

        XCTAssertEqual(claimed?.id, unrelated.id)
    }

    func testExplicitAllowedKindsSerializeMailWorkerGroupAcrossStores() throws {
        let (firstStore, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let secondStore = try SQLiteMailStore(path: url.path)
        try secondStore.migrate()
        let mailKinds: Set<PlainpostOperationKind> = [
            .approvedDelivery, .denySend,
        ]
        _ = try firstStore.enqueueJob(
            try mailRequest(in: firstStore, key: "mail-runner-active", priority: 200)
        )
        XCTAssertNotNil(try firstStore.claimNextJob(allowedKinds: mailKinds))
        _ = try firstStore.enqueueJob(
            try mailRequest(in: firstStore, key: "mail-runner-second", priority: 100)
        )

        XCTAssertNil(try secondStore.claimNextJob(allowedKinds: mailKinds))
    }

    func testOccupiedMailGroupDoesNotStarveLowerEligibleAIGroup() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let mailKinds: Set<PlainpostOperationKind> = [
            .approvedDelivery, .denySend,
        ]
        _ = try store.enqueueJob(
            try mailRequest(in: store, key: "occupied-mail-group", priority: 300)
        )
        XCTAssertNotNil(try store.claimNextJob(allowedKinds: mailKinds))
        _ = try store.enqueueJob(
            try mailRequest(in: store, key: "blocked-mail-candidate", priority: 200)
        )
        let lowerAI = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                priority: 100,
                idempotencyKey: "lower-ai-candidate"
            )
        )

        let claimed = try store.claimNextJob(allowedKinds: mailKinds.union([.aiOperation]))

        XCTAssertEqual(claimed?.id, lowerAI.id)
    }

    func testEnqueueIsIdempotentAndClaimUsesFiniteLease() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let request = try mailRequest(in: store, key: "sync:acc_one", priority: 10)

        let first = try store.enqueueJob(request)
        let duplicate = try store.enqueueJob(request)
        XCTAssertEqual(first.id, duplicate.id)

        let claimed = try XCTUnwrap(store.claimNextJob(now: Date(), leaseDuration: 30))
        XCTAssertEqual(claimed.id, first.id)
        XCTAssertEqual(claimed.state, .running)
        XCTAssertEqual(claimed.attempt, 1)
        XCTAssertNotNil(claimed.leaseToken)
        XCTAssertNotNil(claimed.leaseExpiresAt)
        XCTAssertNil(try store.claimNextJob(now: Date(), leaseDuration: 30))
    }

    func testExpiredJobIsReclaimedAndCompletedWithOriginalId() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let request = PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            idempotencyKey: "search:all"
        )
        let queued = try store.enqueueJob(request)
        let start = Date()
        _ = try store.claimNextJob(now: start, leaseDuration: 10)

        let reclaimed = try XCTUnwrap(store.claimNextJob(now: start.addingTimeInterval(11), leaseDuration: 10))
        XCTAssertEqual(reclaimed.id, queued.id)
        XCTAssertEqual(reclaimed.attempt, 2)
        let token = try XCTUnwrap(reclaimed.leaseToken)
        try store.completeJob(id: reclaimed.id, leaseToken: token, resultArtifactID: nil)
        XCTAssertEqual(try store.job(id: queued.id).state, .completed)
    }

    func testClaimSkipsAcknowledgedManualPause() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try establishReadySyncScope(store: store, url: url)
        let paused = try enqueueOrganizer(store: store, key: "manual-pause-claim")
        try store.requestJobPause(id: paused.id)

        XCTAssertNil(
            try store.claimNextJob(
                allowedKinds: [.aiOperation]
            )
        )
        XCTAssertEqual(try store.job(id: paused.id).state, .paused)
        XCTAssertEqual(try store.job(id: paused.id).pauseReason, "user-requested")
    }

    func testManualPauseCannotPreemptRunningWork() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let paused = try enqueueOrganizer(store: store, key: "manual-pause-preemption")
        try store.requestJobPause(id: paused.id)

        XCTAssertNil(
            try store.nextPendingJob(
                higherPriorityThan: 0,
                allowedKinds: [.aiOperation]
            )
        )
    }

    func testExpiredPauseRequestBecomesManualPauseBeforeNextClaim() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try establishReadySyncScope(store: store, url: url)
        let start = Date(timeIntervalSince1970: 2_000_000_000)
        let pausing = try enqueueOrganizer(store: store, key: "expired-pause-request")
        let running = try XCTUnwrap(
            store.claimNextJob(
                now: start,
                leaseDuration: 10,
                allowedKinds: [.aiOperation]
            )
        )
        XCTAssertEqual(running.id, pausing.id)
        try store.requestJobPause(id: pausing.id)
        let next = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                priority: 0,
                idempotencyKey: "search-after-manual-pause"
            )
        )

        let claimed = try XCTUnwrap(
            store.claimNextJob(
                now: start.addingTimeInterval(11),
                leaseDuration: 10,
                allowedKinds: [.aiOperation]
            )
        )
        let recovered = try store.job(id: pausing.id)

        XCTAssertEqual(claimed.id, next.id)
        XCTAssertEqual(recovered.state, .paused)
        XCTAssertEqual(recovered.pauseReason, "user-requested")
        XCTAssertFalse(recovered.pauseRequested)
        XCTAssertNil(recovered.leaseToken)
        XCTAssertNil(recovered.leaseExpiresAt)
    }

    func testExpiredCancellationWinsOverPauseRequestBeforeNextClaim() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try establishReadySyncScope(store: store, url: url)
        let start = Date(timeIntervalSince1970: 2_000_000_000)
        let cancelling = try enqueueOrganizer(store: store, key: "expired-cancel-and-pause")
        let running = try XCTUnwrap(
            store.claimNextJob(
                now: start,
                leaseDuration: 10,
                allowedKinds: [.aiOperation]
            )
        )
        XCTAssertEqual(running.id, cancelling.id)
        try store.requestJobPause(id: cancelling.id)
        try store.requestJobCancellation(id: cancelling.id)
        let next = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                priority: 0,
                idempotencyKey: "search-after-cancelled-pause"
            )
        )

        let claimed = try XCTUnwrap(
            store.claimNextJob(
                now: start.addingTimeInterval(11),
                leaseDuration: 10,
                allowedKinds: [.aiOperation]
            )
        )

        XCTAssertEqual(claimed.id, next.id)
        XCTAssertEqual(try store.job(id: cancelling.id).state, .cancelled)
    }

    func testBackgroundRecoveryAcknowledgesExpiredManualPauseRequest() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try establishReadySyncScope(store: store, url: url)
        let start = Date(timeIntervalSince1970: 2_000_000_000)
        let pausing = try enqueueOrganizer(store: store, key: "background-expired-pause")
        let running = try XCTUnwrap(
            store.claimNextJob(
                now: start,
                leaseDuration: 10,
                allowedKinds: [.aiOperation]
            )
        )
        XCTAssertEqual(running.id, pausing.id)
        try store.requestJobPause(id: pausing.id)

        let summary = try store.recoverBackgroundAgentJobs(
            allowedKinds: [.aiOperation],
            now: start.addingTimeInterval(11)
        )
        let recovered = try store.job(id: pausing.id)

        XCTAssertEqual(summary.requeuedExpiredCount, 0)
        XCTAssertEqual(recovered.state, .paused)
        XCTAssertEqual(recovered.pauseReason, "user-requested")
        XCTAssertFalse(recovered.pauseRequested)
        XCTAssertNil(recovered.leaseToken)
        XCTAssertNil(recovered.leaseExpiresAt)
    }

    func testBackgroundRecoveryPostsOperationsChangeForPauseOnlyRecovery() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try establishReadySyncScope(store: store, url: url)
        let start = Date(timeIntervalSince1970: 2_000_000_000)
        let pausing = try enqueueOrganizer(store: store, key: "background-pause-notification")
        let running = try XCTUnwrap(
            store.claimNextJob(
                now: start,
                leaseDuration: 10,
                allowedKinds: [.aiOperation]
            )
        )
        XCTAssertEqual(running.id, pausing.id)
        try store.requestJobPause(id: pausing.id)
        let notifications = OperationsNotificationRecorder()
        let observer = NotificationCenter.default.addObserver(
            forName: MailStoreChangeSignal.notificationName,
            object: nil,
            queue: nil
        ) { notification in
            notifications.record(notification)
        }
        defer { NotificationCenter.default.removeObserver(observer) }

        let summary = try store.recoverBackgroundAgentJobs(
            allowedKinds: [.aiOperation],
            now: start.addingTimeInterval(11)
        )

        XCTAssertEqual(summary.requeuedExpiredCount, 0)
        XCTAssertEqual(summary.cancelledDuplicateCount, 0)
        XCTAssertEqual(notifications.scopes, [.operations])
    }

    func testClaimPostsOperationsChangeWhenOnlyRecoveryAcknowledgesPause() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        try establishReadySyncScope(store: store, url: url)
        let start = Date(timeIntervalSince1970: 2_000_000_000)
        let pausing = try enqueueOrganizer(store: store, key: "claim-pause-notification")
        let running = try XCTUnwrap(
            store.claimNextJob(
                now: start,
                leaseDuration: 10,
                allowedKinds: [.aiOperation]
            )
        )
        XCTAssertEqual(running.id, pausing.id)
        try store.requestJobPause(id: pausing.id)
        let notifications = OperationsNotificationRecorder()
        let observer = NotificationCenter.default.addObserver(
            forName: MailStoreChangeSignal.notificationName,
            object: nil,
            queue: nil
        ) { notification in
            notifications.record(notification)
        }
        defer { NotificationCenter.default.removeObserver(observer) }

        XCTAssertNil(
            try store.claimNextJob(
                now: start.addingTimeInterval(11),
                leaseDuration: 10,
                allowedKinds: [.aiOperation]
            )
        )

        XCTAssertEqual(try store.job(id: pausing.id).state, .paused)
        XCTAssertEqual(notifications.scopes, [.operations])
    }

    func testAutomaticSchedulerPauseRemainsClaimable() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let job = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                idempotencyKey: "automatic-scheduler-pause"
            )
        )
        let running = try XCTUnwrap(store.claimNextJob())
        try store.pauseJob(
            id: running.id,
            leaseToken: try XCTUnwrap(running.leaseToken),
            reason: "scheduler-preempted",
            progress: .init(
                current: 0,
                total: 1,
                phase: "paused",
                label: "Search"
            )
        )

        let resumed = try XCTUnwrap(store.claimNextJob())

        XCTAssertEqual(resumed.id, job.id)
        XCTAssertEqual(resumed.state, .running)
        XCTAssertNil(resumed.pauseReason)
    }

    func testRestrictedClaimCannotTakeAIWorkIntoTheMailProcess() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let aiJob = try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: plainpostTestAIOperationPayloadJSON,
                priority: 100,
                idempotencyKey: "ai:isolated"
            )
        )
        let syncJob = try store.enqueueJob(
            try mailRequest(in: store, key: "sync:local", priority: 10)
        )

        let claimed = try XCTUnwrap(
            store.claimNextJob(
                now: Date(),
                leaseDuration: 30,
                allowedKinds: [.approvedDelivery, .denySend]
            )
        )

        XCTAssertEqual(claimed.id, syncJob.id)
        XCTAssertEqual(try store.job(id: aiJob.id).state, .queued)
    }

    func testPreferencesDefaultToRecentOneHundredAndPersistCompleteHistory() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let accountID = AccountID("acc_one")
        XCTAssertEqual(try store.syncPreferences(accountID: accountID).recentMessageLimit, 100)
        XCTAssertFalse(try store.syncPreferences(accountID: accountID).downloadCompleteHistory)

        try store.saveSyncPreferences(
            MailSyncPreferences(
                accountID: accountID,
                downloadCompleteHistory: true,
                recentMessageLimit: 250,
                realTimeMonitoringEnabled: true
            )
        )
        let saved = try store.syncPreferences(accountID: accountID)
        XCTAssertTrue(saved.downloadCompleteHistory)
        XCTAssertEqual(saved.recentMessageLimit, 250)
    }

    func testMailboxSelectionIncludesImplicitlyEnabledInboxAlongsidePersistedMailboxes() {
        let accountID = AccountID("acc_one")
        let selected = MailboxSyncSelection.selectedMailboxPaths(
            availableMailboxPaths: ["INBOX", "Archive", "Sent"],
            preferences: [
                MailboxSyncPreference(accountID: accountID, mailboxPath: "Archive", mode: .complete),
                MailboxSyncPreference(accountID: accountID, mailboxPath: "Sent", mode: .complete)
            ]
        )

        XCTAssertEqual(selected, ["Archive", "INBOX", "Sent"])
    }

    func testMailboxSelectionDefaultsToRecentForSpecialUseSentAndArchive() {
        let accountID = AccountID("acc_one")
        let selected = MailboxSyncSelection.selectedMailboxPaths(
            availableMailboxes: [
                Mailbox(id: MailboxID("mbx_inbox"), accountID: accountID, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
                Mailbox(id: MailboxID("mbx_archive"), accountID: accountID, name: "Archive", path: "Archive", specialUse: "\\Archive"),
                Mailbox(id: MailboxID("mbx_sent"), accountID: accountID, name: "Sent", path: "Sent", specialUse: "\\Sent"),
                Mailbox(id: MailboxID("mbx_projects"), accountID: accountID, name: "Projects", path: "Projects", specialUse: nil)
            ],
            preferences: []
        )

        XCTAssertEqual(selected, ["Archive", "INBOX", "Sent"])
    }

    /// The phone's Drafts folder shows drafts written in other mail apps.
    func testMailboxSelectionDefaultsToRecentForSpecialUseDrafts() {
        let accountID = AccountID("acc_one")
        let selected = MailboxSyncSelection.selectedMailboxPaths(
            availableMailboxes: [
                Mailbox(id: MailboxID("mbx_inbox"), accountID: accountID, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
                Mailbox(id: MailboxID("mbx_drafts"), accountID: accountID, name: "Drafts", path: "[Gmail]/Drafts", specialUse: "\\Drafts"),
                Mailbox(id: MailboxID("mbx_plain"), accountID: accountID, name: "Drafts", path: "Drafts", specialUse: nil)
            ],
            preferences: []
        )

        XCTAssertEqual(selected, ["[Gmail]/Drafts", "INBOX"])
    }

    func testMailboxSelectionRespectsExplicitlyDisabledInbox() {
        let accountID = AccountID("acc_one")
        let selected = MailboxSyncSelection.selectedMailboxPaths(
            availableMailboxPaths: ["INBOX", "Archive"],
            preferences: [
                MailboxSyncPreference(accountID: accountID, mailboxPath: "inbox", mode: .off),
                MailboxSyncPreference(accountID: accountID, mailboxPath: "Archive", mode: .recent)
            ]
        )

        XCTAssertEqual(selected, ["Archive"])
    }

    func testMailboxSelectionKeepsCaseDistinctNonInboxPaths() {
        let accountID = AccountID("acc_one")
        let selected = MailboxSyncSelection.selectedMailboxPaths(
            availableMailboxPaths: ["INBOX", "Projects/Foo", "Projects/foo"],
            preferences: [
                MailboxSyncPreference(accountID: accountID, mailboxPath: "Projects/Foo", mode: .recent),
                MailboxSyncPreference(accountID: accountID, mailboxPath: "Projects/foo", mode: .complete)
            ]
        )

        XCTAssertEqual(Set(selected), Set(["INBOX", "Projects/Foo", "Projects/foo"]))
    }

    func testFTSSearchesBodyAndDoesNotInventAttachmentContent() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let messageID = MessageID("msg_search")
        let account = Account(
            id: AccountID("search-account"),
            displayName: "Search",
            email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com",
            smtpHost: "smtp.example.com"
        )
        try store.cacheAccounts([account])
        _ = try store.commitIncomingMessage(
            MessageSummary(
                id: messageID,
                threadID: nil,
                from: EmailAddress("alice@example.com"),
                subject: "Quarterly plans",
                preview: "Roadmap",
                body: "The comet project ships on Friday.",
                smartCategory: .personal
            ),
            metadata: .init(
                to: [EmailAddress("bob@example.com")],
                cc: [],
                bcc: [],
                attachments: [.init(
                    filename: "budget-2026.xlsx",
                    mimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
                )],
                messageIdentifiers: ["<message@example.com>"]
            ),
            accountID: account.id,
            mailboxPath: "INBOX",
            uidValidity: 1,
            uid: 1,
            notificationEligible: false
        )

        let service = CoreMailSearchService(store: store)
        let messageIDs = { (response: MailSearchResponse) in
            response.hits.compactMap { hit -> MessageID? in
                guard case .message(let message) = hit else { return nil }
                return message.messageID
            }
        }
        let bodyResponse = try await service.search(.init(query: "comet", mode: .messages))
        let filenameResponse = try await service.search(
            .init(query: "filename:budget", mode: .messages)
        )
        let recipientResponse = try await service.search(
            .init(query: "to:bob@example.com", mode: .messages)
        )
        let attachmentContentResponse = try await service.search(
            .init(query: "spreadsheet-cell-secret", mode: .messages)
        )
        XCTAssertEqual(messageIDs(bodyResponse), [messageID])
        XCTAssertEqual(messageIDs(filenameResponse), [messageID])
        XCTAssertEqual(messageIDs(recipientResponse), [messageID])
        XCTAssertTrue(messageIDs(attachmentContentResponse).isEmpty)
    }

    private func runSQL(_ sql: String, at url: URL) throws {
        var database: OpaquePointer?
        guard sqlite3_open(url.path, &database) == SQLITE_OK else {
            throw PlainpostError.validationFailed("Could not open SQLite database.")
        }
        TestCoreStore.attach(database, databasePath: url.path)
        defer { sqlite3_close(database) }
        guard sqlite3_exec(database, sql, nil, nil, nil) == SQLITE_OK else {
            throw PlainpostError.validationFailed("Could not execute SQLite statement.")
        }
    }

    private func makeStore() throws -> (SQLiteMailStore, URL) {
        let url = SQLiteTestFiles.databaseURL("plainpost-operations")
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([PlainpostFixtures.personalAccount])
        return (store, url)
    }

    private func localAccount(port: UInt16) -> Account {
        Account(
            id: AccountID("acc_mailbox_flag"),
            displayName: "Mailbox Flag",
            email: EmailAddress("me@example.com"),
            username: "me@example.com",
            imapHost: "127.0.0.1",
            imapPort: port,
            smtpHost: "smtp.example.com"
        )
    }

    private func emptySearchMetadata() -> IncomingMessageSearchMetadata {
        IncomingMessageSearchMetadata(
            to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []
        )
    }

    /// The account synced its current scope, as the core's first successful sync leaves it.
    private func establishReadySyncScope(store: SQLiteMailStore, url: URL) throws {
        try store.cacheAccounts([PlainpostFixtures.personalAccount])
        try store.cacheMailboxes([
            Mailbox(
                id: MailboxID("mbx_inbox"),
                accountID: PlainpostFixtures.personalAccount.id,
                name: "Inbox",
                path: "INBOX",
                specialUse: "\\Inbox"
            ),
            Mailbox(
                id: MailboxID("mbx_archive"),
                accountID: PlainpostFixtures.personalAccount.id,
                name: "Archive",
                path: "Archive",
                specialUse: "\\Archive"
            ),
            Mailbox(
                id: MailboxID("mbx_projects"),
                accountID: PlainpostFixtures.personalAccount.id,
                name: "Projects",
                path: "Projects",
                specialUse: nil
            ),
        ])
        try seedSyncReadiness(store: store, databaseURL: url, accountID: PlainpostFixtures.personalAccount.id)
    }

    private func enqueueOrganizer(store: SQLiteMailStore, key: String) throws -> PlainpostDurableJob {
        try store.enqueueJob(
            try Self.aiRequest(
                input: PlainpostAIOperationInput(
                    operation: .recategorizeInbox,
                    recordID: "",
                    providerID: "test"
                ),
                priority: 50,
                key: key
            )
        )
    }

    /// A queued job of the mail worker group (the Swift inbox-sync job is gone, P4-g): the Deny
    /// of a fresh send request.
    private func mailRequest(in store: SQLiteMailStore, key: String, priority: Int = 100) throws -> PlainpostJobRequest {
        let account = PlainpostFixtures.personalAccount
        let draft = try store.createDraft(Draft(
            id: DraftID("mail-group-\(key)"), accountID: account.id,
            from: account.email, to: [EmailAddress("recipient@example.com")], cc: [], bcc: [],
            subject: "Mail group \(key)", bodyPlain: "Synthetic", createdBy: "codex",
            aiGenerated: false, sourceThreadID: nil
        ), actor: PlainpostFixtures.codexActor)
        let request = try store.requestSend(draftID: draft.id, actor: PlainpostFixtures.codexActor, reason: nil)
        return try approvalJob(
            kind: .denySend,
            input: PlainpostApprovalDecisionInput(requestID: request.id, actorID: PlainpostFixtures.guiUser.id),
            priority: priority,
            key: key
        )
    }

    private func approvalJob(
        kind: PlainpostOperationKind,
        input: PlainpostApprovalDecisionInput,
        priority: Int,
        key: String,
        availableAt: Date? = nil
    ) throws -> PlainpostJobRequest {
        PlainpostJobRequest(
            kind: kind,
            payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
            priority: priority,
            maxAttempts: 1,
            idempotencyKey: key,
            availableAt: availableAt
        )
    }

    private static func aiRequest(
        input: PlainpostAIOperationInput,
        priority: Int,
        key: String
    ) throws -> PlainpostJobRequest {
        let data = try JSONEncoder().encode(input)
        return PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: String(decoding: data, as: UTF8.self),
            priority: priority,
            idempotencyKey: key
        )
    }

    private func overwriteLegacyJob(
        id: String,
        kind: PlainpostOperationKind,
        payloadJSON: String,
        databaseURL: URL
    ) throws {
        var database: OpaquePointer?
        guard sqlite3_open(databaseURL.path, &database) == SQLITE_OK,
              let database else {
            throw PlainpostError.validationFailed("Unable to open legacy job database.")
        }
        TestCoreStore.attach(database, databasePath: databaseURL.path)
        defer { sqlite3_close(database) }
        var statement: OpaquePointer?
        guard sqlite3_prepare_v2(
            database,
            "UPDATE durable_jobs SET kind = ?, payload_json = ?, max_attempts = 1 WHERE id = ?",
            -1,
            &statement,
            nil
        ) == SQLITE_OK,
              let statement else {
            throw PlainpostError.validationFailed("Unable to prepare legacy job update.")
        }
        defer { sqlite3_finalize(statement) }
        let transient = unsafeBitCast(-1, to: sqlite3_destructor_type.self)
        sqlite3_bind_text(statement, 1, kind.rawValue, -1, transient)
        sqlite3_bind_text(statement, 2, payloadJSON, -1, transient)
        sqlite3_bind_text(statement, 3, id, -1, transient)
        guard sqlite3_step(statement) == SQLITE_DONE else {
            throw PlainpostError.validationFailed("Unable to write legacy job update.")
        }
    }

}

private enum FailureTimeTestError: Error {
    case transient
}

private final class RuntimeSQLiteWriteLock: @unchecked Sendable {
    private var database: OpaquePointer?
    private let lock = NSLock()
    private var didBegin = false
    private var isHeld = false

    init(databaseURL: URL) throws {
        guard sqlite3_open(databaseURL.path, &database) == SQLITE_OK else {
            throw PlainpostError.validationFailed("Could not open SQLite writer connection.")
        }
        TestCoreStore.attach(database, databasePath: databaseURL.path)
    }

    deinit {
        if let database {
            sqlite3_close(database)
        }
    }

    func beginImmediate() throws {
        try lock.withLock {
            guard !didBegin else {
                throw PlainpostError.validationFailed("SQLite writer was acquired more than once.")
            }
            try executeLocked("BEGIN IMMEDIATE")
            didBegin = true
            isHeld = true
        }
    }

    func rollbackIfHeld() throws {
        try lock.withLock {
            guard isHeld else { return }
            try executeLocked("ROLLBACK")
            isHeld = false
        }
    }

    private func executeLocked(_ sql: String) throws {
        guard let database, sqlite3_exec(database, sql, nil, nil, nil) == SQLITE_OK else {
            throw PlainpostError.validationFailed("Could not execute SQLite writer statement.")
        }
    }
}

private final class TranslationProviderResolutionCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0

    var value: Int {
        lock.withLock { count }
    }

    func increment() {
        lock.withLock { count += 1 }
    }
}

private final class RuntimeSQLiteWriteLockHolder: @unchecked Sendable {
    private let lock = NSLock()
    private var writer: RuntimeSQLiteWriteLock?

    func install(_ writer: RuntimeSQLiteWriteLock) throws {
        try lock.withLock {
            guard self.writer == nil else {
                throw PlainpostError.validationFailed("SQLite writer was installed more than once.")
            }
            self.writer = writer
        }
    }

    func beginImmediate() throws {
        try requiredWriter().beginImmediate()
    }

    func rollbackIfHeld() throws {
        try requiredWriter().rollbackIfHeld()
    }

    private func requiredWriter() throws -> RuntimeSQLiteWriteLock {
        try lock.withLock {
            guard let writer else {
                throw PlainpostError.validationFailed("SQLite writer was not installed.")
            }
            return writer
        }
    }
}

/// Behaves like OpenRouter refusing every request: remote, permitted, and always failing.
private final class RejectingOpenRouterProbe: AIProvider, @unchecked Sendable {
    let id = RemoteAIVendor.openRouter.providerID
    let displayName = RemoteAIVendor.openRouter.displayName
    let capabilities = AICapabilities(
        supportsChat: true, supportsEmbeddings: false, supportsJSONMode: true,
        supportsStreaming: false, maxContextTokens: 32_768, runsLocally: false
    )
    private let error: RemoteAIError
    private let lock = NSLock()
    private var calls = 0
    var callCount: Int { lock.withLock { calls } }

    init(error: RemoteAIError) { self.error = error }

    private func fail() throws -> Never {
        lock.withLock { calls += 1 }
        throw error
    }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse { try fail() }
    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse { try fail() }
    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse { try fail() }
    func classifyBatch(_ request: AIClassificationBatchRequest) async throws -> AIClassificationBatchResponse { try fail() }
    func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse { try fail() }
    func generateStructured(_ request: AIStructuredGenerationRequest) async throws -> AIStructuredGenerationResponse { try fail() }
}

private final class NonLocalAIProviderProbe: AIProvider, @unchecked Sendable {
    let id = "remote-test-provider"
    let displayName = "Remote Test Provider"
    let capabilities = AICapabilities(
        supportsChat: true,
        supportsEmbeddings: false,
        supportsJSONMode: false,
        supportsStreaming: false,
        maxContextTokens: 4_096,
        runsLocally: false
    )
    private let lock = NSLock()
    private var storedGenerationCount = 0

    var generationCount: Int {
        lock.withLock { storedGenerationCount }
    }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        lock.withLock { storedGenerationCount += 1 }
        return AIGenerationResponse(text: "remote", modelID: id, localOnly: false)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse {
        throw AIProviderError.unavailable
    }

    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse {
        throw AIProviderError.unavailable
    }
}

private actor RecordingOperationWorkerSignal: OperationWorkerSignaling {
    private var count = 0

    func signalWork() async throws {
        count += 1
    }

    func signalCount() -> Int {
        count
    }
}

private final class OperationsNotificationRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var recordedScopes: [MailStoreChangeScope] = []

    var scopes: [MailStoreChangeScope] {
        lock.withLock { recordedScopes }
    }

    func record(_ notification: Notification) {
        lock.withLock {
            recordedScopes.append(MailStoreChangeSignal.scope(from: notification))
        }
    }
}

private func accountSMTPPasswordKey(_ accountID: AccountID) -> CredentialRecordKey {
    CredentialRecordKey(rawValue: "account:\(accountID.rawValue):smtp-password")
}

private actor ThrowingCredentialVault: CredentialVault {
    private let error: CredentialVaultError

    init(error: CredentialVaultError) {
        self.error = error
    }

    func store(_ secret: Data, for key: CredentialRecordKey) throws {
        throw error
    }

    func load(_ key: CredentialRecordKey) throws -> Data? {
        throw error
    }

    func remove(_ key: CredentialRecordKey) throws {
        throw error
    }

    func loadOrCreate(
        _ keys: [CredentialRecordKey],
        create: @escaping @Sendable () throws -> [Data]
    ) throws -> [Data?] {
        throw error
    }
}

private final class ApprovedSendRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: [NodeModeApprovedSend] = []
    var sends: [NodeModeApprovedSend] { lock.withLock { stored } }
    func record(_ send: NodeModeApprovedSend) { lock.withLock { stored.append(send) } }
}

private struct ApprovedNodeDeliveryFixture {
    let smtp: LocalSMTPServer
    let store: SQLiteMailStore
    let url: URL
    let credentials: InMemoryCredentialVault
    let requestID: SendRequestID
    let jobID: String

    static func make(mode: NodeBackedMode, key: String) async throws -> ApprovedNodeDeliveryFixture {
        let smtp = LocalSMTPServer(username: "me@example.com", password: "secret")
        try await smtp.start()
        let url = SQLiteTestFiles.databaseURL("plainpost-approved-node")
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let account = Account(
            id: PlainpostFixtures.personalAccount.id, displayName: "Personal", email: PlainpostFixtures.personalAccount.email,
            imapHost: "127.0.0.1", smtpHost: "127.0.0.1", smtpPort: Int(smtp.port)
        )
        try store.cacheAccounts([account])
        let source = try store.replaceMailSource(
            AccountMailSource.direct(account.id).nodeBacked(
                nodeID: "40000000-0000-4000-8000-000000000919",
                logicalMailboxID: "ERERERERERERERERERERERERERERERERERERERERERE",
                providerIdentity: account.email.rawValue
            ),
            expectedGeneration: 0
        )
        if mode == .fallback {
            _ = try store.replaceMailSource(source.withMode(.fallback), expectedGeneration: source.generation)
        }
        let draft = try store.createDraft(PlainpostFixtures.replyDraft, actor: PlainpostFixtures.codexActor)
        let request = try store.requestSend(draftID: draft.id, actor: PlainpostFixtures.codexActor, reason: "Node-mode approval")
        let input = PlainpostApprovalDecisionInput(requestID: request.id, actorID: PlainpostFixtures.guiUser.id)
        let job = try store.enqueueJob(PlainpostJobRequest(
            kind: .approvedDelivery,
            payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
            priority: 100, maxAttempts: 5, idempotencyKey: "node-mode-approved-\(key)"
        ))
        let credentials = InMemoryCredentialVault()
        try await credentials.store(Data("secret".utf8), for: accountSMTPPasswordKey(account.id))
        return ApprovedNodeDeliveryFixture(smtp: smtp, store: store, url: url, credentials: credentials,
                                           requestID: request.id, jobID: job.id)
    }

    func cleanUp() {
        smtp.stop()
        FileManager.default.removeSQLiteDatabase(at: url)
    }
}

/// Translates every piece except the ones containing `skipping`, which it leaves out.
private struct SkippingTranslationProvider: AIProvider {
    let id = "skipping"
    let displayName = "Skipping"
    let chatModelID = "skipping-model"
    let capabilities = AICapabilities(
        supportsChat: true, supportsEmbeddings: false, supportsJSONMode: true,
        supportsStreaming: false, maxContextTokens: 4_096, runsLocally: true
    )
    let skipping: String

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse { throw AIProviderError.unavailable }
    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse { throw AIProviderError.unavailable }
    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse { throw AIProviderError.unavailable }

    func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse {
        AITranslationResponse(
            segments: request.segments.filter { !$0.text.contains(skipping) }.map {
                AITranslatedSegment(id: $0.id, translation: "[\(request.targetLanguageID)] \($0.text)")
            },
            modelID: chatModelID,
            localOnly: true
        )
    }
}

private final class HandoffCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    var value: Int { lock.withLock { count } }
    func increment() { lock.withLock { count += 1 } }
}

/// The store's core reader, recording each message read as one line before passing it on: `MessagesQuery <filter kind>
/// bodies|no-bodies` or `Messages <ids>`.
private struct BodyReadRecorder: CoreMailStoreReading {
    let coreFile: String
    let record: @Sendable (String) -> Void

    private func inner() throws -> any CoreMailStoreReading {
        guard let reader = try TestCoreReaders.reader(forCoreFile: coreFile) else {
            throw CoreReadBoundaryError.noCoreReader(function: #function)
        }
        return reader
    }

    func callRaw(_ request: Data) throws -> Data {
        note(request)
        return try inner().callRaw(request)
    }

    func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        note(request)
        return try await inner().submitRaw(request)
    }

    private func note(_ envelope: Data) {
        guard let object = try? JSONSerialization.jsonObject(with: envelope) as? [String: Any],
              let request = object["request"] as? [String: Any], let kind = request["kind"] as? String else { return }
        switch kind {
        case "MessagesQuery":
            let filter = (request["filter"] as? [String: Any])?["kind"] as? String ?? "?"
            record("MessagesQuery \(filter) \(request["bodies"] as? Bool == false ? "no-bodies" : "bodies")")
        case "Messages":
            record("Messages \((request["ids"] as? [String] ?? []).sorted().joined(separator: ","))")
        default:
            break
        }
    }
}
