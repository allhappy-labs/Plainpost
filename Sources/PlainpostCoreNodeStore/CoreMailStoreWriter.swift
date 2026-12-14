import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostOperations
import PlainpostProtocolTypes
import Synchronization

/// `CoreMailStoreWriting` on a writer core (P4-f1b): drafts, send-request decisions, the AI writes and user
/// labels as core commands. The core's refusals become the errors `SQLiteMailStore`'s own writes throw, so
/// callers see no difference.
///
/// It speaks to the core through `PlainpostCoreClient` (P4-f2): the process's own writer core (the iPhone, the
/// Mac service), or, in the Mac app, the service's writer core over XPC (`CoreServiceClient`).
public struct CoreMailStoreWriter: CoreMailStoreWriting {
    public let core: any PlainpostCoreClient

    public init(core: PlainpostCore) {
        self.core = core
    }

    public init(client: any PlainpostCoreClient) {
        self.core = client
    }

    /// Installs a writer on `core` for its own file, so every store attaching that file writes
    /// the moved tables through it.
    public static func install(on core: PlainpostCore) {
        CoreMailStoreWriters.install(CoreMailStoreWriter(core: core), forCoreFile: coreFile(of: core))
    }

    /// Removes the writer `install(on: core)` installed, and only that one: a writer another core
    /// (or the app's XPC client) installed for the same file since stays.
    public static func uninstall(from core: PlainpostCore) {
        CoreMailStoreWriters.uninstall(forCoreFile: coreFile(of: core)) { installed in
            guard let installed = installed as? CoreMailStoreWriter else { return false }
            return (installed.core as AnyObject) === core
        }
    }

    /// Installs a writer over `client` for the core file at `coreFile`: the Mac app's, over XPC to the service's
    /// writer core, for the file its stores attach (`<core directory>/core-mail.sqlite`).
    public static func install(client: any PlainpostCoreClient, forCoreFile coreFile: URL) {
        CoreMailStoreWriters.install(CoreMailStoreWriter(client: client), forCoreFile: coreFile)
    }

    public static func uninstall(forCoreFile coreFile: URL) {
        CoreMailStoreWriters.uninstall(forCoreFile: coreFile)
    }

    static func coreFile(of core: PlainpostCore) -> URL {
        coreFile(inDirectory: core.configuration.dataDirectory)
    }

    /// `<directory>/core-mail.sqlite`, the file a core in `directory` writes.
    public static func coreFile(inDirectory directory: URL) -> URL {
        directory.appendingPathComponent("core-mail.sqlite")
    }

    public func saveDraft(_ draft: Draft, expectedHash: String?, expectedSourceGeneration: Int64?) throws -> String {
        try saveDraft(draft, expectedHash: expectedHash, expectedSourceGeneration: expectedSourceGeneration,
                      revision: DraftRevisionCheck()).contentHash
    }

    /// A revision refusal throws `DraftRevisionConflict` (`CoreNodeStoreCall.call`); keep my version is
    /// `PlainpostCore.keepMyDraftVersion`'s save (`serverBase`) with this writer's source fence.
    public func saveDraft(
        _ draft: Draft, expectedHash: String?, expectedSourceGeneration: Int64?, revision: DraftRevisionCheck
    ) throws -> DraftSaveOutcome {
        guard case .draftSaved(let saved) = try fenced(.saveDraft(.init(
            draft: PlainpostCore.record(draft), expectedHash: expectedHash,
            expectedSourceGeneration: expectedSourceGeneration.map { Int($0) },
            baseRevision: revision.baseRevision.map { Int($0) }, serverBase: revision.serverBase.map { Int($0) },
            sendLaterJobID: revision.sendLaterJobID
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return DraftSaveOutcome(contentHash: saved.contentHash, revision: saved.revision.map { Int64($0) })
    }

    public func deleteDraft(_ id: DraftID, expectedHash: String?) throws {
        try mapped { try core.deleteDraft(id, expectedHash: expectedHash) }
    }

    public func denySend(requestID: SendRequestID, actorID: String) throws {
        try mapped { try core.denySend(requestID: requestID.rawValue, actorID: actorID) }
    }

    public func cancelSendRequest(requestID: SendRequestID, actorID: String) throws {
        try mapped { try core.cancelSendRequest(requestID: requestID.rawValue, actorID: actorID) }
    }

    public func claimRoutedSend(
        requestID: SendRequestID, actorID: String, currentDraftHash: String, deliveryOperationID: String
    ) throws {
        try mapped {
            try core.claimRoutedSend(
                requestID: requestID.rawValue, actorID: actorID, currentDraftHash: currentDraftHash,
                deliveryOperationID: deliveryOperationID
            )
        }
    }

    public func settleRoutedSend(requestID: SendRequestID, to status: SendRequestStatus, deliveryOperationID: String?) throws -> Bool {
        let coreStatus: CoreAPIV1.SettleRoutedSendStatus
        switch status {
        case .sent: coreStatus = .sent
        case .failed: coreStatus = .failed
        case .deliveryUncertain: coreStatus = .deliveryUncertain
        default: throw PlainpostError.validationFailed("The send request is no longer eligible for this transition.")
        }
        return try mapped {
            try core.settleRoutedSend(requestID: requestID.rawValue, status: coreStatus, deliveryOperationID: deliveryOperationID)
        }
    }

    public func deliverApprovedSend(requestID: SendRequestID, actorID: String, sentMailbox: String?) async throws -> CoreApprovedDelivery {
        do {
            let sent = try await core.deliverApprovedSend(.init(
                requestID: requestID.rawValue, actorID: actorID,
                sentMailbox: sentMailbox?.isEmpty == false ? sentMailbox : nil))
            return CoreApprovedDelivery(messageID: sent.messageID, remoteSentCopyAppended: sent.remoteSentCopyAppended)
        } catch {
            throw Self.storeError(error)
        }
    }

    public func setClassification(
        messageID: MessageID, category: String, priority: String?, requiresAction: Bool?, confidence: Double?
    ) throws -> Bool {
        try mapped {
            try core.setClassification(messageID: messageID, category: category, priority: priority,
                                       requiresAction: requiresAction, confidence: confidence)
        }
    }

    public func setClassifications(_ items: [CoreAPIV1.ClassificationItem]) throws -> [MessageID] {
        try mapped { try core.setClassifications(items) }
    }

    public func setAILabels(messageID: MessageID, labelIDs: [String]) throws -> [String] {
        try mapped { try core.setAILabels(messageID: messageID, labelIDs: labelIDs) }
    }

    public func markAutoDone(messageID: MessageID, labelID: String, accountID: AccountID) throws -> Bool {
        try mapped { try core.markAutoDone(messageID: messageID, labelID: labelID, accountID: accountID) }
    }

    public func setAutoDoneHost(_ host: CoreAPIV1.SetAutoDoneHost) throws {
        guard case .accepted = try mapped({ try core.coreCall(.setAutoDoneHost(host)) }) else {
            throw CoreNodeStoreError.unexpectedResult
        }
    }

    public func armSendAndDone(_ arm: CoreAPIV1.ArmSendAndDone) throws {
        guard case .accepted = try mapped({ try core.coreCall(.armSendAndDone(arm)) }) else {
            throw CoreNodeStoreError.unexpectedResult
        }
    }

    public func autoDoneIsFailing() throws -> Bool {
        guard case .autoDoneStatusResult(let status) = try mapped({ try core.coreCall(.autoDoneStatus(.init())) }) else {
            throw CoreNodeStoreError.unexpectedResult
        }
        return status.failing
    }

    public func setMessageLabel(messageID: MessageID, labelID: String, add: Bool, expectedSource: CoreExpectedSource?) throws {
        guard case .accepted = try fenced(.setMessageLabel(.init(
            messageID: messageID.rawValue, labelID: labelID, add: add, expectedSource: Self.expected(expectedSource)
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    // MARK: Labels and rules (P4-f1b)

    public func writeMailLabels(_ ops: [CoreMailLabelOp], expectedSource: CoreExpectedSource?) throws {
        guard case .accepted = try fenced(.mailLabelWrite(.init(ops: ops.map(Self.op), expectedSource: Self.expected(expectedSource))))
        else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func recordRuleActions(_ request: CoreRuleActionsRequest) throws -> CoreRecordedRuleActions {
        guard case .ruleActionsRecorded(let recorded) = try fenced(.recordRuleActions(.init(
            messageID: request.messageID.rawValue, accountID: request.accountID.rawValue,
            actions: request.actions.map { CoreAPIV1.MailRuleAction(rawValue: $0.rawValue) }
                .sorted { $0.rawValue < $1.rawValue },
            sourceRuleIDs: request.sourceRuleIDs, junkAvailable: request.junkAvailable,
            availableAt: request.availableAt?.timeIntervalSince1970,
            expectedSourceGeneration: request.expectedSourceGeneration.map { Int($0) }
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return CoreRecordedRuleActions(
            records: recorded.records.compactMap { record in
                MailRuleAction(rawValue: record.action.rawValue).map { ($0, record.jobIDs) }
            },
            junkMissing: recorded.junkMissing)
    }

    // MARK: Apply to Existing (#82)

    /// The run calls on this writer's core (the Mac app's over the service channel), their refusals mapped as
    /// every write's.
    private var ruleRunCalls: CoreMailRuleRunCalls {
        let core = core
        return CoreMailRuleRunCalls { request in
            do { return try core.coreCall(request) } catch { throw Self.storeError(error) }
        }
    }

    public func applyRuleToExisting(
        _ rule: CoreAPIV1.MailRuleRecord, nodeAccounts: Bool, availableAt: Date?
    ) throws -> CoreAPIV1.MailRuleRunResult {
        try ruleRunCalls.applyRuleToExisting(rule, nodeAccounts: nodeAccounts, availableAt: availableAt)
    }

    public func cancelRuleRun(runID: String, now: Date?) throws -> CoreAPIV1.MailRuleRunCancelled {
        try ruleRunCalls.cancelRuleRun(runID: runID, now: now)
    }

    public func importMailRuleRuns(_ runs: [CoreAPIV1.MailRuleRunImport]) throws -> [Bool] {
        try ruleRunCalls.importMailRuleRuns(runs)
    }

    static func op(_ op: CoreMailLabelOp) -> CoreAPIV1.MailLabelOp {
        switch op {
        case .upsert(let label):
            .upsertMailLabel(.init(label: .init(
                id: label.id, title: label.title, normalizedTitle: label.normalizedTitle, description: label.description,
                smartInboxEnabled: label.isSmartInboxEnabled, autoDone: label.autoDone,
                scopeAccountID: label.scope.accountID?.rawValue, createdAt: label.createdAt.timeIntervalSince1970,
                updatedAt: label.updatedAt.timeIntervalSince1970)))
        case .delete(let labelID):
            .deleteMailLabel(.init(labelID: labelID))
        case .merge(let from, let into):
            .mergeMailLabel(.init(fromLabelID: from, intoLabelID: into))
        case .dropRuleLabels(let ruleID, let labelIDs):
            .dropRuleLabels(.init(ruleID: ruleID, labelIDs: labelIDs))
        case .replaceRuleLabels(let ruleID, let messageID, let labelIDs):
            .replaceRuleLabels(.init(ruleID: ruleID, messageID: messageID.rawValue, labelIDs: labelIDs))
        }
    }

    // MARK: Accounts (P4-f1b)

    public func cacheAccountSetup(accountID: AccountID, inbox: Mailbox, directSource: Bool) throws {
        guard case .cacheAccountSetupResult = try journal(.cacheAccountSetup(.init(
            accountID: accountID.rawValue,
            inbox: .init(id: inbox.id.rawValue, name: inbox.name, path: inbox.path, specialUse: inbox.specialUse),
            directSource: directSource
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func saveSyncPreferences(_ preferences: MailSyncPreferences) throws {
        guard case .saveSyncPreferencesResult = try journal(.saveSyncPreferences(.init(
            accountID: preferences.accountID.rawValue, downloadCompleteHistory: preferences.downloadCompleteHistory,
            recentMessageLimit: preferences.recentMessageLimit, realTimeMonitoringEnabled: preferences.realTimeMonitoringEnabled,
            keepDays: preferences.keepDays
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func saveMailboxSyncPreference(_ preference: MailboxSyncPreference) throws {
        let mode: CoreAPIV1.SaveMailboxSyncPreferenceMode = switch preference.mode {
        case .off: .off
        case .recent: .recent
        case .complete: .complete
        }
        guard case .saveMailboxSyncPreferenceResult = try journal(.saveMailboxSyncPreference(.init(
            accountID: preference.accountID.rawValue, mailboxPath: preference.mailboxPath, mode: mode
        ))) else { throw CoreNodeStoreError.unexpectedResult }
    }

    public func purgeAccountMail(
        accountID: AccountID, expectedDirectSourceGeneration: Int64?, expectedNodeSourceGeneration: Int64?
    ) throws -> CoreAccountMailPurge {
        guard case .purgeAccountMailResult(let result) = try journal(.purgeAccountMail(.init(
            accountID: accountID.rawValue,
            expectedDirectGeneration: expectedDirectSourceGeneration.map(Int.init),
            expectedNodeGeneration: expectedNodeSourceGeneration.map(Int.init)
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return CoreAccountMailPurge(
            removedMessageIDs: result.removedMessageIDs.map { MessageID($0) },
            preservedMessageIDs: result.preservedMessageIDs.map { MessageID($0) },
            draftIDs: result.draftIDs.map { DraftID($0) }, labelIDs: result.labelIDs
        )
    }

    // MARK: Account registry (CR-6)

    public func addAccount(_ request: CoreAPIV1.AddAccount) async throws -> CoreAPIV1.AccountAdded {
        let core = core
        let accountID = AccountID.stableAccountID(
            email: EmailAddress(request.profile.email),
            scope: request.profile.scope.flatMap(MailAccountIDScope.init(rawValue:)) ?? .personal
        ).rawValue
        return try await CoreAccountsChangedWaiters.run(on: core, accountID: accountID, changed: { $0.outcome == .added }) {
            guard case .accountAdded(let added) = try await core.coreSubmitReportingProviderFailure(.addAccount(request)) else {
                throw CoreNodeStoreError.unexpectedResult
            }
            return added
        }
    }

    public func updateAccount(_ request: CoreAPIV1.UpdateAccount) async throws {
        let core = core
        try await CoreAccountsChangedWaiters.run(on: core, accountID: request.accountID) {
            guard case .accepted = try await core.coreSubmitReportingProviderFailure(.updateAccount(request)) else {
                throw CoreNodeStoreError.unexpectedResult
            }
        }
    }

    public func deleteAccount(accountID: AccountID) async throws -> CoreAccountMailPurge {
        let core = core
        let deleted = try await CoreAccountsChangedWaiters.run(on: core, accountID: accountID.rawValue) {
            do {
                guard case .accountDeleted(let deleted) = try await core.coreSubmit(.deleteAccount(.init(accountID: accountID.rawValue))) else {
                    throw CoreNodeStoreError.unexpectedResult
                }
                return deleted.purge
            } catch PlainpostCore.CoreError.failed(code: .unknownAccount, _) {
                // Deleted already (a repeat after the core's part finished): nothing more was purged.
                return CoreAPIV1.PurgeAccountMailResult(removedMessageIDs: [], preservedMessageIDs: [], draftIDs: [], labelIDs: [])
            }
        }
        return CoreAccountMailPurge(
            removedMessageIDs: deleted.removedMessageIDs.map { MessageID($0) },
            preservedMessageIDs: deleted.preservedMessageIDs.map { MessageID($0) },
            draftIDs: deleted.draftIDs.map { DraftID($0) }, labelIDs: deleted.labelIDs
        )
    }

    #if DEBUG
    /// Test and fixture seeding (CR-6) on a writer core: `RegisterAccount` writes the registry row (with the secret
    /// refs `AddAccount` derives), then `UpdateAccount` names it and its Sent folder. Checks no server.
    public func seedRegistryAccount(
        _ account: Account, authentication: AccountAuthenticationMethod, state: AccountAuthenticationState
    ) throws {
        // The Mac app's writer over XPC may not register (the service refuses `RegisterAccount`, CR-6): a test seeds
        // the service core's registry itself (`CoreTestRegistry.register`).
        guard core is PlainpostCore else {
            throw PlainpostError.validationFailed("Seed the registry on the writer core itself, not over the service channel.")
        }
        let id = account.id
        let refs: CoreAPIV1.AccountSecretRefs = switch authentication {
        case .password: .init(imapPassword: PlainpostCore.secretRef(id, .imapPassword),
                              smtpPassword: PlainpostCore.secretRef(id, .smtpPassword))
        case .googleOAuth: .init(refreshToken: PlainpostCore.secretRef(id, .googleRefreshToken))
        case .microsoftOAuth: .init(refreshToken: PlainpostCore.secretRef(id, .microsoftRefreshToken))
        }
        let imapPort = account.imapPort == 0 ? 993 : Int(account.imapPort)
        let smtpPort = (1...65535).contains(account.smtpPort) ? account.smtpPort : 465
        let registration = CoreAPIV1.RegisterAccount(
            accountID: id.rawValue, email: account.email.rawValue,
            username: account.username.isEmpty ? account.email.rawValue : account.username,
            servers: .init(
                imap: .init(host: account.imapHost.isEmpty ? "imap.invalid" : account.imapHost, port: imapPort,
                            security: SQLiteMailStore.seedIMAPSecurity(host: account.imapHost, port: imapPort)),
                smtp: .init(host: account.smtpHost.isEmpty ? "smtp.invalid" : account.smtpHost, port: smtpPort,
                            security: SQLiteMailStore.seedSMTPSecurity(host: account.smtpHost, port: smtpPort))),
            authKind: authentication.registryKind, secretRefs: refs,
            oauthClient: authentication == .password ? nil : .init(clientID: "plainpost-fixture")
        )
        guard case .accepted = try core.coreCall(.registerAccount(registration)) else {
            throw CoreNodeStoreError.unexpectedResult
        }
        let core = core
        let update = CoreAPIV1.UpdateAccount(
            accountID: id.rawValue, displayName: account.displayName,
            sentMailbox: account.sentMailbox == "Sent" ? "" : account.sentMailbox)
        try Self.waitForSeeding { _ = try await core.coreSubmit(.updateAccount(update)) }
        _ = state
    }

    /// Seeding's one wait on a submit from synchronous code (DEBUG fixtures and tests only).
    private static func waitForSeeding(_ work: @escaping @Sendable () async throws -> Void) throws {
        let semaphore = DispatchSemaphore(value: 0)
        let failure = Mutex<(any Error)?>(nil)
        Task.detached {
            do { try await work() } catch { failure.withLock { $0 = error } }
            semaphore.signal()
        }
        semaphore.wait()
        if let error = failure.withLock({ $0 }) { throw error }
    }
    #endif

    /// The definitions go to the same core, as raw envelopes (`SQLiteMailStore.writeDefinitions`; P6-u3).
    public var definitionsTransport: (@Sendable (Data) throws -> Data)? {
        let core = core
        return { try core.coreCallRaw($0) }
    }

    public func syncCoreUserRecords(
        nodeAccountID: String, force: Bool, kinds: [CoreAPIV1.UserRecordKindSetting]
    ) async throws -> CoreAPIV1.UserRecordSyncResult {
        if !kinds.isEmpty {
            guard case .setUserRecordKindsResult = try core.coreCall(.setUserRecordKinds(.init(kinds: kinds))) else {
                throw CoreNodeStoreError.unexpectedResult
            }
        }
        guard case .userRecordSyncResult(let result) = try await core.coreSubmit(.userRecordSync(.init(
            nodeAccountID: nodeAccountID, force: force
        ))) else { throw CoreNodeStoreError.unexpectedResult }
        return result
    }

    public func downloadAttachments(_ request: CoreAPIV1.DownloadAttachments) async throws -> CoreAPIV1.DownloadAttachmentsResult {
        guard case .downloadAttachmentsResult(let result) = try await core.coreSubmit(.downloadAttachments(request)) else {
            throw CoreNodeStoreError.unexpectedResult
        }
        return result
    }

    public func loadOlderMail(_ request: CoreAPIV1.LoadOlderMail) async throws -> CoreAPIV1.LoadOlderMailResult {
        guard case .loadOlderMailResult(let result) = try await core.coreSubmit(.loadOlderMail(request)) else {
            throw CoreNodeStoreError.unexpectedResult
        }
        return result
    }

    public func nodeSearch(_ request: CoreAPIV1.NodeSearch) async throws -> CoreAPIV1.NodeSearchResult {
        guard case .nodeSearchResult(let result) = try await core.coreSubmit(.nodeSearch(request)) else {
            throw CoreNodeStoreError.unexpectedResult
        }
        return result
    }

    public func scheduleJob(_ request: CoreAPIV1.ScheduleJob) async throws -> CoreAPIV1.ScheduleJobResult {
        let answer: CoreAPIV1.Result
        do {
            answer = try await core.coreSubmit(.scheduleJob(request))
        } catch {
            // A refusal as the store's error (a snooze's message not stored: `notFound`; its time passed or too
            // long: `validationFailed`), so the app's shared models, which don't link the bridge, can tell them.
            throw Self.storeError(error)
        }
        guard case .scheduleJobResult(let result) = answer else { throw CoreNodeStoreError.unexpectedResult }
        return result
    }

    public func cancelJob(jobID: String) async throws -> CoreAPIV1.CancelJobResult {
        guard case .cancelJobResult(let result) = try await core.coreSubmit(.cancelJob(.init(jobID: jobID))) else {
            throw CoreNodeStoreError.unexpectedResult
        }
        return result
    }

    public func scheduledMailRequest(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        switch request {
        case .scheduleMail, .updateScheduledMail, .cancelScheduledMail, .scheduledMail:
            do {
                return try await core.coreSubmit(request)
            } catch PlainpostCore.CoreError.failed(.invalidRequest, let message) {
                // A definite refusal (a target missing what its kind needs, a payload too large): nothing was sent.
                throw PlainpostError.validationFailed(message)
            } catch {
                // The core's other refusals as the store's errors; a transport failure as it is (it may have landed).
                throw Self.storeError(error)
            }
        default:
            throw CoreNodeStoreError.unexpectedResult
        }
    }

    /// One account store op on the core (`AccountStoreWrite`): a refusal throws its Swift store error.
    private func journal(_ op: CoreAPIV1.AccountStoreOp) throws -> CoreAPIV1.JournalOpResult {
        let core = core
        guard case .journalIntentResult(let batch) = try CoreNodeStoreCall.call(
            CoreNodeStoreCall.accountStoreWrite([op]), transport: { try core.coreCallRaw($0) }
        ), batch.results.count == 1 else { throw CoreNodeStoreError.unexpectedResult }
        return batch.results[0]
    }

    private func mapped<T>(_ body: () throws -> T) throws -> T {
        do { return try body() } catch { throw Self.storeError(error) }
    }

    /// A write that may carry a source fence (P6-e): the core's `generationConflict` refusal (a source flip since
    /// the caller's `MailSources` read) is `NodeMailModeStoreError.generationConflict`, as the attach fences
    /// threw; every other refusal maps as `mapped`.
    private func fenced(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        let core = core
        return try mapped { try CoreNodeStoreCall.call(request, transport: { try core.coreCallRaw($0) }) }
    }

    static func expected(_ source: CoreExpectedSource?) -> CoreAPIV1.ExpectedMailSource? {
        source.map { .init(accountID: $0.accountID.rawValue, generation: Int($0.generation)) }
    }

    /// A core refusal as the error the Swift store throws for it.
    static func storeError(_ error: Error) -> Error {
        guard case PlainpostCore.CoreError.failed(let code, let message) = error else { return error }
        switch code {
        case .notFound: return PlainpostError.notFound(message)
        case .draftConflict: return DraftOptimisticUpdateError.conflict
        case .mailRefused, .storeRefused: return PlainpostError.validationFailed(message)
        case .forbidden: return PlainpostError.permissionDenied(message)
        // STO-5: the writer stopped writing to a damaged file; the app offers Reset Mail Storage.
        case .storeCorrupt: return MailStorageDamaged(detail: message)
        default: return error
        }
    }
}
