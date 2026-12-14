import Foundation
import XCTest
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostNodeMailMode
import PlainpostNodeTransport
@testable import PlainpostSecrets
@testable import PlainpostService
@testable import PlainpostServiceIPC
import PlainpostNodeSeeding

/// The service's Node mail writer composition (the mirror itself runs in the writer core since P6-h2).
final class NodeMailMirrorServiceCompositionTests: XCTestCase {
    /// R4-F4: a service whose core didn't open (or whose split is blocked) gives every Node
    /// component the refusing writer, never the store's DEBUG-only Swift writer; with a core,
    /// `CoreNodeHostMailWriter`.
    func testTheServiceNodeMailWriterRefusesWithoutACoreAndIsTheCoresWithOne() throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-service-writer-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let databaseURL = directory.appendingPathComponent("plainpost.sqlite")
        let writerCore = try ServiceNodeMailWriterCore(besideDatabase: databaseURL)
        defer { writerCore.close() }
        let store = try writerCore.openStore(at: databaseURL)

        let refusing = PlainpostServiceComposition.nodeMailWriter(core: nil, store: store)
        XCTAssertTrue(refusing is RefusingNodeHostMailWriter)
        XCTAssertThrowsError(try refusing.markNodeBulkJobScheduled(jobID: "bm-1")) {
            guard case CoreWriteBoundaryError.noCoreWriter = $0 else { return XCTFail("\($0)") }
        }

        XCTAssertTrue(PlainpostServiceComposition.nodeMailWriter(core: writerCore.core, store: store) is CoreNodeHostMailWriter)
    }
}

/// A Node-only Mac: mirrored new mail waits in `awaiting_rules` until the rule
/// step makes it `ready`. Only a background-job drain ran that step, so a Mac
/// whose mail arrives only through the mirror alerted late or never (the event
/// expires after 15 minutes). The step runs after every mirror pass that
/// committed mail, whether or not the vault is open.
final class NodeMailMirrorNewMailAlertTests: XCTestCase {
    func testAMirrorPassThatCommittedNewMailMakesItsAlertReadyAndSignalsDelivery() async throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-service-mirror-alert-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("plainpost.sqlite").path)
        try store.migrate()
        let account = Account(id: AccountID("acc-node"), displayName: "Node", email: EmailAddress("n@example.test"),
                              imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccounts([account])
        let operations = PlainpostServiceOperations(
            applicationSupportURL: directory, store: store,
            assembly: SQLiteCredentialVaultAssembly(store: store, provider: MirrorAlertVaultKeyProvider()),
            backgroundJobWakeScheduler: MirrorAlertNoopWakeScheduler(),
            mailMonitorFactory: { _ in MirrorAlertNoopMailMonitor() }, nodeMailWriter: store
        )
        let message = MessageSummary(id: MessageID("msg-node-new"), threadID: nil, from: EmailAddress("s@example.test"),
                                     subject: "New", preview: "Hello", smartCategory: .personal)
        _ = try store.commitIncomingMessage(
            message, metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1,
            notificationDisposition: .candidate(providerArrivalAt: Date().addingTimeInterval(-2))
        )
        XCTAssertEqual(try store.macNewMailEvents(accountID: account.id).map(\.state), [.awaitingRules])
        let signals = MirrorAlertSignalCounter()
        let observer = NotificationCenter.default.addObserver(forName: MailStoreChangeSignal.notificationName, object: nil, queue: nil) { notification in
            if MailStoreChangeSignal.scope(from: notification) == .operations { signals.increment() }
        }
        defer { NotificationCenter.default.removeObserver(observer) }
        let committed = MirrorAlertSignalCounter()
        let after = PlainpostServiceComposition.afterNodeMirroring(operations: operations, mailCommitted: { committed.increment() })
        await after([account.id.rawValue])
        XCTAssertEqual(committed.value, 1, "the app hears the mirror committed mail, for its post-sync work")

        XCTAssertEqual(try store.macNewMailEvents(accountID: account.id).map(\.state), [.ready],
                       "the mirrored message's alert is ready without waiting for a background drain")
        XCTAssertGreaterThan(signals.value, 0, "the app's delivery hears about it at once")
    }

    /// Settings › Inbox's default Important policy, end to end on the Node mirror path: a
    /// mirrored person alerts, a mirrored newsletter doesn't.
    func testMirroredImportantMailAlertsAndANewsletterDoesNot() async throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-service-mirror-policy-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("plainpost.sqlite").path)
        try store.migrate()
        let account = Account(id: AccountID("acc-node"), displayName: "Node", email: EmailAddress("n@example.test"),
                              imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        try store.cacheAccounts([account])
        let nodeID = "30000000-0000-4000-8000-000000000801"
        let logicalMailboxID = String(repeating: "A", count: 43)
        let current = try store.mailSource(accountID: account.id)
        _ = try store.replaceMailSource(
            current.nodeBacked(nodeID: nodeID, logicalMailboxID: logicalMailboxID, providerIdentity: account.email.rawValue),
            expectedGeneration: current.generation
        )
        let scope = NodeMirrorScope(accountID: account.id, nodeID: nodeID, logicalMailboxID: logicalMailboxID)
        let operations = PlainpostServiceOperations(
            applicationSupportURL: directory, store: store,
            assembly: SQLiteCredentialVaultAssembly(store: store, provider: MirrorAlertVaultKeyProvider()),
            backgroundJobWakeScheduler: MirrorAlertNoopWakeScheduler(),
            mailMonitorFactory: { _ in MirrorAlertNoopMailMonitor() }, nodeMailWriter: store
        )
        func mirror(_ id: String, from: String, category: SmartCategory, uid: Int) throws -> MessageID {
            let message = MessageSummary(id: MessageID(id), threadID: nil, from: EmailAddress(from),
                                         subject: "New", preview: "Hello", smartCategory: category)
            _ = try store.commitMirroredMessage(
                message, metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                scope: scope, nodeMessageID: "node-\(id)",
                memberships: [MirroredMembership(key: StableMessageKey(accountID: account.id, mailboxPath: "INBOX",
                                                                       uidValidity: 7, uid: uid), flags: [])],
                notification: .candidate(providerArrivalAt: Date().addingTimeInterval(-2))
            )
            return message.id
        }
        let person = try mirror("msg-person", from: "anna@x.test", category: .personal, uid: 1)
        let newsletter = try mirror("msg-news", from: "news@shop.test", category: .newsletter, uid: 2)

        await operations.resolveNewMailRules()

        let states = Dictionary(uniqueKeysWithValues: try store.macNewMailEvents(accountID: account.id).map { ($0.messageID, $0.state) })
        XCTAssertEqual(states[person], .ready)
        XCTAssertEqual(states[newsletter], .suppressed)
    }
}

private final class MirrorAlertSignalCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var stored = 0
    var value: Int { lock.withLock { stored } }
    func increment() { lock.withLock { stored += 1 } }
}

private struct MirrorAlertVaultKeyProvider: VaultKeyProvider {
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { Data(repeating: 0x45, count: 32) }
    func countMatchingItems() async throws -> Int { 1 }
}

private actor MirrorAlertNoopMailMonitor: ServiceMailMonitoring {
    func start() {}
    func stop() {}
}

private struct MirrorAlertNoopWakeScheduler: BackgroundJobWakeScheduling {
    func replaceWake(at date: Date?, action: @escaping @Sendable () async -> Void) async {}
}

private final class ResolveCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var stored = 0
    var value: Int { lock.withLock { stored } }
    func increment() { lock.withLock { stored += 1 } }
}
