import Foundation
import GRDB
import XCTest
import PlainpostAccounts
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostCoreTestSupport
import PlainpostTestSupport
@testable import PlainpostCLI
@testable import PlainpostServiceIPC
@testable import PlainpostService
import PlainpostNodeSeeding

/// The Mac's write boundary (phase 4 plan, decision 6; P4-f2): with the Mac's mail on the
/// service's writer core, no service mail path writes a moved table through the attach. The
/// composition is the service's (`PlainpostServiceOperations` with its `CoreMailEngine`, the
/// installed `CoreMailStoreWriter`, the monitor over the core's IDLE, Node mail mode's
/// `CoreNodeHostMailWriter`) and so are its connections: since P6-f a production store attaches nothing
/// (P4-f3 attached the core's file read-only), so a Swift write to a moved table fails ("no such table", or
/// `CoreWriteBoundaryError` before any SQL) instead of landing in the core's file. Only the seed
/// before the proof writes through a test seeding attach (`CoreAttachSeedingForTesting`). Each flow then checks
/// the core's file holds its result. The flows are the foreground operations the app, the CLI
/// and the local server send the service.
final class MacServiceWriteBoundaryTests: XCTestCase {
    private var world: MacBoundaryWorld!

    nonisolated(unsafe) static var readOnlyRefusals: [String] = []
    static let refusalsLock = NSLock()

    override class func setUp() {
        super.setUp()
        Database.logError = { code, message in
            // A write to a moved table on a production connection: SQLITE_READONLY through a read-only attach
            // (P4-f3), or "no such table" since P6-f, when release connections attach nothing (decision 8).
            guard code.primaryResultCode == .SQLITE_READONLY
                || (code.primaryResultCode == .SQLITE_ERROR && message.contains("no such table")) else { return }
            refusalsLock.withLock { readOnlyRefusals.append(message) }
        }
    }

    override func tearDown() async throws {
        await world?.close()
        world = nil
        try await super.tearDown()
    }

    /// The proof, over the production attach (read-only on every connection since P4-f3).
    func testMacServiceMailFlowsWriteNoMovedTableThroughTheProductionAttach() async throws {
        Self.refusalsLock.withLock { Self.readOnlyRefusals = [] }
        world = try await MacBoundaryWorld()
        let world = try XCTUnwrap(world)
        let store = world.store
        let operations = world.operations
        let accountID = world.account.id
        XCTAssertNotNil(store.coreMailWriter, "the service's engine installs the core's writer for its file")
        XCTAssertFalse(store.coreStoreSeeding, "a production store: no seeding attach")
        do {
            try await store.databasePool.write { try $0.execute(sql: "UPDATE messages SET is_flagged = 0 WHERE id = 'none'") }
            XCTFail("a moved table is writable on the app DB's connection")
        } catch {}

        // The runtime opens: the monitor resumes the core, which watches its registry's accounts (IDLE on INBOX).
        await operations.reopenRuntimeConstruction()
        XCTAssertEqual(try store.registryAccounts().map(\.accountID), [accountID.rawValue])

        // The user's refresh (SyncNow).
        guard case .inboxSync = try await operations.perform(.inboxSync(.init(accountID: accountID, trigger: .manual))) else {
            return XCTFail("inboxSync answered another result")
        }
        let inbox = try store.mailboxListMessages(inMailboxPath: "INBOX").map(\.id)
        XCTAssertEqual(inbox.count, 4)
        let first = try XCTUnwrap(inbox.first)

        // Inbox actions: read state and the star store first on the writer core (the app's core channel's
        // `MailboxAction`, client-runtime A5; the typed read-state operations are retired, agent-actions section 16),
        // leaving at once without a window.
        let core = world.engine.core
        func storeFirst(_ action: CoreAPIV1.MailboxActionAction, _ id: MessageID, destination: String? = nil) async throws {
            guard case .mailIntentDispatch = try await core.coreSubmit(.mailboxAction(.init(
                accountID: accountID.rawValue, messageID: id.rawValue, action: action, destination: destination,
                operationID: UUID().uuidString.lowercased(), undoWindowMs: 0))) else { return XCTFail("\(action) answered another result") }
        }
        try await storeFirst(.markRead, first)
        try await storeFirst(.markUnread, first)
        XCTAssertEqual(try world.coreInt("SELECT is_seen FROM messages WHERE id = '\(first.rawValue)'"), 0)
        try await storeFirst(.flag, first)
        XCTAssertEqual(try world.coreInt("SELECT is_flagged FROM messages WHERE id = '\(first.rawValue)'"), 1)
        try await storeFirst(.unflag, first)
        XCTAssertEqual(try world.coreInt("SELECT is_flagged FROM messages WHERE id = '\(first.rawValue)'"), 0)
        // The CLI's Done and delete (agent-actions slice 8): the person's PerformActions over the CLI's core channel,
        // admitted as the service admits them from the CLI's connection.
        let cli = CLIPersonActions(channel: CLIConnectionCoreChannel(core: core))
        let archived = inbox[1]
        guard case .result(let archive) = await cli.perform(.mailArchive(.init(messageIDs: [archived.rawValue], shownIn: "INBOX"))) else {
            return XCTFail("archive answered no result")
        }
        XCTAssertEqual(archive.status, .done, "\(archive)")
        XCTAssertEqual(try world.coreString("SELECT group_concat(mailbox_path) FROM mailbox_messages WHERE message_id = '\(archived.rawValue)'"), "Archive")
        let deleted = inbox[2]
        guard case .result(let delete) = await cli.perform(.mailTrash(.init(messageIDs: [deleted.rawValue], shownIn: "INBOX"))) else {
            return XCTFail("delete answered no result")
        }
        XCTAssertEqual(delete.status, .done, "\(delete)")
        XCTAssertEqual(try world.coreString("SELECT group_concat(mailbox_path) FROM mailbox_messages WHERE message_id = '\(deleted.rawValue)'"), "Trash")
        let moved = inbox[3]
        try await storeFirst(.move, moved, destination: "Junk")
        XCTAssertEqual(try world.coreString("""
            SELECT group_concat(mailbox_path) FROM mailbox_messages WHERE message_id = '\(moved.rawValue)'
            """), "Junk")

        // User labels: the CLI's label add and remove, the person's PerformActions too.
        guard case .result(let added) = await cli.perform(.mailLabelAdd(.init(messageIDs: [first.rawValue], labelID: MacBoundaryWorld.labelID))) else {
            return XCTFail("label add answered no result")
        }
        XCTAssertEqual(added.status, .done, "\(added)")
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM message_label_assignments WHERE message_id = '\(first.rawValue)' AND source_kind = 'user'"), 1)
        guard case .result(let removed) = await cli.perform(.mailLabelRemove(.init(messageIDs: [first.rawValue], labelID: MacBoundaryWorld.labelID))) else {
            return XCTFail("label remove answered no result")
        }
        XCTAssertEqual(removed.status, .done, "\(removed)")
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM message_label_assignments WHERE message_id = '\(first.rawValue)'"), 0)

        // A composed draft (SaveDraft), its server copy (SyncDraftToServer), its send (SendDraft) and
        // the Sent copy.
        let draft = try store.createDraft(world.draft(subject: "Boundary send"), actor: MacBoundaryWorld.user)
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM drafts WHERE id = '\(draft.id.rawValue)'"), 1)
        let synced = try await operations.syncDraftToServer(draftID: draft.id.rawValue, mailbox: "Drafts")
        XCTAssertNotNil(synced.serverDraftUID)
        let stored = try store.draft(id: draft.id)
        guard case .deliverDirectDraft = try await operations.perform(.deliverDirectDraft(.init(
            draftID: draft.id.rawValue, expectedHash: stored.contentHash, actorID: MacBoundaryWorld.user.id))) else {
            return XCTFail("deliverDirectDraft answered another result")
        }
        XCTAssertEqual(try world.coreString("SELECT state FROM direct_send_intents WHERE draft_id = '\(draft.id.rawValue)'"), "sent")
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM messages WHERE subject = 'Boundary send'"), 1)

        // Agent approvals: the request (RequestSend), approve (DeliverApprovedSend), deny (DenySend).
        let approve = try store.requestSend(
            draftID: try store.createDraft(world.draft(subject: "Approve me"), actor: MacBoundaryWorld.user).id,
            actor: MacBoundaryWorld.agent, reason: "agent")
        let deny = try store.requestSend(
            draftID: try store.createDraft(world.draft(subject: "Deny me"), actor: MacBoundaryWorld.user).id,
            actor: MacBoundaryWorld.agent, reason: "agent")
        _ = try await operations.perform(.approveSend(.init(requestID: approve.id, actorID: MacBoundaryWorld.user.id)))
        _ = try await operations.perform(.denySend(.init(requestID: deny.id, actorID: MacBoundaryWorld.user.id)))
        XCTAssertEqual(try world.coreString("SELECT json_extract(payload_json, '$.status') FROM send_requests WHERE id = '\(approve.id.rawValue)'"), "sent")
        XCTAssertEqual(try world.coreString("SELECT json_extract(payload_json, '$.status') FROM send_requests WHERE id = '\(deny.id.rawValue)'"), "denied")

        // Approval jobs a Direct account queued before the switch (Swift `approved-delivery` and
        // `deny-send` durable jobs): the runtime decides them on the core, never on the Swift path.
        let queuedApprove = try store.requestSend(
            draftID: try store.createDraft(world.draft(subject: "Queued approval"), actor: MacBoundaryWorld.user).id,
            actor: MacBoundaryWorld.agent, reason: "agent")
        let queuedDeny = try store.requestSend(
            draftID: try store.createDraft(world.draft(subject: "Queued denial"), actor: MacBoundaryWorld.user).id,
            actor: MacBoundaryWorld.agent, reason: "agent")
        var preSwitchJobIDs: Set<String> = []
        for (kind, request) in [(PlainpostOperationKind.approvedDelivery, queuedApprove), (.denySend, queuedDeny)] {
            let input = PlainpostApprovalDecisionInput(requestID: request.id, actorID: MacBoundaryWorld.user.id)
            preSwitchJobIDs.insert(try store.enqueueJob(PlainpostJobRequest(
                kind: kind, payloadJSON: String(decoding: try JSONEncoder().encode(input), as: UTF8.self),
                priority: 100, maxAttempts: 1, idempotencyKey: "\(kind.rawValue):\(request.id.rawValue)")).id)
        }
        _ = try await operations.processBackgroundJobs()
        XCTAssertEqual(try world.coreString("SELECT json_extract(payload_json, '$.status') FROM send_requests WHERE id = '\(queuedApprove.id.rawValue)'"), "sent")
        XCTAssertEqual(try world.coreString("SELECT json_extract(payload_json, '$.status') FROM send_requests WHERE id = '\(queuedDeny.id.rawValue)'"), "denied")
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM core_mutations WHERE kind = 'approvedDelivery' AND idempotency_key = 'approved-delivery:\(queuedApprove.id.rawValue)' AND state = 'completed'"), 1)
        XCTAssertEqual(try store.jobs(limit: 1_000).filter { preSwitchJobIDs.contains($0.id) }.map(\.state), [.completed, .completed])

        // A browser reply (RequestSend under its key, then DeliverApprovedSend).
        let browserDraft = try store.createDraft(world.draft(
            subject: "Browser reply", id: "drf_browser_\(UUID().uuidString.lowercased())", createdBy: "browser-extension-user"),
            actor: MacBoundaryWorld.browser)
        guard case .deliverBrowserReply(let reply) = try await operations.perform(.deliverBrowserReply(.init(
            draftID: browserDraft.id.rawValue, expectedHash: browserDraft.contentHash, idempotencyKey: "boundary-key"))) else {
            return XCTFail("deliverBrowserReply answered another result")
        }
        XCTAssertEqual(reply.state, "sent")
        // The same key again: the receipt, nothing sent twice.
        guard case .deliverBrowserReply(let again) = try await operations.perform(.deliverBrowserReply(.init(
            draftID: browserDraft.id.rawValue, expectedHash: browserDraft.contentHash, idempotencyKey: "boundary-key"))) else {
            return XCTFail("deliverBrowserReply answered another result")
        }
        XCTAssertEqual(again.state, "sent")
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM messages WHERE subject = 'Browser reply'"), 1)

        // New mail while the runtime is open: the core's IDLE watch syncs it, and the service's replay
        // queues its alert (NewMail → mac_new_mail_events).
        try await world.deliver(subject: "Boundary arrival")
        var arrived = false
        for _ in 0..<200 where !arrived {
            arrived = try store.mailboxListMessages(inMailboxPath: "INBOX").contains { $0.subject == "Boundary arrival" }
            if !arrived { try await Task.sleep(for: .milliseconds(50)) }
        }
        XCTAssertTrue(arrived, "IDLE brought the new mail in; core log: \(world.logs.joined(separator: " | "))")

        // Real-time monitoring off (a saved preference): the core stops the account's IDLE watch, so
        // new mail waits for a pass; back on, the watch syncs it again. The account is still polled
        // (`MailMonitorSchedule`, R4 M7): the change runs its passes at once, then the next is 5
        // minutes away, so mail delivered once they're over waits.
        var preferences = try store.syncPreferences(accountID: accountID)
        preferences.realTimeMonitoringEnabled = false
        try store.saveSyncPreferences(preferences)
        try await world.waitForNoPass(for: .milliseconds(1_500))
        let monitorPassesBefore = world.monitorPasses
        try await world.deliver(subject: "Unwatched arrival")
        try await Task.sleep(for: .milliseconds(1_500))
        // A late account-change signal (the preference save's distributed notification) may still
        // start a monitor pass, which syncs it as polling should; only IDLE must not.
        if world.monitorPasses == monitorPassesBefore {
            XCTAssertFalse(try store.mailboxListMessages(inMailboxPath: "INBOX").contains { $0.subject == "Unwatched arrival" },
                           "IDLE kept watching an account with real-time monitoring off")
        }
        preferences.realTimeMonitoringEnabled = true
        try store.saveSyncPreferences(preferences)
        try await Task.sleep(for: .milliseconds(300))
        try await world.deliver(subject: "Watched again")
        var rewatched = false
        for _ in 0..<200 where !rewatched {
            let subjects = Set(try store.mailboxListMessages(inMailboxPath: "INBOX").map(\.subject))
            rewatched = subjects.isSuperset(of: ["Unwatched arrival", "Watched again"])
            if !rewatched { try await Task.sleep(for: .milliseconds(50)) }
        }
        XCTAssertTrue(rewatched, "monitoring back on, IDLE synced the waiting mail; core log: \(world.logs.joined(separator: " | "))")
        let arrival = try XCTUnwrap(store.mailboxListMessages(inMailboxPath: "INBOX").first { $0.subject == "Boundary arrival" }?.id)
        var alerted = 0
        for _ in 0..<100 where alerted == 0 {
            alerted = try await store.databasePool.read {
                try Int.fetchOne($0, sql: "SELECT COUNT(*) FROM mac_new_mail_events WHERE message_id = ?", arguments: [arrival.rawValue]) ?? 0
            }
            if alerted == 0 { try await Task.sleep(for: .milliseconds(50)) }
        }
        XCTAssertEqual(alerted, 1, "the arrival's alert was queued")

        // The periodic pass (SyncNow{background}) and the whole history (HistoricalSync).
        try await operations.handleRealtimeMailSignal(accountID: accountID, reconcilingRemoteState: true)
        _ = try await operations.perform(.historicalSync(.init(accountID: accountID, trigger: .manual, scope: .completeHistory)))
        // A synced Sent folder doesn't add a second copy of a message sent from here: a direct send's,
        // an approval's (also one queued before the switch) and a browser reply's local copy all have
        // the canonical ID of their Message-ID (message-identity-v1).
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM messages WHERE id LIKE 'msg_sent_%'"), 0)
        for subject in ["Boundary send", "Approve me", "Queued approval", "Browser reply"] {
            XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM messages WHERE subject = '\(subject)'"), 1,
                           "\(subject): \((try? world.coreRows("SELECT m.id, mm.mailbox_path, mm.uid FROM messages m LEFT JOIN mailbox_messages mm ON mm.message_id = m.id WHERE m.subject = '\(subject)'")) ?? [])")
            XCTAssertEqual(try world.coreInt("""
                SELECT COUNT(*) FROM mailbox_messages mm JOIN messages m ON m.id = mm.message_id
                WHERE m.subject = '\(subject)' AND mm.uid_validity > 0
                """), 1, "\(subject): the server's Sent copy was synced onto the local one")
        }

        // Sync preferences (SaveSyncPreferences).
        try store.saveSyncPreferences(MailSyncPreferences(accountID: accountID, recentMessageLimit: 500))
        XCTAssertEqual(try world.coreInt("SELECT recent_message_limit FROM sync_preferences WHERE account_id = '\(accountID.rawValue)'"), 500)

        // No Swift mail job was queued by any of it (the sync/flag/archive kinds are gone, P4-g).
        let mailJobs: Set<PlainpostOperationKind> = [.approvedDelivery, .denySend]
        XCTAssertEqual(try store.jobs(limit: 1_000).filter { mailJobs.contains($0.kind) && !preSwitchJobIDs.contains($0.id) }.map(\.kind), [])

        await operations.beginVaultLockdown()
        let refusals = Self.refusalsLock.withLock { Self.readOnlyRefusals }
        XCTAssertFalse(refusals.isEmpty, "the error log saw the deliberate write's refusal: \(refusals)")
        XCTAssertEqual(refusals.filter { !$0.contains("UPDATE messages SET is_flagged = 0 WHERE id = 'none'") }, [])
    }

    /// The CLI's Smart Inbox batch (agent-actions slice 8) on the service's core: the person's Mark Read, then one
    /// Done per mailbox, as the service admits them from the CLI's connection; every change is the core's. A batch
    /// that fails before anything is Done fails; one that runs through archives every match.
    func testSmartInboxBatchRunsOnTheCoreAsThePerson() async throws {
        world = try await MacBoundaryWorld()
        let world = try XCTUnwrap(world)
        let operations = world.operations
        let accountID = world.account.id
        await operations.reopenRuntimeConstruction()
        _ = try await operations.perform(.inboxSync(.init(accountID: accountID, trigger: .manual)))
        let inbox = try world.store.mailboxListMessages(inMailboxPath: "INBOX")
        XCTAssertEqual(inbox.count, 4)
        let core = world.engine.core

        // Unreachable before any change: nothing Done, the batch fails.
        let unreachable = await CLISmartInboxBatch(matching: inbox).run(CLIPersonActions(channel: nil))
        guard case .refused = unreachable else { return XCTFail("\(unreachable)") }
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'"), 4)

        let ran = await CLISmartInboxBatch(matching: inbox).run(CLIPersonActions(channel: CLIConnectionCoreChannel(core: core)))
        guard case .done(let affected, let unprocessed) = ran else { return XCTFail("\(ran)") }
        XCTAssertEqual(Set(affected), Set(inbox.map(\.id.rawValue)))
        XCTAssertEqual(unprocessed, [])
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM messages WHERE is_seen = 0"), 0, "read first")
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM mailbox_messages WHERE mailbox_path = 'INBOX'"), 0)
        XCTAssertEqual(try world.coreInt("SELECT COUNT(*) FROM mailbox_messages WHERE mailbox_path = 'Archive'"), 4)
        await operations.beginVaultLockdown()
    }

}

/// The CLI's connection to the service's writer core: what the service's listener does with it (admitted for the
/// CLI's capability, re-encoded, then submitted), over the test's core.
private struct CLIConnectionCoreChannel: PlainpostCoreRequestChannel {
    let core: PlainpostCore

    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        let admitted = try PlainpostCoreRequestPolicy.forwardedEnvelope(
            envelope, mode: submit ? .submit : .call, nodeAttachmentsDirectory: nil, capability: .cli)
        return try await PlainpostServiceComposition.coreRequestHandler(core: core)!(admitted, submit)
    }

    func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        throw PlainpostServiceClientError.serviceUnavailable
    }
}

/// A writer core with its own IMAP/SMTP fixture}

/// A writer core with its own IMAP/SMTP fixture, an app DB beside it (as account setup left it),
/// the service's engine on that core, and every store attaching the core's file read-only.
private final class MacBoundaryWorld: @unchecked Sendable {
    static let labelID = "lbl_mac_boundary"
    static let user = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
    static let agent = Actor(id: "agent", kind: .user, displayName: "Agent", permissions: .guiUser)
    static let browser = Actor(id: "browser-extension-user", kind: .user, displayName: "Plainpost Browser Extension", permissions: .guiUser)

    let root: URL
    let url: URL
    let core: PlainpostCore
    let account: Account
    let engine: CoreMailEngine
    let store: SQLiteMailStore
    let operations: PlainpostServiceOperations
    private let fixture: CoreAPIV1.DebugIMAPFixtureStarted
    private let email = "mac-reader@example.test"
    private let logBox = LogBox()
    var logs: [String] { logBox.lock.withLock { logBox.lines } }
    /// The monitor passes (each resumes the core first) so far.
    var monitorPasses: Int { logBox.lock.withLock { logBox.monitorPasses } }

    init() async throws {
        PlainpostCoreRuntime.startForTesting()
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("mwb-\(UUID().uuidString.prefix(8))", isDirectory: true)
        let directory = root.appendingPathComponent("Core", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        url = root.appendingPathComponent("Plainpost.sqlite")

        // The core's file first (the service's writer opens it before the app DB); its SecretStore
        // port answers from the service's vault, made once the store exists.
        let hostBox = SecretHostBox()
        core = try PlainpostCore(
            configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true, allowTestAnchors: true,
                                 syncIdle: true, newMailWindow: .seconds(24 * 60 * 60)),
            hostHandler: { request in
                guard let host = hostBox.host, let result = try await host.answer(request) else { throw CancellationError() }
                return result
            })
        // As account setup left it: the account, its Direct source and Inbox, a user label.
        // The seed only writes through a test seeding attach; the proof's stores attach read-only.
        CoreAttachSeedingForTesting.isOn = true
        defer { CoreAttachSeedingForTesting.isOn = false }
        let seed = try SQLiteMailStore(path: url.path)
        try seed.migrate()
        let assembly = SQLiteCredentialVaultAssembly(store: seed, provider: BoundaryVaultKeyProvider())
        try await assembly.unlockForeground(prompt: "Mac write boundary")
        hostBox.host = CoreSecretHost(vault: assembly.vault)
        guard case .debugIMAPFixtureStarted(let fixture) = try core.call(.debugStartIMAPFixture(.init(
            username: email, password: "incoming", messageCount: 4))) else { throw CancellationError() }
        self.fixture = fixture
        account = Account(
            id: AccountID("acc_mac_boundary_example_test"), displayName: "Reader", email: EmailAddress(email),
            imapHost: fixture.host, imapPort: UInt16(fixture.port), smtpHost: fixture.host, smtpPort: fixture.smtpPort ?? 587)
        try seed.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_\(account.id.rawValue)_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        try seed.saveMailLabel(MailLabelDefinition(
            id: Self.labelID, title: "Boundary", description: "Mail about the boundary", isSmartInboxEnabled: false,
            scope: .allAccounts, createdAt: Date(), updatedAt: Date()))
        try await assembly.vault.store(Data("incoming".utf8), for: MailCredentialKeys.imapPassword(account.id))
        try await assembly.vault.store(Data("incoming".utf8), for: MailCredentialKeys.smtpPassword(account.id))

        CoreAttachSeedingForTesting.isOn = false
        engine = CoreMailEngine(core: core, consumer: ServiceCoreMail.consumer)
        // The core's registry has the seeded row; its engine learns the account (with the fixture's TLS) as
        // `AddAccount` would leave it (CR-6).
        try CoreTestRegistry.register(account, on: core, imap: .ssl, smtp: .startTLS)
        let logBox = logBox
        engine.observeEvents { event in
            if case .log(let line) = event { logBox.lock.withLock { logBox.lines.append(line.message) } }
            if case .syncState = event { logBox.lock.withLock { logBox.lastSyncState = ContinuousClock.now } }
            // The monitor's pass starts by resuming the core (CoreIdleSupervisor); an IDLE sync doesn't.
            if case .log(let line) = event, line.message.contains("lifecycle: foreground") {
                logBox.lock.withLock { logBox.monitorPasses += 1 }
            }
        }
        store = try SQLiteMailStore(path: url.path)
        let serviceAssembly = SQLiteCredentialVaultAssembly(store: store, provider: BoundaryVaultKeyProvider())
        try await serviceAssembly.unlockForeground(prompt: "Mac write boundary")
        operations = PlainpostServiceOperations(
            applicationSupportURL: root, store: store, assembly: serviceAssembly, coreMail: engine,
            nodeMailWriter: CoreNodeMirrorStore(core: core, appStore: store))
    }

    func close() async {
        CoreAttachSeedingForTesting.isOn = false
        core.close()
        try? FileManager.default.removeItem(at: root)
    }

    func draft(subject: String, id: String? = nil, createdBy: String = MacBoundaryWorld.user.id) -> Draft {
        Draft(
            id: DraftID(id ?? "drf_\(UUID().uuidString.lowercased())"), accountID: account.id, from: account.email,
            to: [EmailAddress("friend@example.test")], cc: [], bcc: [], subject: subject, bodyPlain: "Hello",
            createdBy: createdBy, aiGenerated: false, sourceThreadID: nil)
    }

    /// New mail on the fixture's server.
    func deliver(subject: String) async throws {
        let anchor = try XCTUnwrap(fixture.certificateDER.flatMap { Data(base64Encoded: $0) })
        try await FixtureIMAPAppender.append(
            host: fixture.host, port: UInt16(fixture.port), anchorDER: anchor, username: email, password: "incoming",
            message:
            "From: Sender <post@example.test>\r\nTo: \(email)\r\nSubject: \(subject)\r\nMessage-ID: <\(UUID().uuidString)@example.test>\r\n\r\nArrived\r\n")
    }

    /// Waits until no sync pass has reported for `quiet` (at most 20 s): the passes a change
    /// started are over.
    func waitForNoPass(for quiet: Duration) async throws {
        let deadline = ContinuousClock.now + .seconds(20)
        try await Task.sleep(for: quiet)
        while ContinuousClock.now < deadline {
            let last = logBox.lock.withLock { logBox.lastSyncState }
            guard let last, ContinuousClock.now - last < quiet else { return }
            try await Task.sleep(for: .milliseconds(100))
        }
    }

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

private final class LogBox: @unchecked Sendable {
    let lock = NSLock()
    var lines: [String] = []
    var lastSyncState: ContinuousClock.Instant?
    var monitorPasses = 0
}

private final class SecretHostBox: @unchecked Sendable {
    var host: CoreSecretHost?
}

private actor BoundaryVaultKeyProvider: VaultKeyProvider {
    private let key = Data(repeating: 0x4d, count: 32)
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { key }
    func countMatchingItems() async throws -> Int { 1 }
}
