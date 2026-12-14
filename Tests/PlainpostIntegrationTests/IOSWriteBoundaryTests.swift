import Foundation
import GRDB
import XCTest
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostIOSRuntime
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostCoreTestSupport
import PlainpostTestSupport
@testable import PlainpostUI

/// The iPhone's write boundary (phase 4 plan, decision 6; P4-f1b): with its mail on its writer core,
/// no iPhone production path writes a moved table through the attach. The composition is the phone's
/// (`IOSLocalMailRuntimeDependencies` with `IOSCoreMailEngine`, the device-wide runtime, the
/// installed `CoreMailStoreWriter`) and so is the store: since P6-f a production store attaches nothing
/// (P4-f3 attached the core's file read-only), so a Swift write to a moved table fails (no such table in the
/// app DB, or `CoreWriteBoundaryError` before any SQL) instead of landing in the core's file. Only the seed
/// before the proof writes through a test seeding attach (`CoreAttachSeedingForTesting`). Each flow
/// then checks the core's file holds its result.
final class IOSWriteBoundaryTests: XCTestCase {
    private var world: BoundaryWorld!

    /// Every SQLITE_READONLY and every "no such table" the process's SQLite logs, swallowed by a caller or not
    /// (SQLite's error log, `SQLITE_CONFIG_LOG`, which must be set before any connection opens: so before this
    /// class's first test). With nothing attached (P6-f), Swift SQL over a moved table finds no such table.
    nonisolated(unsafe) static var readOnlyRefusals: [String] = []
    static let refusalsLock = NSLock()

    override class func setUp() {
        super.setUp()
        Database.logError = { code, message in
            guard code.primaryResultCode == .SQLITE_READONLY || message.hasPrefix("no such table") else { return }
            refusalsLock.withLock { readOnlyRefusals.append(message) }
        }
    }

    override func tearDown() async throws {
        await world?.close()
        world = nil
        try await super.tearDown()
    }

    /// The proof, over a production store (nothing attached since P6-f; read-only on every connection P4-f3–P6-f).
    @MainActor func testIPhoneMailFlowsWriteNoMovedTableThroughTheProductionAttach() async throws {
        Self.refusalsLock.withLock { Self.readOnlyRefusals = [] }
        world = try await BoundaryWorld()
        let world = try XCTUnwrap(world)
        let store = world.store
        XCTAssertFalse(store.coreStoreSeeding, "a production store: nothing attached")
        XCTAssertTrue(store.coreStoreSplits)
        XCTAssertNotNil(store.coreMailWriter, "the engine installs the core's writer for its file")
        // A Swift write to a moved table fails.
        do {
            try await store.databasePool.write { try $0.execute(sql: "UPDATE messages SET is_flagged = 0 WHERE id = 'none'") }
            XCTFail("a moved table is writable")
        } catch {}
        await world.engine.prepare(store: store)
        try await world.engine.syncNow(accountID: world.account.id, background: false)

        // Smart Inbox's apply (SetClassification + SetAILabels), before the runtime's own AI worker
        // could claim the job.
        let first = try XCTUnwrap(store.mailboxListMessages(inMailboxPath: "INBOX").first?.id)
        try world.applySmartInboxClassification(to: first)
        XCTAssertEqual(try world.coreString("SELECT smart_category FROM messages WHERE id = '\(first.rawValue)'"), "personal")

        let runtime = try world.runtime()

        // First sync (SyncNow), silent.
        let synced = await runtime.syncAllDirectMailNow()
        XCTAssertNoThrow(try synced[world.account.id]?.get())
        // The list as the phone reads it (the core's MailboxPage); actions check it.
        let inbox = try await runtime.folderRows(accountID: world.account.id, path: "INBOX", limit: 50).map { MessageID($0.id) }
        XCTAssertEqual(inbox.count, 4)
        let messageID = try XCTUnwrap(inbox.first)

        // Inbox actions (MailboxAction).
        let actions = runtime.makeInboxMailActionViewModel()
        for action: InboxMailAction in [.markRead, .markUnread, .flag, .unflag] {
            guard case .succeeded = await actions.perform(action, messageID: messageID.rawValue, shownIn: "INBOX") else {
                return XCTFail("\(action) failed: \(actions.statusMessage ?? "")")
            }
        }
        XCTAssertEqual(try world.coreInt("SELECT is_flagged FROM messages WHERE id = '\(messageID.rawValue)'"), 0)
        let archived = try XCTUnwrap(inbox.dropFirst().first)
        guard case .succeeded = await actions.perform(.archive, messageID: archived.rawValue, shownIn: "INBOX") else {
            return XCTFail("archive failed: \(actions.statusMessage ?? "")")
        }
        let junk = try XCTUnwrap(inbox.dropFirst(2).first)
        guard case .succeeded = await actions.perform(.markAsJunk(junkPath: "Junk"), messageID: junk.rawValue, shownIn: "INBOX") else {
            return XCTFail("junk failed: \(actions.statusMessage ?? "")")
        }

        // User labels (SetMessageLabel).
        try store.establishUserLabel(labelID: BoundaryWorld.labelID, on: messageID, actor: BoundaryWorld.user)
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM message_label_assignments WHERE message_id = '\(messageID.rawValue)' AND source_kind = 'user'"), 1)
        try store.removeUserOrSmartInboxLabel(labelID: BoundaryWorld.labelID, from: messageID, actor: BoundaryWorld.user)
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM message_label_assignments WHERE message_id = '\(messageID.rawValue)'"), 0)

        // Auto Done's log (MarkAutoDone).
        try store.recordAutoDone(messageID: archived, labelID: BoundaryWorld.labelID, accountID: world.account.id, now: Date())
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM auto_done_log WHERE message_id = '\(archived.rawValue)'"), 1)

        // The composer's autosave and discard (SaveDraft / DeleteDraft).
        let composer = runtime.makeComposerViewModel()
        composer.enableAutosave() // as the iPhone's composer sheet does
        composer.markOpened()
        composer.to = "friend@example.test"
        composer.subject = "Autosaved"
        composer.bodyMarkdown = "A draft"
        let saved = await composer.saveBeforeClosing()
        XCTAssertTrue(saved, composer.statusMessage ?? "")
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM drafts WHERE payload_json LIKE '%Autosaved%'"), 1)
        try await composer.discardDraft()
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM drafts WHERE payload_json LIKE '%Autosaved%'"), 0)

        // A send at once (the unsubscribe email: the device-wide draft handler, then SendDraft).
        let outcome = try await runtime.sendUnsubscribeEmail(
            UnsubscribeEmail(to: "unsubscribe@example.test", subject: "Unsubscribe", body: "Please"),
            accountID: world.account.id)
        XCTAssertEqual(outcome, .sent)
        // Its local Sent copy (the core's RecordSent).
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM messages WHERE subject = 'Unsubscribe'"), 1,
                       "\((try? world.coreRows("SELECT 'i', draft_id, state FROM direct_send_intents UNION ALL SELECT 'm', subject, mailbox_path FROM messages UNION ALL SELECT 'd', id, substr(payload_json,1,80) FROM drafts")) ?? [])")

        // Approve and deny on the phone (DeliverApprovedSend / DenySend).
        let approvals = runtime.makeApprovalQueueViewModel()
        let approveID = try world.requestSend(subject: "Approve me")
        let denyID = try world.requestSend(subject: "Deny me")
        try await approvals.deny(requestID: denyID, reason: nil)
        try await approvals.approve(requestID: approveID, username: "", password: "")
        XCTAssertEqual(try world.coreString("SELECT json_extract(payload_json, '$.status') FROM send_requests WHERE id = '\(denyID)'"), "denied")
        XCTAssertEqual(try world.coreString("SELECT json_extract(payload_json, '$.status') FROM send_requests WHERE id = '\(approveID)'"), "sent")
        // The whole history, Sent included (HistoricalSync): the server's Sent copies land on the
        // local ones (the canonical ID of their Message-ID, message-identity-v1), one row each.
        try await world.engine.historicalSync(accountID: world.account.id)
        for subject in ["Unsubscribe", "Approve me"] {
            XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM messages WHERE subject = '\(subject)'"), 1,
                           "\(subject): \((try? world.coreRows("SELECT m.id, mm.mailbox_path, mm.uid FROM messages m LEFT JOIN mailbox_messages mm ON mm.message_id = m.id WHERE m.subject = '\(subject)'")) ?? [])")
            XCTAssertEqual(try world.coreInt("""
                SELECT COUNT(*) FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
                WHERE m.subject = '\(subject)' AND mm.uid_validity > 0
                """), 1, "\(subject): the server's Sent copy was synced onto the local one")
        }

        // Pull to refresh and the background window (SyncNow / RunFor) after mail arrives.
        try await world.deliver(subject: "Boundary arrival")
        let refreshed = await runtime.refreshDirectMailInBackground()
        XCTAssertTrue(refreshed)
        XCTAssertTrue(try store.mailboxListMessages(inMailboxPath: "INBOX").map(\.subject).contains("Boundary arrival"))

        // Sync preferences (SaveSyncPreferences).
        try store.saveSyncPreferences(MailSyncPreferences(accountID: world.account.id, recentMessageLimit: 500))
        XCTAssertEqual(try world.coreInt("SELECT recent_message_limit FROM sync_preferences WHERE account_id = '\(world.account.id.rawValue)'"), 500)

        // Label definitions (MailLabelWrite).
        try store.saveMailLabel(MailLabelDefinition(
            id: "lbl_boundary_temp", title: "Temporary", description: "", isSmartInboxEnabled: false,
            scope: .allAccounts, createdAt: Date(), updatedAt: Date()))
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM mail_labels WHERE id = 'lbl_boundary_temp'"), 1)
        try store.deleteMailLabel(id: "lbl_boundary_temp")
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM mail_labels WHERE id = 'lbl_boundary_temp'"), 0)

        // A rule's actions on existing mail (RecordRuleActions): held in the core, run by its
        // journal; no Swift write-back job, so nothing runs twice.
        let ruled = try XCTUnwrap(inbox.last)
        let jobsBeforeRule = try store.jobs(limit: 1_000).map(\.id)
        _ = try store.enqueueMailRuleActions(
            messageID: ruled, accountID: world.account.id, actions: [.markAsRead, .skipInbox], sourceRuleIDs: ["rule_boundary"])
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM mail_rule_message_actions WHERE message_id = '\(ruled.rawValue)'"), 2)
        // (No mailbox job kind exists since P4-g; nor does any job queue for it.)
        XCTAssertEqual(try store.jobs(limit: 1_000).map(\.id), jobsBeforeRule)

        // Account setup and deletion (CacheAccountSetup, PurgeAccountMail).
        let second = Account(
            id: AccountID("acc_boundary_second_test"), displayName: "Second", email: EmailAddress("second@example.test"),
            imapHost: "127.0.0.1", imapPort: 993, smtpHost: "127.0.0.1", smtpPort: 465)
        try store.cacheAccountSetup(
            account: second,
            inbox: Mailbox(id: MailboxID("mbx_\(second.id.rawValue)_inbox"), accountID: second.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: second.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM account_mail_sources WHERE account_id = '\(second.id.rawValue)'"), 1)
        // Every audit row has an owner (one the core hadn't written yet would block deletion).
        let ambiguous = try await store.databasePool.read {
            try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM audit_entries WHERE ownership_kind = 'ambiguous'")
        }
        XCTAssertEqual(ambiguous, 0)
        try await store.deleteDirectAccountData(accountID: second.id, expectedSourceGeneration: 1, credentials: world.vault)
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM account_mail_sources WHERE account_id = '\(second.id.rawValue)'"), 0)
        XCTAssertFalse(store.accounts.contains { $0.id == second.id })

        await runtime.shutdown()
        // No Swift write to a moved table was refused, even one a caller swallowed.
        let refusals = Self.refusalsLock.withLock { Self.readOnlyRefusals }
        XCTAssertFalse(refusals.isEmpty, "the error log saw the deliberate write's refusal: \(refusals)")
        XCTAssertEqual(refusals.filter { !$0.contains("UPDATE messages SET is_flagged = 0 WHERE id = 'none'") }, [])
    }
}

/// A writer core with its own IMAP/SMTP fixture, an app DB beside it (seeded before the proof
/// starts, as account setup left it), the phone's engine on that core, and every store attaching
/// the core's file read-only.
private final class BoundaryWorld: @unchecked Sendable {
    static let labelID = "lbl_boundary"
    static let aiPayloadJSON = #"{"operation":"recategorizeInbox","recordID":"","providerID":"deterministic","conversation":[],"smartInboxRunRequest":{"mode":"incremental","scope":{"allAccounts":{}}},"smartInboxClassifierIdentity":{"providerID":"deterministic","modelID":"deterministic-local","promptVersion":"2026-07-23","schemaVersion":"smart-inbox-triage-labels-v2"},"enqueueOnly":false}"#
    static let user = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    let root: URL
    let url: URL
    let core: PlainpostCore
    let vault = InMemoryCredentialVault()
    let account: Account
    let engine: IOSCoreMailEngine
    let store: SQLiteMailStore
    private let fixture: CoreAPIV1.DebugIMAPFixtureStarted
    private let email = "reader@example.test"

    init() async throws {
        PlainpostCoreRuntime.startForTesting()
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("iwb-\(UUID().uuidString.prefix(8))", isDirectory: true)
        let directory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let host = CoreSecretHost(vault: vault)
        core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true, allowTestAnchors: true,
                                 newMailWindow: .seconds(24 * 60 * 60)),
            hostHandler: { request in
                guard let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
        guard case .debugIMAPFixtureStarted(let fixture) = try core.call(.debugStartIMAPFixture(.init(
            username: email, password: "incoming", messageCount: 4))) else { throw CancellationError() }
        self.fixture = fixture

        url = root.appendingPathComponent("p.sqlite")
        account = Account(
            id: AccountID("acc_boundary_example_test"), displayName: "Reader", email: EmailAddress(email),
            imapHost: fixture.host, imapPort: UInt16(fixture.port), smtpHost: fixture.host, smtpPort: fixture.smtpPort ?? 587)
        // As account setup left it: the account, its Direct source and Inbox, a user label.
        // The seed only writes through a test seeding attach; the proof's stores attach read-only.
        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        let seed = try SQLiteMailStore(path: url.path)
        try seed.migrate()
        try seed.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_\(account.id.rawValue)_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        try seed.saveMailLabel(MailLabelDefinition(
            id: Self.labelID, title: "Boundary", description: "Mail about the boundary", isSmartInboxEnabled: true,
            scope: .allAccounts, createdAt: Date(), updatedAt: Date()))
        try await vault.store(Data("incoming".utf8), for: MailCredentialKeys.imapPassword(account.id))
        try await vault.store(Data("incoming".utf8), for: MailCredentialKeys.smtpPassword(account.id))

        CoreAttachSeedingForTesting.isOn = false
        engine = IOSCoreMailEngine.shared(core: core)
        // The core's registry has the seeded row; its engine learns the account (with the fixture's TLS) as
        // `AddAccount` would leave it (CR-6).
        try CoreTestRegistry.register(account, on: core, imap: .ssl, smtp: .startTLS)
        store = try SQLiteMailStore(path: url.path)
    }

    @MainActor func runtime() throws -> PlainpostAppRuntime {
        try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: url,
                runtimeDependencies: IOSLocalMailRuntimeDependencies(credentials: vault, coreMail: engine)),
            notificationScheduler: NoopLocalNotificationScheduler())
    }

    func close() async {
        CoreAttachSeedingForTesting.isOn = false
        core.close()
        try? FileManager.default.removeItem(at: root)
    }

    /// A send request of a new draft, as an agent would ask (`RequestSend` in the core).
    func requestSend(subject: String) throws -> String {
        let draft = Draft(
            id: DraftID("drf_\(UUID().uuidString.lowercased())"), accountID: account.id, from: account.email,
            to: [EmailAddress("friend@example.test")], cc: [], bcc: [], subject: subject, bodyPlain: "Hello",
            createdBy: Self.user.id, aiGenerated: false, sourceThreadID: nil)
        try core.saveDraft(draft)
        return try core.requestSend(draftID: draft.id, actor: Self.user, reason: nil).request.id
    }

    /// New mail on the fixture's server.
    func deliver(subject: String) async throws {
        let anchor = try XCTUnwrap(fixture.certificateDER.flatMap { Data(base64Encoded: $0) })
        try await FixtureIMAPAppender.append(
            host: fixture.host, port: UInt16(fixture.port), anchorDER: anchor, username: email, password: "incoming",
            message:
            "From: Sender <post@example.test>\r\nTo: \(email)\r\nSubject: \(subject)\r\nMessage-ID: <\(UUID().uuidString)@example.test>\r\n\r\nArrived\r\n")
    }

    /// Smart Inbox's job, as the AI runtime runs it: work prepared, classified, applied.
    func applySmartInboxClassification(to messageID: MessageID) throws {
        let input = try XCTUnwrap(store.smartInboxClassificationInputs(scope: .allAccounts).first { $0.message.id == messageID })
        let identity = SmartInboxClassifierIdentity(
            providerID: "deterministic", modelID: "deterministic-local", schemaVersion: "schema-v1", promptVersion: "prompt-v1")
        let job = try store.enqueueJob(.init(
            kind: .aiOperation, payloadJSON: Self.aiPayloadJSON,
            idempotencyKey: "boundary-\(UUID().uuidString)"))
        let claimed = try XCTUnwrap(store.claimNextJob(allowedKinds: [.aiOperation]))
        let lease = try XCTUnwrap(claimed.leaseToken)
        try store.prepareSmartInboxWork(jobID: job.id, leaseToken: lease, seeds: [
            .init(ordinal: 0, messageID: messageID.rawValue, sourceFingerprint: SmartInboxClassificationFingerprint.message(
                input, classifierDiscriminator: identity.discriminator)),
        ])
        _ = try store.recordSmartInboxClassification(
            jobID: job.id, leaseToken: lease, ordinal: 0,
            classification: .init(messageID: messageID, category: .personal, priority: .high, requiresAction: true, confidence: 0.9,
                                  labelMatches: [.init(labelID: Self.labelID, confidence: 0.9)]),
            providerID: identity.providerID, modelID: identity.modelID,
            classifierDiscriminator: identity.discriminator, actor: Self.user)
        _ = try store.applySmartInboxWork(jobID: job.id, leaseToken: lease, actor: Self.user)
        try store.completeJob(id: job.id, leaseToken: lease, resultArtifactID: nil)
    }

    /// Reads the core's own file (not through the app DB).
    func coreInt(_ sql: String) throws -> Int? {
        try coreQueue().read { try Int.fetchOne($0, sql: sql) }
    }

    func coreString(_ sql: String) throws -> String? {
        try coreQueue().read { try String.fetchOne($0, sql: sql) }
    }

    func coreRows(_ sql: String) throws -> [String] {
        try coreQueue().read { try Row.fetchAll($0, sql: sql).map(\.description) }
    }

    private func coreQueue() throws -> DatabaseQueue {
        var configuration = Configuration()
        configuration.readonly = true
        return try DatabaseQueue(path: root.appendingPathComponent("Core/core-mail.sqlite").path, configuration: configuration)
    }
}
