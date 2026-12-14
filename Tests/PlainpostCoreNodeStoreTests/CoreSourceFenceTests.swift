import Foundation
import GRDB
import PlainpostCore
import PlainpostCoreBridge
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostOperations
import PlainpostSecrets
import XCTest
import PlainpostNodeSeeding
import PlainpostProtocolTypes

/// P6-e (phase 6 plan, decision 7) on a real writer core, as both apps run it (`CoreMailStoreWriter` installed):
/// for each guarded write, a source flip **and its replay** run between the fence's `MailSources` read and the
/// write's commit (`CoreSourceFence.withTestHook`), and another flip after the commit. Each write is refused in
/// the core, compensated by row ID, or refused at use, and no draft is ever deleted.
final class CoreSourceFenceTests: XCTestCase {
    private var root: URL!
    private var core: PlainpostCore!
    private var store: SQLiteMailStore!

    private let account = Account(
        id: AccountID("acc_fence"), displayName: "Fence", email: EmailAddress("fence@example.test"),
        imapHost: "imap.example.test", smtpHost: "smtp.example.test"
    )
    private let message = MessageID("msg_fence")
    private let actor = Actor(id: "local-operation-agent", kind: .system, displayName: "Agent", permissions: .guiUser)
    private static let nodeID = "6f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f"

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("csf-\(UUID().uuidString.prefix(8))", isDirectory: true)
        let directory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
        _ = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        store = try SQLiteMailStore(path: root.appendingPathComponent("p.sqlite").path)
        try store.migrate()
        // Seeded through the store's seeding attach: the account, its Direct source at generation 1, one Inbox
        // message, a label and a draft that must survive every fence.
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_acc_fence_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1)
        )
        _ = try store.commitIncomingMessage(
            MessageSummary(id: message, threadID: nil, from: EmailAddress("s@example.test"), subject: "Plans",
                           preview: "Lunch on Friday?", body: "Lunch on Friday?", smartCategory: .personal),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1, notificationEligible: false
        )
        CoreMailStoreWriter.install(on: core)
        XCTAssertNotNil(store.coreMailWriter)
        try store.saveMailLabel(try MailLabelDefinition.validated(
            id: "travel", title: "Travel", description: "Trips", isSmartInboxEnabled: false, scope: .allAccounts,
            createdAt: Date(timeIntervalSince1970: 100), updatedAt: Date(timeIntervalSince1970: 100)))
        _ = try store.createDirectDraft(draft("drf_kept", "Kept"), actor: actor, expectedDirectSourceGeneration: 1)
    }

    override func tearDownWithError() throws {
        if let core {
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
        }
        store = nil
        if let root { try? FileManager.default.removeItem(at: root) }
    }

    // MARK: Helpers

    private func draft(_ id: String, _ subject: String) -> Draft {
        Draft(id: DraftID(id), accountID: account.id, from: account.email, to: [EmailAddress("you@example.test")],
              cc: [], bcc: [], subject: subject, bodyPlain: "Body", createdBy: actor.id, aiGenerated: true, sourceThreadID: nil)
    }

    private var generation: Int64 { get throws { try XCTUnwrap(store.sourceFence().generation(accountID: account.id)) } }

    /// The flip a supervisor or switcher makes (through the core: it logs `sourceChanged`), Direct → Node or back.
    private func flip() throws {
        let source = try store.mailSource(accountID: account.id)
        let next = source.kind == .direct
            ? source.nodeBacked(nodeID: Self.nodeID, logicalMailboxID: String(repeating: "A", count: 43),
                                providerIdentity: account.email.rawValue)
            : source.revertedToDirect()
        _ = try CoreNodeMirrorStore(core: core, appStore: store).replaceMailSource(next, expectedGeneration: source.generation)
    }

    /// The flip as the core makes it, without the Swift wrapper's own cleanup: only the replay acts on it.
    private func flipInTheCoreOnly() throws {
        let source = try store.mailSource(accountID: account.id)
        let next = source.nodeBacked(nodeID: Self.nodeID, logicalMailboxID: String(repeating: "A", count: 43),
                                     providerIdentity: account.email.rawValue)
        guard case .journalIntentResult = try core.call(.journalIntent(.init(ops: [.replaceMailSource(.init(
            source: CoreNodeMirrorStore.coreSource(next), expectedGeneration: Int(source.generation),
            deliveryJobsUnresolved: false, jobsUnresolved: false, deletionPending: false
        ))]))) else { return XCTFail("the flip didn't land") }
    }

    @discardableResult
    private func replay() throws -> CoreChangeReplayer.Replay {
        try CoreChangeReplayer(store: store, log: CoreChangeLogClient(core: core), consumer: "fence-test", trimsLog: false,
                               postSignal: { _ in }).replay()
    }

    /// Runs `body` with a flip and its replay at `stage` of the first fence it reaches.
    private func withFlip<T>(at stage: CoreSourceFence.Stage, _ body: () throws -> T) throws -> T {
        nonisolated(unsafe) var flipped = false
        nonisolated(unsafe) var failure: Error?
        let result = try CoreSourceFence.withTestHook({ reached, _ in
            guard reached == stage, !flipped else { return }
            flipped = true
            do {
                try self.flip()
                try self.replay()
            } catch { failure = error }
        }, body)
        XCTAssertTrue(flipped, "the write never reached its fence's \(stage) stage")
        if let failure { throw failure }
        return result
    }

    private func assertRefused(_ body: @autoclosure () throws -> Any, _ message: String, line: UInt = #line) {
        XCTAssertThrowsError(try body(), message, line: line) { error in
            XCTAssertEqual(error as? NodeMailModeStoreError, .generationConflict, message, line: line)
        }
    }

    private func coreCount(_ sql: String) throws -> Int {
        var configuration = Configuration()
        configuration.readonly = true
        let path = root.appendingPathComponent("Core/core-mail.sqlite").path
        return try DatabaseQueue(path: path, configuration: configuration).read { try Int.fetchOne($0, sql: sql) ?? -1 }
    }

    private func appCount(_ sql: String) throws -> Int {
        try store.databasePool.read { try Int.fetchOne($0, sql: sql) ?? -1 }
    }

    private func assertNoDraftDeleted(line: UInt = #line) throws {
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM drafts WHERE id = 'drf_kept'"), 1, "a fence deleted a draft", line: line)
    }

    // MARK: Core writes: refused in the core

    func testADraftDecidedBeforeAFlipIsRefusedByTheCore() throws {
        for (label, save) in [
            ("Direct draft", { try self.store.createDirectDraft(self.draft("drf_new", "New"), actor: self.actor, expectedDirectSourceGeneration: 1) }),
            ("AI draft", { try self.store.createAIDraft(self.draft("drf_new", "New"), actor: self.actor, expectedDirectSourceGeneration: 1) }),
        ] as [(String, () throws -> Draft)] {
            assertRefused(try withFlip(at: .read, save), "\(label): a flip between the read and the core's commit")
            XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM drafts WHERE id = 'drf_new'"), 0, label)
            try assertNoDraftDeleted()
            // A fresh Direct account for the next one.
            try tearDownWithError()
            try setUpWithError()
        }
        // Saved, then the flip and its replay: the draft stays.
        XCTAssertNoThrow(try store.createDirectDraft(draft("drf_new", "New"), actor: actor, expectedDirectSourceGeneration: 1))
        try flip()
        try replay()
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM drafts WHERE id IN ('drf_new', 'drf_kept')"), 2)
    }

    func testRuleActionsDecidedBeforeAFlipAreRefusedByTheCore() throws {
        assertRefused(try withFlip(at: .read) {
            try self.store.enqueueMailRuleActions(messageID: self.message, accountID: self.account.id, actions: [.markAsRead],
                                                  sourceRuleIDs: ["rule"], expectedDirectSourceGeneration: 1)
        }, "a flip between the read and the core's commit")
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM mail_rule_message_actions"), 0)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM core_mutations"), 0, "no provider job queued")
        // At the new source's generation it is the Node's mail: Direct rule actions stay refused before the core.
        assertRefused(try store.enqueueMailRuleActions(messageID: message, accountID: account.id, actions: [.markAsRead],
                                                       sourceRuleIDs: ["rule"], expectedDirectSourceGeneration: try generation),
                      "a Node account's mail takes no Direct rule actions")
        // Recorded, then flipped: the held row stays (its job is fenced by the journal when it runs).
        try flip()
        XCTAssertFalse(try store.enqueueMailRuleActions(messageID: message, accountID: account.id, actions: [.markAsRead],
                                                        sourceRuleIDs: ["rule"], expectedDirectSourceGeneration: try generation).isEmpty)
        try flip()
        try replay()
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM mail_rule_message_actions"), 1)
        try assertNoDraftDeleted()
    }

    func testALabelDecidedBeforeAFlipIsRefusedByTheCore() throws {
        let user = Actor(id: "label-user", kind: .user, displayName: "User",
                         permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: true))
        XCTAssertThrowsError(try withFlip(at: .read) {
            try self.store.establishUserLabel(labelID: "travel", on: self.message, actor: user, selectedDirectSource: (self.account.id, 1))
        }) { XCTAssertEqual($0 as? NodeMailModeStoreError, .generationConflict) }
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM message_label_assignments"), 0)
        XCTAssertThrowsError(try withFlip(at: .read) {
            try self.store.replaceRuleLabels(ruleID: "rule", labelIDs: ["travel"], on: self.message, actor: user,
                                             selectedDirectSource: (self.account.id, 1))
        }) { XCTAssertEqual($0 as? NodeMailModeStoreError, .generationConflict) }
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM message_label_assignments"), 0)
        // A mirrored Node account takes labels at its own generation; a flip after keeps them.
        let current = try generation
        try store.establishUserLabel(labelID: "travel", on: message, actor: user, selectedDirectSource: (account.id, current))
        try flip()
        try replay()
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM message_label_assignments WHERE source_kind = 'user'"), 1)
        XCTAssertThrowsError(try store.removeUserOrSmartInboxLabel(labelID: "travel", from: message, actor: user,
                                                                    selectedDirectSource: (account.id, current)))
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM message_label_assignments WHERE source_kind = 'user'"), 1)
        try assertNoDraftDeleted()
    }

    // MARK: App-DB artifacts: compensated by row ID, or refused at use

    private func translation() -> CachedMessageTranslation {
        let summary = MessageSummary(id: message, threadID: nil, from: EmailAddress("s@example.test"), subject: "Plans",
                                     preview: "Lunch on Friday?", body: "Lunch on Friday?", smartCategory: .personal)
        return CachedMessageTranslation(
            messageID: message, targetLanguageID: "de", sourceFingerprint: MailTranslationFingerprint.message(summary),
            providerID: "foundation", modelID: "model", contractVersion: "message-translation-v1",
            bodyKind: .plainText, translatedBody: "Mittagessen am Freitag?", createdAt: Date(), updatedAt: Date()
        )
    }

    func testATranslationAFlipOvertookIsDeletedByItsKeyOrRefusedWhenRead() throws {
        let cached = translation()
        let rows = "SELECT COUNT(*) FROM message_translations"
        for stage in [CoreSourceFence.Stage.read, .committed] {
            let generation = try self.generation
            assertRefused(try withFlip(at: stage) {
                try self.store.compareAndSaveCachedTranslation(
                    cached, expectedSourceFingerprint: cached.sourceFingerprint, expectedDirectSourceGeneration: generation)
            }, "a flip at \(stage)")
            XCTAssertEqual(try appCount(rows), 0, "the row written at \(stage) is deleted by its key")
        }
        // Saved, then a flip: the row stays, but it is refused when read.
        XCTAssertEqual(try store.compareAndSaveCachedTranslation(
            cached, expectedSourceFingerprint: cached.sourceFingerprint, expectedDirectSourceGeneration: try generation), .saved)
        XCTAssertNotNil(try store.cachedTranslation(messageID: message, targetLanguageID: "de"))
        try flip()
        try replay()
        XCTAssertNil(try store.cachedTranslation(messageID: message, targetLanguageID: "de"), "refused at use")
        XCTAssertEqual(try appCount(rows), 1, "the replay deletes nothing")
        // A translation kept with no fence is read as before.
        XCTAssertEqual(try store.compareAndSaveCachedTranslation(cached, expectedSourceFingerprint: cached.sourceFingerprint), .saved)
        XCTAssertNotNil(try store.cachedTranslation(messageID: message, targetLanguageID: "de"))
        try assertNoDraftDeleted()
    }

    func testAnAIArtifactAFlipOvertookIsDeletedByItsIDOrRefusedWhenRead() throws {
        func input(_ generation: Int64) -> PlainpostAIOperationInput {
            PlainpostAIOperationInput(operation: .summarizeMessage, recordID: message.rawValue, conversationReferenceKind: .message,
                                      accountID: account.id, expectedDirectSourceGeneration: generation,
                                      providerID: "deterministic", enqueueOnly: false)
        }
        func artifact(_ id: String) throws -> DurableOperationArtifact {
            DurableOperationArtifact(id: id, kind: "summarizeMessage", recordID: message.rawValue, payloadJSON: String(
                decoding: try JSONEncoder().encode(PlainpostLocalAIArtifactPayload(text: "Lunch", resultRecordID: message.rawValue)),
                as: UTF8.self))
        }
        for stage in [CoreSourceFence.Stage.read, .committed] {
            let generation = try self.generation
            assertRefused(try withFlip(at: stage) {
                try self.store.saveTypedAIOperationArtifact(try artifact("art-\(stage)"), input: input(generation))
            }, "a flip at \(stage)")
        }
        XCTAssertEqual(try appCount("SELECT COUNT(*) FROM durable_operation_artifacts"), 0, "each row written is deleted by its ID")
        // Saved, then a flip: the row stays, but it is refused when read.
        try store.saveTypedAIOperationArtifact(try artifact("art-kept"), input: input(try generation))
        XCTAssertNoThrow(try store.durableOperationArtifact(id: "art-kept"))
        try flip()
        try replay()
        XCTAssertThrowsError(try store.durableOperationArtifact(id: "art-kept"), "refused at use")
        XCTAssertThrowsError(try store.durableOperationArtifact(id: "art-kept", accountID: account.id), "refused at use")
        XCTAssertEqual(try appCount("SELECT COUNT(*) FROM durable_operation_artifacts"), 1, "the replay deletes nothing")
        try assertNoDraftDeleted()
    }

    private func smartInboxRun(_ generation: Int64, request: String) -> PlainpostAIOperationInput {
        PlainpostAIOperationInput(
            operation: .recategorizeInbox, recordID: "", accountID: account.id, expectedDirectSourceGeneration: generation,
            providerID: "deterministic",
            smartInboxRunRequest: .init(mode: .rerunAll, scope: .account(account.id), requestedLabelID: nil),
            smartInboxRequestID: request
        )
    }

    private func jobStates() throws -> [String] {
        try store.databasePool.read { try String.fetchAll($0, sql: "SELECT state FROM durable_jobs WHERE kind = 'ai-operation' ORDER BY created_at") }
    }

    func testASmartInboxRunAFlipOvertookIsCancelledByItsIDOrRefusedAtItsClaim() throws {
        assertRefused(try withFlip(at: .read) {
            try self.store.enqueueSmartInboxJob(input: self.smartInboxRun(1, request: "overtaken"))
        }, "a flip between the read and the commit")
        XCTAssertEqual(try jobStates(), ["cancelled"], "the job written is cancelled by its ID, not deleted")
        // Back to Direct, then a run queued; a flip after it (in the core only) leaves it queued but unclaimable.
        try flip()
        try replay()
        guard case .job(let queued) = try store.enqueueSmartInboxJob(input: smartInboxRun(try generation, request: "queued")) else {
            return XCTFail("expected a queued run")
        }
        try flipInTheCoreOnly()
        XCTAssertNil(try store.claimNextJob(allowedKinds: [.aiOperation]), "refused at its claim")
        XCTAssertEqual(try store.job(id: queued.id).state, .queued)
        // The flip's replay ends it: endDirectWork rides sourceChanged.
        let replayed = try replay()
        XCTAssertTrue(replayed.scopes.contains(.operations))
        XCTAssertTrue(replayed.scopes.contains(.accounts))
        XCTAssertEqual(try store.job(id: queued.id).state, .cancelled)
        try assertNoDraftDeleted()
    }

    // MARK: The replay

    /// `sourceChanged` carries every flip; its replay ends only the Direct work recorded under an older generation,
    /// so replaying an old flip late never ends work queued after a later flip back to direct sync.
    func testTheReplayEndsOnlyWorkTheFlipLeftBehind() throws {
        try flipInTheCoreOnly() // Direct (1) → Node (2): endDirectWork
        let toNode = try generation
        try flip() // Node (2) → Direct (3)
        guard case .job(let current) = try store.enqueueSmartInboxJob(input: smartInboxRun(try generation, request: "after")) else {
            return XCTFail("expected a queued run")
        }
        let changes = try CoreChangeLogClient(core: core).changes(since: 0, limit: 100)
        let flips = changes.compactMap(\.source)
        XCTAssertEqual(flips.map(\.to), ["node", "direct"])
        XCTAssertEqual(flips.map(\.from), ["direct", "node"])
        XCTAssertEqual(flips.map(\.generation), [toNode, toNode + 1])
        XCTAssertEqual(flips.map(\.endDirectWork), [true, false])
        XCTAssertTrue(changes.filter { $0.kind == CoreChangeKind.sourceChanged }.allSatisfy { $0.ids == [account.id.rawValue] })
        try replay()
        XCTAssertEqual(try store.job(id: current.id).state, .queued, "a run queued after the flip back stays")
        try assertNoDraftDeleted()
    }
}
