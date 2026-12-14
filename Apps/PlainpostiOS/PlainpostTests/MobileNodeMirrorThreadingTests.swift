import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostIOSRuntime
import PlainpostNodeMailMode
import PlainpostNodeTransport
import PlainpostSecrets
import PlainpostProtocolTypes
import SQLite3
import XCTest
@testable import Plainpost
@testable import PlainpostUI
import PlainpostNodeSeeding

/// The iPhone's Sync Node mirror threads through the core (Spec A phase 5, decision 11; P5-h2): the fixture Sync
/// Node (`DebugTwoAccountNodeSender` with its conversation) mirrored into grace's account by the core's own Node client
/// (P6-h1: `IOSCoreNodeClient`, the app's fixture client, its wire served in the app through `DebugRouteNodeToHost`).
/// A Sync Node account keeps header grouping: a reply that names only its direct parent, mirrored before that parent,
/// joins the fixture message's conversation once the parent arrives, and the Node's Gmail thread ID is stored without
/// changing it.
final class MobileNodeMirrorThreadingTests: XCTestCase {
    private var directory: URL!
    private var core: PlainpostCore?
    private var client: IOSCoreNodeClient?

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-mobile-mirror-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    override func tearDown() async throws {
        try? await client?.stop()
        CoreNodeSessionHost.install(nil)
        CoreNodeSwitchHost.install(nil)
        core?.close()
        try? FileManager.default.removeItem(at: directory)
    }

    func testTheFixtureNodesConversationStaysOneConversationOnThePhone() async throws {
        let url = directory.appendingPathComponent("plainpost.sqlite")
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: url)
        try FileManager.default.createDirectory(at: coreFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        // The app's own host-request registry answers the core (custody, facts, the switch, the fixture's wire).
        let core = try PlainpostCore(configuration: .init(dataDirectory: coreFile.deletingLastPathComponent(), role: .writer, debugHooks: true),
                                     hostHandler: { request in try await CoreHostRequests.answer(request) })
        self.core = core
        try Self.openCoreStore(core)
        let store = try SQLiteMailStore(path: url.path, coreStore: .file(coreFile.path))
        try store.migrate()

        let grace = Account(id: AccountID("acc-grace"), displayName: "Grace", email: EmailAddress("grace@example.test"),
                            imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        try store.cacheAccounts([grace])
        let logical = try NodeSyncCodec.encodeLogicalMailboxID(LogicalMailboxID(rawValue: Data(repeating: 2, count: 32))!)
        let current = try store.mailSource(accountID: grace.id)
        _ = try CoreNodeMirrorStore(core: core, appStore: store).replaceMailSource(
            current.nodeBacked(nodeID: DebugTwoAccountNodeSender.nodeID, logicalMailboxID: logical,
                               providerIdentity: "grace@example.test"),
            expectedGeneration: current.generation
        )

        // The phone's Node client over this core, its wire answered by the fixture Node in the app.
        let sender = DebugTwoAccountNodeSender(conversation: true)
        let seen = DebugProbeLog()
        let client = try IOSCoreNodeClient.debugFixture(nodeID: DebugTwoAccountNodeSender.nodeID, endpoint: "https://node.example.ts.net:443") { method, path, body in
            do {
                let response = try await sender.send(method: method, path: path, body: body, maximumResponseBytes: 50 << 20)
                seen.add("\(method) \(path) \(response.statusCode)")
                return response
            } catch {
                seen.add("\(method) \(path) threw \(error)")
                throw error
            }
        }
        self.client = client
        client.attach(core: core, store: store, moving: { false }, observeEvents: nil)
        try await client.start()
        let passed = await client.mirrorPass(before: Date().addingTimeInterval(30))
        if !passed {
            let status: String
            do {
                let response = try await client.appSender.send(method: "GET", path: "/v1/status", body: Data(), maximumResponseBytes: 1 << 20)
                status = "status \(response.statusCode)"
            } catch { status = "status threw \(error)" }
            XCTFail("the core's mirror passed against the fixture Node; \(status); requests: \(seen.all)")
        }

        let id = { (node: String) throws -> MessageID in
            try XCTUnwrap(store.mirroredMessageID(forNodeMessageID: node, accountID: grace.id), node)
        }
        let fixture = try id("gm2.00000000000000000000000000000000000000a2")
        let threads = try [fixture, try id("conv.reply"), try id("conv.late")].map { messageID in
            try XCTUnwrap(try store.messageSummary(id: messageID)?.threadID, messageID.rawValue)
        }
        XCTAssertEqual(Set(threads).count, 1, "one conversation: \(threads)")
        XCTAssertEqual(Set(store.messages(accountID: grace.id).map(MailThreading.listGroupKey(for:))), [threads[0].rawValue])

        // The core's file, read-only: what the core wrote.
        XCTAssertEqual(try Self.strings(coreFile, "SELECT id FROM threads WHERE account_id = '\(grace.id.rawValue)'"),
                       [threads[0].rawValue], "the late reply's own thread row went when it moved")
        XCTAssertEqual(try Self.strings(coreFile, "SELECT DISTINCT provider_thread_id FROM messages WHERE account_id = '\(grace.id.rawValue)' AND provider_thread_id IS NOT NULL"),
                       [DebugTwoAccountNodeSender.conversationThreadID])
        // The core commits a mirror page as one batch and threads it once (decision 20, P6-m): the late reply and its
        // parent arrive in one page, so nothing has to move afterwards (the Swift mirror's per-message writes logged a
        // `rethreaded` move here).
        XCTAssertEqual(try Self.strings(coreFile, "SELECT kind FROM core_changes WHERE kind = 'rethreaded'"), [],
                       "one page, threaded once: no move")
    }

    /// One text column of `sql` over the file, read-only.
    private static func strings(_ file: URL, _ sql: String) throws -> [String] {
        var database: OpaquePointer?
        guard sqlite3_open_v2(file.path, &database, SQLITE_OPEN_READONLY, nil) == SQLITE_OK else {
            sqlite3_close(database)
            throw NSError(domain: "MobileNodeMirrorThreadingTests", code: 2)
        }
        defer { sqlite3_close(database) }
        var statement: OpaquePointer?
        guard sqlite3_prepare_v2(database, sql, -1, &statement, nil) == SQLITE_OK else {
            throw NSError(domain: "MobileNodeMirrorThreadingTests", code: 3,
                          userInfo: [NSLocalizedDescriptionKey: String(cString: sqlite3_errmsg(database))])
        }
        defer { sqlite3_finalize(statement) }
        var values: [String] = []
        while sqlite3_step(statement) == SQLITE_ROW {
            values.append(String(cString: sqlite3_column_text(statement, 0)))
        }
        return values
    }

    /// The core creates its file on its first store op; this one writes nothing.
    private static func openCoreStore(_ core: PlainpostCore) throws {
        let response = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        guard String(decoding: response, as: UTF8.self).contains(#""ok":true"#) else {
            throw NSError(domain: "MobileNodeMirrorThreadingTests", code: 1,
                          userInfo: [NSLocalizedDescriptionKey: String(decoding: response, as: UTF8.self)])
        }
    }
}


/// Undo Send on a Direct account on the iPhone (P6-j2, decision 13), app-hosted: the phone's writer core in the
/// app's process, its `CoreMailStoreWriter` and reader installed as the app installs them, `CoreUndoSendJobs` over
/// the store and the shared coordinator. Send schedules the core's job at the generation of Send; Undo cancels it;
/// an account moved to a Sync Node during the window fails the job (`sourceChanged`) and keeps the draft.
@MainActor
final class MobileUndoSendDirectJobTests: XCTestCase {
    private var directory: URL!
    private var core: PlainpostCore?
    private var store: SQLiteMailStore!
    private let account = Account(id: AccountID("acc_phone_undo"), displayName: "Phone", email: EmailAddress("phone@example.test"),
                                  imapHost: "imap.example.test", smtpHost: "smtp.example.test")

    override func setUp() async throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-mobile-undo-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let url = directory.appendingPathComponent("plainpost.sqlite")
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: url)
        try FileManager.default.createDirectory(at: coreFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        let core = try PlainpostCore(configuration: .init(dataDirectory: coreFile.deletingLastPathComponent(), role: .writer, debugHooks: true))
        self.core = core
        CoreMailStoreWriter.install(on: core)
        CoreMailStoreReader.install(on: core)
        // A send job of an account the core doesn't know yet waits for its registration (CR-11), so register it
        // as the app's engine does; the servers are never reached (the account moves before the job is due).
        try core.registerAccount(CoreAPIV1.RegisterAccount(
            accountID: account.id.rawValue, email: account.email.rawValue, username: account.email.rawValue,
            servers: .init(imap: .init(host: account.imapHost, port: 993, security: .ssl),
                           smtp: .init(host: account.smtpHost, port: 587, security: .startTLS)),
            authKind: .password,
            secretRefs: .init(imapPassword: PlainpostCore.secretRef(account.id, .imapPassword),
                              smtpPassword: PlainpostCore.secretRef(account.id, .smtpPassword))))
        store = try SQLiteMailStore(path: url.path, coreStore: .file(coreFile.path))
        try store.migrate()
        try store.cacheAccountSetup(
            account: account,
            inbox: Mailbox(id: MailboxID("mbx_acc_phone_undo_inbox"), accountID: account.id, name: "INBOX", path: "INBOX",
                           specialUse: "\\Inbox"),
            source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                          logicalMailboxID: nil, providerIdentity: nil, generation: 1))
    }

    override func tearDown() async throws {
        if let core {
            CoreMailStoreReader.uninstall(from: core)
            CoreMailStoreWriter.uninstall(from: core)
            core.close()
        }
        store = nil
        try? FileManager.default.removeItem(at: directory)
    }

    private func savedDraft(_ id: String) throws -> Draft {
        let draft = Draft(id: DraftID(id), accountID: account.id, from: account.email, to: [EmailAddress("friend@example.test")],
                          cc: [], bcc: [], subject: "Phone undo \(id)", bodyPlain: "Hi", createdBy: "local-user",
                          aiGenerated: false, sourceThreadID: nil)
        _ = try store.coreMailWriter?.saveDraft(draft, expectedHash: nil)
        return draft
    }

    private func jobs() throws -> [CoreAPIV1.CoreJob] {
        try store.coreReads().jobs(.init(accountID: account.id.rawValue))
    }

    private func waitUntil(_ condition: @MainActor () throws -> Bool) async throws {
        for _ in 0..<600 {
            if try condition() { return }
            try await Task.sleep(for: .milliseconds(50))
        }
        XCTFail("Condition was not met.")
    }

    func testAnAccountMovedDuringTheWindowFailsTheJobAndKeepsTheDraft() async throws {
        let draft = try savedDraft("drf_phone_moved")
        let subject = UndoSendCoordinator(sender: UnconfiguredDirectComposerSender(), delay: .seconds(1),
                                          nodeOutcomePolls: 40, nodeOutcomeInterval: .milliseconds(250))
        subject.directJobs = CoreUndoSendJobs(store: store)
        let snapshot = ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: nil)
        XCTAssertTrue(subject.schedule(draft: draft, restoring: snapshot))
        try await waitUntil { try self.jobs().count == 1 }
        XCTAssertEqual(try jobs().first?.expectedSourceGeneration, 1)

        let source = try store.mailSource(accountID: account.id)
        _ = try CoreNodeMirrorStore(core: try XCTUnwrap(core), appStore: store).replaceMailSource(
            source.nodeBacked(nodeID: "6f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f",
                              logicalMailboxID: String(repeating: "A", count: 43), providerIdentity: account.email.rawValue),
            expectedGeneration: source.generation)

        try await waitUntil { subject.hasFailedSend }
        XCTAssertEqual(subject.snackbarState, .failed(snapshot: snapshot, reason: UndoSendDirectJobFailure.sourceChanged.reason))
        XCTAssertEqual(try jobs().first?.failure, .sourceChanged)
        XCTAssertEqual(try store.draft(id: draft.id).id, draft.id, "the draft stays in Drafts")
    }

    func testUndoCancelsThePhonesJob() async throws {
        let draft = try savedDraft("drf_phone_undo")
        let subject = UndoSendCoordinator(sender: UnconfiguredDirectComposerSender(), delay: .seconds(10))
        subject.directJobs = CoreUndoSendJobs(store: store)
        let snapshot = ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: nil)
        subject.schedule(draft: draft, restoring: snapshot)
        try await waitUntil { try self.jobs().count == 1 }
        let restored = await subject.undo()
        XCTAssertEqual(restored, snapshot)
        XCTAssertTrue(try jobs().isEmpty)
        XCTAssertEqual(try store.draft(id: draft.id).id, draft.id)
    }
}

private final class DebugProbeLog: @unchecked Sendable {
    private let lock = NSLock()
    private var lines: [String] = []
    var all: [String] { lock.withLock { lines } }
    func add(_ line: String) { lock.withLock { lines.append(line) } }
}
