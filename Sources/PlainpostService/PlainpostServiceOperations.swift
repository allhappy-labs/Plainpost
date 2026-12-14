import Foundation
import PlainpostAccounts
import PlainpostAI
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostLocalServer
import PlainpostNodeMailMode
import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostServiceIPC
import os

private let serviceMailModeLogger = Logger(
    subsystem: "com.marynavdovenko.Plainpost", category: "service-mail-mode"
)

actor PlainpostServiceOperations {
    private let applicationSupportURL: URL
    private let store: SQLiteMailStore
    private let assembly: SQLiteCredentialVaultAssembly
    private let backgroundJobWakeScheduler:
        any BackgroundJobWakeScheduling
    private let dateProvider: @Sendable () -> Date
    private let accountRuntimeFactory: @Sendable () -> AccountSetupService
    private let operationRuntimeFactory: @Sendable () -> LocalOperationRuntime
    private let mailMonitorFactory:
        @Sendable (ServiceMailSignals)
            -> any ServiceMailMonitoring
    /// The Mac's mail on the service's writer core (P4-f2): sync, IDLE, the inbox actions,
    /// drafts and sends of every account the Mac syncs itself. Nil when the core didn't open:
    /// there is no mail engine ("Mail can't start", decision 13), so every mail operation is
    /// refused before any change; the next start opens it again. (The Swift engine is gone, P4-g.)
    let coreMail: CoreMailEngine?
    /// Where a Sync Node account's moved-table writes go (its read state shown before the Node
    /// answers): the service core's `CoreNodeHostMailWriter` (decision 6, P4-f3; P6-f), or
    /// `RefusingNodeHostMailWriter` when the core didn't open. Required (R4-F4): never the store's
    /// DEBUG-only Swift writer, which only a test passes.
    let nodeMailWriter: any NodeHostMailWriting
    /// Approved sends of Node-backed accounts go through the core's router (`ApprovedSendRoute`, P6-h2).
    private let approvedSendHandoff: NodeModeApprovedSendHandoff?
    /// The core's Node client host: told when the vault opens, locks and a lockdown begins (decision 4).
    private var nodeClient: ServiceNodeClient?
    /// Where the Node-backed accounts' intents go: the writer core's router (`coreMail`'s core); tests pass a fake.
    private let intentTransport: (any CoreNodeClientTransport)?
    private var runtimeConstructionIsOpen = false
    private var vaultLockdownOwnsRuntimeTransition = false
    private var accountRuntime: AccountSetupService?
    private var operationRuntime: LocalOperationRuntime?
    private var backgroundOperationRuntime: LocalOperationRuntime?
    private var operationClient: LocalOperationClient?
    private var mailMonitor: (any ServiceMailMonitoring)?
    private var backgroundJobDrainFlight: (
        id: UUID,
        task: Task<PlainpostBackgroundJobResult, Error>
    )?
    private var backgroundJobDrainRerunRequested = false
    private var activeOperationCount = 0
    private var operationDrainWaiters: [CheckedContinuation<Void, Never>] = []
    private var accountDeletionIsInProgress = false
    private var accountDeletionWaiters: [CheckedContinuation<Void, Never>] = []

    init(
        applicationSupportURL: URL,
        store: SQLiteMailStore,
        assembly: SQLiteCredentialVaultAssembly,
        backgroundJobWakeScheduler:
            (any BackgroundJobWakeScheduling)? = nil,
        dateProvider: @escaping @Sendable () -> Date = { Date() },
        accountRuntimeFactory: (@Sendable () -> AccountSetupService)? = nil,
        operationRuntimeFactory: (@Sendable () -> LocalOperationRuntime)? = nil,
        mailMonitorFactory: (
            @Sendable (ServiceMailSignals)
                -> any ServiceMailMonitoring
        )? = nil,
        googleOAuthTokens: GoogleOAuthTokenClient? = nil,
        microsoftOAuth: MicrosoftMailOAuthProvider? = nil,
        coreMail: CoreMailEngine? = nil,
        nodeMailWriter: any NodeHostMailWriting,
        intentTransport: (any CoreNodeClientTransport)? = nil
    ) {
        self.intentTransport = intentTransport ?? coreMail.map { InProcessCoreNodeTransport(core: $0.core) }
        self.coreMail = coreMail
        self.nodeMailWriter = nodeMailWriter
        self.applicationSupportURL = applicationSupportURL
        self.store = store
        self.assembly = assembly
        self.backgroundJobWakeScheduler =
            backgroundJobWakeScheduler
                ?? TaskBackgroundJobWakeScheduler()
        self.dateProvider = dateProvider
        // With the core, setup's IMAP check is its `VerifyIMAP` and the first sync its `SyncNow`.
        let setupVerifier: AccountSetupIMAPVerifier? = coreMail.map(ServiceCoreMail.setupVerifier)
        let setupSyncer: (any AccountInboxSyncOrchestrating)? = coreMail.map { CoreSetupInboxSyncer(engine: $0) }
        self.accountRuntimeFactory = accountRuntimeFactory ?? {
            AccountSetupService(
                store: store,
                credentials: assembly.vault,
                inboxSyncOrchestrator: setupSyncer,
                googleOAuthTokens: googleOAuthTokens,
                microsoftOAuth: microsoftOAuth,
                imapVerifier: setupVerifier
            )
        }
        let approvedSendHandoff = self.intentTransport.map { transport in
            ServiceApprovedSendRouting.handoff(store: store) { request in
                _ = try await ServiceApprovedSendRouting.route(transport: transport, request: request)
            }
        }
        self.approvedSendHandoff = approvedSendHandoff
        self.operationRuntimeFactory = operationRuntimeFactory ?? {
            // The core runs the mail (sync, flag and archive write-back, search): the Swift runtime
            // runs the AI jobs and the approval decisions (a Node-backed one through the router).
            let runtime = LocalOperationRuntime(
                store: store,
                credentials: assembly.vault,
                nodeModeApprovedSendHandoff: approvedSendHandoff
            )
            runtime.coreApprovalDecision = coreMail.map { ServiceCoreMail.approvalDecision(core: $0.core, store: store) }
            runtime.aiTurnedOff = { LocalAIProviderResolver.isTurnedOff(in: Self.appDefaults()) }
            runtime.autoDraftSettings = { AutoDraftSettings.load(from: Self.appDefaults()) }
            return runtime
        }
        self.mailMonitorFactory = mailMonitorFactory ?? { signals in
            // The core watches INBOX itself (IDLE); the monitor keeps the periodic pass. Without a
            // core nothing is watched.
            ServiceMailMonitor(
                store: store,
                idleSupervisor: coreMail.map { CoreIdleSupervisor(engine: $0, store: store) as any IMAPIdleSupervising }
                    ?? NoMailEngineIdleSupervisor(),
                signal: signals.realtime, reconcilingSignal: signals.reconciling
            )
        }
    }

    /// The core's Node client host (composition, once both exist); it learns the vault state from here on.
    func setNodeClient(_ client: ServiceNodeClient?) async {
        nodeClient = client
        await client?.setVault(open: runtimeIsOpen, lockdown: vaultLockdownOwnsRuntimeTransition)
    }

    func reopenRuntimeConstruction() async {
        vaultLockdownOwnsRuntimeTransition = false
        runtimeConstructionIsOpen = true
        // Intents dispatch again (decision 4's mayDispatch).
        await nodeClient?.setVault(open: true, lockdown: false)
        if mailMonitor == nil {
            let monitor = mailMonitorFactory(ServiceMailSignals(
                realtime: { [weak self] accountID in
                    try await self?.handleRealtimeMailSignal(accountID: accountID)
                },
                reconciling: { [weak self] accountID in
                    try await self?.handleRealtimeMailSignal(
                        accountID: accountID, reconcilingRemoteState: true
                    )
                }
            ))
            mailMonitor = monitor
            await monitor.start()
        }
        try? await replaceBackgroundJobWakeFromPersistedQueue()
    }

    func beginVaultLockdown() async {
        vaultLockdownOwnsRuntimeTransition = true
        runtimeConstructionIsOpen = false
        // No intent dispatches from here: a fallback dispatch would meet the locked vault's refusal.
        await nodeClient?.setVault(open: false, lockdown: true)
        let monitor = mailMonitor
        mailMonitor = nil
        await monitor?.stop()
        if accountDeletionIsInProgress {
            await withCheckedContinuation {
                accountDeletionWaiters.append($0)
            }
        }
        if activeOperationCount > 0 {
            await withCheckedContinuation {
                operationDrainWaiters.append($0)
            }
        }
        await backgroundJobWakeScheduler.replaceWake(
            at: nil,
            action: {}
        )
        accountRuntime = nil
        operationRuntime = nil
        backgroundOperationRuntime = nil
        operationClient = nil
        await nodeClient?.setVault(open: false, lockdown: false)
    }

    /// True while the service runtime is open: the vault is unlocked and no
    /// lockdown is in progress. The reachability supervisor dispatches mail
    /// intents only then, because a fallback dispatch with the vault locked
    /// would meet the direct paths' credential refusal and fail the intent.
    var runtimeIsOpen: Bool {
        runtimeConstructionIsOpen && !vaultLockdownOwnsRuntimeTransition
    }

    var hasBackgroundOperationRuntimeForTesting: Bool {
        backgroundOperationRuntime != nil
    }

    func handleRealtimeMailSignal(
        accountID: AccountID,
        reconcilingRemoteState: Bool = false
    ) async throws {
        guard runtimeConstructionIsOpen,
              !accountDeletionIsInProgress
        else { return }
        do {
            guard try store.mailSource(accountID: accountID).runsDirectSync else { return }
        } catch {
            // Dropped, not refused: the monitor's fallback poll signals again.
            serviceMailModeLogger.error(
                "Realtime mail signal skipped: the account mail source could not be read."
            )
            return
        }
        // The periodic pass (and the pass after an account change): the core reconciles flags
        // and removals on every pass, and raises NewMail for a background one.
        _ = reconcilingRemoteState
        guard let coreMail else { return }
        try await coreMail.syncNow(accountID: accountID, background: true)
    }

    /// Enqueues an inbox sync for a reauthorized account. The coalesced
    /// enqueue resumes a sync paused while the grant was refused, and the
    /// background wake runs it. Reauthorization already succeeded, so a
    /// failure here only leaves the paused job for the next sync.
    private func resumeInboxSyncAfterReauthorization(accountID: AccountID) async {
        guard runtimeConstructionIsOpen, !accountDeletionIsInProgress else { return }
        guard let coreMail else { return }
        // Sign In Again's `UpdateAccount` cleared the core's needsSignIn (CR-6): a pass runs now.
        Task { try? await coreMail.syncNow(accountID: accountID, background: false) }
    }

    func confirmVaultLocked() {
        precondition(!runtimeConstructionIsOpen)
        precondition(activeOperationCount == 0)
        precondition(!accountDeletionIsInProgress)
    }

    func perform(_ operation: PlainpostForegroundOperation) async throws
        -> PlainpostForegroundOperationResult
    {
        try operation.validate()
        if case .deleteAccount(let input) = operation {
            return try await performAccountDeletion(input)
        }
        if case .deliverBrowserReply(let input) = operation {
            return try await performBrowserReplyDelivery(input)
        }
        try beginOperation()
        defer { finishOperation() }
        switch operation {
        case .inboxSync(let input):
            return .inboxSync(syncResultWithMetadata(try await coreSync(input)))
        case .historicalSync(let input):
            return .historicalSync(syncResultWithMetadata(try await coreSync(input)))
        case .ai(let input):
            if input.enqueueOnly, input.operation == .learnWritingStyle {
                let jobID = try await operationClientForUse().enqueueWritingStyleLearning(input)
                return .ai(.init(operation: input.operation, recordID: input.recordID, artifactID: "", jobID: jobID))
            }
            if input.enqueueOnly, input.operation == .autoDraft {
                try await operationClientForUse().enqueueAutoDrafts(
                    messageIDs: [MessageID(input.recordID)], providerID: input.providerID
                )
                return .ai(.init(operation: input.operation, recordID: input.recordID, artifactID: "", jobID: "auto-draft-enqueued"))
            }
            if input.enqueueOnly {
                guard input.operation == .recategorizeInbox, input.smartInboxRunMode == .incremental else {
                    throw PlainpostServiceClientError.invalidRequest
                }
                try await operationClientForUse().enqueueIncrementalSmartInbox(input)
                return .ai(.init(
                    operation: input.operation,
                    recordID: input.recordID,
                    artifactID: "",
                    jobID: "smart-inbox-enqueued"
                ))
            }
            return .ai(try await operationClientForUse().executeAI(input))
        case .translateMessage(let input):
            return .translateMessage(try await operationClientForUse().executeAI(input))
        case .approveSend(let input) where approvalRunsInCore(input.requestID):
            // `DeliverApprovedSend` (P4-f2). A Node-backed account's approval stays on the
            // approved-delivery job, whose handoff claims it and submits `ApprovedSendRoute` (P6-h2).
            _ = try requireCoreMail()
            try await CoreForegroundMail.approve(store: store, input: input)
            return .approveSend
        case .denySend(let input) where approvalRunsInCore(input.requestID):
            // `DenySend` (the store routes it to the core), without a job.
            _ = try requireCoreMail()
            try CoreForegroundMail.deny(store: store, input: input)
            return .denySend
        case .approveSend(let input):
            try await operationClientForUse().approveSend(
                requestID: input.requestID, approvedBy: input.actorID)
            return .approveSend
        case .denySend(let input):
            try await operationClientForUse().denySend(
                requestID: input.requestID, deniedBy: input.actorID)
            return .denySend
        case .accountAdd(let input):
            let result = try await accountRuntimeForUse().addAccount(Self.accountRequest(input))
            return .accountAdd(
                PlainpostAccountSetupSemanticResult(
                    accountID: result.account.id.rawValue, email: result.account.email.rawValue,
                    isIMAPVerified: result.imapVerified, isSMTPVerified: result.smtpVerified,
                    syncedMessageCount: result.syncedMessageCount))
        case .accountTest(let input):
            let result = try await accountRuntimeForUse().testAccount(Self.accountRequest(input))
            return .accountTest(
                PlainpostAccountTestSemanticResult(
                    isIMAPVerified: result.imapVerified, isSMTPVerified: result.smtpVerified))
        case .replaceAccountCredentials(let input):
            try await accountRuntimeForUse().replaceCredentials(
                accountID: AccountID(input.accountID), imapPassword: input.imapPassword,
                smtpPassword: input.smtpPassword)
            return .replaceAccountCredentials
        case .googleAccountAdd(let input):
            return try await Self.performGoogleAccountAdd(input, runtime: accountRuntimeForUse())
        case .replaceGoogleAccountCredential(let input):
            let result = try await Self.performReplaceGoogleAccountCredential(input, runtime: accountRuntimeForUse())
            await resumeInboxSyncAfterReauthorization(accountID: AccountID(input.accountID))
            return result
        case .switchGoogleAccountToAppPassword(let input):
            let result = try await Self.performSwitchGoogleAccountToAppPassword(input, runtime: accountRuntimeForUse())
            await resumeInboxSyncAfterReauthorization(accountID: AccountID(input.accountID))
            return result
        case .microsoftAccountAdd(let input):
            return try await Self.performMicrosoftAccountAdd(input, runtime: accountRuntimeForUse())
        case .replaceMicrosoftAccountCredential(let input):
            let result = try await Self.performReplaceMicrosoftAccountCredential(input, runtime: accountRuntimeForUse())
            await resumeInboxSyncAfterReauthorization(accountID: AccountID(input.accountID))
            return result
        case .deleteAccount:
            throw PlainpostServiceClientError.operationFailed
        case .deliverDirectDraft(let input):
            // An unreadable draft refuses too; the check is never skipped.
            let draft = try store.draft(id: DraftID(input.draftID))
            if try store.mailSource(accountID: draft.accountID).kind == .nodeBacked {
                return .deliverDirectDraft(try await routedDraftDelivery(input, draft: draft))
            }
            try refuseNodeModeAccount(draft.accountID)
            // `SendDraft` on the stored draft at the hash the composer sent (P4-f2).
            let coreMail = try requireCoreMail()
            return .deliverDirectDraft(try await CoreForegroundMail.deliverStoredDraft(
                coreMail.core, store: store, payload: input, draft: draft))
        case .deliverBrowserReply:
            // Handled before the operation count (`performBrowserReplyDelivery`).
            throw PlainpostServiceClientError.invalidRequest
        case .delete(let input):
            // The apps' Delete Permanently (D8; `validate` takes only an erase), the app's alone.
            return .delete(try await mailAction(
                .deletePermanently, messageID: input.messageID,
                shownIn: input.sourceMailbox, shownUID: input.sourceUID
            ))
        case .uploadNodeDraft(let input):
            return .uploadNodeDraft(try await uploadNodeDraft(input))
        }
    }

    func processBackgroundJobs() async throws
        -> PlainpostBackgroundJobResult
    {
        if let backgroundJobDrainFlight {
            // A caller can arrive after the active pass's final empty claim.
            // Keep one successor pass attached to the shared result.
            backgroundJobDrainRerunRequested = true
            return try await backgroundJobDrainFlight.task.value
        }
        let flightID = UUID()
        backgroundJobDrainRerunRequested = false
        let task = Task { [weak self] in
            guard let self else {
                throw PlainpostServiceClientError.serviceUnavailable
            }
            return try await self.performBackgroundJobDrainFlight(
                id: flightID
            )
        }
        backgroundJobDrainFlight = (flightID, task)
        return try await task.value
    }

    private func performBackgroundJobDrainFlight(
        id flightID: UUID
    ) async throws -> PlainpostBackgroundJobResult {
        var recoveredJobCount = 0
        var processedJobCount = 0
        do {
            while true {
                let result = try await performBackgroundJobDrain()
                recoveredJobCount += result.recoveredJobCount
                processedJobCount += result.processedJobCount
                guard backgroundJobDrainRerunRequested else {
                    clearBackgroundJobDrainFlight(id: flightID)
                    return PlainpostBackgroundJobResult(
                        recoveredJobCount: recoveredJobCount,
                        processedJobCount: processedJobCount
                    )
                }
                backgroundJobDrainRerunRequested = false
            }
        } catch {
            clearBackgroundJobDrainFlight(id: flightID)
            throw error
        }
    }

    private func performBackgroundJobDrain() async throws
        -> PlainpostBackgroundJobResult
    {
        try beginOperation()
        defer { finishOperation() }
        try recoverMacNewMailRulePolicy(now: dateProvider())
        let recovery = try store.recoverBackgroundAgentJobs(
            allowedKinds: PlainpostBackgroundAgentJobPolicy.allowedKinds
        )
        let runtime = try backgroundOperationRuntimeForUse()
        var processedJobCount = 0
        var readyCutoff = dateProvider()
        var wakeQueryTime = readyCutoff
        var nextQueuedAt: Date?
        while true {
            while try await runtime
                .processNextJobContinuingAfterFailure(
                    now: readyCutoff
                ) != nil
            {
                processedJobCount += 1
                readyCutoff = dateProvider()
            }
            wakeQueryTime = dateProvider()
            // Keep the cutoff from the final empty claim. A fresh cutoff
            // would exclude work that became due while the drain unwound.
            nextQueuedAt =
                try store.earliestQueuedJobAvailability(
                    strictlyAfterReadyCutoff: readyCutoff,
                    allowedKinds:
                        PlainpostBackgroundAgentJobPolicy.allowedKinds
                )
            guard let nextQueuedAt,
                  nextQueuedAt <= wakeQueryTime
            else {
                break
            }
            readyCutoff = wakeQueryTime
        }
        await replaceBackgroundJobWake(at: nextQueuedAt)
        try store.pruneTerminalJobs(
            before: wakeQueryTime.addingTimeInterval(-3_600)
        )
        return PlainpostBackgroundJobResult(
            recoveredJobCount:
                recovery.requeuedExpiredCount
                + recovery.cancelledDuplicateCount
                + recovery.cancelledExpiredCount,
            processedJobCount: processedJobCount
        )
    }

    /// The rule step for new-mail alerts waiting in `awaiting_rules`, outside a
    /// background-job drain: the Node mirror runs it after a pass that committed
    /// mail. It reads only the local store (rules and messages), so it runs while
    /// the vault is locked too, but not during an account deletion. Ready alerts
    /// signal `.operations`, which the app's delivery observes.
    func resolveNewMailRules() {
        guard !accountDeletionIsInProgress else { return }
        do {
            try recoverMacNewMailRulePolicy(now: dateProvider())
        } catch {
            // The next drain retries; the 15-minute window bounds the wait.
        }
    }

    private func recoverMacNewMailRulePolicy(now: Date) throws {
        for batch in try store.awaitingMacNewMailEventMessageIDs(limit: 500, now: now) {
            do {
                let suppressed = try MailRuleNotificationPolicy.evaluate(
                    messageIDs: batch.messageIDs,
                    accountID: batch.accountID,
                    store: store
                )
                try store.resolveMacNewMailEvents(
                    accountID: batch.accountID,
                    messageIDs: batch.messageIDs,
                    suppressedIDs: suppressed,
                    now: now
                )
            } catch {
                for messageID in batch.messageIDs {
                    try? store.recordMailRuleEvaluationFailure(messageID: messageID, error: error)
                }
                try store.failMacNewMailRuleEvaluation(
                    accountID: batch.accountID,
                    messageIDs: batch.messageIDs,
                    now: now
                )
            }
        }
    }

    private func clearBackgroundJobDrainFlight(id: UUID) {
        guard backgroundJobDrainFlight?.id == id else { return }
        backgroundJobDrainFlight = nil
        backgroundJobDrainRerunRequested = false
    }

    private func performAccountDeletion(
        _ input: PlainpostAccountDeletionPayload
    ) async throws -> PlainpostForegroundOperationResult {
        try requireRuntimeConstruction()
        guard !accountDeletionIsInProgress else {
            throw PlainpostServiceClientError.operationFailed
        }
        accountDeletionIsInProgress = true
        let deletionRuntime: AccountSetupService
        do {
            deletionRuntime = try accountRuntimeForUse()
        } catch {
            accountDeletionIsInProgress = false
            throw error
        }

        var interruptedIncrementalJobIDs: [String] = []
        do {
            if activeOperationCount > 0 {
                await withCheckedContinuation {
                    operationDrainWaiters.append($0)
                }
            }
            interruptedIncrementalJobIDs =
                await operationClient?.cancelAndWaitForIncrementalSmartInbox() ?? []
            if let backgroundJobDrainFlight {
                backgroundJobDrainFlight.task.cancel()
                _ = try? await backgroundJobDrainFlight.task.value
                clearBackgroundJobDrainFlight(id: backgroundJobDrainFlight.id)
            }
            await backgroundJobWakeScheduler.replaceWake(at: nil, action: {})
            try await deletionRuntime.deleteAccount(
                accountID: AccountID(input.accountID)
            )
        } catch {
            await operationClient?.resumeIncrementalSmartInbox(
                jobIDs: interruptedIncrementalJobIDs
            )
            await finishAccountDeletion()
            throw error
        }

        await operationClient?.resumeIncrementalSmartInbox(
            jobIDs: interruptedIncrementalJobIDs
        )
        await finishAccountDeletion()
        return .deleteAccount
    }

    private func finishAccountDeletion() async {
        accountDeletionIsInProgress = false
        let waiters = accountDeletionWaiters
        accountDeletionWaiters.removeAll()
        for waiter in waiters {
            waiter.resume()
        }
        if !vaultLockdownOwnsRuntimeTransition
            && runtimeConstructionIsOpen
        {
            try? await replaceBackgroundJobWakeFromPersistedQueue()
        }
    }

    private func replaceBackgroundJobWakeFromPersistedQueue()
        async throws
    {
        let nextQueuedAt =
            try store.earliestQueuedJobAvailability(
                allowedKinds:
                    PlainpostBackgroundAgentJobPolicy.allowedKinds
            )
        await replaceBackgroundJobWake(at: nextQueuedAt)
    }

    private func replaceBackgroundJobWake(
        at nextQueuedAt: Date?
    ) async {
        await backgroundJobWakeScheduler.replaceWake(
            at: nextQueuedAt
        ) { [weak self] in
            _ = try? await self?.processBackgroundJobs()
        }
    }

    /// The delivery runs as a counted operation; a reply queued for the
    /// Sync Node then waits for its outcome outside the count, so a vault
    /// lockdown never waits on it.
    private func performBrowserReplyDelivery(
        _ input: PlainpostBrowserReplyDeliveryPayload
    ) async throws -> PlainpostForegroundOperationResult {
        let result: LocalAPIDeliveryResult
        do {
            try beginOperation()
            defer { finishOperation() }
            // `RequestSend` under the reply's key in the core (P4-d3), then the core's delivery
            // for a Direct account, or the mail-intent router for a Sync Node one (P4-g).
            let coreMail = try requireCoreMail()
            let draft = try store.draft(id: DraftID(input.draftID))
            result = try await coreBrowserReply(coreMail.core, input: input, draft: draft)
            if result.state != .waitingForNode {
                return .deliverBrowserReply(PlainpostBrowserReplyDeliverySemanticResult(
                    requestID: result.requestID, jobID: result.jobID, state: result.state.rawValue))
            }
        }
        var state = result.state
        if state == .waitingForNode {
            state = await settledBrowserReply(requestID: SendRequestID(result.requestID)) ?? .waitingForNode
        }
        return .deliverBrowserReply(
            PlainpostBrowserReplyDeliverySemanticResult(
                requestID: result.requestID, jobID: result.jobID, state: state.rawValue))
    }

    /// A Direct account's browser reply on the core (P4-d3, P4-f2): `RequestSend` under the
    /// reply's idempotency key (its approval: the extension's user authorized it), then
    /// `DeliverApprovedSend` under the same key. A key the core already delivered answers its
    /// receipt and sends nothing. The answer's `jobID` is the key (there is no Swift job).
    private func coreBrowserReply(
        _ core: PlainpostCore, input: PlainpostBrowserReplyDeliveryPayload, draft: Draft
    ) async throws -> LocalAPIDeliveryResult {
        guard !input.idempotencyKey.isEmpty, input.idempotencyKey.utf8.count <= 128 else {
            throw PlainpostServiceClientError.invalidRequest
        }
        let key = "browser-send:" + input.idempotencyKey
        let actor = Actor(id: "browser-extension-user", kind: .user, displayName: "Plainpost Browser Extension", permissions: .guiUser)
        let requested: CoreAPIV1.SendRequested
        do {
            requested = try core.requestSend(
                draftID: draft.id, actor: actor, reason: "Direct reply authorized in Plainpost browser extension",
                expectedHash: input.expectedHash, idempotencyKey: key, requiredDraftIDPrefix: "drf_browser_")
        } catch PlainpostCore.CoreError.failed(code: _, message: let message) {
            throw PlainpostError.validationFailed(message)
        }
        let requestID = requested.request.id
        if try store.mailSource(accountID: draft.accountID).kind == .nodeBacked {
            return try await routedBrowserReply(requestID: SendRequestID(requestID), actorID: actor.id, key: key)
        }
        if let receipt = requested.receipt {
            let state: LocalAPIDeliveryState = switch receipt.state {
            case .completed: .sent
            case .uncertain, .running, .queued: .deliveryUncertain
            case .failed, .cancelled: .failed
            }
            return LocalAPIDeliveryResult(requestID: requestID, jobID: key, state: state)
        }
        let sentMailbox = store.accounts.first { $0.id == draft.accountID }?.sentMailbox
        do {
            _ = try await core.deliverApprovedSend(.init(
                requestID: requestID, actorID: actor.id, idempotencyKey: key,
                sentMailbox: sentMailbox?.isEmpty == false ? sentMailbox : nil))
            return LocalAPIDeliveryResult(requestID: requestID, jobID: key, state: .sent)
        } catch PlainpostCore.CoreError.failed(code: let code, message: _) where code == .sendUncertain || code == .sentNotRecorded {
            return LocalAPIDeliveryResult(requestID: requestID, jobID: key, state: .deliveryUncertain)
        } catch {
            return LocalAPIDeliveryResult(requestID: requestID, jobID: key, state: .failed)
        }
    }

    /// A Sync Node account's browser reply: its request (made in the core by `RequestSend`, so a
    /// retry under the same key finds it) goes through the mail-intent router as an agent
    /// approval's does (`ServiceApprovedSendRouting`: the claim, then the core's `ApprovedSendRoute`). A request already
    /// settled answers its state and sends nothing; one still sending is waited for below.
    private func routedBrowserReply(requestID: SendRequestID, actorID: String, key: String) async throws -> LocalAPIDeliveryResult {
        guard let approvedSendHandoff else { throw PlainpostServiceClientError.nodeSession(.unavailable) }
        let request = try store.sendRequest(id: requestID)
        switch request.status {
        case .pending, .approved, .sending:
            try await approvedSendHandoff(NodeModeApprovedSend(jobID: key, requestID: requestID, actorID: actorID))
        case .sent, .deliveryUncertain, .denied, .failed, .cancelled, .expired:
            break
        }
        let settled = (try? store.sendRequest(id: requestID))?.status ?? request.status
        return LocalAPIDeliveryResult(
            requestID: requestID.rawValue, jobID: key, state: LocalAPIDeliveryState.completedDelivery(requestStatus: settled))
    }

    /// How long a browser reply queued for the Sync Node is held for its
    /// outcome before the reply answers "waiting" (shown to the extension as
    /// "may have been sent", locked).
    private var browserReplySettleTimeout: Duration = .seconds(20)
    private var browserReplySettlePoll: Duration = .milliseconds(250)

    func setBrowserReplySettleTiming(timeout: Duration, poll: Duration) {
        browserReplySettleTimeout = timeout
        browserReplySettlePoll = poll
    }

    /// Waits, bounded, for a routed browser reply to settle: asks the core's router about the request's own intent
    /// (`ApprovedSendRoute` again: the same approval finds its row, and a settled row moves the request) until it is
    /// sent, failed or uncertain.
    private func settledBrowserReply(requestID: SendRequestID) async -> LocalAPIDeliveryState? {
        guard let intentTransport else { return nil }
        let deadline = ContinuousClock.now + browserReplySettleTimeout
        var polls = 0
        while true {
            // A lock, lockdown or account deletion ends the wait at once: the reply stays
            // waiting (locked in the extension) and settles later.
            guard runtimeConstructionIsOpen, !accountDeletionIsInProgress else { return nil }
            if polls % 4 == 0, (try? store.sendRequest(id: requestID))?.status == .sending {
                _ = try? await ServiceApprovedSendRouting.route(transport: intentTransport, request: requestID)
            }
            polls += 1
            if let request = try? store.sendRequest(id: requestID) {
                let state = LocalAPIDeliveryState.completedDelivery(requestStatus: request.status)
                if state != .waitingForNode { return state }
            }
            guard ContinuousClock.now < deadline, !Task.isCancelled else { return nil }
            try? await Task.sleep(for: browserReplySettlePoll)
        }
    }

    func syncDraftToServer(
        draftID: String,
        mailbox: String
    ) async throws -> PlainpostDraftSyncResult {
        try beginOperation()
        defer { finishOperation() }
        let draft = try store.draft(id: DraftID(draftID))
        guard let account = store.accounts.first(where: {
            $0.id == draft.accountID
        }) else {
            throw PlainpostError.notFound("Account not found.")
        }
        if try store.mailSource(accountID: account.id).kind == .nodeBacked {
            return try await routedDraftSync(draft, mailbox: mailbox)
        }
        try refuseNodeModeAccount(account.id)
        // `SyncDraftToServer`: the APPEND and its record in the core, which erases the copy a
        // resave replaces (P4-d3).
        let coreMail = try requireCoreMail()
        return try await CoreForegroundMail.syncDraftToServer(coreMail.core, draftID: draft.id, mailbox: mailbox)
    }

    private func accountRuntimeForUse() throws -> AccountSetupService {
        try requireRuntimeConstruction()
        if let accountRuntime {
            return accountRuntime
        }
        let runtime = accountRuntimeFactory()
        accountRuntime = runtime
        return runtime
    }

    private func operationRuntimeForUse() throws -> LocalOperationRuntime {
        try requireRuntimeConstruction()
        if let operationRuntime {
            return operationRuntime
        }
        let runtime = operationRuntimeFactory()
        operationRuntime = runtime
        return runtime
    }

    private func backgroundOperationRuntimeForUse() throws
        -> LocalOperationRuntime
    {
        try requireRuntimeConstruction()
        if let backgroundOperationRuntime {
            return backgroundOperationRuntime
        }
        let runtime = LocalOperationRuntime(
            store: store,
            credentials: assembly.vault,
            allowedJobKinds: PlainpostBackgroundAgentJobPolicy.allowedKinds,
            failureDateProvider: dateProvider,
            nodeModeApprovedSendHandoff: approvedSendHandoff
        )
        runtime.coreApprovalDecision = coreMail.map { ServiceCoreMail.approvalDecision(core: $0.core, store: store) }
        runtime.aiTurnedOff = { LocalAIProviderResolver.isTurnedOff(in: Self.appDefaults()) }
        runtime.autoDraftSettings = { AutoDraftSettings.load(from: Self.appDefaults()) }
        backgroundOperationRuntime = runtime
        return runtime
    }

    private func operationClientForUse() throws -> LocalOperationClient {
        try requireRuntimeConstruction()
        if let operationClient { return operationClient }
        let client = LocalOperationClient(runtime: try operationRuntimeForUse())
        operationClient = client
        return client
    }

    /// A foreground sync on the core: the user's refresh (`SyncNow`), or the account's whole
    /// history (`HistoricalSync`).
    /// Whether a send request's decision runs in the core: with the core, for a draft of an
    /// account that isn't Node-backed.
    private func approvalRunsInCore(_ requestID: SendRequestID) -> Bool {
        CoreForegroundMail.approvalRunsInCore(requestID, store: store)
    }

    private func coreSync(_ input: PlainpostInboxSyncInput) async throws -> PlainpostInboxSyncResult {
        try await CoreForegroundMail.sync(try requireCoreMail(), store: store, input: input)
    }

    /// The service's mail engine; none (the core didn't open) refuses before any change.
    private func requireCoreMail() throws -> CoreMailEngine {
        try requireRuntimeConstruction()
        guard let coreMail else { throw PlainpostServiceClientError.serviceUnavailable }
        return coreMail
    }

    private func syncResultWithMetadata(
        _ result: PlainpostInboxSyncResult
    ) -> PlainpostInboxSyncResult {
        let messageMetadata = store.messagesWithoutBodies
            .filter {
                store.accountID(forMessageID: $0.id)
                    == result.accountID
            }
            .sorted { $0.id.rawValue < $1.id.rawValue }
            .map {
                PlainpostInboxSyncMessageMetadata(
                    messageID: $0.id,
                    subject: $0.subject,
                    preview: $0.preview,
                    path: $0.mailboxPath
                )
            }
        let mailboxMetadata = store.mailboxes
            .filter { $0.accountID == result.accountID }
            .map(\.path)
            .sorted()
            .map(PlainpostInboxSyncMailboxMetadata.init(path:))
        return PlainpostInboxSyncResult(
            accountID: result.accountID,
            syncedMessageCount: result.syncedMessageCount,
            newlyDiscoveredMessageCount:
                result.newlyDiscoveredMessageCount,
            source: result.source,
            newMessageIDs: result.newMessageIDs,
            suppressedNotificationMessageIDs:
                result.suppressedNotificationMessageIDs,
            jobID: result.jobID,
            mailboxes: mailboxMetadata,
            messages: messageMetadata
        )
    }

    /// One inbox action. A failure is logged here, where its type is still known, and a known
    /// kind (an out-of-date list, an unreachable server or Node) crosses XPC as its refusal so
    /// the Mac app says what the iPhone says (`MailActionFailure`).
    private func mailAction(
        _ action: ServiceMailAction,
        messageID: String,
        shownIn shownMailbox: String? = nil,
        shownUID: Int? = nil
    ) async throws
        -> PlainpostMailActionSemanticResult
    {
        do {
            return try await performMailAction(action, messageID: messageID, shownIn: shownMailbox, shownUID: shownUID)
        } catch let error as PlainpostServiceClientError {
            // Already an XPC error, typed on both sides: the app reads its kind itself.
            MailActionFailure.log(error, action: "service-\(action)")
            throw error
        } catch {
            throw MailActionFailure.forTransport(error, action: "service-\(action)")
        }
    }

    private func performMailAction(
        _ action: ServiceMailAction,
        messageID: String,
        shownIn shownMailbox: String?,
        shownUID: Int?
    ) async throws
        -> PlainpostMailActionSemanticResult
    {
        try requireRuntimeConstruction()
        let id = MessageID(messageID)
        if let accountID = store.accountID(forMessageID: id),
           try store.mailSource(accountID: accountID).kind == .nodeBacked {
            switch action {
            case .deletePermanently:
                // The Sync Node never erases, and its fallback route mustn't either.
                throw PlainpostError.validationFailed(MailActionRefusal.noPermanentDeleteWithSyncNode.message)
            }
        }
        let coreAction: CoreAPIV1.MailboxActionAction = switch action {
        case .deletePermanently: .deletePermanently
        }
        // A Direct account's action on the core (`MailboxAction`, P4-f2), as the seeded app's stand-in runs it
        // (`CoreForegroundMail`).
        return try await CoreForegroundMail.mailAction(
            try requireCoreMail().core, store: store, action: coreAction, messageID: id,
            destination: nil, shownIn: shownMailbox, shownUID: shownUID)
    }

    /// Direct provider writes are refused for an account the Sync Node
    /// handles; Direct and fallback accounts pass. A source read error
    /// propagates as itself instead of posing as a refusal.
    private func refuseNodeModeAccount(_ accountID: AccountID) throws {
        guard try store.mailSource(accountID: accountID).runsDirectSync else {
            throw PlainpostServiceClientError.invalidRequest
        }
    }

    static func accountRequest(_ input: PlainpostAccountSetupPayload) -> AccountSetupRequest
    {
        AccountSetupRequest(
            displayName: input.displayName, email: EmailAddress(input.email),
            imapHost: input.imapHost, imapPort: input.imapPort, smtpHost: input.smtpHost,
            smtpPort: input.smtpPort, username: input.username, sentMailbox: input.sentMailbox,
            imapPassword: input.imapPassword, smtpPassword: input.smtpPassword)
    }

    private func requireRuntimeConstruction() throws {
        guard runtimeConstructionIsOpen else {
            throw CredentialVaultError.locked
        }
    }

    private func beginOperation() throws {
        try requireRuntimeConstruction()
        guard !accountDeletionIsInProgress else {
            throw PlainpostServiceClientError.operationFailed
        }
        activeOperationCount += 1
    }

    private func finishOperation() {
        precondition(activeOperationCount > 0)
        activeOperationCount -= 1
        guard activeOperationCount == 0 else {
            return
        }
        let waiters = operationDrainWaiters
        operationDrainWaiters.removeAll()
        for waiter in waiters {
            waiter.resume()
        }
    }
}

// MARK: - Node-backed routing

/// One routed change as the core's intent router answered it (`MailIntentDispatch`, P6-h2), in the Swift router's
/// terms the replies below were written for.
struct CoreIntentDispatch: Sendable {
    let operationID: String
    let outcome: MailIntentDispatchOutcome
    let route: MailIntentRoute?
    let state: MailIntentState?
    /// A Node draft save's pin once filed: the revision and content digest a scheduled send names.
    let savedPin: NodeDraftPin?
    /// What a confirmed Direct (fallback) write did at the provider, as the core's device engine reported it: where the
    /// message is now, a delete's outcome, a send's Sent copy and whether it reached the provider's Sent folder.
    let directMailboxPath: String?
    let deleteOutcome: DeleteOutcome?
    let sentMessageID: String?
    let remoteSentCopyAppended: Bool?

    init(_ dispatch: CoreAPIV1.MailIntentDispatch) {
        operationID = dispatch.operationID
        outcome = switch dispatch.outcome {
        case .confirmed: .confirmed
        case .waitingForNode: .waitingForNode
        case .uncertain: .uncertain
        case .failed: .failed(dispatch.failure ?? "This change can't be sent.")
        // Client-runtime A2/A4 outcomes the service's typed mail actions don't reach yet (A5 retires them): nothing
        // took effect; waitingForApproval is reserved for agent-actions slice 5.
        case .cancelled, .withdrawn: .failed(dispatch.failure ?? "This change was withdrawn.")
        case .waitingForApproval: .waitingForNode
        }
        route = dispatch.route.flatMap { MailIntentRoute(rawValue: $0.rawValue) }
        state = MailIntentState(rawValue: dispatch.state.rawValue)
        if let revision = dispatch.savedRevision, let digest = dispatch.savedDigest {
            savedPin = NodeDraftPin(revision: revision, digest: digest)
        } else {
            savedPin = nil
        }
        directMailboxPath = dispatch.mailboxPath
        deleteOutcome = dispatch.deleteOutcome.flatMap { DeleteOutcome(rawValue: $0.rawValue) }
        sentMessageID = dispatch.sentMessageID
        remoteSentCopyAppended = dispatch.remoteSentCopyAppended
    }
}

extension PlainpostServiceOperations {
    static let mayHaveReachedProviderMessage =
        "This change may already have reached your mail provider. It will show after the next sync."
    static let mayHaveBeenSentMessage =
        "This message may have been sent. Check Sent before sending it again."
    static let draftChangedMessage = "This draft changed since it was saved. Save it again, then schedule it."
    static let sendInProgressMessage =
        "This message is already being sent. Check Sent before sending it again."

    /// Submits one of the router's requests to the service's writer core (the core's intent router, P6-h2): the
    /// Node in node mode, Direct through the device engine in fallback. Without a core there is no router.
    private func submitIntent(_ request: CoreAPIV1.Request, mailAction: Bool = false) async throws -> CoreAPIV1.Result {
        // A Node-backed account is never handled directly without the router.
        guard let intentTransport else { throw PlainpostServiceClientError.nodeSession(.unavailable) }
        do {
            return try await intentTransport.submit(request)
        } catch {
            throw Self.routingError(error, mailAction: mailAction)
        }
    }

    private func dispatchIntent(_ request: CoreAPIV1.Request, mailAction: Bool = false) async throws -> CoreIntentDispatch {
        guard case .mailIntentDispatch(let dispatch) = try await submitIntent(request, mailAction: mailAction) else {
            throw PlainpostServiceClientError.operationFailed
        }
        return CoreIntentDispatch(dispatch)
    }

    /// The router's typed refusals as XPC errors. Nothing here falls back. A mail action keeps
    /// the core's `store_unavailable` (this device's storage, not the Node), which
    /// `MailActionFailure` words as the iPhone does.
    static func routingError(_ error: any Error, mailAction: Bool = false) -> any Error {
        guard case PlainpostCore.CoreError.failed(let code, let message) = error else { return error }
        switch code {
        case .storeUnavailable where mailAction: return error
        // A Direct account's change (notNodeBacked), an invalid intent.
        case .storeRefused, .invalidRequest: return PlainpostServiceClientError.invalidRequest
        case .alreadySubmitted: return PlainpostError.validationFailed(sendInProgressMessage)
        case .notFound: return PlainpostError.notFound(message)
        case .storeUnavailable: return PlainpostServiceClientError.nodeSession(.unavailable)
        // STO-5: the store is damaged; the app offers Reset Mail Storage.
        case .storeCorrupt: return MailStorageDamaged(detail: message)
        default: return error
        }
    }

    /// A Node-backed account's send: one journal row for the draft save and
    /// the send. In fallback the device outbox delivers with a Mac-owned
    /// Sent copy and never retries through the Node.
    func routedDraftDelivery(
        _ input: PlainpostDirectDraftDeliveryPayload,
        draft: Draft
    ) async throws -> PlainpostDirectDraftDeliverySemanticResult {
        guard draft.contentHash == input.expectedHash else { throw DraftOptimisticUpdateError.conflict }
        guard draft.createdBy == input.actorID else {
            throw PlainpostError.permissionDenied("This actor cannot deliver that draft.")
        }
        // The approved hash is journaled; every later dispatch sends only that content, and the draft is locked
        // against a second send.
        let dispatch = try await dispatchIntent(.sendMailIntent(.init(
            draftID: draft.id.rawValue, approvedContentHash: input.expectedHash)))
        switch (dispatch.outcome, dispatch.route) {
        case let (.failed(message), _):
            throw PlainpostError.validationFailed(message)
        case (.uncertain, _):
            throw PlainpostError.validationFailed(Self.mayHaveBeenSentMessage)
        case (.confirmed, .direct?):
            // The device outbox sent it and recorded its Sent copy; whether that copy reached the provider's Sent
            // folder is what the outbox reported (never assumed).
            return PlainpostDirectDraftDeliverySemanticResult(
                messageID: dispatch.sentMessageID ?? SQLiteMailStore.sentCopyID(draft).rawValue,
                remoteSentCopyAppended: dispatch.remoteSentCopyAppended ?? false)
        case (.confirmed, _):
            // The Node sent it and owns the Sent copy. The core's router wrote the local copy when it confirmed the
            // send, under the canonical ID of `<draftID@plainpost.local>`, so the mirrored copy lands on it.
            return PlainpostDirectDraftDeliverySemanticResult(
                messageID: dispatch.sentMessageID ?? SQLiteMailStore.sentCopyID(draft).rawValue, remoteSentCopyAppended: true)
        case (.waitingForNode, _):
            // Queued (not dispatched yet) or admitted but unfinished: never
            // reported as sent. The draft stays locked meanwhile.
            return PlainpostDirectDraftDeliverySemanticResult(
                messageID: draft.id.rawValue, remoteSentCopyAppended: false, waitingForNode: true)
        }
    }

    /// Send Later's draft upload: the draft must be on the Node, not merely journaled or
    /// written to the provider by the fallback route.
    static func nodeDraftUploadResult(
        draftID: String, outcome: MailIntentDispatchOutcome, route: MailIntentRoute?, state: MailIntentState? = nil,
        savedPin: NodeDraftPin? = nil
    ) -> PlainpostNodeDraftUploadSemanticResult {
        if outcome == .waitingForNode, state == .admitted {
            // Taken but still saving: the Node is there, so not "unreachable".
            return PlainpostNodeDraftUploadSemanticResult(
                draftID: draftID, state: .failed, message: MailIntentRouterRefusal.sendLaterStillSavingMessage)
        }
        switch (outcome, route) {
        case (.confirmed, .direct?), (.waitingForNode, _):
            return PlainpostNodeDraftUploadSemanticResult(draftID: draftID, state: .nodeUnreachable, message: nil)
        case (.confirmed, _):
            return PlainpostNodeDraftUploadSemanticResult(draftID: draftID, state: .confirmed, message: nil, pin: savedPin)
        case (.uncertain, _):
            return PlainpostNodeDraftUploadSemanticResult(
                draftID: draftID, state: .failed, message: "\(PlainpostNodeWording.process.theNameCapitalized) didn't confirm the draft. Try again.")
        case let (.failed(message), _):
            return PlainpostNodeDraftUploadSemanticResult(draftID: draftID, state: .failed, message: message)
        }
    }

    /// Saves the stored draft on its account's Sync Node for Send Later: at `baseRevision`
    /// when a scheduled edit gives one, and with the Markdown source, so any device keeps
    /// the formatting.
    func uploadNodeDraft(_ input: PlainpostNodeDraftUploadPayload) async throws -> PlainpostNodeDraftUploadSemanticResult {
        let draft = try store.draft(id: DraftID(input.draftID))
        // Only the content the app saved and scheduled, as `deliverDirectDraft` checks.
        guard draft.contentHash == input.expectedHash else {
            throw PlainpostError.validationFailed(Self.draftChangedMessage)
        }
        guard try store.mailSource(accountID: draft.accountID).kind == .nodeBacked else {
            throw PlainpostError.validationFailed("Send Later needs an account on \(PlainpostNodeWording.process.productName).")
        }
        let dispatch = try await dispatchIntent(.saveNodeDraft(.init(
            draftID: draft.id.rawValue,
            sendLater: CoreAPIV1.NodeDraftSendLater(baseRevision: input.baseRevision, carriesMarkdown: true))))
        return Self.nodeDraftUploadResult(draftID: input.draftID, outcome: dispatch.outcome, route: dispatch.route,
                                          state: dispatch.state, savedPin: dispatch.savedPin)
    }

    /// A Node-backed account's draft save. In fallback the router appends to the provider's drafts
    /// mailbox over IMAP (the account's Drafts folder: owner decision 8).
    func routedDraftSync(_ draft: Draft, mailbox: String) async throws -> PlainpostDraftSyncResult {
        let dispatch = try await dispatchIntent(.saveNodeDraft(.init(draftID: draft.id.rawValue)))
        switch (dispatch.outcome, dispatch.route) {
        case let (.failed(message), _):
            throw PlainpostError.validationFailed(message)
        case (.uncertain, .direct?):
            throw PlainpostError.validationFailed(Self.mayHaveReachedProviderMessage)
        case (.confirmed, .direct?):
            let synced = try store.draft(id: draft.id)
            return PlainpostDraftSyncResult(
                draftID: draft.id.rawValue, mailbox: synced.serverDraftMailboxID ?? mailbox,
                serverDraftUID: synced.serverDraftUID)
        default:
            return PlainpostDraftSyncResult(draftID: draft.id.rawValue, mailbox: mailbox, serverDraftUID: nil)
        }
    }

    private func requireMessage(_ messageID: MessageID) throws -> MessageSummary {
        guard let message = try store.messageSummary(id: messageID) else { throw PlainpostError.notFound("Message not found.") }
        return message
    }
}

/// What is left of the service's own mail operations (agent-actions slice 8, section 16): the apps' erase. Every other
/// change, read state included, is a `PerformAction`.
enum ServiceMailAction {
    case deletePermanently
}

extension PlainpostServiceOperations {
    @Sendable static func appDefaults() -> UserDefaults? {
        guard let serviceID = Bundle.main.bundleIdentifier, serviceID.hasSuffix(".Service") else { return nil }
        return UserDefaults(suiteName: String(serviceID.dropLast(".Service".count)))
    }
}
