import Foundation
import SQLite3
import XCTest
@testable import PlainpostAI
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostOperationRuntime
@testable import PlainpostOperations
import PlainpostSecrets
import PlainpostTestSupport

final class InteractiveAIPreemptionTests: XCTestCase {
    func testMessageTranslationCancelsInFlightClassificationThenOrganizerRetriesIt() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("immediate-translation-preemption")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "Erste"))
        try store.cacheOwnedTestMessage(Self.message(id: "msg_2", preview: "Zweite"))

        let provider = CancellableClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizerInput = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "",
            providerID: provider.id
        )
        let organizer = try store.enqueueJob(
            Self.jobRequest(input: organizerInput, idempotencyKey: "immediate-organizer")
        )
        let firstPass = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        let translationInput = PlainpostAIOperationInput(
            operation: .translateMessage,
            recordID: "msg_1",
            accountID: PlainpostFixtures.personalAccount.id,
            providerID: provider.id,
            targetLanguageIdentifier: "en",
            targetLanguageName: "English"
        )
        let translation = try store.enqueueJob(
            Self.jobRequest(input: translationInput, idempotencyKey: "immediate-translation")
        )

        let paused = try await Self.value(of: firstPass, within: Self.hangGuard)
        XCTAssertEqual(paused?.state, .paused)
        XCTAssertEqual(paused?.pauseReason, "message-translation")
        XCTAssertEqual(paused?.progress?.current, 0)
        XCTAssertEqual(
            try Self.smartInboxWorkState(databaseURL: databaseURL, jobID: organizer.id, ordinal: 0),
            "pending"
        )
        XCTAssertEqual(try store.smartInboxWorkSummary(jobID: organizer.id).failed, 0)

        let completedTranslation = try await runtime.processNextJob()
        let completedOrganizer = try await runtime.processNextJob()
        let events = await provider.events()
        XCTAssertEqual(completedTranslation?.id, translation.id)
        XCTAssertEqual(completedOrganizer?.id, organizer.id)
        XCTAssertEqual(events, [
            "classify:msg_1",
            "cancel:msg_1",
            "translate",
            "classify:msg_1",
            "classify:msg_2",
        ])
    }

    func testCancellingActiveRerunRecordsCanonicalCompletionAudit() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("rerun-cancellation-audit")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheAccounts([PlainpostFixtures.personalAccount])
        try store.cacheThread(MailThread(
            id: ThreadID("thr_shared"),
            accountID: PlainpostFixtures.personalAccount.id,
            subjectNormalized: "shared thread",
            participantEmails: [PlainpostFixtures.personalAccount.email, EmailAddress("alice@example.com")]
        ))
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        let provider = CancellableClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let input = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "",
            providerID: provider.id,
            smartInboxRunMode: .rerunAll,
            smartInboxRequestID: "rerun-cancellation-audit"
        )
        let organizer = try store.enqueueJob(
            Self.jobRequest(input: input, idempotencyKey: "rerun-cancellation-audit")
        )

        let running = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        try store.requestJobCancellation(id: organizer.id)

        let cancelled = try await Self.value(of: running, within: Self.hangGuard)
        XCTAssertEqual(cancelled?.state, .cancelled)
        XCTAssertEqual(try store.smartInboxWorkSummary(jobID: organizer.id).categorized, 0)
        XCTAssertEqual(try store.smartInboxWorkSummary(jobID: organizer.id).failed, 0)
        let audit = try XCTUnwrap(
            store.recentAuditEntries(limit: 20).first {
                $0.action == "smart_inbox.reclassification.complete" && $0.targetID == organizer.id
            }
        )
        XCTAssertEqual(
            audit.result,
            """
            {"errorClass":"cancelled","failed":0,"jobID":"\(organizer.id)","modelID":"\(provider.id)","providerID":"\(provider.id)","scope":"allAccounts","status":"cancelled","unchanged":0,"updated":0}
            """
        )
    }

    func testInteractiveEnqueueDiscardsConcurrentProviderFailureThenRunsFirst() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("provider-failure-preemption")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        let provider = ConcurrentFailureClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: .init(operation: .recategorizeInbox, recordID: "", providerID: provider.id),
            idempotencyKey: "provider-failure-organizer"
        ))

        let firstPass = Task { try await runtime.processNextJob() }
        await provider.waitUntilClassificationStarts()
        let translation = try store.enqueueJob(Self.jobRequest(
            input: .init(
                operation: .translateMessage,
                recordID: "msg_1",
                accountID: PlainpostFixtures.personalAccount.id,
                providerID: provider.id,
                targetLanguageIdentifier: "en",
                targetLanguageName: "English"
            ),
            idempotencyKey: "provider-failure-translation"
        ))
        await provider.releaseFailure()

        let paused = try await Self.value(of: firstPass, within: Self.hangGuard)
        XCTAssertEqual(paused?.state, .paused)
        XCTAssertEqual(paused?.pauseReason, "message-translation")
        XCTAssertEqual(try store.smartInboxWorkSummary(jobID: organizer.id).failed, 0)
        XCTAssertEqual(
            try Self.smartInboxWorkState(databaseURL: databaseURL, jobID: organizer.id, ordinal: 0),
            "pending"
        )
        let completedTranslation = try await runtime.processNextJob()
        let completedOrganizer = try await runtime.processNextJob()
        XCTAssertEqual(completedTranslation?.id, translation.id)
        XCTAssertEqual(completedOrganizer?.id, organizer.id)
    }

    func testExternalCancellationDuringClassificationPropagatesWithoutFailingJob() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("external-cancellation")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        let provider = CancellationHoldingClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: .init(operation: .recategorizeInbox, recordID: "", providerID: provider.id),
            idempotencyKey: "external-cancellation-organizer"
        ))

        let running = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        running.cancel()
        await provider.waitUntilCancellationStarts()
        await provider.releaseCancellation()

        do {
            _ = try await Self.value(of: running, within: Self.hangGuard)
            XCTFail("Expected external cancellation to propagate")
        } catch is CancellationError {
        }
        let job = try store.job(id: organizer.id)
        XCTAssertNotEqual(job.state, .failed)
        XCTAssertEqual(job.attempt, 1)
        XCTAssertEqual(
            try Self.smartInboxWorkState(databaseURL: databaseURL, jobID: organizer.id, ordinal: 0),
            "pending"
        )
    }

    func testAutomaticPreemptionPublishesPausingUntilProviderCancellationDrains() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("automatic-pausing-progress")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        let provider = CancellationHoldingClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: .init(operation: .recategorizeInbox, recordID: "", providerID: provider.id),
            idempotencyKey: "automatic-pausing-organizer"
        ))

        let firstPass = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        _ = try store.enqueueJob(Self.jobRequest(
            input: .init(
                operation: .translateMessage,
                recordID: "msg_1",
                accountID: PlainpostFixtures.personalAccount.id,
                providerID: provider.id,
                targetLanguageIdentifier: "en",
                targetLanguageName: "English"
            ),
            idempotencyKey: "automatic-pausing-translation"
        ))
        await provider.waitUntilCancellationStarts()

        let draining = try store.job(id: organizer.id)
        XCTAssertEqual(draining.state, .running)
        XCTAssertFalse(draining.pauseRequested)
        XCTAssertEqual(draining.progress?.phase, "pausing")
        await provider.releaseCancellation()

        let paused = try await Self.value(of: firstPass, within: Self.hangGuard)
        XCTAssertEqual(paused?.state, .paused)
        XCTAssertFalse(paused?.pauseRequested ?? true)
        XCTAssertEqual(paused?.pauseReason, "message-translation")
        XCTAssertEqual(paused?.progress?.phase, "paused")
    }

    func testExternalCancellationDuringAutomaticPreemptionDrainPropagatesWithoutSchedulerPauseOrFailure() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("external-cancellation-preemption-drain")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        let provider = CancellationHoldingClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: .init(operation: .recategorizeInbox, recordID: "", providerID: provider.id),
            idempotencyKey: "external-cancellation-preemption-drain-organizer"
        ))

        let running = Task { try await runtime.processNextJob() }
        try await Self.waitUntil(within: Self.hangGuard) {
            await provider.hasFirstClassificationStarted()
        }
        let beforeCancellation = try store.job(id: organizer.id)
        let retainedLease = try XCTUnwrap(beforeCancellation.leaseToken)
        _ = try store.enqueueJob(Self.jobRequest(
            input: .init(
                operation: .translateMessage,
                recordID: "msg_1",
                accountID: PlainpostFixtures.personalAccount.id,
                providerID: provider.id,
                targetLanguageIdentifier: "en",
                targetLanguageName: "English"
            ),
            idempotencyKey: "external-cancellation-preemption-drain-translation"
        ))
        try await Self.waitUntil(within: Self.hangGuard) {
            await provider.hasCancellationStarted()
        }
        running.cancel()
        await provider.releaseCancellation()

        do {
            _ = try await Self.value(of: running, within: Self.hangGuard)
            XCTFail("Expected external cancellation to propagate instead of a scheduler pause")
        } catch is CancellationError {
        }
        let job = try store.job(id: organizer.id)
        XCTAssertEqual(job.state, .running)
        XCTAssertEqual(job.leaseToken, retainedLease)
        XCTAssertEqual(job.attempt, beforeCancellation.attempt)
        XCTAssertEqual(job.availableAt, beforeCancellation.availableAt)
        XCTAssertNil(job.errorCode)
        XCTAssertNil(job.errorMessage)
        XCTAssertEqual(try store.smartInboxWorkSummary(jobID: organizer.id).failed, 0)
        XCTAssertEqual(
            try Self.smartInboxWorkState(databaseURL: databaseURL, jobID: organizer.id, ordinal: 0),
            "pending"
        )
    }

    func testExternalCancellationWinsConcurrentProviderFailureWithoutFailingJob() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("external-cancellation-provider-failure")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        let provider = ConcurrentFailureClassificationProvider()
        let failureSelected = HeldProviderFailureSelectionHook()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider },
            afterSmartInboxProviderFailureSelected: {
                await failureSelected.enterAndWait()
            }
        )
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: .init(operation: .recategorizeInbox, recordID: "", providerID: provider.id),
            idempotencyKey: "external-cancellation-provider-failure-organizer"
        ))

        let running = Task { try await runtime.processNextJob() }
        try await Self.waitUntil(within: Self.hangGuard) {
            await provider.hasClassificationStarted()
        }
        let beforeCancellation = try store.job(id: organizer.id)
        let retainedLease = try XCTUnwrap(beforeCancellation.leaseToken)
        await provider.releaseFailure()
        try await Self.waitUntil(within: Self.hangGuard) {
            await failureSelected.hasEntered()
        }
        let failureSelectionCount = await failureSelected.entryCount
        XCTAssertEqual(failureSelectionCount, 1)
        running.cancel()
        await failureSelected.release()

        do {
            _ = try await Self.value(of: running, within: Self.hangGuard)
            XCTFail("Expected external cancellation to win the concurrent provider failure")
        } catch is CancellationError {
        }
        let job = try store.job(id: organizer.id)
        XCTAssertEqual(job.state, .running)
        XCTAssertEqual(job.leaseToken, retainedLease)
        XCTAssertEqual(job.attempt, beforeCancellation.attempt)
        XCTAssertEqual(job.availableAt, beforeCancellation.availableAt)
        XCTAssertNil(job.errorCode)
        XCTAssertNil(job.errorMessage)
        XCTAssertEqual(try store.smartInboxWorkSummary(jobID: organizer.id).failed, 0)
        XCTAssertEqual(
            try Self.smartInboxWorkState(databaseURL: databaseURL, jobID: organizer.id, ordinal: 0),
            "pending"
        )
    }

    func testEveryUserTriggeredAIOperationOutranksSmartInbox() {
        let operations: [PlainpostAIOperationKind] = [
            .summarizeThread,
            .summarizeMessage,
            .translateMessage,
            .answerThreadQuestion,
            .answerMailboxQuestion,
            .draftReply,
            .rewriteDraft,
            .classifyMessage,
        ]
        for operation in operations {
            XCTAssertGreaterThan(operation.priority, PlainpostAIOperationKind.recategorizeInbox.priority)
            XCTAssertFalse(operation.schedulerPauseReason.isEmpty)
        }
    }

    func testOrganizerResumesAfterAllQueuedInteractiveWorkDrains() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("interactive-queue-drain")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        try store.cacheOwnedTestMessage(Self.message(id: "msg_2", preview: "Second"))
        let provider = CancellableClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: PlainpostAIOperationInput(
                operation: .recategorizeInbox,
                recordID: "",
                providerID: provider.id
            ),
            idempotencyKey: "drain-organizer"
        ))
        let firstPass = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        let summary = try store.enqueueJob(Self.jobRequest(
            input: PlainpostAIOperationInput(
                operation: .summarizeMessage,
                recordID: "msg_1",
                accountID: PlainpostFixtures.personalAccount.id,
                providerID: provider.id
            ),
            idempotencyKey: "drain-summary"
        ))
        let translation = try store.enqueueJob(Self.jobRequest(
            input: PlainpostAIOperationInput(
                operation: .translateMessage,
                recordID: "msg_1",
                accountID: PlainpostFixtures.personalAccount.id,
                providerID: provider.id,
                targetLanguageIdentifier: "en",
                targetLanguageName: "English"
            ),
            idempotencyKey: "drain-translation"
        ))

        _ = try await Self.value(of: firstPass, within: Self.hangGuard)
        let firstInteractiveJob = try await runtime.processNextJob()
        let secondInteractiveJob = try await runtime.processNextJob()
        let resumedOrganizerJob = try await runtime.processNextJob()
        let firstInteractive = try XCTUnwrap(firstInteractiveJob)
        let secondInteractive = try XCTUnwrap(secondInteractiveJob)
        let resumedOrganizer = try XCTUnwrap(resumedOrganizerJob)
        XCTAssertEqual(Set([firstInteractive.id, secondInteractive.id]), Set([summary.id, translation.id]))
        XCTAssertEqual(resumedOrganizer.id, organizer.id)
    }

    func testWatcherIgnoresFutureTerminalAndEqualPriorityJobs() throws {
        let databaseURL = SQLiteTestFiles.databaseURL("preemption-filter")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let now = Date(timeIntervalSince1970: 2_000_000_000)
        let terminal = try store.enqueueJob(PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            priority: 100,
            idempotencyKey: "terminal-interactive"
        ))
        let claimedTerminal = try XCTUnwrap(
            store.claimNextJob(now: now, leaseDuration: 30, allowedKinds: [.aiOperation])
        )
        try store.completeJob(
            id: terminal.id,
            leaseToken: try XCTUnwrap(claimedTerminal.leaseToken),
            resultArtifactID: nil
        )
        let organizerInput = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "",
            providerID: "deterministic"
        )
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: organizerInput,
            idempotencyKey: "predicate-organizer"
        ))
        _ = try store.enqueueJob(PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            priority: 100,
            idempotencyKey: "future-interactive",
            availableAt: now.addingTimeInterval(60)
        ))
        _ = try store.enqueueJob(PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: plainpostTestAIOperationPayloadJSON,
            priority: PlainpostAIServiceClass.bulk.priority,
            idempotencyKey: "equal-priority-rebuild"
        ))
        let claimedOrganizer = try XCTUnwrap(
            store.claimNextJob(now: now, allowedKinds: [.aiOperation])
        )
        let watcher = SmartInboxPreemptionWatcher(
            store: store,
            jobID: organizer.id,
            leaseToken: try XCTUnwrap(claimedOrganizer.leaseToken),
            priority: organizer.priority,
            allowedKinds: [.aiOperation],
            pollInterval: .milliseconds(25)
        )

        XCTAssertNil(try watcher.directive(now: now))
    }

    func testInFlightWatcherReportsLeaseLoss() throws {
        let databaseURL = SQLiteTestFiles.databaseURL("preemption-lease-loss")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: PlainpostAIOperationInput(
                operation: .recategorizeInbox,
                recordID: "",
                providerID: "deterministic"
            ),
            idempotencyKey: "lease-loss-organizer"
        ))
        let claimed = try XCTUnwrap(
            store.claimNextJob(allowedKinds: [.aiOperation])
        )
        let leaseToken = try XCTUnwrap(claimed.leaseToken)
        try store.pauseJob(
            id: organizer.id,
            leaseToken: leaseToken,
            reason: "test-lease-loss",
            progress: .init(current: 0, total: 0, phase: "paused", label: "Smart Inbox")
        )
        let watcher = SmartInboxPreemptionWatcher(
            store: store,
            jobID: organizer.id,
            leaseToken: leaseToken,
            priority: organizer.priority,
            allowedKinds: [.aiOperation],
            pollInterval: .milliseconds(25)
        )

        XCTAssertEqual(try watcher.directive(), .leaseLost)
    }

    func testDisappearedInteractiveTriggerRetriesTheInterruptedClassification() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("preemption-disappeared-trigger")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        let provider = CancellationHoldingClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: PlainpostAIOperationInput(
                operation: .recategorizeInbox,
                recordID: "",
                providerID: provider.id
            ),
            idempotencyKey: "disappeared-trigger-organizer"
        ))
        let firstPass = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        let interactive = try store.enqueueJob(Self.jobRequest(
            input: PlainpostAIOperationInput(
                operation: .translateMessage,
                recordID: "msg_1",
                accountID: PlainpostFixtures.personalAccount.id,
                providerID: provider.id,
                targetLanguageIdentifier: "en",
                targetLanguageName: "English"
            ),
            idempotencyKey: "disappeared-trigger-interactive"
        ))
        await provider.waitUntilCancellationStarts()
        try store.requestJobCancellation(id: interactive.id)
        await provider.releaseCancellation()

        let completed = try await Self.value(of: firstPass, within: Self.hangGuard)
        let events = await provider.events()
        XCTAssertEqual(completed?.id, organizer.id)
        XCTAssertEqual(completed?.state, .completed)
        XCTAssertEqual(events, [
            "classify:msg_1",
            "cancel:msg_1",
            "classify:msg_1",
        ])
    }

    func testManualPauseCancelsInFlightClassificationImmediately() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("preemption-manual-pause")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        let provider = CancellableClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: PlainpostAIOperationInput(
                operation: .recategorizeInbox,
                recordID: "",
                providerID: provider.id
            ),
            idempotencyKey: "manual-pause-organizer"
        ))
        let firstPass = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        try store.requestJobPause(id: organizer.id)

        let paused = try await Self.value(of: firstPass, within: Self.hangGuard)
        let events = await provider.events()
        XCTAssertEqual(paused?.state, .paused)
        XCTAssertEqual(paused?.pauseReason, "user-requested")
        XCTAssertEqual(paused?.progress?.current, 0)
        XCTAssertEqual(events, ["classify:msg_1", "cancel:msg_1"])
    }

    func testSummaryPreemptionDiscardsResponseWhenBoundaryWins() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("interactive-ai-preemption")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheAccounts([PlainpostFixtures.personalAccount])
        try store.cacheThread(MailThread(
            id: ThreadID("thr_shared"),
            accountID: PlainpostFixtures.personalAccount.id,
            subjectNormalized: "shared thread",
            participantEmails: [PlainpostFixtures.personalAccount.email, EmailAddress("alice@example.com")]
        ))
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"))
        try store.cacheOwnedTestMessage(Self.message(id: "msg_2", preview: "Second"))

        let provider = ControlledAIProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizerInput = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "",
            providerID: provider.id
        )
        let organizer = try store.enqueueJob(
            Self.jobRequest(input: organizerInput, idempotencyKey: "organizer")
        )

        let firstPass = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        let summaryInput = PlainpostAIOperationInput(
            operation: .summarizeThread,
            recordID: "thr_shared",
            accountID: PlainpostFixtures.personalAccount.id,
            providerID: provider.id
        )
        let summary = try store.enqueueJob(Self.jobRequest(input: summaryInput, idempotencyKey: "summary"))
        await provider.releaseFirstClassification()

        let paused = try await firstPass.value
        XCTAssertEqual(paused?.id, organizer.id)
        XCTAssertEqual(paused?.state, .paused)
        XCTAssertEqual(paused?.progress?.current, 0)
        XCTAssertEqual(paused?.pauseReason, "thread-summary")
        XCTAssertEqual(
            try Self.smartInboxWorkState(databaseURL: databaseURL, jobID: organizer.id, ordinal: 0),
            "pending"
        )
        XCTAssertEqual(try store.messageSummary(id: MessageID("msg_1"))?.smartCategory, .unknown)
        let auditContents = try String(contentsOf: store.auditLogURL, encoding: .utf8)
        XCTAssertFalse(auditContents.contains("\"action\":\"smart_inbox.reconcile\""))

        let completedSummary = try await runtime.processNextJob()
        XCTAssertEqual(completedSummary?.id, summary.id)
        XCTAssertEqual(completedSummary?.state, .completed)

        let completedOrganizer = try await runtime.processNextJob()
        XCTAssertEqual(completedOrganizer?.id, organizer.id)
        XCTAssertEqual(completedOrganizer?.state, .completed)
        XCTAssertEqual(completedOrganizer?.progress?.current, 2)
        let events = await provider.events()
        XCTAssertEqual(events, ["classify:msg_1", "generate", "classify:msg_1", "classify:msg_2"])
        XCTAssertEqual(try store.messageSummary(id: MessageID("msg_1"))?.smartCategory, .newsletter)
        XCTAssertEqual(try store.messageSummary(id: MessageID("msg_2"))?.smartCategory, .newsletter)
        let completedAuditContents = try String(contentsOf: store.auditLogURL, encoding: .utf8)
        XCTAssertTrue(completedAuditContents.contains("\"action\":\"smart_inbox.reconcile\""))
        XCTAssertTrue(completedAuditContents.contains("\"targetID\":\"msg_1\""))
    }

    func testDraftReplyPreemptionDiscardsResponseWhenBoundaryWins() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("interactive-draft-preemption")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        let account = Account(
            id: AccountID("acc_shared"),
            displayName: "Me",
            email: EmailAddress("me@example.com"),
            imapHost: "127.0.0.1",
            smtpHost: "127.0.0.1"
        )
        try store.cacheAccounts([account])
        try seedSyncReadiness(store: store, databaseURL: databaseURL, accountID: account.id)
        try store.cacheThread(
            MailThread(
                id: ThreadID("thr_shared"),
                accountID: account.id,
                subjectNormalized: "shared thread",
                participantEmails: [account.email, EmailAddress("alice@example.com")]
            )
        )
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "First"), account: account)
        try store.cacheOwnedTestMessage(Self.message(id: "msg_2", preview: "Second"), account: account)

        let provider = ControlledAIProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let organizerInput = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "",
            providerID: provider.id
        )
        let organizer = try store.enqueueJob(Self.jobRequest(input: organizerInput, idempotencyKey: "draft-organizer"))

        let firstPass = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        let draftInput = PlainpostAIOperationInput(
            operation: .draftReply,
            recordID: "thr_shared",
            conversationReferenceKind: .thread,
            accountID: account.id,
            providerID: provider.id
        )
        let draft = try store.enqueueJob(Self.jobRequest(input: draftInput, idempotencyKey: "draft"))
        await provider.releaseFirstClassification()

        let paused = try await firstPass.value
        XCTAssertEqual(paused?.id, organizer.id)
        XCTAssertEqual(paused?.state, .paused)
        XCTAssertEqual(paused?.pauseReason, "ai-draft")

        let completedDraft = try await runtime.processNextJob()
        XCTAssertEqual(completedDraft?.id, draft.id)
        XCTAssertEqual(completedDraft?.state, .completed)
        let completedOrganizer = try await runtime.processNextJob()
        XCTAssertEqual(completedOrganizer?.id, organizer.id)
        XCTAssertEqual(completedOrganizer?.state, .completed)
        let events = await provider.events()
        XCTAssertEqual(events, ["classify:msg_1", "generate", "classify:msg_1", "classify:msg_2"])
    }

    func testChangedSnapshotItemsCompleteAsSkippedInsteadOfProviderFailure() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("interactive-skip-stale")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "Original first"))
        try store.cacheOwnedTestMessage(Self.message(id: "msg_2", preview: "Original second"))
        let provider = ControlledAIProvider()
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let input = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "",
            providerID: provider.id
        )
        let organizer = try store.enqueueJob(Self.jobRequest(input: input, idempotencyKey: "skip-stale"))

        let work = Task { try await runtime.processNextJob() }
        await provider.waitUntilFirstClassificationStarts()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "Changed first"))
        try store.cacheOwnedTestMessage(Self.message(id: "msg_2", preview: "Changed second"))
        await provider.releaseFirstClassification()

        let completed = try await work.value
        XCTAssertEqual(completed?.id, organizer.id)
        XCTAssertEqual(completed?.state, .completed)
        let events = await provider.events()
        XCTAssertEqual(events, ["classify:msg_1", "classify:msg_2"])
        XCTAssertEqual(try store.smartInboxWorkSummary(jobID: organizer.id).categorized, 0)
        XCTAssertEqual(try store.smartInboxWorkSummary(jobID: organizer.id).failed, 0)
    }

    func testOrganizerClaimsWhenNoSyncIsActiveDespiteIncompleteReadiness() async throws {
        let context = try SmartInboxRuntimeContext(messages: [
            Self.message(id: "msg_1", preview: "First")
        ])
        try context.store.cacheAccounts([PlainpostFixtures.personalAccount])
        let organizer = try context.enqueue(mode: .incremental, providerID: "provider-a")

        let completed = try await context.runtime.processNextJob()

        let events = await context.provider.events()
        XCTAssertEqual(completed?.id, organizer.id)
        XCTAssertEqual(completed?.state, .completed)
        XCTAssertEqual(events, ["classify:msg_1"])
    }

    func testIncrementalOrganizerInvalidatesCachedMessagesAcrossProviders() async throws {
        let context = try SmartInboxRuntimeContext(messages: [
            Self.message(id: "msg_1", preview: "First"),
            Self.message(id: "msg_2", preview: "Second"),
        ])
        _ = try await context.run(mode: .incremental, providerID: "provider-a")
        let cache = try context.store.smartInboxClassificationCache()
        XCTAssertEqual(Set(cache.keys.map(\.rawValue)), Set(["msg_1", "msg_2"]))
        XCTAssertEqual(Set(cache.values.map(\.providerID)), Set(["provider-a"]))
        try context.store.cacheOwnedTestMessage(Self.message(id: "msg_3", preview: "Third"))

        _ = try await context.run(mode: .incremental, providerID: "provider-b")

        let events = await context.provider.events()
        XCTAssertEqual(events, [
            "classify:msg_1", "classify:msg_2", "classify:msg_1", "classify:msg_2", "classify:msg_3",
        ])
    }

    func testChangedFingerprintInvalidatesOnlyThatMessage() async throws {
        let context = try SmartInboxRuntimeContext(messages: [
            Self.message(id: "msg_1", preview: "First"),
            Self.message(id: "msg_2", preview: "Second"),
        ])
        _ = try await context.run(mode: .incremental, providerID: "provider-a")
        try context.store.cacheOwnedTestMessage(Self.message(id: "msg_2", preview: "Changed second"))

        _ = try await context.run(mode: .incremental, providerID: "provider-a")

        let events = await context.provider.events()
        XCTAssertEqual(events, [
            "classify:msg_1", "classify:msg_2", "classify:msg_2",
        ])
    }

    func testRerunAllBypassesEveryValidCacheEntry() async throws {
        let context = try SmartInboxRuntimeContext(messages: [
            Self.message(id: "msg_1", preview: "First"),
            Self.message(id: "msg_2", preview: "Second"),
        ])
        _ = try await context.run(mode: .incremental, providerID: "provider-a")

        _ = try await context.run(mode: .rerunAll, providerID: "provider-b")

        let events = await context.provider.events()
        XCTAssertEqual(events, [
            "classify:msg_1", "classify:msg_2", "classify:msg_1", "classify:msg_2",
        ])
    }

    func testEmptyIncrementalOrganizerResumeKeepsOriginalSnapshot() async throws {
        let context = try SmartInboxRuntimeContext(messages: [])
        let organizer = try context.enqueue(mode: .incremental, providerID: "provider-a")
        let claimed = try XCTUnwrap(
            context.store.claimNextJob(allowedKinds: [.aiOperation])
        )
        let firstLease = try XCTUnwrap(claimed.leaseToken)
        try context.store.prepareSmartInboxWork(jobID: organizer.id, leaseToken: firstLease, seeds: [])
        try context.store.pauseJob(
            id: organizer.id,
            leaseToken: firstLease,
            reason: "test-preemption",
            progress: .init(current: 0, total: 0, phase: "paused", label: "Smart Inbox")
        )
        let laterMessage = Self.message(id: "msg_later", preview: "Arrived later")
        try context.store.cacheOwnedTestMessage(laterMessage)

        let completed = try await context.runtime.processNextJob()
        let events = await context.provider.events()

        XCTAssertEqual(completed?.id, organizer.id)
        XCTAssertEqual(completed?.state, .completed)
        XCTAssertEqual(events, [])
        XCTAssertEqual(try context.store.smartInboxWorkSummary(jobID: organizer.id).total, 0)
        XCTAssertEqual(
            try context.store.messageSummary(id: laterMessage.id)?.smartCategory,
            .unknown
        )
    }

    private static func jobRequest(
        input: PlainpostAIOperationInput,
        idempotencyKey: String
    ) throws -> PlainpostJobRequest {
        let data = try JSONEncoder().encode(input)
        return PlainpostJobRequest(
            kind: .aiOperation,
            payloadJSON: String(decoding: data, as: UTF8.self),
            priority: input.operation.priority,
            idempotencyKey: idempotencyKey
        )
    }

    private static func message(id: String, preview: String) -> MessageSummary {
        MessageSummary(
            id: MessageID(id),
            threadID: ThreadID("thr_shared"),
            from: EmailAddress("alice@example.com"),
            subject: "Shared thread",
            preview: preview,
            smartCategory: .unknown
        )
    }

    private static func smartInboxWorkState(
        databaseURL: URL,
        jobID: String,
        ordinal: Int
    ) throws -> String {
        var database: OpaquePointer?
        guard sqlite3_open_v2(databaseURL.path, &database, SQLITE_OPEN_READONLY, nil) == SQLITE_OK else {
            throw PlainpostError.validationFailed("Could not open SQLite database.")
        }
        TestCoreStore.attach(database, databasePath: databaseURL.path)
        defer { sqlite3_close(database) }
        var statement: OpaquePointer?
        let sql = "SELECT state FROM smart_inbox_work_items WHERE job_id = ? AND ordinal = ?"
        guard sqlite3_prepare_v2(database, sql, -1, &statement, nil) == SQLITE_OK else {
            throw PlainpostError.validationFailed("Could not prepare SQLite query.")
        }
        defer { sqlite3_finalize(statement) }
        let transient = unsafeBitCast(-1, to: sqlite3_destructor_type.self)
        sqlite3_bind_text(statement, 1, jobID, -1, transient)
        sqlite3_bind_int(statement, 2, Int32(ordinal))
        guard sqlite3_step(statement) == SQLITE_ROW,
              let value = sqlite3_column_text(statement, 0) else {
            throw PlainpostError.validationFailed("SQLite query returned no row.")
        }
        return String(cString: value)
    }

    private enum AsyncTestTimeout: Error {
        case exceeded
    }

    /// How long a wait may take before the test calls it a hang. Every wait here is on state
    /// (the provider's events, the job's row); this bound only stops a wedged test. It is not
    /// a timing budget: on a loaded machine a store write takes seconds (2 s timed out a
    /// run whose release-to-completion takes ~25 ms when idle).
    private static let hangGuard: Duration = .seconds(30)

    private static func waitUntil(
        within duration: Duration,
        condition: @escaping @Sendable () async -> Bool
    ) async throws {
        let clock = ContinuousClock()
        let deadline = clock.now.advanced(by: duration)
        while !(await condition()) {
            guard clock.now < deadline else {
                throw AsyncTestTimeout.exceeded
            }
            try await Task.sleep(for: .milliseconds(5))
        }
    }

    private static func value<T: Sendable>(
        of task: Task<T, any Error>,
        within duration: Duration
    ) async throws -> T {
        return try await withThrowingTaskGroup(of: AsyncTestOutcome<T>.self) { group in
            group.addTask { .value(try await task.value) }
            group.addTask {
                try await Task.sleep(for: duration)
                return .timeout
            }
            guard let outcome = try await group.next() else {
                throw AsyncTestTimeout.exceeded
            }
            switch outcome {
            case .value(let value):
                group.cancelAll()
                return value
            case .timeout:
                task.cancel()
                _ = try? await task.value
                group.cancelAll()
                throw AsyncTestTimeout.exceeded
            }
        }
    }
}

private enum AsyncTestOutcome<Value: Sendable>: Sendable {
    case value(Value)
    case timeout
}

private actor HeldProviderFailureSelectionHook {
    private(set) var entryCount = 0
    private var releaseContinuation: CheckedContinuation<Void, Never>?

    func hasEntered() -> Bool {
        entryCount > 0
    }

    func enterAndWait() async {
        entryCount += 1
        await withCheckedContinuation { releaseContinuation = $0 }
    }

    func release() {
        releaseContinuation?.resume()
        releaseContinuation = nil
    }
}

private final class ConcurrentFailureClassificationProvider: AIProvider, @unchecked Sendable {
    let id = "concurrent-failure"
    let displayName = "Concurrent Failure"
    let capabilities = AICapabilities(
        supportsChat: true,
        supportsEmbeddings: false,
        supportsJSONMode: false,
        supportsStreaming: false,
        maxContextTokens: 4_096,
        runsLocally: true
    )
    private let controller = ConcurrentFailureClassificationController()

    func waitUntilClassificationStarts() async {
        await controller.waitUntilClassificationStarts()
    }

    func hasClassificationStarted() async -> Bool {
        await controller.hasClassificationStarted()
    }

    func releaseFailure() async {
        await controller.releaseFailure()
    }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        AIGenerationResponse(text: "Generated", modelID: id, localOnly: true)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse {
        throw AIProviderError.unavailable
    }

    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse {
        try await controller.classify()
        return AIClassificationResponse(category: .newsletter, confidence: 0.9, reason: "Controlled")
    }

    func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse {
        AITranslationResponse(
            segments: request.segments.map {
                AITranslatedSegment(id: $0.id, translation: "Translated \($0.text)")
            },
            modelID: id,
            localOnly: true
        )
    }
}

private actor ConcurrentFailureClassificationController {
    private var started = false
    private var startWaiters: [CheckedContinuation<Void, Never>] = []
    private var failureRelease: CheckedContinuation<Void, Never>?

    func waitUntilClassificationStarts() async {
        if started { return }
        await withCheckedContinuation { startWaiters.append($0) }
    }

    func hasClassificationStarted() -> Bool {
        started
    }

    func releaseFailure() {
        failureRelease?.resume()
        failureRelease = nil
    }

    func classify() async throws {
        if !started {
            started = true
            let waiters = startWaiters
            startWaiters.removeAll()
            waiters.forEach { $0.resume() }
            await withCheckedContinuation { failureRelease = $0 }
            throw AIProviderError.unavailable
        }
    }
}

private final class CancellableClassificationProvider: AIProvider, @unchecked Sendable {
    let id = "cancellable"
    let displayName = "Cancellable"
    let capabilities = AICapabilities(
        supportsChat: true,
        supportsEmbeddings: false,
        supportsJSONMode: false,
        supportsStreaming: false,
        maxContextTokens: 4_096,
        runsLocally: true
    )
    private let controller = CancellableClassificationController()

    func waitUntilFirstClassificationStarts() async {
        await controller.waitUntilFirstClassificationStarts()
    }

    func events() async -> [String] { await controller.events }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        await controller.append("generate")
        return AIGenerationResponse(text: "Generated reply or summary", modelID: id, localOnly: true)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse {
        throw AIProviderError.unavailable
    }

    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse {
        try await controller.classify(messageID: request.message.id.rawValue)
        return AIClassificationResponse(category: .newsletter, confidence: 0.9, reason: "Controlled")
    }

    func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse {
        await controller.append("translate")
        return AITranslationResponse(
            segments: request.segments.map {
                AITranslatedSegment(id: $0.id, translation: "Translated \($0.text)")
            },
            modelID: id,
            localOnly: true
        )
    }
}

private actor CancellableClassificationController {
    private(set) var events: [String] = []
    private var invocationCount = 0
    private var startWaiters: [CheckedContinuation<Void, Never>] = []

    func waitUntilFirstClassificationStarts() async {
        if invocationCount > 0 { return }
        await withCheckedContinuation { startWaiters.append($0) }
    }

    func append(_ event: String) { events.append(event) }

    func classify(messageID: String) async throws {
        invocationCount += 1
        events.append("classify:\(messageID)")
        if invocationCount == 1 {
            let waiters = startWaiters
            startWaiters.removeAll()
            waiters.forEach { $0.resume() }
            do {
                try await Task.sleep(for: .seconds(60))
            } catch is CancellationError {
                events.append("cancel:\(messageID)")
                throw CancellationError()
            }
        }
    }
}

private final class CancellationHoldingClassificationProvider: AIProvider, @unchecked Sendable {
    let id = "cancellation-holding"
    let displayName = "Cancellation Holding"
    let capabilities = AICapabilities(
        supportsChat: true,
        supportsEmbeddings: false,
        supportsJSONMode: false,
        supportsStreaming: false,
        maxContextTokens: 4_096,
        runsLocally: true
    )
    private let controller = CancellationHoldingClassificationController()

    func waitUntilFirstClassificationStarts() async {
        await controller.waitUntilFirstClassificationStarts()
    }

    func hasFirstClassificationStarted() async -> Bool {
        await controller.hasFirstClassificationStarted()
    }

    func waitUntilCancellationStarts() async {
        await controller.waitUntilCancellationStarts()
    }

    func hasCancellationStarted() async -> Bool {
        await controller.hasCancellationStarted()
    }

    func releaseCancellation() async {
        await controller.releaseCancellation()
    }

    func events() async -> [String] { await controller.events }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        AIGenerationResponse(text: "Generated", modelID: id, localOnly: true)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse {
        throw AIProviderError.unavailable
    }

    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse {
        try await controller.classify(messageID: request.message.id.rawValue)
        return AIClassificationResponse(category: .newsletter, confidence: 0.9, reason: "Controlled")
    }

    func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse {
        throw AIProviderError.unavailable
    }
}

private actor CancellationHoldingClassificationController {
    private(set) var events: [String] = []
    private var invocationCount = 0
    private var startWaiters: [CheckedContinuation<Void, Never>] = []
    private var cancellationWaiters: [CheckedContinuation<Void, Never>] = []
    private var cancellationRelease: CheckedContinuation<Void, Never>?

    func waitUntilFirstClassificationStarts() async {
        if invocationCount > 0 { return }
        await withCheckedContinuation { startWaiters.append($0) }
    }

    func hasFirstClassificationStarted() -> Bool {
        invocationCount > 0
    }

    func waitUntilCancellationStarts() async {
        if events.contains(where: { $0.hasPrefix("cancel:") }) { return }
        await withCheckedContinuation { cancellationWaiters.append($0) }
    }

    func hasCancellationStarted() -> Bool {
        events.contains { $0.hasPrefix("cancel:") }
    }

    func releaseCancellation() {
        cancellationRelease?.resume()
        cancellationRelease = nil
    }

    func classify(messageID: String) async throws {
        invocationCount += 1
        events.append("classify:\(messageID)")
        guard invocationCount == 1 else { return }
        let starters = startWaiters
        startWaiters.removeAll()
        starters.forEach { $0.resume() }
        do {
            try await Task.sleep(for: .seconds(60))
        } catch is CancellationError {
            events.append("cancel:\(messageID)")
            let waiters = cancellationWaiters
            cancellationWaiters.removeAll()
            waiters.forEach { $0.resume() }
            await withCheckedContinuation { cancellationRelease = $0 }
            throw CancellationError()
        }
    }
}

private final class ControlledAIProvider: AIProvider, @unchecked Sendable {
    let id = "controlled"
    let displayName = "Controlled"
    let capabilities = AICapabilities(
        supportsChat: true,
        supportsEmbeddings: false,
        supportsJSONMode: false,
        supportsStreaming: false,
        maxContextTokens: 4096,
        runsLocally: true
    )
    private let controller = ControlledAIController()

    func waitUntilFirstClassificationStarts() async {
        await controller.waitUntilFirstClassificationStarts()
    }

    func releaseFirstClassification() async {
        await controller.releaseFirstClassification()
    }

    func events() async -> [String] {
        await controller.recordedEvents()
    }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        await controller.recordGeneration()
        return AIGenerationResponse(text: "The thread contains two messages.", modelID: id, localOnly: true)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse {
        throw AIProviderError.unavailable
    }

    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse {
        await controller.classify(messageID: request.message.id.rawValue)
        return AIClassificationResponse(category: .newsletter, confidence: 0.9, reason: "Controlled classification")
    }

    func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse {
        await controller.recordTranslation()
        return AITranslationResponse(
            segments: request.segments.map {
                AITranslatedSegment(id: $0.id, translation: "Translated \($0.text)")
            },
            modelID: chatModelID,
            localOnly: true
        )
    }
}

private actor ControlledAIController {
    private var eventLog: [String] = []
    private var firstClassificationStarted = false
    private var startWaiters: [CheckedContinuation<Void, Never>] = []
    private var releaseContinuation: CheckedContinuation<Void, Never>?

    func waitUntilFirstClassificationStarts() async {
        guard !firstClassificationStarted else { return }
        await withCheckedContinuation { continuation in
            startWaiters.append(continuation)
        }
    }

    func releaseFirstClassification() {
        releaseContinuation?.resume()
        releaseContinuation = nil
    }

    func classify(messageID: String) async {
        eventLog.append("classify:\(messageID)")
        guard !firstClassificationStarted else { return }
        firstClassificationStarted = true
        let waiters = startWaiters
        startWaiters.removeAll()
        waiters.forEach { $0.resume() }
        await withCheckedContinuation { continuation in
            releaseContinuation = continuation
        }
    }

    func recordGeneration() {
        eventLog.append("generate")
    }

    func recordTranslation() {
        eventLog.append("translate")
    }

    func recordedEvents() -> [String] {
        eventLog
    }
}

private final class SmartInboxRuntimeContext {
    let store: SQLiteMailStore
    let runtime: LocalOperationRuntime
    let provider = RecordingClassificationProvider()
    private let databaseURL: URL

    init(messages: [MessageSummary]) throws {
        databaseURL = SQLiteTestFiles.databaseURL("smart-inbox-cache")
        store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        for message in messages {
            try store.cacheOwnedTestMessage(message)
        }
        let provider = self.provider
        runtime = LocalOperationRuntime(
            store: store,
            credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
    }

    deinit {
        FileManager.default.removeSQLiteDatabase(at: databaseURL)
    }

    func enqueue(mode: PlainpostSmartInboxRunMode, providerID: String) throws -> PlainpostDurableJob {
        let input = PlainpostAIOperationInput(
            operation: .recategorizeInbox,
            recordID: "",
            providerID: providerID,
            smartInboxRunMode: mode,
            smartInboxRequestID: mode == .rerunAll ? UUID().uuidString.lowercased() : nil
        )
        let data = try JSONEncoder().encode(input)
        return try store.enqueueJob(
            PlainpostJobRequest(
                kind: .aiOperation,
                payloadJSON: String(decoding: data, as: UTF8.self),
                priority: input.operation.priority,
                idempotencyKey: "test-organizer:\(UUID().uuidString.lowercased())"
            )
        )
    }

    func run(mode: PlainpostSmartInboxRunMode, providerID: String) async throws -> PlainpostDurableJob? {
        _ = try enqueue(mode: mode, providerID: providerID)
        return try await runtime.processNextJob()
    }

}

private final class RecordingClassificationProvider: AIProvider, @unchecked Sendable {
    let id = "recording"
    let displayName = "Recording"
    let capabilities = AICapabilities(
        supportsChat: true,
        supportsEmbeddings: false,
        supportsJSONMode: false,
        supportsStreaming: false,
        maxContextTokens: 4_096,
        runsLocally: true
    )
    private let recorder = ClassificationEventRecorder()

    func events() async -> [String] { await recorder.events }
    func classificationCallCount() async -> Int { await recorder.classificationCallCount() }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        AIGenerationResponse(text: "Generated", modelID: id, localOnly: true)
    }

    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse {
        throw AIProviderError.unavailable
    }

    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse {
        await recorder.append("classify:\(request.message.id.rawValue)")
        return AIClassificationResponse(category: .newsletter, confidence: 0.9, reason: "Recorded")
    }
}

private actor ClassificationEventRecorder {
    private(set) var events: [String] = []
    func append(_ event: String) { events.append(event) }
    func classificationCallCount() -> Int { events.filter { $0.hasPrefix("classify:") }.count }
}

extension InteractiveAIPreemptionTests {
    private func translationInput(_ recordID: String, providerID: String) -> PlainpostAIOperationInput {
        PlainpostAIOperationInput(
            operation: .translateMessage,
            recordID: recordID,
            accountID: PlainpostFixtures.personalAccount.id,
            providerID: providerID,
            targetLanguageIdentifier: "en",
            targetLanguageName: "English"
        )
    }

    /// A person waiting on a translation runs only that translation, not an older one another
    /// screen queued and then abandoned (it sat ahead and the new request waited on it).
    func testAWaitingTranslationRunsOnlyItsOwnJob() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("own-job-only")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "Erste"))
        try store.cacheOwnedTestMessage(Self.message(id: "msg_2", preview: "Zweite"))
        let provider = CancellableClassificationProvider()
        let runtime = LocalOperationRuntime(
            store: store, credentials: InMemoryCredentialVault(),
            allowedJobKinds: [.aiOperation],
            aiProviderResolver: { _ in provider }
        )
        let abandoned = try store.enqueueJob(Self.jobRequest(
            input: translationInput("msg_2", providerID: provider.id), idempotencyKey: "abandoned-translation"
        ))

        _ = try await LocalOperationClient(runtime: runtime)
            .executeAI(translationInput("msg_1", providerID: provider.id))

        let events = await provider.events()
        XCTAssertEqual(events, ["translate"])
        XCTAssertEqual(try store.job(id: abandoned.id).state, .queued)
    }

    /// After a relaunch no one waits for an old question or translation; a Smart Inbox run keeps going.
    func testAbandonedInteractiveJobsAreCancelledAndSmartInboxIsKept() throws {
        let databaseURL = SQLiteTestFiles.databaseURL("abandoned-interactive")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheOwnedTestMessage(Self.message(id: "msg_1", preview: "Erste"))
        let translation = try store.enqueueJob(Self.jobRequest(
            input: translationInput("msg_1", providerID: "fixture"), idempotencyKey: "old-translation"
        ))
        let organizer = try store.enqueueJob(Self.jobRequest(
            input: PlainpostAIOperationInput(operation: .recategorizeInbox, recordID: "", providerID: "fixture"),
            idempotencyKey: "old-organizer"
        ))

        XCTAssertEqual(try LocalOperationRuntime.cancelAbandonedInteractiveAIJobs(in: store), 0,
                       "Fresh work may still have a waiting screen")
        XCTAssertEqual(
            try LocalOperationRuntime.cancelAbandonedInteractiveAIJobs(in: store, now: Date().addingTimeInterval(3_600)),
            1
        )
        XCTAssertEqual(try store.job(id: translation.id).state, .cancelled)
        XCTAssertEqual(try store.job(id: organizer.id).state, .queued)
    }
}
