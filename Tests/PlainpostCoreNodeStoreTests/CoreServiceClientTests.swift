import Foundation
import GRDB
import PlainpostCoreBridge
import PlainpostCoreTestSupport
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostServiceIPC
import XCTest
@testable import PlainpostCore
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB

/// P4-f2: the Mac app's writer is `CoreMailStoreWriter` over the XPC core channel (`CoreServiceClient`). A shared
/// `SQLiteMailStore` write made in the app process reaches the service's writer core as its core-api-v1 envelope;
/// the core's refusal comes back as the store error the Swift write throws. The "service" here is a channel that
/// applies the service's admission policy and answers from a real writer core in a temp dir, as the listener does.
final class CoreServiceClientTests: XCTestCase {
    private var root: URL!
    private var core: PlainpostCore!
    private var channel: ServiceCoreChannel!
    private var store: SQLiteMailStore!
    private var directory: URL { root.appendingPathComponent("Core", isDirectory: true) }

    private let account = Account(
        id: AccountID("acc_xpc_writer"), displayName: "XPC", email: EmailAddress("xpc@example.test"),
        imapHost: "imap.example.test", smtpHost: "smtp.example.test"
    )
    private let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory.appendingPathComponent("csc-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
        _ = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        store = try SQLiteMailStore(path: root.appendingPathComponent("p.sqlite").path)
        try store.migrate()
        // The app's writer: the service's core over the channel (no in-process writer is installed).
        channel = ServiceCoreChannel(core: core)
        CoreServiceClient.installAppWriter(channel: channel, coreDirectory: directory)
        XCTAssertTrue(store.coreMailWriter is CoreMailStoreWriter)
        // The account as `AddAccount` leaves it (CR-6): its registry row on the service's core, then setup's cache over
        // the channel.
        try CoreTestRegistry.register(account, on: core, imap: .ssl, smtp: .implicitTLS)
        try XCTUnwrap(store.coreMailWriter).cacheAccountSetup(
            accountID: account.id,
            inbox: Mailbox(id: MailboxID("mbx_acc_xpc_writer_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            directSource: true)
    }

    override func tearDownWithError() throws {
        if let root { CoreServiceClient.uninstallAppWriter(coreDirectory: root.appendingPathComponent("Core", isDirectory: true)) }
        core?.close()
        store = nil
        if let root { try? FileManager.default.removeItem(at: root) }
    }

    private func coreCount(_ sql: String) throws -> Int {
        var configuration = Configuration()
        configuration.readonly = true
        return try DatabaseQueue(path: directory.appendingPathComponent("core-mail.sqlite").path, configuration: configuration)
            .read { try Int.fetchOne($0, sql: sql) ?? -1 }
    }

    private func draft(_ id: String) -> Draft {
        Draft(id: DraftID(id), accountID: account.id, from: account.email, to: [EmailAddress("you@example.test")],
              cc: [], bcc: [], subject: "Over XPC", bodyPlain: "Hello", createdBy: actor.id, aiGenerated: false,
              sourceThreadID: nil)
    }

    func testSharedWritesInTheAppProcessGoToTheServiceCore() throws {
        XCTAssertEqual(channel.kinds, ["AccountStoreWrite"], "account setup's cache went over the channel")
        let saved = try store.createDraft(draft("drf_xpc_1"), actor: actor)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM drafts WHERE id = 'drf_xpc_1'"), 1)
        XCTAssertEqual(channel.kinds.last, "SaveDraft")

        // The browser and AI draft routes' hash-fenced update (LocalServer, CLI): `SaveDraft` over the same hash.
        let edited = try store.updateDraft(id: saved.id, expectedHash: try store.draft(id: saved.id).contentHash,
                                           patch: DraftPatch(subject: "Edited over XPC"), actor: actor)
        XCTAssertEqual(edited.subject, "Edited over XPC")
        XCTAssertEqual(channel.kinds.last, "SaveDraft")
        XCTAssertEqual(try store.draft(id: saved.id).subject, "Edited over XPC")
        XCTAssertThrowsError(try store.updateDraft(id: saved.id, expectedHash: "stale", patch: DraftPatch(subject: "x"), actor: actor)) {
            XCTAssertEqual($0 as? DraftOptimisticUpdateError, .conflict)
        }

        var preferences = try store.syncPreferences(accountID: account.id)
        preferences.recentMessageLimit = 250
        try store.saveSyncPreferences(preferences)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM sync_preferences WHERE recent_message_limit = 250"), 1)

        try store.deleteDraft(id: saved.id, expectedHash: try store.draft(id: saved.id).contentHash, actor: actor,
                              requiredIDPrefix: "drf_", requiredCreatorID: actor.id)
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM drafts WHERE id = 'drf_xpc_1'"), 0)
        XCTAssertEqual(channel.kinds.suffix(1), ["DeleteDraft"])
        XCTAssertFalse(channel.submits.contains(true), "every one of these is a call")
    }

    /// P4-f2: the CLI's and the app's `send cancel` is the core's `CancelSendRequest` (pending → cancelled); the
    /// audit row stays the app DB's, and only a pending request cancels.
    func testCancelSendRequestGoesThroughTheServiceCore() throws {
        let saved = try store.createDraft(draft("drf_xpc_cancel"), actor: actor)
        let request = try store.requestSend(draftID: saved.id, actor: actor, reason: "check")
        XCTAssertEqual(channel.kinds.last, "RequestSend")
        let cancelled = try store.cancelSendRequest(id: request.id, actor: actor)
        XCTAssertEqual(cancelled.status, .cancelled)
        XCTAssertEqual(cancelled.reason, "check")
        XCTAssertEqual(channel.kinds.last, "CancelSendRequest")
        XCTAssertEqual(try coreCount(
            "SELECT COUNT(*) FROM send_requests WHERE id = '\(request.id.rawValue)' AND json_extract(payload_json, '$.status') = 'cancelled'"), 1)
        XCTAssertEqual(store.auditEntries.filter { $0.action == "send.cancel" && $0.targetID == request.id.rawValue }.count, 1)
        let calls = channel.kinds.count
        XCTAssertThrowsError(try store.cancelSendRequest(id: request.id, actor: actor)) {
            guard case PlainpostError.validationFailed = $0 else { return XCTFail("\($0)") }
        }
        XCTAssertEqual(channel.kinds.count, calls, "a request that isn't pending is refused before the core is asked")
        XCTAssertThrowsError(try store.cancelSendRequest(id: SendRequestID("srq_missing"), actor: actor)) {
            guard case PlainpostError.notFound = $0 else { return XCTFail("\($0)") }
        }
    }

    func testACoreRefusalOverTheChannelIsTheStoreError() throws {
        let saved = try store.createDraft(draft("drf_xpc_conflict"), actor: actor)
        XCTAssertThrowsError(try store.deleteDraft(id: saved.id, expectedHash: "not-its-hash", actor: actor,
                                                   requiredIDPrefix: "drf_", requiredCreatorID: actor.id)) { error in
            XCTAssertEqual(error as? DraftOptimisticUpdateError, .conflict)
        }
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM drafts WHERE id = 'drf_xpc_conflict'"), 1)
    }

    func testTheChannelFailingIsAWriteFailureNotASwiftFallback() throws {
        channel.failsWith = PlainpostServiceClientError.serviceUnavailable
        XCTAssertThrowsError(try store.createDraft(draft("drf_xpc_down"), actor: actor)) { error in
            XCTAssertEqual(error as? PlainpostServiceClientError, .serviceUnavailable)
        }
        XCTAssertEqual(try coreCount("SELECT COUNT(*) FROM drafts WHERE id = 'drf_xpc_down'"), 0)
    }

    func testASubmitGoesOverTheChannelAsASubmit() async throws {
        let client = CoreServiceClient(channel: channel)
        do {
            _ = try await client.deliverApprovedSend(.init(requestID: "req_missing", actorID: actor.id))
            XCTFail("an unknown request isn't delivered")
        } catch PlainpostCore.CoreError.failed(let code, _) {
            // The core's own refusal, carried back as its response envelope.
            XCTAssertEqual(code, .mailRefused)
        }
        XCTAssertEqual(channel.submits.last, true)
        XCTAssertEqual(channel.kinds.last, "DeliverApprovedSend")
    }
}

/// The service end of the channel: the listener's admission, then the writer core's raw round trip.
private final class ServiceCoreChannel: PlainpostCoreRequestChannel, @unchecked Sendable {
    let core: PlainpostCore
    private let lock = NSLock()
    private var recorded: [(kind: String, submit: Bool)] = []
    var failsWith: (any Error)?

    init(core: PlainpostCore) { self.core = core }

    var kinds: [String] { lock.withLock { recorded.map(\.kind) } }
    var submits: [Bool] { lock.withLock { recorded.map(\.submit) } }

    private func admit(_ envelope: Data, submit: Bool) throws {
        if let failsWith { throw failsWith }
        let request = try PlainpostCoreRequestPolicy.admit(envelope, mode: submit ? .submit : .call)
        let kind = PlainpostCoreRequestPolicy.kind(of: request)
        lock.withLock { recorded.append((kind, submit)) }
    }

    func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        try admit(envelope, submit: false)
        return try core.callRaw(envelope)
    }

    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        try admit(envelope, submit: submit)
        guard submit else { return try core.callRaw(envelope) }
        return try JSONEncoder().encode(try await core.submitRaw(envelope))
    }
}
