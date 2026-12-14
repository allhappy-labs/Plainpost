import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostOperations
import PlainpostProtocolTypes
@testable import PlainpostCLI

/// Plainpost Service's writer core as the CLI's store reaches it: the `CoreMailStoreWriting` the `plainpost`
/// executable installs over the CLI's core channel. It records each command and, unless told otherwise, applies it
/// to the store's core file the way the service does, so what the CLI reads back afterwards is the service's state.
/// Applying goes through a seeding test store with this writer stepped aside (that store would route back here).
final class ServiceWriterStandIn: CoreMailStoreWriting, @unchecked Sendable {
    enum Behaviour {
        /// Applies the command, as the service does.
        case apply
        /// Throws, changing nothing (the service unreachable, a refusal).
        case fail(any Error)
        /// Answers without changing anything: what the CLI reads back is still the old state.
        case answerWithoutApplying
        /// Applies every command but the named one, which throws.
        case failOn(String, any Error)
    }

    let coreFile: URL
    private let backing: SQLiteMailStore
    private let lock = NSLock()
    private var recorded: [String] = []
    private var currentBehaviour: Behaviour = .apply

    init(coreFile: URL, backing: SQLiteMailStore) {
        self.coreFile = coreFile
        self.backing = backing
    }

    var calls: [String] { lock.withLock { recorded } }
    var behaviour: Behaviour {
        get { lock.withLock { currentBehaviour } }
        set { lock.withLock { currentBehaviour = newValue } }
    }

    /// Writes `body` makes on the seeding store land in the core file directly (the test's own seed).
    func seed<T>(_ body: (SQLiteMailStore) throws -> T) rethrows -> T {
        let installed = CoreMailStoreWriters.writer(forCoreFile: coreFile.path) != nil
        CoreMailStoreWriters.uninstall(forCoreFile: coreFile)
        defer { if installed { CoreMailStoreWriters.install(self, forCoreFile: coreFile) } }
        return try body(backing)
    }

    private func command<T>(_ name: String, unapplied: T, _ apply: (SQLiteMailStore) throws -> T) throws -> T {
        lock.withLock { recorded.append(name) }
        switch behaviour {
        case .apply:
            return try seed(apply)
        case .fail(let error):
            throw error
        case .answerWithoutApplying:
            return unapplied
        case .failOn(let failing, let error):
            if failing == name { throw error }
            return try seed(apply)
        }
    }

    private static let serviceActor = Actor(
        id: "plainpost-service", kind: .system, displayName: "Plainpost Service",
        permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: true)
    )

    func saveDraft(_ draft: Draft, expectedHash: String?, expectedSourceGeneration: Int64?) throws -> String {
        try command("saveDraft", unapplied: draft.contentHash) { store in
            if let expectedHash, try store.draft(id: draft.id).contentHash != expectedHash {
                throw DraftOptimisticUpdateError.conflict
            }
            return try store.createDraft(draft, actor: Self.serviceActor).contentHash
        }
    }

    func deleteDraft(_ id: DraftID, expectedHash: String?) throws {
        try command("deleteDraft", unapplied: ()) { store in
            let existing = try store.draft(id: id)
            try store.deleteDraft(
                id: id, expectedHash: expectedHash ?? existing.contentHash, actor: Self.serviceActor,
                requiredIDPrefix: "", requiredCreatorID: existing.createdBy
            )
        }
    }

    func requestSend(draftID: DraftID, actor: Actor, reason: String?) throws -> SendRequestID {
        try command("requestSend", unapplied: SendRequestID("srq_\(draftID.rawValue)")) { store in
            try store.requestSend(draftID: draftID, actor: actor, reason: reason).id
        }
    }

    func cancelSendRequest(requestID: SendRequestID, actorID: String) throws {
        try command("cancelSendRequest", unapplied: ()) { store in
            _ = try store.cancelSendRequest(id: requestID, actor: Self.serviceActor)
        }
    }

    // The CLI sends no other command: each is recorded and refused.

    private func unexpected(_ name: String) -> Error {
        lock.withLock { recorded.append(name) }
        return PlainpostError.validationFailed("The CLI doesn't send \(name).")
    }

    func denySend(requestID: SendRequestID, actorID: String) throws { throw unexpected("denySend") }
    func claimRoutedSend(requestID: SendRequestID, actorID: String, currentDraftHash: String, deliveryOperationID: String) throws {
        throw unexpected("claimRoutedSend")
    }
    func settleRoutedSend(requestID: SendRequestID, to status: SendRequestStatus, deliveryOperationID: String?) throws -> Bool {
        throw unexpected("settleRoutedSend")
    }
    func deliverApprovedSend(requestID: SendRequestID, actorID: String, sentMailbox: String?) async throws -> CoreApprovedDelivery {
        throw unexpected("deliverApprovedSend")
    }
    func setClassification(messageID: MessageID, category: String, priority: String?, requiresAction: Bool?, confidence: Double?) throws -> Bool {
        throw unexpected("setClassification")
    }
    func setAILabels(messageID: MessageID, labelIDs: [String]) throws -> [String] { throw unexpected("setAILabels") }
    func markAutoDone(messageID: MessageID, labelID: String, accountID: AccountID) throws -> Bool { throw unexpected("markAutoDone") }
    func setMessageLabel(messageID: MessageID, labelID: String, add: Bool, expectedSource: CoreExpectedSource?) throws { throw unexpected("setMessageLabel") }
    func writeMailLabels(_ ops: [CoreMailLabelOp], expectedSource: CoreExpectedSource?) throws { throw unexpected("writeMailLabels") }
    func recordRuleActions(_ request: CoreRuleActionsRequest) throws -> CoreRecordedRuleActions { throw unexpected("recordRuleActions") }
    func cacheAccountSetup(accountID: AccountID, inbox: Mailbox, directSource: Bool) throws { throw unexpected("cacheAccountSetup") }
    func saveSyncPreferences(_ preferences: MailSyncPreferences) throws { throw unexpected("saveSyncPreferences") }
    func saveMailboxSyncPreference(_ preference: MailboxSyncPreference) throws { throw unexpected("saveMailboxSyncPreference") }
    func purgeAccountMail(accountID: AccountID, expectedDirectSourceGeneration: Int64?, expectedNodeSourceGeneration: Int64?) throws -> CoreAccountMailPurge {
        throw unexpected("purgeAccountMail")
    }
    func addAccount(_ request: CoreAPIV1.AddAccount) async throws -> CoreAPIV1.AccountAdded { throw unexpected("addAccount") }
    func updateAccount(_ request: CoreAPIV1.UpdateAccount) async throws { throw unexpected("updateAccount") }
    func deleteAccount(accountID: AccountID) async throws -> CoreAccountMailPurge { throw unexpected("deleteAccount") }
    func seedRegistryAccount(_ account: Account, authentication: AccountAuthenticationMethod, state: AccountAuthenticationState) throws {
        throw unexpected("seedRegistryAccount")
    }
}

/// An app store with one account and the service's writer stand-in installed for its core file: what the CLI's
/// draft and send-request commands get from `world.opener` (the only way a test gives them a store).
final class ServiceMailWorld: @unchecked Sendable {
    static let account = Account(
        id: AccountID("acc_cli_service"), displayName: "CLI Service", email: EmailAddress("cli@example.test"),
        imapHost: "imap.example.test", smtpHost: "smtp.example.test"
    )

    let root: URL
    let databasePath: String
    /// The store the CLI is handed.
    let store: SQLiteMailStore
    let writer: ServiceWriterStandIn
    private let lock = NSLock()
    private var opened: [String] = []

    /// `installsWriter: false` hands the CLI a store no service writer takes (a DEBUG seeding store, whose own
    /// writes would land): the CLI must refuse it.
    init(installsWriter: Bool = true) throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("cli-service-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        databasePath = root.appendingPathComponent("Plainpost.sqlite").path
        let backing = try SQLiteMailStore(path: databasePath)
        try backing.migrate()
        try backing.cacheAccountSetup(
            account: Self.account,
            inbox: Mailbox(
                id: MailboxID("mbx_acc_cli_service_inbox"), accountID: Self.account.id,
                name: "INBOX", path: "INBOX", specialUse: "\\Inbox"
            )
        )
        store = try SQLiteMailStore(path: databasePath)
        let coreFile = URL(fileURLWithPath: try XCTUnwrapCorePath(backing))
        writer = ServiceWriterStandIn(coreFile: coreFile, backing: backing)
        if installsWriter {
            CoreMailStoreWriters.install(writer, forCoreFile: coreFile)
        }
    }

    var opener: PlainpostCLIMailStoreOpener {
        PlainpostCLIMailStoreOpener { [self] path in
            lock.withLock { opened.append(path) }
            return store
        }
    }

    /// The database paths the CLI asked the opener for.
    var openedPaths: [String] { lock.withLock { opened } }

    /// The drafts a surface made (`drf_cli_` by `cli`, `drf_mcp_` by `plainpost`, …), as the service's store holds them.
    func drafts(prefix: String, creator: String) throws -> [Draft] {
        try store.drafts(requiredIDPrefix: prefix, requiredCreatorID: creator, accountID: Self.account.id, limit: 1_000)
    }

    /// Every send request the service's store holds.
    var sendRequests: [SendRequest] { store.approvalQueueRequests }

    /// A draft of the account's, saved straight into the core file (the test's seed).
    @discardableResult
    func seedDraft(id: String, createdBy: String) throws -> Draft {
        try writer.seed { store in
            try store.createDraft(
                Draft(
                    id: DraftID(id), accountID: Self.account.id, from: Self.account.email,
                    to: [EmailAddress("friend@example.test")], cc: [], bcc: [], subject: "Seeded", bodyPlain: "Hello",
                    createdBy: createdBy, aiGenerated: false, sourceThreadID: nil
                ),
                actor: Actor(
                    id: createdBy, kind: .system, displayName: createdBy,
                    permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: true)
                )
            )
        }
    }

    func close() {
        CoreMailStoreWriters.uninstall(forCoreFile: writer.coreFile)
        try? FileManager.default.removeItem(at: root)
    }
}

private struct MissingCoreFile: Error {}

private func XCTUnwrapCorePath(_ store: SQLiteMailStore) throws -> String {
    guard let path = store.coreStorePath else { throw MissingCoreFile() }
    return path
}
