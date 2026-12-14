import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC
import PlainpostRuntimeTestSupport
@testable import PlainpostUI
import XCTest
import PlainpostTestSupport
import PlainpostNodeSeeding
import GRDB

/// P4-f2: the Mac's device-wide runtime reads lists, threads and the reader through the app's reader core
/// (`CoreMailStoreReaders`, installed by `PlainpostAppCore` for the service's core file) via
/// `CoreInboxProjectionSource`, as the iPhone does through its writer core; without a reader it reads over the
/// attach as before. The reader here is a scripted transport, so a row only the attach holds shows which path a
/// read took.
@MainActor
final class MacCoreReaderRuntimeTests: XCTestCase {
    private var databaseURL: URL!
    private var coreFile: URL?

    override func setUp() {
        databaseURL = SQLiteTestFiles.databaseURL("plainpost-mac-core-reader")
    }

    override func tearDown() {
        if let coreFile { CoreMailStoreReaders.uninstall(forCoreFile: coreFile) }
        FileManager.default.removeSQLiteDatabase(at: databaseURL)
        if let coreFile { FileManager.default.removeSQLiteDatabase(at: coreFile) }
    }

    private let account = Account(
        id: AccountID("acc_mac_reader"), displayName: "Mac", email: EmailAddress("mac@example.com"),
        username: "mac@example.com", imapHost: "imap.example.com", smtpHost: "smtp.example.com"
    )

    /// An account with one Inbox message, written over the attach (test seeding).
    private func seed() throws -> SQLiteMailStore {
        let store = try SQLiteMailStore(path: databaseURL.path)
        try store.migrate()
        try store.cacheAccounts([account])
        try store.databasePool.write { database in
            try database.execute(sql: """
                INSERT INTO messages (id, from_email, subject, preview, smart_category, account_id, mailbox_path)
                VALUES ('msg_mac_attach', 'a@example.com', 'Attach only', 'p', 'personal', 'acc_mac_reader', 'INBOX');
                INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id)
                VALUES ('acc_mac_reader', 'INBOX', 1, 1, 'msg_mac_attach');
                """)
        }
        coreFile = try URL(fileURLWithPath: XCTUnwrap(store.coreStorePath))
        return store
    }

    private func macRuntime() throws -> PlainpostAppRuntime {
        try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: databaseURL, keychainService: "PlainpostMacCoreReader.\(UUID().uuidString)",
                serviceClient: RuntimeServiceClientFake()
            ),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
    }

    func testTheMacRuntimeReadsFolderListsThroughTheReaderCore() async throws {
        _ = try seed()
        let reader = ScriptedReaderCore()
        CoreMailStoreReaders.install(reader.transport, forCoreFile: try XCTUnwrap(coreFile))
        let runtime = try macRuntime()
        defer { Task { await runtime.shutdown() } }

        let rows = try await runtime.folderRows(accountID: account.id, path: "INBOX", limit: 50)
        XCTAssertEqual(rows.map(\.id), [], "the reader core's answer, not the attach's row")
        XCTAssertTrue(reader.kinds.contains("MailboxRows"), "\(reader.kinds)")
    }

    func testWithoutAReaderTheMacRuntimeReadsOverTheAttach() async throws {
        _ = try seed()
        let runtime = try macRuntime()
        defer { Task { await runtime.shutdown() } }

        let rows = try await runtime.folderRows(accountID: account.id, path: "INBOX", limit: 50)
        XCTAssertEqual(rows.map(\.id), ["msg_mac_attach"])
        XCTAssertNil(runtime.macCoreChangeFollower, "no reader core: nothing follows the service's log")
    }

    /// With its reader core the Mac runtime follows the service's change log through it; alerts starting catch it up.
    func testTheMacRuntimeFollowsTheServicesLogThroughTheReaderCore() async throws {
        _ = try seed()
        let reader = ScriptedReaderCore()
        CoreMailStoreReaders.install(reader.transport, forCoreFile: try XCTUnwrap(coreFile))
        let runtime = try macRuntime()
        defer { Task { await runtime.shutdown() } }
        let follower = try XCTUnwrap(runtime.macCoreChangeFollower)
        follower.catchUp()
        XCTAssertTrue(reader.kinds.contains("ChangesSince"), "\(reader.kinds)")
        XCTAssertFalse(reader.kinds.contains("TrimChanges"), "the app never trims")
    }

    /// Opening an unread Direct message on the Mac: the person's `mail.mark_read` PerformAction on the service's core
    /// (agent-actions section 16: the typed `markRead` operation is retired), no undo entry, and the app writes
    /// nothing itself.
    func testOpeningAnUnreadDirectMessageIsThePersonsMarkReadPerformAction() async throws {
        let store = try seed()
        _ = try store.replaceMailSource(
            AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil,
                              providerIdentity: nil, generation: 1), expectedGeneration: 0)
        let core = await FakeMailIntentCore()
        let open = PlainpostAppRuntime.serviceCoreOpen(store: store, transport: core)
        let opened = try await open(MessageID("msg_mac_attach"))
        XCTAssertEqual(opened.id, MessageID("msg_mac_attach"))
        let performs = await core.performs
        XCTAssertEqual(performs.count, 1)
        let perform = try XCTUnwrap(performs.first)
        XCTAssertEqual(perform.actor, CoreAPIV1.ActionActor(origin: .human, surface: .ui))
        XCTAssertEqual(perform.action, .mailMarkRead(.init(messageIDs: ["msg_mac_attach"])))
        XCTAssertNil(perform.undoTitle, "opening isn't an action to take back")
        XCTAssertNil(perform.grantID)
        XCTAssertNil(perform.signature)
        // A service client without a core channel can't mark it: the open says so rather than writing it itself.
        let withoutChannel = PlainpostAppRuntime.serviceCoreOpen(store: store, serviceClient: RuntimeServiceClientFake())
        do {
            _ = try await withoutChannel(MessageID("msg_mac_attach"))
            XCTFail("an unread message opened with no core channel")
        } catch {
            XCTAssertEqual(error as? PlainpostServiceClientError, .serviceUnavailable)
        }
        XCTAssertEqual(try store.messageSummary(id: MessageID("msg_mac_attach"))?.isSeen, false)
    }
}

/// A reader core that answers every list with no rows, recording each request's kind.
private final class ScriptedReaderCore: @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [String] = []
    var kinds: [String] { lock.withLock { recorded } }

    var transport: CoreMailStoreReaders.Transport {
        { [self] data in
            let object = try JSONSerialization.jsonObject(with: data) as? [String: Any]
            let kind = (object?["request"] as? [String: Any])?["kind"] as? String ?? "?"
            lock.withLock { recorded.append(kind) }
            let result: CoreAPIV1.Result? = switch kind {
            case "MailboxPage": .mailboxPageResult(.init(messages: []))
            case "MailboxRows": .mailboxRowsResult(.init(rows: []))
            case "ChangesSince": .changesSinceResult(.init(changes: [], epoch: "e1"))
            // The runtime's unsettled Direct send intents (P5-r4 reads them through the core): none.
            case "DirectSendIntents": .directSendIntentsResult(.init(intents: []))
            // The definitions (P6-u3): none, already imported.
            case "Definitions": .definitionsResult(.init(
                mailRules: [], mailRuleStatuses: [], inboxSplits: [], senderSplitOverrides: [], reminderReturns: [],
                notificationPolicies: [], importedAt: 1
            ))
            default: nil
            }
            guard let result else {
                return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(
                    ok: false, error: .init(code: .invalidRequest, message: "not scripted: \(kind)")))
            }
            return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(ok: true, result: result))
        }
    }
}
