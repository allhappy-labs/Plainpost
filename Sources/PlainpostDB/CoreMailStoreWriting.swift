import Foundation
import PlainpostCore
import PlainpostOperations
import PlainpostProtocolTypes

/// The device writes into the moved tables that aren't Node mail mode's (phase 4 plan, decisions 6
/// and 17; P4-f1b): drafts, send-request decisions, the AI results the list shows, user labels on
/// a message. Implemented over the Go writer core by `CoreMailStoreWriter` (PlainpostCoreNodeStore).
///
/// `SQLiteMailStore`'s own write methods route through it (`coreMailWriter`), so every caller,
/// shared or per platform, writes through the core once the process installed a writer for the
/// core file its store attaches (`CoreMailStoreWriters.install`). The iPhone installs its writer
/// core's at launch (`IOSCoreMailEngine`); the Mac keeps its Swift writes until P4-f2 installs the
/// service's. Without one (the Mac today, and tests that don't install one) the store writes the
/// moved tables itself, over the transitional read-write attach (P4-f0).
/// The core's account registry calls (core-account-registry CR-6), which every core writer takes: `AddAccount`,
/// `UpdateAccount`, `DeleteAccount`. Account setup and the settings reach them through the store
/// (`SQLiteMailStore.accountRegistry`).
public protocol AccountRegistryWriting: Sendable {
    /// `AddAccount`: the core checks the servers, puts the credentials into the vault once and writes the registry
    /// row, its Direct source and the INBOX, then emits `AccountsChanged`, which this waits for (in a process whose
    /// engine reads the core's events). Answers the core's `AccountAdded`.
    func addAccount(_ request: CoreAPIV1.AddAccount) async throws -> CoreAPIV1.AccountAdded
    /// `UpdateAccount`: display name, Sent folder, servers or new credentials (Sign In Again), checked first.
    func updateAccount(_ request: CoreAPIV1.UpdateAccount) async throws
    /// `DeleteAccount`: records the deletion, purges the mail, erases the calendar, deletes the secrets and the
    /// registry row, emits `AccountsChanged`. Account deletion's core step, after the fenced purge and before the
    /// Swift rows go; an account the core no longer has (a repeat) answers its purge as empty.
    func deleteAccount(accountID: AccountID) async throws -> CoreAccountMailPurge
}

public protocol CoreMailStoreWriting: AccountRegistryWriting, CoreMailRuleRunWriting {
    /// `SaveDraft`: the draft as given (the owner fence is the core's); answers its content hash. With
    /// `expectedSourceGeneration` the core saves it only while the draft's account is at that source generation
    /// (P6-e; else `NodeMailModeStoreError.generationConflict`, nothing saved).
    @discardableResult
    func saveDraft(_ draft: Draft, expectedHash: String?, expectedSourceGeneration: Int64?) throws -> String
    /// `SaveDraft` with the draft's revision checks (#37): `revision.baseRevision` the stored draft must be at (else
    /// `DraftRevisionConflict` local, nothing saved), `revision.serverBase` keep my version after a server or Node
    /// conflict. Answers the saved hash and revision.
    @discardableResult
    func saveDraft(
        _ draft: Draft, expectedHash: String?, expectedSourceGeneration: Int64?, revision: DraftRevisionCheck
    ) throws -> DraftSaveOutcome
    /// `DeleteDraft` (and its server copy's erase): `notFound`, `DraftOptimisticUpdateError.conflict`.
    func deleteDraft(_ id: DraftID, expectedHash: String?) throws
    /// `RequestSend` (P4-f2): a draft's pending send request; answers its ID.
    func requestSend(draftID: DraftID, actor: Actor, reason: String?) throws -> SendRequestID
    /// `DenySend`.
    func denySend(requestID: SendRequestID, actorID: String) throws
    /// `CancelSendRequest` (P4-f2): a pending request becomes cancelled; the audit row is the caller's.
    func cancelSendRequest(requestID: SendRequestID, actorID: String) throws
    /// `ClaimRoutedSend` (P4-f3): a Sync Node account's approved send, which the mail-intent router sends,
    /// becomes sending under `deliveryOperationID` (approved by `actorID` first when pending).
    func claimRoutedSend(requestID: SendRequestID, actorID: String, currentDraftHash: String, deliveryOperationID: String) throws
    /// `SettleRoutedSend` (P4-f3): the request of a routed approved send settles (`sent`, `failed` or
    /// `deliveryUncertain`); with `deliveryOperationID` only that claim's. Answers whether it moved.
    func settleRoutedSend(requestID: SendRequestID, to status: SendRequestStatus, deliveryOperationID: String?) throws -> Bool
    /// `DeliverApprovedSend`: approves and delivers a pending send request.
    func deliverApprovedSend(requestID: SendRequestID, actorID: String, sentMailbox: String?) async throws -> CoreApprovedDelivery
    /// `SetClassification`: `priority` nil writes the category only.
    @discardableResult
    func setClassification(
        messageID: MessageID, category: String, priority: String?, requiresAction: Bool?, confidence: Double?
    ) throws -> Bool
    /// `SetClassifications`: many classifications in one transaction (at most 500); answers the applied message IDs.
    @discardableResult
    func setClassifications(_ items: [CoreAPIV1.ClassificationItem]) throws -> [MessageID]
    /// `SetAILabels`: answers the label IDs kept.
    @discardableResult
    func setAILabels(messageID: MessageID, labelIDs: [String]) throws -> [String]
    /// `MarkAutoDone`.
    @discardableResult
    func markAutoDone(messageID: MessageID, labelID: String, accountID: AccountID) throws -> Bool
    /// `SetAutoDoneHost`: what only the app knows for the core's Auto Done (the AI switch, the conversations held).
    func setAutoDoneHost(_ host: CoreAPIV1.SetAutoDoneHost) throws
    /// `AutoDoneStatus`: whether an archive Auto Done couldn't make waits for its retry.
    func autoDoneIsFailing() throws -> Bool
    /// `ArmSendAndDone`: the core marks the conversation Done once these sends went out (docs/plans/
    /// 2026-11-29-parity-core-design.md).
    func armSendAndDone(_ arm: CoreAPIV1.ArmSendAndDone) throws
    /// `SetMessageLabel`: the user's own label added to or removed from a message; with `expectedSource` only while
    /// that account is at that source generation (P6-e; else `generationConflict`).
    func setMessageLabel(messageID: MessageID, labelID: String, add: Bool, expectedSource: CoreExpectedSource?) throws

    // MARK: Labels and rules (P4-f1b)

    /// `MailLabelWrite`: the ops in one core transaction, in order (`CoreMailLabelOp`); with `expectedSource` only
    /// while that account is at that source generation (P6-e; else `generationConflict`, nothing written).
    func writeMailLabels(_ ops: [CoreMailLabelOp], expectedSource: CoreExpectedSource?) throws
    /// `RecordRuleActions`: a message's held rule actions and the core jobs that carry them out.
    func recordRuleActions(_ request: CoreRuleActionsRequest) throws -> CoreRecordedRuleActions

    // MARK: Accounts (P4-f1b)

    /// `CacheAccountSetup`: a seeded account's inbox and, with `directSource`, its Direct source at generation 1
    /// (test and fixture seeding; production's `AddAccount` writes them with the registry row).
    func cacheAccountSetup(accountID: AccountID, inbox: Mailbox, directSource: Bool) throws
    /// `SaveSyncPreferences`.
    func saveSyncPreferences(_ preferences: MailSyncPreferences) throws
    /// `SaveMailboxSyncPreference`.
    func saveMailboxSyncPreference(_ preference: MailboxSyncPreference) throws
    /// `PurgeAccountMail`: account deletion's moved-table part, before the Swift part. A source
    /// changed since the caller read its generation throws `NodeMailModeStoreError.generationConflict`.
    func purgeAccountMail(
        accountID: AccountID, expectedDirectSourceGeneration: Int64?, expectedNodeSourceGeneration: Int64?
    ) throws -> CoreAccountMailPurge
    #if DEBUG
    /// Test and fixture seeding (CR-6): the account's registry row as `AddAccount` writes it, checking nothing.
    func seedRegistryAccount(_ account: Account, authentication: AccountAuthenticationMethod, state: AccountAuthenticationState) throws
    #endif

    // MARK: Definitions (P6-u3)

    /// The writer core's call transport for the definitions (`DefinitionWrite`, `ImportUserRecords`; phase 6 plan,
    /// decision 14): core-api-v1 request envelopes in, response envelopes out, as `SQLiteMailStore.writeDefinitions`
    /// sends them. Nil: this writer takes no definitions.
    var definitionsTransport: (@Sendable (Data) throws -> Data)? { get }
    /// One pass of the core's user-record sync with the Node of `nodeAccountID` (`UserRecordSync`), after setting
    /// the kinds' activity (`SetUserRecordKinds`): the hosts run it until P6-h0's client does.
    func syncCoreUserRecords(
        nodeAccountID: String, force: Bool, kinds: [CoreAPIV1.UserRecordKindSetting]
    ) async throws -> CoreAPIV1.UserRecordSyncResult

    // MARK: Jobs (P6-j2)

    /// `ScheduleJob`: a job the device's core runs at its due time (a Direct account's Undo Send, decision 13).
    /// Idempotent by job ID: a replay answers the stored job (`created` false). A refusal throws the core's
    /// `CoreError.failed` as it is (`mail_refused`, `invalid_request`, the draft and fence codes).
    func scheduleJob(_ request: CoreAPIV1.ScheduleJob) async throws -> CoreAPIV1.ScheduleJobResult
    /// `CancelJob`: deletes a job no claim has taken yet; else answers its state (nil: no such job).
    func cancelJob(jobID: String) async throws -> CoreAPIV1.CancelJobResult

    // MARK: Routed scheduling (CR-7, CR-8)

    /// One of `ScheduleMail`, `UpdateScheduledMail`, `CancelScheduledMail` or `ScheduledMail` (submit, writer): the
    /// core routes it to this device's job runner or the account's Sync Node and answers an outcome, so the shells
    /// pick no mode and build no Node operation. A refusal (invalid_request, not_found) throws `CoreError.failed`.
    func scheduledMailRequest(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result

    // MARK: Attachments left for later (issue #60)

    /// `DownloadAttachments`: downloads the parts of a message a Direct account's sync left for later
    /// (`SQLiteIncomingAttachmentMetadata.isPending`), from the account's server: the named parts, or with
    /// `inlineWithin` the images its body can show inline. It waits on the server; the answer says whether they are
    /// on the device now, can't be read now, or are gone.
    func downloadAttachments(_ request: CoreAPIV1.DownloadAttachments) async throws -> CoreAPIV1.DownloadAttachmentsResult

    // MARK: Older mail (scroll past the window)

    /// `LoadOlderMail`: loads the next page of older mail of the list `request.query` names (MailboxRows' query), for
    /// the account-folder whose edge holds the list back; a split tab reads up to 3 pages while a page brings it no
    /// row. `force` (a tap) tries at once after a failure; without it (a scroll) a call within 30 s of the folder's
    /// last failure answers failed without trying. Answers how many messages it brought and the list's `older` after
    /// it, as `MailboxRows` answers it. The core holds the paging state; the caller holds only "a call is in flight".
    /// The iPhone's writer core runs it in process, the Mac's service's over XPC.
    /// `LoadOlderMail` on this store's writer core.
    func loadOlderMail(_ request: CoreAPIV1.LoadOlderMail) async throws -> CoreAPIV1.LoadOlderMailResult
    /// `NodeSearch` on this store's writer core (remote search across Sync Node and windowed Direct accounts,
    /// works even without a Sync Node configured).
    func nodeSearch(_ request: CoreAPIV1.NodeSearch) async throws -> CoreAPIV1.NodeSearchResult
}

/// A draft save's revision checks (#37; conversation-state design §3.5): core-api `SaveDraft.baseRevision` and
/// `serverBase`. nil checks nothing.
public struct DraftRevisionCheck: Equatable, Sendable {
    /// The revision the stored draft must be at (0: no draft stored yet).
    public var baseRevision: Int64?
    /// Keep my version: the draft's next server save replaces the version at this revision.
    public var serverBase: Int64?
    /// An edit in place of a draft this device's Send Later holds (#96): the core saves it only while that job is
    /// scheduled and unclaimed, and moves the job's pin to it in the same transaction (`SaveDraft.sendLaterJobID`).
    public var sendLaterJobID: String?

    public init(baseRevision: Int64? = nil, serverBase: Int64? = nil, sendLaterJobID: String? = nil) {
        self.baseRevision = baseRevision
        self.serverBase = serverBase
        self.sendLaterJobID = sendLaterJobID
    }
}

/// A saved draft's content hash and revision (`DraftSaved`); revision nil when the writer keeps none.
public struct DraftSaveOutcome: Equatable, Sendable {
    public let contentHash: String
    public let revision: Int64?

    public init(contentHash: String, revision: Int64?) {
        self.contentHash = contentHash
        self.revision = revision
    }
}

/// Apply to Existing's writes in the core (#82; core-account-registry design CR-9, CR-10): the run, its Undo and the
/// app DB's runs handed over once. Each is a writer call (the Mac app's go to the service: `PlainpostCoreRequestPolicy`
/// admits them as calls); a run's counts are a read (`CoreReadClient.mailRuleRunStatus`).
public protocol CoreMailRuleRunWriting: Sendable {
    /// `ApplyRuleToExisting`: the core previews `rule` (the stored one, else `refusal: ruleChanged`), writes one run
    /// and runs its device items; with `nodeAccounts`, a Node account's matches go to its Node as one
    /// `mail_rule_apply.v1` request held until `availableAt`.
    func applyRuleToExisting(
        _ rule: CoreAPIV1.MailRuleRecord, nodeAccounts: Bool, availableAt: Date?
    ) throws -> CoreAPIV1.MailRuleRunResult
    /// `CancelRuleRun`: Undo at `now` (nil: the core's clock). An unknown run throws `PlainpostError.notFound`.
    func cancelRuleRun(runID: String, now: Date?) throws -> CoreAPIV1.MailRuleRunCancelled
    /// `ImportMailRuleRuns` (CR-10): answers, per run, whether the core wrote it (false: it had it already).
    func importMailRuleRuns(_ runs: [CoreAPIV1.MailRuleRunImport]) throws -> [Bool]
}

/// `CoreMailRuleRunWriting` over a core call: `CoreMailStoreWriter`'s, and DEBUG a test's writer core's.
public struct CoreMailRuleRunCalls: CoreMailRuleRunWriting {
    private let call: @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result

    public init(call: @escaping @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result) {
        self.call = call
    }

    public func applyRuleToExisting(
        _ rule: CoreAPIV1.MailRuleRecord, nodeAccounts: Bool, availableAt: Date?
    ) throws -> CoreAPIV1.MailRuleRunResult {
        guard case .mailRuleRunResult(let result) = try call(.applyRuleToExisting(.init(
            rule: rule, nodeAccounts: nodeAccounts, availableAt: availableAt?.timeIntervalSince1970
        ))) else { throw CoreReadClient.ReadError.unexpectedResult }
        return result
    }

    public func cancelRuleRun(runID: String, now: Date?) throws -> CoreAPIV1.MailRuleRunCancelled {
        guard case .mailRuleRunCancelled(let cancelled) = try call(.cancelRuleRun(.init(
            runID: runID, now: now?.timeIntervalSince1970
        ))) else { throw CoreReadClient.ReadError.unexpectedResult }
        return cancelled
    }

    public func importMailRuleRuns(_ runs: [CoreAPIV1.MailRuleRunImport]) throws -> [Bool] {
        guard case .importMailRuleRunsResult(let result) = try call(.importMailRuleRuns(.init(runs: runs))),
              result.imported.count == runs.count else { throw CoreReadClient.ReadError.unexpectedResult }
        return result.imported
    }
}

extension CoreMailStoreWriting {
    /// A writer without revisions (a test's) saves unchecked and answers none.
    @discardableResult
    public func saveDraft(
        _ draft: Draft, expectedHash: String?, expectedSourceGeneration: Int64?, revision _: DraftRevisionCheck
    ) throws -> DraftSaveOutcome {
        DraftSaveOutcome(
            contentHash: try saveDraft(draft, expectedHash: expectedHash, expectedSourceGeneration: expectedSourceGeneration),
            revision: nil)
    }

    public var definitionsTransport: (@Sendable (Data) throws -> Data)? { nil }

    public func applyRuleToExisting(
        _ rule: CoreAPIV1.MailRuleRecord, nodeAccounts: Bool, availableAt: Date?
    ) throws -> CoreAPIV1.MailRuleRunResult {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }

    public func cancelRuleRun(runID: String, now: Date?) throws -> CoreAPIV1.MailRuleRunCancelled {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }

    public func importMailRuleRuns(_ runs: [CoreAPIV1.MailRuleRunImport]) throws -> [Bool] {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }

    public func scheduleJob(_ request: CoreAPIV1.ScheduleJob) async throws -> CoreAPIV1.ScheduleJobResult {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }

    public func cancelJob(jobID: String) async throws -> CoreAPIV1.CancelJobResult {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }

    public func scheduledMailRequest(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }

    public func downloadAttachments(_ request: CoreAPIV1.DownloadAttachments) async throws -> CoreAPIV1.DownloadAttachmentsResult {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }

    public func loadOlderMail(_ request: CoreAPIV1.LoadOlderMail) async throws -> CoreAPIV1.LoadOlderMailResult {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }

    public func nodeSearch(_ request: CoreAPIV1.NodeSearch) async throws -> CoreAPIV1.NodeSearchResult {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }

    public func syncCoreUserRecords(
        nodeAccountID: String, force: Bool, kinds: [CoreAPIV1.UserRecordKindSetting]
    ) async throws -> CoreAPIV1.UserRecordSyncResult {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }
}

extension SQLiteMailStore {
    /// `SetUserRecordKinds` with each kind's activity (a Node without the rules capability takes the rule kinds out),
    /// through this store's definitions writer; nothing without one.
    public func setCoreUserRecordKinds(_ kinds: [String: Bool]) async throws {
        guard hasDefinitionsWriter else { return }
        try setHostUserRecordKinds(kinds.sorted { $0.key < $1.key }.map { .init(recordKind: $0.key, active: $0.value) })
    }

    /// `CoreMailStoreWriting.loadOlderMail` on this store's writer (scroll past the window): the next page of older
    /// mail of the list `query` names; `force` for a tap. Nil without a writer (nothing to load from).
    public func loadOlderMail(query: CoreAPIV1.MailboxQuery, force: Bool) async throws -> CoreAPIV1.LoadOlderMailResult? {
        guard let writer = coreMailWriter else { return nil }
        return try await writer.loadOlderMail(.init(query: query, force: force ? true : nil))
    }

    /// `CoreMailStoreWriting.nodeSearch` on this store's writer (provider phase search for Sync Node and windowed
    /// Direct accounts). Nil without a writer.
    public func nodeSearch(_ request: CoreAPIV1.NodeSearch) async throws -> CoreAPIV1.NodeSearchResult? {
        guard let writer = coreMailWriter else { return nil }
        return try await writer.nodeSearch(request)
    }

    /// `CoreMailStoreWriting.syncCoreUserRecords` on this store's writer; nothing without one. `kinds` is each kind's
    /// activity (a Node without the rules capability takes the rule kinds out).
    public func syncCoreUserRecords(nodeAccountID: AccountID, force: Bool, kinds: [String: Bool]) async throws {
        guard let writer = coreMailWriter else { return }
        _ = try await writer.syncCoreUserRecords(
            nodeAccountID: nodeAccountID.rawValue, force: force,
            kinds: kinds.sorted { $0.key < $1.key }.map { .init(recordKind: $0.key, active: $0.value) }
        )
    }
}

/// What `PurgeAccountMail` and `DeleteAccount` removed, for the app DB's half of account deletion. The core keeps
/// its deletion's own record (`core_account_deletions`); an app-DB half that didn't finish is `AccountJanitor`'s,
/// which needs none of it (the change log's `removed` entries clean the message-keyed rows).
public struct CoreAccountMailPurge: Equatable, Codable, Sendable {
    /// Messages whose row is gone: their Swift-owned rows go too.
    public var removedMessageIDs: [MessageID]
    /// Messages another account kept: their Auto Drafts (written for the deleted account) go.
    public var preservedMessageIDs: [MessageID]
    /// The account's drafts and labels the purge deleted.
    public var draftIDs: [DraftID]
    public var labelIDs: [String]
    public init(removedMessageIDs: [MessageID], preservedMessageIDs: [MessageID], draftIDs: [DraftID], labelIDs: [String]) {
        self.removedMessageIDs = removedMessageIDs
        self.preservedMessageIDs = preservedMessageIDs
        self.draftIDs = draftIDs
        self.labelIDs = labelIDs
    }

    /// Nothing removed: the janitor's half for an account the registry already dropped.
    public static let nothing = CoreAccountMailPurge(removedMessageIDs: [], preservedMessageIDs: [], draftIDs: [], labelIDs: [])

    /// Both purges' IDs, each once, in order: `DeleteAccount`'s adds what came back since the fenced purge.
    public func union(_ other: CoreAccountMailPurge) -> CoreAccountMailPurge {
        func merged<T: Hashable>(_ a: [T], _ b: [T]) -> [T] {
            var seen = Set(a)
            return a + b.filter { seen.insert($0).inserted }
        }
        return CoreAccountMailPurge(
            removedMessageIDs: merged(removedMessageIDs, other.removedMessageIDs),
            preservedMessageIDs: merged(preservedMessageIDs, other.preservedMessageIDs)
                .filter { !other.removedMessageIDs.contains($0) },
            draftIDs: merged(draftIDs, other.draftIDs), labelIDs: merged(labelIDs, other.labelIDs)
        )
    }
}

/// What `DeliverApprovedSend` answers.
public struct CoreApprovedDelivery: Equatable, Sendable {
    public var messageID: String
    public var remoteSentCopyAppended: Bool
    public init(messageID: String, remoteSentCopyAppended: Bool) {
        self.messageID = messageID
        self.remoteSentCopyAppended = remoteSentCopyAppended
    }
}

/// The writers this process installed, by the core file they write. A store attaches a core file
/// and routes its moved-table writes to that file's writer, whichever store instance it is.
public enum CoreMailStoreWriters {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var writers: [String: any CoreMailStoreWriting] = [:]

    /// Installs `writer` for the core file at `coreFile` (`<dataDirectory>/core-mail.sqlite`).
    public static func install(_ writer: any CoreMailStoreWriting, forCoreFile coreFile: URL) {
        let key = normalized(coreFile.path)
        lock.withLock { writers[key] = writer }
    }

    /// Removes the writer for `coreFile` (its core closed).
    public static func uninstall(forCoreFile coreFile: URL) {
        let key = normalized(coreFile.path)
        lock.withLock { writers[key] = nil }
    }

    /// Removes the writer for `coreFile` only while `isOwn` says the installed one is the caller's:
    /// an engine going away leaves a newer engine's writer for the same file in place.
    public static func uninstall(forCoreFile coreFile: URL, where isOwn: (any CoreMailStoreWriting) -> Bool) {
        let key = normalized(coreFile.path)
        lock.withLock {
            if let installed = writers[key], isOwn(installed) { writers[key] = nil }
        }
    }

    /// The writer for the core file at `path`, if one is installed.
    public static func writer(forCoreFile path: String) -> (any CoreMailStoreWriting)? {
        let key = normalized(path)
        return lock.withLock { writers[key] }
    }

    static func normalized(_ path: String) -> String {
        URL(fileURLWithPath: path).standardizedFileURL.resolvingSymlinksInPath().path
    }
}

extension SQLiteMailStore {
    /// The core's writer for this store's attached core file, when the process installed one: the
    /// moved-table writes go there instead of through the attach.
    public var coreMailWriter: (any CoreMailStoreWriting)? {
        guard let coreStorePath else { return nil }
        return CoreMailStoreWriters.writer(forCoreFile: coreStorePath)
    }

    /// Where this store's account registry writes go (CR-6): its core writer; DEBUG, a test's stand-in registry for
    /// its core file first (`AccountRegistryStandIns`).
    public var accountRegistry: (any AccountRegistryWriting)? {
        #if DEBUG
        if let coreStorePath, let standIn = AccountRegistryStandIns.registry(forCoreFile: coreStorePath) { return standIn }
        #endif
        return coreMailWriter
    }
}

#if DEBUG
/// Tests only: a stand-in for the core's registry calls on one core file, for setup and settings tests that run
/// without a writer core (a seeding store). Production always reaches the core's writer.
public enum AccountRegistryStandIns {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var registries: [String: any AccountRegistryWriting] = [:]

    public static func install(_ registry: (any AccountRegistryWriting)?, forCoreFile path: String) {
        let key = CoreMailStoreWriters.normalized(path)
        lock.withLock { registries[key] = registry }
    }

    static func registry(forCoreFile path: String) -> (any AccountRegistryWriting)? {
        let key = CoreMailStoreWriters.normalized(path)
        return lock.withLock { registries[key] }
    }
}
#endif

/// The writes without a source fence (P6-e's fenced forms with none).
extension CoreMailStoreWriting {
    /// A writer without the batch (a test's) writes each item on its own.
    @discardableResult
    public func setClassifications(_ items: [CoreAPIV1.ClassificationItem]) throws -> [MessageID] {
        try items.compactMap { item in
            try setClassification(messageID: MessageID(item.messageID), category: item.category, priority: item.priority,
                                  requiresAction: item.requiresAction, confidence: item.confidence)
                ? MessageID(item.messageID) : nil
        }
    }

    @discardableResult
    public func saveDraft(_ draft: Draft, expectedHash: String?) throws -> String {
        try saveDraft(draft, expectedHash: expectedHash, expectedSourceGeneration: nil)
    }

    public func setMessageLabel(messageID: MessageID, labelID: String, add: Bool) throws {
        try setMessageLabel(messageID: messageID, labelID: labelID, add: add, expectedSource: nil)
    }

    public func writeMailLabels(_ ops: [CoreMailLabelOp]) throws {
        try writeMailLabels(ops, expectedSource: nil)
    }
}

public extension CoreMailStoreWriting {
    /// A writer without Auto Done (a test's): the host's part goes nowhere.
    func setAutoDoneHost(_ host: CoreAPIV1.SetAutoDoneHost) throws {}
    func autoDoneIsFailing() throws -> Bool { false }
    /// A writer without Send & Done (a test's): nothing is armed.
    func armSendAndDone(_ arm: CoreAPIV1.ArmSendAndDone) throws {
        throw CoreWriteBoundaryError.noCoreWriter(function: #function)
    }
}
