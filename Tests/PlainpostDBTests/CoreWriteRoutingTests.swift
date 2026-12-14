import Foundation
import GRDB
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostTestSupport

/// Decision 6 (P4-f3) at the store: over the production attach (read-only, no seeding) every
/// `SQLiteMailStore` write of a moved table goes to the core writer installed for its core file,
/// and without one it is refused with `CoreWriteBoundaryError` before any SQL runs, never written.
final class CoreWriteRoutingTests: XCTestCase {
    private var root: URL!
    private var databasePath: String!
    private var corePath: String!
    private let actor = PlainpostFixtures.codexActor
    private let account = PlainpostFixtures.personalAccount
    private var pendingRequestID: SendRequestID!
    private var claimedRequestID: SendRequestID!

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("cwr-\(UUID().uuidString.prefix(8))")
        let coreDirectory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: coreDirectory, withIntermediateDirectories: true)
        databasePath = root.appendingPathComponent("plainpost.sqlite").path
        corePath = SQLiteMailStore.coreStoreURL(besideDatabase: URL(fileURLWithPath: databasePath)).path
        try TestCoreStoreTemplate.ensure(at: corePath)

        // The seed, as account setup and earlier sends left it: written through a test seeding attach.
        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        let seed = try SQLiteMailStore(path: databasePath)
        try seed.migrate()
        XCTAssertTrue(seed.coreStoreSeeding)
        try seed.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        try seed.cacheThread(PlainpostFixtures.aliceThread)
        try seed.cacheMessage(PlainpostFixtures.aliceMessage)
        _ = try seed.createDraft(PlainpostFixtures.replyDraft, actor: actor)
        pendingRequestID = try seed.requestSend(draftID: PlainpostFixtures.replyDraft.id, actor: actor, reason: "why").id
        var second = PlainpostFixtures.replyDraft
        second = Draft(id: DraftID("drf_reply_2"), accountID: second.accountID, from: second.from, to: second.to, cc: [], bcc: [],
                       subject: "Claimed", bodyPlain: "x", createdBy: "codex", aiGenerated: true, sourceThreadID: second.sourceThreadID)
        let created = try seed.createDraft(second, actor: actor)
        let claimed = try seed.requestSend(draftID: created.id, actor: actor, reason: "why")
        claimedRequestID = try seed.claimSendRequestForDelivery(
            id: claimed.id, currentDraftHash: created.contentHash, actor: PlainpostFixtures.guiUser,
            deliveryOperationID: "op-1"
        ).id
    }

    override func tearDownWithError() throws {
        CoreMailStoreWriters.uninstall(forCoreFile: URL(fileURLWithPath: corePath))
        try? FileManager.default.removeItem(at: root)
    }

    /// The production configuration: the beside file attached read-only, the store its writer store.
    private func productionStore() throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: databasePath)
        XCTAssertFalse(store.coreStoreSeeding)
        XCTAssertTrue(store.coreStoreSplits)
        XCTAssertEqual(try store.storeSplitStatus(), .split)
        return store
    }

    private func coreRows(_ sql: String) throws -> Int {
        let queue = try DatabaseQueue(path: corePath, configuration: { var c = Configuration(); c.readonly = true; return c }())
        defer { try? queue.close() }
        return try queue.read { try Int.fetchOne($0, sql: sql) ?? -1 }
    }

    func testWithoutACoreWriterEveryMovedTableWriteIsRefusedBeforeAnySQL() throws {
        let store = try productionStore()
        XCTAssertNil(store.coreMailWriter)
        let before = try coreRows("SELECT (SELECT COUNT(*) FROM drafts) * 1000 + (SELECT COUNT(*) FROM send_requests)")
        let refusals = RefusalLog()
        Database.logError = { code, message in
            if code.primaryResultCode == .SQLITE_READONLY { refusals.append(message) }
        }
        defer { Database.logError = nil }
        func refused(_ name: String, _ body: () throws -> Void) {
            XCTAssertThrowsError(try body(), name) { error in
                guard case CoreWriteBoundaryError.noCoreWriter = error else {
                    return XCTFail("\(name): \(error)")
                }
            }
        }
        var draft = PlainpostFixtures.replyDraft
        draft = Draft(id: DraftID("drf_new"), accountID: draft.accountID, from: draft.from, to: draft.to, cc: [], bcc: [],
                      subject: "New", bodyPlain: "x", createdBy: "codex", aiGenerated: true, sourceThreadID: draft.sourceThreadID)
        refused("createDraft") { _ = try store.createDraft(draft, actor: actor) }
        refused("updateDraft") {
            _ = try store.updateDraft(id: PlainpostFixtures.replyDraft.id, patch: DraftPatch(subject: "Changed"), actor: actor)
        }
        let stored = try store.draft(id: PlainpostFixtures.replyDraft.id)
        refused("deleteDraft") {
            try store.deleteDraft(id: stored.id, expectedHash: stored.contentHash, actor: actor,
                                  requiredIDPrefix: "drf_", requiredCreatorID: "codex")
        }
        refused("requestSend") { _ = try store.requestSend(draftID: PlainpostFixtures.replyDraft.id, actor: actor, reason: nil) }
        refused("cancelSendRequest") { _ = try store.cancelSendRequest(id: pendingRequestID, actor: actor) }
        refused("updateSendRequest") {
            _ = try store.updateSendRequest(id: pendingRequestID, status: .denied, approvedBy: "user", approvedDraftHash: nil)
        }
        refused("settleRoutedSendRequest") { _ = try store.settleRoutedSendRequest(id: claimedRequestID, operationID: "op-1", to: .sent) }
        refused("saveSyncPreferences") {
            try store.saveSyncPreferences(MailSyncPreferences(
                accountID: account.id, downloadCompleteHistory: true, recentMessageLimit: 10, realTimeMonitoringEnabled: false))
        }
        refused("cacheMailboxes") {
            try store.cacheMailboxes([Mailbox(id: MailboxID("mbx_archive"), accountID: account.id, name: "Archive", path: "Archive", specialUse: nil)])
        }
        refused("recategorize") {
            try store.recategorize([MessageCategoryUpdate(messageID: PlainpostFixtures.aliceMessage.id, category: .personal)], actor: actor)
        }
        refused("recordAutoDone") { try store.recordAutoDone(messageID: PlainpostFixtures.aliceMessage.id, labelID: "l", accountID: account.id, now: Date()) }
        XCTAssertEqual(refusals.messages, [], "refused before any SQL ran")
        XCTAssertEqual(try coreRows("SELECT (SELECT COUNT(*) FROM drafts) * 1000 + (SELECT COUNT(*) FROM send_requests)"), before)
    }

    func testWithACoreWriterEveryRoutedWriteGoesToIt() throws {
        let store = try productionStore()
        let writer = RecordingWriter(requestID: pendingRequestID)
        CoreMailStoreWriters.install(writer, forCoreFile: URL(fileURLWithPath: corePath))
        XCTAssertNotNil(store.coreMailWriter)

        var draft = PlainpostFixtures.replyDraft
        draft = Draft(id: DraftID("drf_new"), accountID: draft.accountID, from: draft.from, to: draft.to, cc: [], bcc: [],
                      subject: "New", bodyPlain: "x", createdBy: "codex", aiGenerated: true, sourceThreadID: draft.sourceThreadID)
        _ = try store.createDraft(draft, actor: actor)
        let stored = try store.draft(id: PlainpostFixtures.replyDraft.id)
        _ = try store.updateDraft(id: stored.id, expectedHash: stored.contentHash, patch: DraftPatch(subject: "Changed"), actor: actor)
        try store.deleteDraft(id: stored.id, expectedHash: stored.contentHash, actor: actor,
                              requiredIDPrefix: "drf_", requiredCreatorID: "codex")
        _ = try store.requestSend(draftID: stored.id, actor: actor, reason: nil)
        _ = try store.cancelSendRequest(id: pendingRequestID, actor: actor)
        _ = try store.updateSendRequest(id: pendingRequestID, status: .denied, approvedBy: "user", approvedDraftHash: nil)
        XCTAssertTrue(try store.settleRoutedSendRequest(id: claimedRequestID, operationID: "op-1", to: .sent))
        XCTAssertFalse(try store.settleRoutedSendRequest(id: claimedRequestID, operationID: "op-other", to: .sent),
                       "another claim's operation never reaches the core")
        try store.saveSyncPreferences(MailSyncPreferences(
            accountID: account.id, downloadCompleteHistory: true, recentMessageLimit: 10, realTimeMonitoringEnabled: false))
        try store.saveMailboxSyncPreference(MailboxSyncPreference(accountID: account.id, mailboxPath: "INBOX", mode: .complete))
        try store.recategorize([MessageCategoryUpdate(messageID: PlainpostFixtures.aliceMessage.id, category: .personal)], actor: actor)
        try store.recordAutoDone(messageID: PlainpostFixtures.aliceMessage.id, labelID: "l", accountID: account.id, now: Date())

        XCTAssertEqual(writer.calls, [
            "saveDraft", "saveDraft", "deleteDraft", "requestSend", "cancelSendRequest", "denySend", "settleRoutedSend",
            "saveSyncPreferences", "saveMailboxSyncPreference", "setClassification", "markAutoDone",
        ])
        // A write the core has no command for is still refused, writer or not.
        XCTAssertThrowsError(try store.cacheMailboxes([
            Mailbox(id: MailboxID("mbx_archive"), accountID: account.id, name: "Archive", path: "Archive", specialUse: nil),
        ])) { error in
            guard case CoreWriteBoundaryError.noCoreWriter = error else { return XCTFail("\(error)") }
        }
    }
}

private final class RefusalLog: @unchecked Sendable {
    private let lock = NSLock()
    private var values: [String] = []
    var messages: [String] { lock.withLock { values } }
    func append(_ message: String) { lock.withLock { values.append(message) } }
}

/// Records each core command a store routes to it; answers what the store reads back.
private final class RecordingWriter: CoreMailStoreWriting, @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [String] = []
    private let requestID: SendRequestID
    var calls: [String] { lock.withLock { recorded } }

    init(requestID: SendRequestID) { self.requestID = requestID }
    private func record(_ call: String) { lock.withLock { recorded.append(call) } }

    func saveDraft(_ draft: Draft, expectedHash: String?, expectedSourceGeneration: Int64?) throws -> String { record("saveDraft"); return draft.contentHash }
    func deleteDraft(_ id: DraftID, expectedHash: String?) throws { record("deleteDraft") }
    func requestSend(draftID: DraftID, actor: Actor, reason: String?) throws -> SendRequestID { record("requestSend"); return requestID }
    func denySend(requestID: SendRequestID, actorID: String) throws { record("denySend") }
    func cancelSendRequest(requestID: SendRequestID, actorID: String) throws { record("cancelSendRequest") }
    func claimRoutedSend(requestID: SendRequestID, actorID: String, currentDraftHash: String, deliveryOperationID: String) throws {
        record("claimRoutedSend")
    }
    func settleRoutedSend(requestID: SendRequestID, to status: SendRequestStatus, deliveryOperationID: String?) throws -> Bool {
        record("settleRoutedSend"); return true
    }
    func deliverApprovedSend(requestID: SendRequestID, actorID: String, sentMailbox: String?) async throws -> CoreApprovedDelivery {
        record("deliverApprovedSend"); return CoreApprovedDelivery(messageID: "m", remoteSentCopyAppended: false)
    }
    func setClassification(messageID: MessageID, category: String, priority: String?, requiresAction: Bool?, confidence: Double?) throws -> Bool {
        record("setClassification"); return true
    }
    func setAILabels(messageID: MessageID, labelIDs: [String]) throws -> [String] { record("setAILabels"); return labelIDs }
    func markAutoDone(messageID: MessageID, labelID: String, accountID: AccountID) throws -> Bool { record("markAutoDone"); return true }
    func setMessageLabel(messageID: MessageID, labelID: String, add: Bool, expectedSource: CoreExpectedSource?) throws { record("setMessageLabel") }
    func writeMailLabels(_ ops: [CoreMailLabelOp], expectedSource: CoreExpectedSource?) throws { record("writeMailLabels") }
    func recordRuleActions(_ request: CoreRuleActionsRequest) throws -> CoreRecordedRuleActions {
        record("recordRuleActions"); return CoreRecordedRuleActions(records: [], junkMissing: false)
    }
    func cacheAccountSetup(accountID: AccountID, inbox: Mailbox, directSource: Bool) throws { record("cacheAccountSetup") }
    func saveSyncPreferences(_ preferences: MailSyncPreferences) throws { record("saveSyncPreferences") }
    func saveMailboxSyncPreference(_ preference: MailboxSyncPreference) throws { record("saveMailboxSyncPreference") }
    func purgeAccountMail(accountID: AccountID, expectedDirectSourceGeneration: Int64?, expectedNodeSourceGeneration: Int64?) throws -> CoreAccountMailPurge {
        record("purgeAccountMail")
        return CoreAccountMailPurge(removedMessageIDs: [], preservedMessageIDs: [], draftIDs: [], labelIDs: [])
    }
    func addAccount(_ request: CoreAPIV1.AddAccount) async throws -> CoreAPIV1.AccountAdded {
        record("addAccount"); return .init(accountID: "acct", outcome: .added)
    }
    func updateAccount(_ request: CoreAPIV1.UpdateAccount) async throws { record("updateAccount") }
    func deleteAccount(accountID: AccountID) async throws -> CoreAccountMailPurge {
        record("deleteAccount")
        return CoreAccountMailPurge(removedMessageIDs: [], preservedMessageIDs: [], draftIDs: [], labelIDs: [])
    }
    func seedRegistryAccount(_ account: Account, authentication: AccountAuthenticationMethod, state: AccountAuthenticationState) throws {
        record("seedRegistryAccount")
    }
}
