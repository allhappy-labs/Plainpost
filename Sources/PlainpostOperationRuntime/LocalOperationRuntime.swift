import Foundation
import PlainpostAccounts
import PlainpostAI
import PlainpostCore
import PlainpostDB
import PlainpostOperations
import PlainpostSecrets

/// An approved send (agent approval or browser reply) of a Node-backed
/// account, or one whose intent is already journaled.
public struct NodeModeApprovedSend: Equatable, Sendable {
    public let jobID: String
    public let requestID: SendRequestID
    public let actorID: String

    public init(jobID: String, requestID: SendRequestID, actorID: String) {
        self.jobID = jobID
        self.requestID = requestID
        self.actorID = actorID
    }
}

/// Routes an approved send through the mail-intent router (the Node, or the
/// provider directly in fallback) and records the outcome on the send
/// request. Returning completes the job. It throws only before anything is
/// journaled; the job then fails (approval jobs have one attempt) and the
/// request is `failed`, so a new approval starts over.
public typealias NodeModeApprovedSendHandoff = @Sendable (NodeModeApprovedSend) async throws -> Void

/// An approved send that must go through the mail-intent router, in a
/// runtime that has no route to it. Nothing was sent: the job fails as a
/// transient error would (approval jobs have a single attempt), the request
/// becomes `failed`, and the user may approve it again.
public struct NodeModeApprovedSendUnroutable: Error, Equatable, Sendable {}

public final class LocalOperationRuntime: @unchecked Sendable {
    public let store: SQLiteMailStore
    private let credentials: any CredentialVault
    private let environment: [String: String]
    private let allowedJobKinds: Set<PlainpostOperationKind>?
    private let requireExplicitDirectSource: Bool
    private let aiProviderResolver: (@Sendable (PlainpostAIOperationInput) throws -> any AIProvider)?
    private let failureDateProvider: @Sendable () -> Date
    private var beforeJobExecution: (@Sendable (PlainpostDurableJob) throws -> Void)?
    /// Set by the service: approved sends of Node-backed accounts go to
    /// the mutation router instead of direct SMTP.
    private let nodeModeApprovedSendHandoff: NodeModeApprovedSendHandoff?
    private var afterSmartInboxProviderFailureSelected: (@Sendable () async -> Void)?
    /// Set by the Mac service with its writer core, before first use (P4-f2): an approved-delivery
    /// or deny-send job of a Direct account (queued before the switch) is decided on the core
    /// (`DeliverApprovedSend`, `DenySend`). It answers false for a request the core doesn't decide
    /// (a Node-backed account's: its Node handoff, until phase 6). A delivery that may have gone
    /// out throws an `SMTPDeliveryAmbiguity` error, so the job is marked uncertain. There is no
    /// Swift send path (P4-g): without it a Direct approval fails before anything is sent.
    public var coreApprovalDecision: (@Sendable (PlainpostDurableJob, PlainpostApprovalDecisionInput) async throws -> Bool)?
    /// The mail rule evaluator; nil uses the process's installed one (the Go core's, installed at
    /// composition: `MailRuleEvaluation`).
    public var mailRuleEvaluator: (any MailRuleEvaluating)?
    /// Whether the user turned AI off now. An AI job queued before that is cancelled instead of
    /// run. In process (the iPhone) the app's own defaults; the Mac service reads the app's.
    public var aiTurnedOff: @Sendable () -> Bool = { LocalAIProviderResolver.isTurnedOff(in: .standard) }
    /// The Auto Drafts toggle and daily cap now. In process the app's own defaults; the Mac service
    /// reads the app's.
    public var autoDraftSettings: @Sendable () -> AutoDraftSettings = { AutoDraftSettings.load(from: .standard) }
    /// Low Power Mode holds bulk AI that costs battery or money and can wait.
    public var isLowPowerMode: @Sendable () -> Bool = { ProcessInfo.processInfo.isLowPowerModeEnabled }
    private let executionGate = RuntimeExecutionGate()
    private let smartInboxProviderCache = SmartInboxProviderResolutionCache()
    private let smartInboxPreemptionPollInterval: Duration = .milliseconds(25)
    /// Lease length and heartbeat cadence for claimed jobs. Tests shorten
    /// the heartbeat; production keeps 180 s leases renewed every 30 s.
    var leaseTiming = LeaseTiming.production
    /// Test failpoint that runs just before the post-gate lease fence.
    var beforeLeaseFence: (@Sendable (PlainpostDurableJob) throws -> Void)?

    struct LeaseTiming: Sendable {
        var duration: TimeInterval
        var heartbeatInterval: Duration

        static let production = LeaseTiming(duration: 180, heartbeatInterval: .seconds(30))
    }

    /// The store's answer when a lease token no longer owns a running job.
    static let leaseLostError = PlainpostError.validationFailed("Local operation lease is no longer valid.")

    private enum JobExecutionOutcome {
        case completed(String?)
        case yielded
    }

    private enum SmartInboxClassificationRaceResult: Sendable {
        case response(AIClassificationBatchResponse)
        case failure(SmartInboxProviderFailure)
        case yield(SmartInboxYieldDirective)
    }

    private struct SmartInboxProviderFailure: Error, @unchecked Sendable {
        let underlying: any Error

        init(_ underlying: any Error) {
            self.underlying = underlying
        }
    }

    static let credentialsUnavailablePauseReason = "credentials-unavailable"
    /// Mail sync, the mailbox actions and Direct sends run in the Go mail core (phase 4, P4-g):
    /// a Swift caller that still asks for one gets this, before any change.
    public static let mailRunsInCore = PlainpostError.validationFailed(
        "Mail can't start. Restart Plainpost and try again."
    )

    public init(
        store: SQLiteMailStore,
        credentials: any CredentialVault,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        allowedJobKinds: Set<PlainpostOperationKind>? = nil,
        requireExplicitDirectSource: Bool = false,
        aiProviderResolver: (@Sendable (PlainpostAIOperationInput) throws -> any AIProvider)? = nil,
        failureDateProvider: @escaping @Sendable () -> Date = { Date() },
        nodeModeApprovedSendHandoff: NodeModeApprovedSendHandoff? = nil
    ) {
        self.store = store
        self.nodeModeApprovedSendHandoff = nodeModeApprovedSendHandoff
        self.credentials = credentials
        self.environment = environment
        self.allowedJobKinds = allowedJobKinds
        self.requireExplicitDirectSource = requireExplicitDirectSource
        self.aiProviderResolver = aiProviderResolver
        self.failureDateProvider = failureDateProvider
    }

    convenience init(
        store: SQLiteMailStore,
        credentials: any CredentialVault,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        allowedJobKinds: Set<PlainpostOperationKind>? = nil,
        aiProviderResolver: (@Sendable (PlainpostAIOperationInput) throws -> any AIProvider)? = nil,
        beforeJobExecution: @escaping @Sendable (PlainpostDurableJob) throws -> Void,
        failureDateProvider: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.init(
            store: store,
            credentials: credentials,
            environment: environment,
            allowedJobKinds: allowedJobKinds,
            aiProviderResolver: aiProviderResolver,
            failureDateProvider: failureDateProvider
        )
        self.beforeJobExecution = beforeJobExecution
    }

    package convenience init(
        store: SQLiteMailStore,
        credentials: any CredentialVault,
        environment: [String: String] = ProcessInfo.processInfo.environment,
        allowedJobKinds: Set<PlainpostOperationKind>? = nil,
        aiProviderResolver: (@Sendable (PlainpostAIOperationInput) throws -> any AIProvider)? = nil,
        afterSmartInboxProviderFailureSelected: @escaping @Sendable () async -> Void,
        failureDateProvider: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.init(
            store: store,
            credentials: credentials,
            environment: environment,
            allowedJobKinds: allowedJobKinds,
            aiProviderResolver: aiProviderResolver,
            failureDateProvider: failureDateProvider
        )
        self.afterSmartInboxProviderFailureSelected = afterSmartInboxProviderFailureSelected
    }

    @discardableResult
    public func processNextJob(
        now: Date = Date()
    ) async throws -> PlainpostDurableJob? {
        try await processNextJob(
            now: now,
            propagatingExecutionFailure: true,
            releaseLeaseOnCancellation: false
        )
    }

    @discardableResult
    package func processNextJobContinuingAfterFailure(
        now: Date = Date()
    ) async throws -> PlainpostDurableJob? {
        try await processNextJob(
            now: now,
            propagatingExecutionFailure: false,
            releaseLeaseOnCancellation: false
        )
    }

    private func processNextJob(
        now: Date,
        propagatingExecutionFailure: Bool,
        releaseLeaseOnCancellation: Bool,
        didFinishOwnedJob: (@Sendable (String, Bool) -> Void)? = nil,
        onlyJobID: String? = nil
    ) async throws -> PlainpostDurableJob? {
        let leaseTiming = self.leaseTiming
        guard let job = try store.claimNextJob(
            now: now,
            leaseDuration: leaseTiming.duration,
            allowedKinds: allowedJobKinds,
            onlyJobID: onlyJobID
        ),
              let leaseToken = job.leaseToken else {
            return nil
        }
        // Renew from the claim onward. The wait for the execution gate below
        // can outlast the lease when a long sync or AI job holds the gate.
        let heartbeat = Task { [store] in
            while !Task.isCancelled {
                try? await Task.sleep(for: leaseTiming.heartbeatInterval)
                guard !Task.isCancelled else { return }
                try? store.renewJobLease(
                    id: job.id,
                    leaseToken: leaseToken,
                    now: Date(),
                    leaseDuration: leaseTiming.duration
                )
            }
        }
        let executionKey = runtimeExecutionKey(for: job)
        var ownsPermit = false
        var deliveryAdmitted = false
        let result: Result<PlainpostDurableJob?, Error>
        do {
            try await executionGate.acquire(executionKey)
            ownsPermit = true
            try Task.checkCancellation()
            result = .success(try await processClaimedJob(
                job, leaseToken: leaseToken, now: now, leaseTiming: leaseTiming,
                propagatingExecutionFailure: propagatingExecutionFailure,
                deliveryAdmitted: &deliveryAdmitted,
                didFinishOwnedJob: didFinishOwnedJob
            ))
        } catch {
            result = .failure(error)
        }
        // Join the heartbeat before cancellation settlement, and return the
        // permit before the caller returns. Only successful acquire owns it.
        heartbeat.cancel()
        await heartbeat.value
        if case .failure(let error) = result, error is CancellationError,
           releaseLeaseOnCancellation, !deliveryAdmitted {
            // Preserve the caller's retry policy. The token-checked update
            // cannot release a replacement owner's lease. Once a delivery
            // provider is admitted, cancellation must retain uncertain recovery.
            _ = try? store.releaseJobLeaseForRetry(id: job.id, leaseToken: leaseToken)
        }
        if ownsPermit {
            await executionGate.release(executionKey)
        }
        return try result.get()
    }

    private func processClaimedJob(
        _ job: PlainpostDurableJob,
        leaseToken: String,
        now: Date,
        leaseTiming: LeaseTiming,
        propagatingExecutionFailure: Bool,
        deliveryAdmitted: inout Bool,
        didFinishOwnedJob: (@Sendable (String, Bool) -> Void)?
    ) async throws -> PlainpostDurableJob? {
        // Fence: confirm this runtime still owns the job after the gate wait.
        // Renewing from the later clock never shortens a lease that was
        // claimed with an injected future `now`.
        let fenced: PlainpostDurableJob
        do {
            try beforeLeaseFence?(job)
            try store.renewJobLease(
                id: job.id,
                leaseToken: leaseToken,
                now: max(now, Date()),
                leaseDuration: leaseTiming.duration
            )
            fenced = try store.job(id: job.id)
        } catch let error as PlainpostError where error == Self.leaseLostError {
            // Another drainer recovered the job during the wait. Running it
            // anyway could send mail that the record already calls uncertain.
            return try store.job(id: job.id)
        } catch {
            // Ownership is unknown, for example the database was busy. Hand
            // the lease back so the job stays retryable instead of sitting
            // `running` until recovery treats it as abandoned. Nothing ran,
            // so the attempt is refunded.
            _ = try? store.releaseJobLeaseForRetry(id: job.id, leaseToken: leaseToken)
            throw error
        }
        // A cancellation requested while the job waited for the gate wins
        // over execution: the user may have cancelled a queued send.
        if fenced.cancellationRequested {
            try store.acknowledgeJobCancellation(id: job.id, leaseToken: leaseToken)
            didFinishOwnedJob?(job.id, false)
            return try store.job(id: job.id)
        }
        // AI turned off after this job was queued: it never reaches a provider.
        if job.kind == .aiOperation, aiTurnedOff() {
            try store.requestJobCancellation(id: job.id)
            try store.acknowledgeJobCancellation(id: job.id, leaseToken: leaseToken)
            didFinishOwnedJob?(job.id, false)
            return try store.job(id: job.id)
        }
        do {
            try Task.checkCancellation()
            try beforeJobExecution?(job)
            try Task.checkCancellation()
            if job.cancellationRequested {
                try store.requestJobCancellation(id: job.id)
                return try store.job(id: job.id)
            }
            switch try await execute(job: job, leaseToken: leaseToken, deliveryAdmitted: &deliveryAdmitted) {
            case .completed(let artifactID):
                try store.completeJob(id: job.id, leaseToken: leaseToken, resultArtifactID: artifactID)
                didFinishOwnedJob?(job.id, true)
            case .yielded:
                break
            }
        } catch {
            let policyError = (error as? SmartInboxSchedulerControlError)?.underlying ?? error
            if policyError is SmartInboxPolicyError {
                _ = try store.acknowledgeSmartInboxBoundary(jobID: job.id, leaseToken: leaseToken,
                    priority: job.priority, allowedKinds: [.aiOperation])
                return try store.job(id: job.id)
            }
            if error is CancellationError {
                throw error
            }
            if let refreshed = try? store.job(id: job.id) {
                if refreshed.cancellationRequested, refreshed.state == .running {
                    try? store.acknowledgeJobCancellation(id: job.id, leaseToken: leaseToken)
                    return try? store.job(id: job.id)
                }
                if refreshed.state == .paused || refreshed.state == .cancelled {
                    return refreshed
                }
            }
            if job.kind == .approvedDelivery,
               Self.isDeliveryAmbiguous(error) {
                try? store.markDeliveryUncertain(
                    id: job.id,
                    leaseToken: leaseToken,
                    message: "SMTP delivery may have crossed the server acceptance boundary. Review before retrying."
                )
                if propagatingExecutionFailure {
                    throw error
                }
                return try store.job(id: job.id)
            }
            let disposition = LocalOperationFailurePolicy.disposition(
                error: error,
                job: job,
                now: failureDateProvider()
            )
            do {
                try store.failJob(
                    id: job.id, leaseToken: leaseToken, code: disposition.code,
                    message: disposition.message, retryAt: disposition.retryAt
                )
                if disposition.retryAt == nil { didFinishOwnedJob?(job.id, false) }
            } catch {
                // Preserve the original failure if persistence/ownership failed;
                // an unsuccessful write does not confer completion ownership.
            }
            if propagatingExecutionFailure {
                throw error
            }
            return try store.job(id: job.id)
        }
        return try store.job(id: job.id)
    }

    private func runtimeExecutionKey(for job: PlainpostDurableJob) -> RuntimeExecutionKey {
        .exclusive
    }

    public func runUntilTerminal(jobID: String) async throws -> PlainpostDurableJob {
        try await runUntilTerminal(jobID: jobID, releaseLeaseOnCancellation: false)
    }

    /// Cancels interactive AI work (a question, translation, summary or draft) that no one is
    /// waiting for: unfinished and untouched for `idle`. Only the screen that asked runs such a
    /// job, so after the app was closed mid-answer it would otherwise stay queued for good.
    @discardableResult
    public static func cancelAbandonedInteractiveAIJobs(
        in store: SQLiteMailStore, idle: TimeInterval = 600, now: Date = Date()
    ) throws -> Int {
        var cancelled = 0
        for job in try store.jobs(limit: 1_000) where job.kind == .aiOperation
            && (job.state == .queued || job.state == .paused
                || (job.state == .running && (job.leaseExpiresAt ?? .distantPast) < now))
            && job.updatedAt < now.addingTimeInterval(-idle) {
            guard let input = try? JSONDecoder().decode(
                PlainpostAIOperationInput.self, from: Data(job.payloadJSON.utf8)
            ),
                  input.operation.serviceClass == .interactive else { continue }
            try store.requestJobCancellation(id: job.id)
            cancelled += 1
        }
        return cancelled
    }

    /// Runs only `jobID`. A person waiting on a question or translation must not first run
    /// an older job someone else queued and abandoned.
    public func runOwnJobUntilTerminal(jobID: String) async throws -> PlainpostDurableJob {
        try await runUntilTerminal(jobID: jobID, releaseLeaseOnCancellation: false, onlyOwnJob: true)
    }

    func runUntilTerminalReleasingLeaseOnCancellation(
        jobID: String,
        didFinishOwnedJob: (@Sendable (String, Bool) -> Void)? = nil
    ) async throws -> PlainpostDurableJob {
        try await runUntilTerminal(jobID: jobID, releaseLeaseOnCancellation: true, didFinishOwnedJob: didFinishOwnedJob)
    }

    private func runUntilTerminal(
        jobID: String,
        releaseLeaseOnCancellation: Bool,
        didFinishOwnedJob: (@Sendable (String, Bool) -> Void)? = nil,
        onlyOwnJob: Bool = false
    ) async throws -> PlainpostDurableJob {
        while true {
            let current = try store.job(id: jobID)
            switch current.state {
            case .completed:
                return current
            case .failed, .cancelled, .deliveryUncertain:
                throw PlainpostError.validationFailed(current.errorMessage ?? "Local operation did not complete.")
            case .paused where current.pauseReason == Self.credentialsUnavailablePauseReason:
                throw PlainpostError.validationFailed(
                    "Mail credentials are unavailable. Unlock the Keychain and retry the sync."
                )
            case .queued, .running, .paused:
                do {
                    if try await processNextJob(
                        now: Date(),
                        propagatingExecutionFailure: true,
                        releaseLeaseOnCancellation: releaseLeaseOnCancellation,
                        didFinishOwnedJob: didFinishOwnedJob,
                        onlyJobID: onlyOwnJob ? jobID : nil
                    ) == nil {
                        try await Task.sleep(for: .milliseconds(50))
                    }
                } catch is CancellationError {
                    throw CancellationError()
                } catch {
                    let refreshed = try store.job(id: jobID)
                    switch refreshed.state {
                    case .queued:
                        let delay = max(0.05, min(1, refreshed.availableAt.timeIntervalSinceNow))
                        try await Task.sleep(for: .seconds(delay))
                    case .paused where refreshed.pauseReason == Self.credentialsUnavailablePauseReason:
                        throw PlainpostError.validationFailed(
                            "Mail credentials are unavailable. Unlock the Keychain and retry the sync."
                        )
                    case .running, .paused:
                        continue
                    case .completed:
                        return refreshed
                    case .failed, .cancelled, .deliveryUncertain:
                        throw error
                    }
                }
            }
        }
    }

    /// When the next job queued for later (never yet attempted: an Undo window, a scheduled
    /// start) becomes due, if that is still ahead of `now`. Such a job has no signal of its own
    /// when the time comes, so the in-process worker sleeps until this instant. A retry backoff
    /// is deliberately not included: it waits for the next user action or sync signal.
    public func nextDeferredJobAvailability(after now: Date = Date()) throws -> Date? {
        try store.earliestDeferredFirstAttemptJobAvailability(
            strictlyAfterReadyCutoff: now,
            allowedKinds: allowedJobKinds ?? Set(PlainpostOperationKind.allCases)
        )
    }

    public func runUntilTerminalState(
        jobID: String,
        pollInterval: Duration = .milliseconds(50)
    ) async throws -> PlainpostDurableJob {
        while true {
            try Task.checkCancellation()
            let current = try store.job(id: jobID)
            switch current.state {
            case .completed, .failed, .cancelled, .deliveryUncertain:
                return current
            case .queued, .running, .paused:
                do {
                    if try await processNextJob() == nil {
                        try await Task.sleep(for: pollInterval)
                    }
                } catch is CancellationError {
                    throw CancellationError()
                } catch {
                    let refreshed = try store.job(id: jobID)
                    switch refreshed.state {
                    case .completed, .failed, .cancelled, .deliveryUncertain:
                        return refreshed
                    case .queued:
                        let delay = max(0.05, min(1, refreshed.availableAt.timeIntervalSinceNow))
                        try await Task.sleep(for: .seconds(delay))
                    case .running, .paused:
                        try await Task.sleep(for: pollInterval)
                    }
                }
            }
        }
    }

    private func execute(
        job: PlainpostDurableJob,
        leaseToken: String,
        deliveryAdmitted: inout Bool
    ) async throws -> JobExecutionOutcome {
        switch job.kind {
        case .aiOperation:
            let decodedInput = try decode(PlainpostAIOperationInput.self, from: job.payloadJSON)
            let input = decodedInput.operation == .recategorizeInbox
                ? decodedInput.resolvingSmartInboxClassifierIdentity(environment: environment)
                : decodedInput
            return try await runAI(input: input, job: job, leaseToken: leaseToken)
        case .approvedDelivery:
            if requireExplicitDirectSource {
                throw PlainpostError.permissionDenied("Direct delivery requires durable send intent.")
            }
            let input = try decode(PlainpostApprovalDecisionInput.self, from: job.payloadJSON)
            if let coreApprovalDecision, try await coreApprovalDecision(job, input) {
                return .completed(nil)
            }
            try await handOffApprovedSend(input: input, jobID: job.id, deliveryAdmitted: &deliveryAdmitted)
            return .completed(nil)
        case .denySend:
            let input = try decode(PlainpostApprovalDecisionInput.self, from: job.payloadJSON)
            if let coreApprovalDecision, try await coreApprovalDecision(job, input) {
                return .completed(nil)
            }
            try denySend(input: input)
            return .completed(nil)
        }
    }

    private func summaryConversation(for input: PlainpostAIOperationInput) throws -> (key: String, messages: [MessageSummary]) {
        let key = input.conversationReferenceKind == .thread && !input.recordID.hasPrefix("thr_uid_")
            ? input.recordID
            : try conversationKey(for: input)
        return (key, try store.conversationMessages(conversationKey: key, accountID: input.accountID)
            .filter { !store.isExcludedFromPrompts($0.id) })
    }

    private func conversationKey(for input: PlainpostAIOperationInput) throws -> String {
        // The key is the record's thread or message metadata: no body is read.
        try Self.resolveConversationKey(
            for: input,
            messages: store.messagesWithoutBodies(accountID: input.accountID)
        )
    }

    /// The messages `LocalAIService` reads for `input`'s operation, from its account (nil: every account): the
    /// record's message, or its conversation, each whole; none for an operation that reads through another service
    /// or not at all (Smart Inbox, Auto Draft, the writing style, a translation, Ask Mail, a rewrite). Never every
    /// message of the account with its body: on a large phone store that one core reply was 501 MB, and copying it
    /// to the app aborted the process (2026-11-17), on each AI job, Smart Inbox's included.
    private func aiServiceMessages(for input: PlainpostAIOperationInput) throws -> [MessageSummary] {
        let accountID = input.accountID
        switch input.operation {
        case .summarizeMessage, .classifyMessage:
            let messageID = MessageID(input.recordID)
            return try store.messages(accountID: accountID, where: { $0.id == messageID })
        case .answerThreadQuestion:
            let key = try conversationKey(for: input)
            return try store.messages(accountID: accountID, where: { MailThreading.listGroupKey(for: $0) == key })
        case .draftReply:
            guard accountID != nil else { return [] } // refused below: a reply draft needs its account
            switch input.conversationReferenceKind {
            case .message:
                // The source and its conversation: the draft answers the conversation's newest message to the user.
                let messageID = MessageID(input.recordID)
                return try store.messages(accountID: accountID, picking: { rows in
                    guard let source = rows.first(where: { $0.id == messageID }) else { return [] }
                    let key = MailThreading.listGroupKey(for: source)
                    return rows.filter { $0.id == messageID || MailThreading.listGroupKey(for: $0) == key }
                })
            case .thread:
                let threadID = ThreadID(input.recordID)
                return try store.messages(accountID: accountID, where: { $0.threadID == threadID })
            case nil:
                return []
            }
        case .summarizeThread, .translateMessage, .answerMailboxQuestion, .rewriteDraft, .recategorizeInbox,
             .learnWritingStyle, .autoDraft:
            return []
        }
    }

    static func resolveConversationKey(
        for input: PlainpostAIOperationInput,
        messages: [MessageSummary]
    ) throws -> String {
        switch input.conversationReferenceKind {
        case .thread:
            if input.recordID.hasPrefix("thr_uid_") {
                guard let message = messages.first(where: {
                    $0.threadID?.rawValue == input.recordID
                }) else {
                    throw PlainpostError.notFound("Thread not found.")
                }
                return MailThreading.listGroupKey(for: message)
            }
            return input.recordID
        case .message:
            guard let message = messages.first(where: { $0.id.rawValue == input.recordID }) else {
                throw PlainpostError.notFound("Message not found.")
            }
            return MailThreading.listGroupKey(for: message)
        case nil:
            throw PlainpostError.validationFailed(
                "An AI conversation operation requires an explicit reference kind."
            )
        }
    }

    private func runAI(
        input: PlainpostAIOperationInput,
        job: PlainpostDurableJob,
        leaseToken: String
    ) async throws -> JobExecutionOutcome {
        let jobID = job.id
        updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "preparing", label: input.operation.activityTitle)
        let translationTarget: (identifier: String, name: String)?
        if input.operation == .translateMessage {
            guard let identifier = input.targetLanguageIdentifier,
                  !identifier.isEmpty,
                  let name = input.targetLanguageName,
                  !name.isEmpty else {
                throw PlainpostError.validationFailed("Translation target language is required.")
            }
            translationTarget = (identifier, name)
        } else {
            translationTarget = nil
        }
        let smartInboxClassifierIdentity = input.operation == .recategorizeInbox
            ? input.resolvedSmartInboxClassifierIdentity
            : nil
        if input.operation == .recategorizeInbox {
            try store.requireSmartInboxDirectSource(input)
        }
        let provider = try resolveAIProvider(
            input,
            smartInboxClassifierIdentity: smartInboxClassifierIdentity
        )
        guard provider.isPermittedMailProcessor else {
            throw AIProviderError.remoteEndpointDisallowed
        }
        let actor = Actor(
            id: "local-operation-agent",
            kind: .system,
            displayName: "Local Operation Agent",
            permissions: .guiUser
        )
        // A summary reads its own conversation, not the mailbox: one opens with every conversation.
        let summaryConversation = input.operation == .summarizeThread ? try summaryConversation(for: input) : nil
        let service = LocalAIService(
            provider: provider,
            store: store,
            selectedMessages: try summaryConversation?.messages ?? aiServiceMessages(for: input),
            writingStyle: input.operation == .draftReply ? (try? store.writingStyle())?.text : nil,
            profile: input.operation == .draftReply ? (try? store.writerProfile()) ?? nil : nil
        )
        let payload: PlainpostLocalAIArtifactPayload

        switch input.operation {
        case .summarizeThread:
            updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "generating", label: "Summarizing thread")
            let conversationKey = try summaryConversation?.key ?? conversationKey(for: input)
            let value = try await service.summarizeThread(
                SummarizeThreadInput(
                    threadID: ThreadID(conversationKey),
                    style: input.summaryStyle.flatMap(SummaryStyle.init(rawValue:)) ?? .actionPoints,
                    languageName: input.targetLanguageName
                ),
                actor: actor
            )
            payload = .init(text: value.summary, items: value.actionItems.map(\.text), modelID: value.modelID,
                            localOnly: value.localOnly, resultRecordID: input.recordID)
        case .summarizeMessage:
            updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "generating", label: "Summarizing message")
            let value = try await service.summarizeMessage(
                SummarizeMessageInput(messageID: MessageID(input.recordID), style: .short), actor: actor
            )
            payload = .init(text: value.summary, modelID: value.modelID, localOnly: value.localOnly,
                            resultRecordID: value.messageID.rawValue)
        case .translateMessage:
            updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "generating", label: "Translating message")
            guard let translationTarget else {
                throw PlainpostError.validationFailed("Translation target language is required.")
            }
            let value = try await LocalMailTranslationService(provider: provider, store: store)
                .translateMessage(
                    TranslateMessageInput(
                        messageID: MessageID(input.recordID),
                        targetLanguageID: translationTarget.identifier,
                        targetLanguageName: translationTarget.name
                    ),
                    actor: actor,
                    expectedDirectSourceGeneration: input.expectedDirectSourceGeneration,
                    // A reader in this process shows the message filling in as it translates.
                    onProgress: { MailTranslationProgressHub.shared.publish($0) }
                )
            payload = .init(
                modelID: value.modelID,
                localOnly: provider.capabilities.runsLocally,
                resultRecordID: value.messageID.rawValue,
                translatedBodyKind: value.renderedBody.kind.rawValue,
                translatedBody: value.renderedBody.safeHTML ?? value.renderedBody.safeText,
                sourceFingerprint: value.sourceFingerprint,
                translationIncomplete: value.isComplete ? nil : true
            )
        case .answerThreadQuestion:
            updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "generating", label: "Answering thread question")
            guard let question = input.question else {
                throw PlainpostError.validationFailed("Question is required.")
            }
            let conversationKey = try conversationKey(for: input)
            let value = try await service.answerThreadQuestion(
                AskThreadQuestionInput(
                    threadID: ThreadID(conversationKey),
                    question: question,
                    priorTurns: input.conversation.map {
                        ThreadQuestionTurn(question: $0.question, answer: $0.answer)
                    }
                ),
                actor: actor
            )
            payload = .init(text: value.answer, modelID: value.modelID, localOnly: value.localOnly,
                            resultRecordID: input.recordID)
        case .answerMailboxQuestion:
            updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "searching", label: "Searching mail")
            guard let question = input.question else {
                throw PlainpostError.validationFailed("Question is required.")
            }
            let value = try await AskMailAnswerService(provider: provider, store: store).answer(
                AskMailboxQuestionInput(
                    question: question,
                    scope: input.retrievalScope ?? .allMail,
                    activeConversationKey: input.activeConversationKey,
                    accountID: input.accountID,
                    priorTurns: input.conversation.map {
                        MailboxConversationTurn(question: $0.question, answer: $0.answer)
                    },
                    filterOverride: input.askMailFilterOverride
                ),
                actor: actor
            )
            payload = .init(
                text: value.answer,
                modelID: value.modelID,
                localOnly: value.localOnly,
                sources: value.sources,
                insufficientEvidence: value.insufficientEvidence,
                retrievalMode: value.retrievalMode.rawValue,
                askMailAnswer: value.askMailAnswer
            )
        case .draftReply:
            updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "generating", label: "Drafting reply")
            let replyInput: DraftReplyInput
            guard let accountID = input.accountID else {
                throw PlainpostError.validationFailed("A reply draft requires an account context.")
            }
            let tone = input.draftTone.flatMap(DraftTone.init(rawValue:)) ?? .neutral
            switch input.conversationReferenceKind {
            case .thread:
                replyInput = DraftReplyInput(
                    threadID: ThreadID(input.recordID),
                    outputDraftID: DraftID("drf_ai_\(job.id)"),
                    tone: tone,
                    instructions: input.question ?? "",
                    replyAll: false
                )
            case .message:
                let messageID = MessageID(input.recordID)
                let validatedAccountID = try store.operationAccountID(
                    forMessageID: messageID,
                    explicitAccountID: accountID
                )
                replyInput = DraftReplyInput(
                    messageID: messageID,
                    accountID: validatedAccountID,
                    outputDraftID: DraftID("drf_ai_\(job.id)"),
                    tone: tone,
                    instructions: input.question ?? "",
                    replyAll: false
                )
            case nil:
                throw PlainpostError.validationFailed("A reply draft requires an explicit conversation reference kind.")
            }
            let value = try await service.draftReply(
                replyInput,
                actor: actor,
                expectedDirectSourceGeneration: input.expectedDirectSourceGeneration
            )
            payload = .init(modelID: provider.id, localOnly: provider.capabilities.runsLocally,
                            resultRecordID: value.id.rawValue)
        case .rewriteDraft:
            updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "generating", label: "Rewriting draft")
            let value = try await service.rewriteDraft(
                RewriteDraftInput(draftID: DraftID(input.recordID), mode: .makeClearer), actor: actor
            )
            payload = .init(text: value.body, modelID: value.modelID, localOnly: value.localOnly,
                            resultRecordID: value.draftID.rawValue)
        case .classifyMessage:
            updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "classifying", label: "Classifying message")
            let value = try await service.classifyMessage(
                ClassifyMessageInput(messageID: MessageID(input.recordID)), actor: actor
            )
            payload = .init(text: value.reason, localOnly: value.localOnly,
                            resultRecordID: value.messageID.rawValue, category: value.category.rawValue,
                            confidence: value.confidence)
        case .recategorizeInbox:
            return try await runSmartInboxRecategorization(
                input: input,
                job: job,
                leaseToken: leaseToken,
                provider: provider,
                actor: actor
            )
        case .learnWritingStyle:
            return try await runWritingStyleLearning(job: job, leaseToken: leaseToken, provider: provider)
        case .autoDraft:
            return try await runAutoDraft(input: input, job: job, provider: provider)
        }

        updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "finalizing", label: input.operation.activityTitle)
        let artifactID = "ai_\(UUID().uuidString.lowercased())"
        try saveAIArtifact(
            id: artifactID,
            kind: input.operation.rawValue,
            recordID: input.recordID,
            jobID: jobID,
            value: payload
        )
        return .completed(artifactID)
    }

    /// One Auto Draft: checks the message again (it may have changed while queued), counts the
    /// attempt against a paid provider's daily cap, makes one structured call and saves the
    /// replies as returned. Each way out without a call leaves no draft and bills nothing.
    private func runAutoDraft(
        input: PlainpostAIOperationInput, job: PlainpostDurableJob, provider: any AIProvider
    ) async throws -> JobExecutionOutcome {
        let settings = autoDraftSettings()
        let messageID = MessageID(input.recordID)
        let now = Date()
        guard input.providerID != LocalAIProviderResolver.offProviderID else { throw AIUnavailableError.off }
        guard settings.isEnabled, settings.stillSelects(input.providerID), !isLowPowerMode(),
              let facts = try store.autoDraftFacts(messageID: messageID, now: now),
              AutoDraftEligibility.isEligible(facts, now: now),
              let accountID = try store.autoDraftAccountID(messageID: messageID),
              let message = try store.messageSummary(id: messageID) else {
            return .completed(nil)
        }
        // A Node message whose text hasn't come yet: nothing to answer, so nothing is claimed or
        // billed, and it's a candidate again when the text arrives.
        guard !message.promptText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
              try store.beginAutoDraftAttempt(messageID: messageID, jobID: job.id, now: now) else {
            return .completed(nil)
        }
        if LocalAIProviderResolver.isPaid(input.providerID) {
            let day = AutoDraftBudget.day(for: now, calendar: .current)
            guard try store.consumeAutoDraftBudget(day: day, cap: settings.dailyCap) else { return .completed(nil) }
        }
        let threadKey = MailThreading.listGroupKey(for: message)
        let response = try await provider.generateStructured(AIStructuredGenerationRequest(
            prompt: AutoDraftPrompt.prompt(
                conversation: try store.promptConversation(threadKey: threadKey, accountID: accountID),
                answering: messageID,
                style: (try? store.writingStyle())?.text,
                profile: (try? store.writerProfile()) ?? nil,
                maxContextTokens: provider.capabilities.maxContextTokens,
                timeZone: .current
            ),
            schema: AutoDraftPrompt.schema,
            feature: .autoDraft,
            accountID: accountID
        ))
        let replies = try AutoDraftPrompt.decode(response.json)
        // What changed during the call: the switches, and mail that makes the replies stale.
        let finished = Date()
        let settingsNow = autoDraftSettings()
        guard settingsNow.isEnabled, settingsNow.stillSelects(input.providerID), !aiTurnedOff(),
              let latest = try store.autoDraftFacts(messageID: messageID, now: finished),
              AutoDraftEligibility.isEligible(latest, now: finished) else {
            return .completed(nil)
        }
        try store.saveAutoDraft(AutoDraft(
            messageID: messageID, accountID: accountID, threadKey: threadKey, replies: replies,
            providerID: input.providerID, modelID: response.modelID, createdAt: finished
        ))
        return .completed(nil)
    }

    /// Learns the writing style from recent sent mail (Direct and Sync Node accounts alike) and
    /// saves it. A failure is remembered for Settings and never touches the previous style.
    private func runWritingStyleLearning(
        job: PlainpostDurableJob, leaseToken: String, provider: any AIProvider
    ) async throws -> JobExecutionOutcome {
        let jobID = job.id
        do {
            let sent = try store.filteredMailMessages(MailKnowledgeFilter(mailbox: .sent), accountID: nil, limit: 400).messages
                .sorted { ($0.sentAt ?? .distantPast) > ($1.sentAt ?? .distantPast) }
            let samples = WritingStyleSampler.samples(from: sent)
            updateAIProgress(jobID: jobID, leaseToken: leaseToken, phase: "reading", label: "Reading 0 of \(samples.count)…")
            let result = try await WritingStyleLearner(provider: provider).learn(
                samples,
                progress: { [store] report in
                    try? store.updateJobProgress(
                        id: jobID, leaseToken: leaseToken,
                        progress: .init(current: report.read, total: report.total, phase: "reading",
                                        label: "Reading \(report.read) of \(report.total)…")
                    )
                },
                isCancelled: { [store] in (try? store.job(id: jobID).cancellationRequested) ?? false }
            )
            let now = Date()
            try store.saveWritingStyle(WritingStyle(
                text: String(result.text.prefix(WritingStyle.maximumTextLength)), origin: .learned, learnedAt: now,
                sampleCount: result.sampleCount, provider: provider.id, updatedAt: now
            ))
            let artifactID = "ai_\(UUID().uuidString.lowercased())"
            try saveAIArtifact(
                id: artifactID, kind: PlainpostAIOperationKind.learnWritingStyle.rawValue, recordID: WritingStyle.recordID,
                jobID: jobID,
                value: PlainpostLocalAIArtifactPayload(
                    text: result.text, modelID: result.modelID, localOnly: provider.capabilities.runsLocally,
                    resultRecordID: WritingStyle.recordID, writingStyleSampleCount: result.sampleCount
                )
            )
            return .completed(artifactID)
        } catch WritingStyleLearningError.notEnoughMail {
            try? store.recordWritingStyleFailure(.notEnoughMail)
            throw PlainpostError.validationFailed("There isn't enough sent mail to learn your writing style from yet.")
        } catch WritingStyleLearningError.cancelled {
            // Not a CancellationError: the runner acknowledges the requested cancellation.
            try? store.recordWritingStyleFailure(.interrupted)
            throw PlainpostError.validationFailed("Learning your writing style was cancelled.")
        } catch is CancellationError {
            try? store.recordWritingStyleFailure(.interrupted)
            throw CancellationError()
        } catch {
            try? store.recordWritingStyleFailure(.failed)
            throw error
        }
    }

    func resolveAIProvider(
        _ input: PlainpostAIOperationInput,
        smartInboxClassifierIdentity: SmartInboxClassifierIdentity? = nil
    ) throws -> any AIProvider {
        let resolve = {
            try self.aiProviderResolver?(input) ?? LocalAIProviderResolver.resolve(
                LocalAIProviderSelection(
                    providerID: input.providerID,
                    ollamaBaseURL: self.environment["PLAINPOST_OLLAMA_URL"].flatMap(URL.init(string:)),
                    ollamaChatModelID: smartInboxClassifierIdentity?.modelID
                        ?? self.environment["PLAINPOST_OLLAMA_CHAT_MODEL"]
                        ?? "qwen3:8b",
                    ollamaEmbeddingModelID: self.environment["PLAINPOST_OLLAMA_EMBEDDING_MODEL"]
                        ?? "mxbai-embed-large"
                )
            )
        }
        guard let smartInboxClassifierIdentity else {
            return try resolve()
        }
        return try smartInboxProviderCache.resolve(
            discriminator: smartInboxClassifierIdentity.discriminator,
            using: resolve
        )
    }

    private func runSmartInboxRecategorization(
        input: PlainpostAIOperationInput,
        job: PlainpostDurableJob,
        leaseToken: String,
        provider: any AIProvider,
        actor: Actor
    ) async throws -> JobExecutionOutcome {
        try store.requireSmartInboxDirectSource(input)
        guard provider.isPermittedMailProcessor else {
            throw AIProviderError.unavailable
        }
        let classifierIdentity = input.resolvedSmartInboxClassifierIdentity
        let classifierModelID = classifierIdentity.modelID
        let classifierDiscriminator = classifierIdentity.discriminator
        let runRequest = input.smartInboxRunRequest
        let catalog = try store.smartInboxLabelCatalogSnapshot(jobID: job.id)
            ?? store.smartInboxLabelCatalogSnapshot()
        let classificationInputs = try store.smartInboxClassificationInputs(
            scope: runRequest.scope
        ).sorted { $0.message.id.rawValue < $1.message.id.rawValue }
        let inputsByID = Dictionary(
            uniqueKeysWithValues: classificationInputs.map { ($0.message.id, $0) }
        )
        let workInputs = runRequest.mode == .incremental
            ? try store.eligibleIncrementalSmartInboxInputs(
                classificationInputs,
                classifierDiscriminator: classifierDiscriminator,
                catalogFingerprint: catalog.fingerprint
            )
            : classificationInputs
        let seeds = workInputs.enumerated().map { index, classificationInput in
            PlainpostSmartInboxWorkSeed(
                ordinal: index,
                messageID: classificationInput.message.id.rawValue,
                sourceFingerprint: SmartInboxClassificationFingerprint.message(
                    classificationInput,
                    classifierDiscriminator: classifierDiscriminator
                )
            )
        }
        try store.prepareSmartInboxWork(
            jobID: job.id,
            leaseToken: leaseToken,
            seeds: seeds,
            catalogSnapshot: catalog
        )
        try store.clearSmartInboxPreemptionProgress(id: job.id, leaseToken: leaseToken)

        let profile = try store.smartInboxBatchProfile(
            providerID: classifierIdentity.providerID,
            modelID: classifierModelID,
            classifierDiscriminator: classifierDiscriminator
        )
        let limits = profile.map {
            SmartInboxBatchLimits(
                maxMessages: $0.maxMessageCount,
                maxPromptCharacters: $0.maxPromptCharacters
            )
        } ?? SmartInboxBatchLimits(
            maxMessages: 1,
            maxPromptCharacters: min(
                6_000,
                SmartInboxPromptBudget.characters(
                    maxContextTokens: provider.capabilities.maxContextTokens
                )
            )
        )
        var failureDiagnosticCounts: [String: Int] = [:]
        while true {
            try Task.checkCancellation()
            if try yieldSmartInboxIfNeeded(job: job, leaseToken: leaseToken, actor: actor) {
                return .yielded
            }
            let claimedItems = try store.nextSmartInboxWorkItems(
                jobID: job.id,
                leaseToken: leaseToken,
                limit: limits.maxMessages
            )
            guard !claimedItems.isEmpty else { break }

            var runnableItems: [PlainpostSmartInboxWorkItem] = []
            runnableItems.reserveCapacity(claimedItems.count)
            for item in claimedItems {
                let classificationInput = inputsByID[MessageID(item.messageID)]
                let isCurrent = classificationInput.map {
                    SmartInboxClassificationFingerprint.message(
                        $0,
                        classifierDiscriminator: classifierDiscriminator
                    ) == item.sourceFingerprint
                } ?? false
                guard isCurrent else {
                    _ = try store.recordSmartInboxWorkItem(
                        jobID: job.id,
                        leaseToken: leaseToken,
                        ordinal: item.ordinal,
                        state: .skipped,
                        classifierDiscriminator: classifierDiscriminator
                    )
                    continue
                }
                runnableItems.append(item)
            }
            guard !runnableItems.isEmpty else { continue }

            let report: SmartInboxBatchRunReport
            do {
                report = try await SmartInboxBatchRunner().run(
                    items: runnableItems,
                    inputsByID: inputsByID,
                    catalog: catalog,
                    limits: limits,
                    classify: { [self] request in
                        try store.requireSmartInboxDirectSource(input)
                        return try await classifySmartInboxBatchPreemptibly(
                            request: request,
                            job: job,
                            leaseToken: leaseToken,
                            actor: actor,
                            provider: provider
                        )
                    },
                    persist: { [store] item, classification in
                        _ = try store.recordSmartInboxClassification(
                            jobID: job.id,
                            leaseToken: leaseToken,
                            ordinal: item.ordinal,
                            classification: classification,
                            providerID: classifierIdentity.providerID,
                            modelID: classifierModelID,
                            classifierDiscriminator: classifierDiscriminator,
                            actor: actor
                        )
                    },
                    shouldYield: { [self] in
                        do {
                            return try self.yieldSmartInboxIfNeeded(
                                job: job,
                                leaseToken: leaseToken,
                                actor: actor
                            )
                        } catch {
                            throw SmartInboxSchedulerControlError(error)
                        }
                    }
                )
            } catch SmartInboxBatchRunnerError.yieldRequested {
                return .yielded
            }

            for item in report.terminalFailures {
                let diagnosticCodes = report.terminalFailureDiagnostics[item.messageID]
                    ?? ["validation.invalid_response"]
                for code in diagnosticCodes {
                    failureDiagnosticCounts[code, default: 0] += 1
                }
                _ = try store.recordSmartInboxWorkItem(
                    jobID: job.id,
                    leaseToken: leaseToken,
                    ordinal: item.ordinal,
                    state: .failed,
                    classifierDiscriminator: classifierDiscriminator,
                    diagnosticCodes: diagnosticCodes,
                    errorMessage: "Smart Inbox classification remained invalid after bounded recovery."
                )
            }
        }

        try Task.checkCancellation()
        if try yieldSmartInboxIfNeeded(job: job, leaseToken: leaseToken, actor: actor) {
            return .yielded
        }
        let summary = try store.applySmartInboxWork(jobID: job.id, leaseToken: leaseToken, actor: actor)
        let allFailuresAreNonRetryableProviderRejections = !failureDiagnosticCounts.isEmpty
            && failureDiagnosticCounts.keys.allSatisfy {
                $0 == "provider.guardrail_violation"
                    || $0 == "provider.unsupported_language_or_locale"
            }
        if summary.total > 0,
           summary.failed == summary.total,
           !allFailuresAreNonRetryableProviderRejections {
            throw AIProviderError.unavailable
        }
        let payload = PlainpostLocalAIArtifactPayload(
            modelID: classifierModelID,
            localOnly: provider.capabilities.runsLocally,
            categorizedMessageCount: summary.categorized,
            unchangedMessageCount: summary.unchanged,
            failedMessageCount: summary.failed,
            smartInboxFailureDiagnostics: failureDiagnosticCounts.isEmpty
                ? nil
                : failureDiagnosticCounts
                    .map { PlainpostSmartInboxFailureDiagnostic(code: $0.key, count: $0.value) }
                    .sorted { $0.code < $1.code }
        )
        try store.updateJobProgress(
            id: job.id,
            leaseToken: leaseToken,
            progress: .init(
                current: summary.processed,
                total: summary.total,
                phase: "finalizing",
                label: input.operation.activityTitle
            )
        )
        let artifactID = "ai_\(UUID().uuidString.lowercased())"
        try store.requireSmartInboxDirectSource(input)
        try saveAIArtifact(
            id: artifactID,
            kind: input.operation.rawValue,
            recordID: input.recordID,
            jobID: job.id,
            value: payload
        )
        return .completed(artifactID)
    }

    private func yieldSmartInboxIfNeeded(
        job: PlainpostDurableJob,
        leaseToken: String,
        actor: Actor
    ) throws -> Bool {
        switch try store.acknowledgeSmartInboxBoundary(
            jobID: job.id,
            leaseToken: leaseToken,
            priority: job.priority,
            allowedKinds: allowedJobKinds ?? [.aiOperation]
        ) {
        case .continueRunning:
            return false
        case .yielded, .leaseLost:
            return true
        }
    }

    private func smartInboxPreemptionWatcher(
        for job: PlainpostDurableJob,
        leaseToken: String
    ) -> SmartInboxPreemptionWatcher {
        SmartInboxPreemptionWatcher(
            store: store,
            jobID: job.id,
            leaseToken: leaseToken,
            priority: job.priority,
            allowedKinds: allowedJobKinds ?? [.aiOperation],
            pollInterval: smartInboxPreemptionPollInterval
        )
    }

    private func classifySmartInboxBatchPreemptibly(
        request: AIClassificationBatchRequest,
        job: PlainpostDurableJob,
        leaseToken: String,
        actor: Actor,
        provider: any AIProvider
    ) async throws -> AIClassificationBatchResponse {
        while true {
            let watcher = smartInboxPreemptionWatcher(for: job, leaseToken: leaseToken)
            let winner = try await withThrowingTaskGroup(of: SmartInboxClassificationRaceResult.self) { group in
                group.addTask {
                    do {
                        return .response(try await provider.classifyBatch(request))
                    } catch is CancellationError {
                        throw CancellationError()
                    } catch {
                        return .failure(SmartInboxProviderFailure(error))
                    }
                }
                group.addTask {
                    do {
                        return .yield(try await watcher.waitForDirective())
                    } catch is CancellationError {
                        throw CancellationError()
                    } catch {
                        throw SmartInboxSchedulerControlError(error)
                    }
                }
                guard let winner = try await group.next() else {
                    throw CancellationError()
                }
                if case .yield(let directive) = winner,
                   case .schedulerPause = directive {
                    do {
                        _ = try store.updateSmartInboxPreemptionProgress(
                            id: job.id,
                            leaseToken: leaseToken,
                            phase: "pausing"
                        )
                    } catch {
                        throw SmartInboxSchedulerControlError(error)
                    }
                }
                group.cancelAll()
                if case .yield = winner {
                    while !group.isEmpty { _ = try? await group.next() }
                }
                return winner
            }
            if case .failure = winner,
               let afterSmartInboxProviderFailureSelected {
                await afterSmartInboxProviderFailureSelected()
            }
            try Task.checkCancellation()
            switch winner {
            case .response(let response):
                let shouldYield: Bool
                do {
                    shouldYield = try yieldSmartInboxIfNeeded(job: job, leaseToken: leaseToken, actor: actor)
                } catch let error as SmartInboxBatchRunnerError {
                    throw error
                } catch {
                    throw SmartInboxSchedulerControlError(error)
                }
                try Task.checkCancellation()
                if shouldYield {
                    throw SmartInboxBatchRunnerError.yieldRequested
                }
                return response
            case .failure(let failure):
                let shouldYield: Bool
                do {
                    shouldYield = try yieldSmartInboxIfNeeded(job: job, leaseToken: leaseToken, actor: actor)
                } catch let error as SmartInboxBatchRunnerError {
                    throw error
                } catch {
                    throw SmartInboxSchedulerControlError(error)
                }
                try Task.checkCancellation()
                if shouldYield {
                    throw SmartInboxBatchRunnerError.yieldRequested
                }
                throw failure.underlying
            case .yield:
                do {
                    try Task.checkCancellation()
                    guard try store.renewSmartInboxLease(id: job.id, leaseToken: leaseToken) else {
                        throw SmartInboxBatchRunnerError.yieldRequested
                    }
                    let shouldYield = try yieldSmartInboxIfNeeded(job: job, leaseToken: leaseToken, actor: actor)
                    try Task.checkCancellation()
                    if shouldYield {
                        throw SmartInboxBatchRunnerError.yieldRequested
                    }
                    try store.clearSmartInboxPreemptionProgress(id: job.id, leaseToken: leaseToken)
                } catch is CancellationError {
                    throw CancellationError()
                } catch let error as SmartInboxBatchRunnerError {
                    throw error
                } catch {
                    throw SmartInboxSchedulerControlError(error)
                }
            }
        }
    }

    private func updateAIProgress(
        jobID: String,
        leaseToken: String,
        phase: String,
        label: String
    ) {
        try? store.updateJobProgress(
            id: jobID,
            leaseToken: leaseToken,
            progress: .init(phase: phase, label: label)
        )
    }

    /// An approved send the core didn't decide: a Node-backed account's, or one whose intent is
    /// already journaled, goes through the mail-intent router (to the Node, or directly in
    /// fallback). A Direct account's needs the core; without it nothing is sent.
    private func handOffApprovedSend(
        input: PlainpostApprovalDecisionInput,
        jobID: String,
        deliveryAdmitted: inout Bool
    ) async throws {
        let request = try store.sendRequest(id: input.requestID)
        let draft = try store.draft(id: request.draftID)
        let account = store.accounts.first(where: { $0.id == draft.accountID })
            ?? (requireExplicitDirectSource ? nil : store.accounts.first(where: { $0.email == draft.from }))
        guard let account else {
            throw PlainpostError.validationFailed("No configured account matches this draft.")
        }
        // A source read error propagates as itself, so the job retries.
        let journaled = try request.deliveryOperationID.map { try store.mailIntent(operationID: $0) != nil } ?? false
        let nodeBacked = try store.mailSource(accountID: account.id).kind == .nodeBacked
        guard journaled || nodeBacked else { throw Self.mailRunsInCore }
        guard let nodeModeApprovedSendHandoff else { throw NodeModeApprovedSendUnroutable() }
        deliveryAdmitted = true
        try await nodeModeApprovedSendHandoff(
            NodeModeApprovedSend(jobID: jobID, requestID: request.id, actorID: input.actorID)
        )
    }

    private func denySend(input: PlainpostApprovalDecisionInput) throws {
        _ = try store.updateSendRequest(
            id: input.requestID,
            status: .denied,
            approvedBy: input.actorID,
            approvedDraftHash: nil
        )
    }

    private func saveAIArtifact<T: Encodable>(
        id: String,
        kind: String,
        recordID: String,
        jobID: String,
        value: T
    ) throws {
        let data = try JSONEncoder().encode(value)
        try store.saveDurableOperationArtifact(
            DurableOperationArtifact(
                id: id,
                kind: kind,
                recordID: recordID,
                payloadJSON: String(decoding: data, as: UTF8.self)
            ),
            forJobID: jobID
        )
    }

    private func decode<T: Decodable>(_ type: T.Type, from json: String) throws -> T {
        try JSONDecoder().decode(type, from: Data(json.utf8))
    }

    /// The same rule `ApprovalSMTPService` applies to the send request.
    private static func isDeliveryAmbiguous(_ error: Error) -> Bool {
        SMTPDeliveryAmbiguity.isAmbiguous(error)
    }
}

private final class SmartInboxProviderResolutionCache: @unchecked Sendable {
    private let lock = NSRecursiveLock()
    private var providers: [String: any AIProvider] = [:]
    private var resolvingDiscriminators = Set<String>()

    func resolve(
        discriminator: String,
        using resolver: () throws -> any AIProvider
    ) throws -> any AIProvider {
        try lock.withLock {
            if let provider = providers[discriminator] {
                return provider
            }
            guard resolvingDiscriminators.insert(discriminator).inserted else {
                throw PlainpostError.validationFailed(
                    "Smart Inbox provider resolution cannot re-enter."
                )
            }
            defer { resolvingDiscriminators.remove(discriminator) }
            let provider = try resolver()
            if provider.capabilities.runsLocally {
                providers[discriminator] = provider
            }
            return provider
        }
    }
}

private extension PlainpostAIOperationKind {
    var activityTitle: String {
        switch self {
        case .summarizeThread: "Summarizing thread"
        case .summarizeMessage: "Summarizing message"
        case .translateMessage: "Translating message"
        case .answerThreadQuestion: "Answering thread question"
        case .answerMailboxQuestion: "Searching and answering mail"
        case .draftReply: "Drafting reply"
        case .rewriteDraft: "Rewriting draft"
        case .classifyMessage: "Classifying message"
        case .recategorizeInbox: "Organizing Smart Inbox"
        case .learnWritingStyle: "Learning your writing style"
        case .autoDraft: "Writing an Auto Draft"
        }
    }
}

private enum RuntimeExecutionKey: Equatable, Sendable {
    case syncAccount(String)
    case exclusive
}

private actor RuntimeExecutionGate {
    private struct Waiter {
        let id: UUID
        let key: RuntimeExecutionKey
        let continuation: CheckedContinuation<Void, Error>
    }

    private var activeSyncAccounts = Set<String>()
    private var exclusiveIsActive = false
    private var waiters: [Waiter] = []

    func acquire(_ key: RuntimeExecutionKey) async throws {
        let id = UUID()
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                guard !Task.isCancelled else {
                    continuation.resume(throwing: CancellationError())
                    return
                }
                if canAcquire(key), !hasWaitingExclusive {
                    markAcquired(key)
                    continuation.resume()
                } else {
                    waiters.append(Waiter(id: id, key: key, continuation: continuation))
                }
            }
        } onCancel: {
            Task { await self.cancelWaiter(id) }
        }
        // Grant may win the actor race with cancellation. In that case this
        // acquire owns the permit and must return it before throwing.
        if Task.isCancelled {
            release(key)
            throw CancellationError()
        }
    }

    private func cancelWaiter(_ id: UUID) {
        guard let index = waiters.firstIndex(where: { $0.id == id }) else { return }
        let waiter = waiters.remove(at: index)
        waiter.continuation.resume(throwing: CancellationError())
        resumeEligibleWaiters()
    }

    func release(_ key: RuntimeExecutionKey) {
        switch key {
        case .syncAccount(let accountID):
            activeSyncAccounts.remove(accountID)
        case .exclusive:
            exclusiveIsActive = false
        }
        resumeEligibleWaiters()
    }

    private var hasWaitingExclusive: Bool {
        waiters.contains { $0.key == .exclusive }
    }

    private func canAcquire(_ key: RuntimeExecutionKey) -> Bool {
        switch key {
        case .syncAccount(let accountID):
            return !exclusiveIsActive && !activeSyncAccounts.contains(accountID)
        case .exclusive:
            return !exclusiveIsActive && activeSyncAccounts.isEmpty
        }
    }

    private func markAcquired(_ key: RuntimeExecutionKey) {
        switch key {
        case .syncAccount(let accountID):
            activeSyncAccounts.insert(accountID)
        case .exclusive:
            exclusiveIsActive = true
        }
    }

    private func resumeEligibleWaiters() {
        while let waiter = waiters.first, canAcquire(waiter.key) {
            waiters.removeFirst()
            markAcquired(waiter.key)
            waiter.continuation.resume()
            if waiter.key == .exclusive { return }
        }
    }
}
